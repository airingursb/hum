package store

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// StagingStore is what the Reaper and DiscardUpload need from a backend:
// multipart uploads plus listing and deleting objects. FSStore and S3Store
// implement it.
type StagingStore interface {
	MultipartStore
	ObjectLister
	Deleter
	Exists(ctx context.Context, key string) (bool, error)
}

var (
	_ StagingStore = (*FSStore)(nil)
	_ StagingStore = (*S3Store)(nil)
)

// DiscardUpload ends an upload core has made void (cancelled, expired,
// content mismatch, draft abandoned), whatever stage it reached: it aborts
// the multipart upload if one is still open, then deletes the staging object
// in case it was already completed (proposal 4.3: an abort that fails
// because the upload was merged does not mean it is clean). id may be "" when
// no multipart upload was recorded. Safe to repeat; nil means neither the
// upload nor the object is left.
//
// Core must call it only for uploads it has moved to state 5, and must not
// call it for a key that is attached to a path (state 4): archived content
// lives under blobs/, but the staging key may still be read until the copy
// is done.
func DiscardUpload(ctx context.Context, st StagingStore, key, id string) error {
	if !IsStagingKey(key) {
		return fmt.Errorf("%w: %q is not a staging key", ErrBadKey, key)
	}
	if id != "" {
		if err := st.AbortMultipart(ctx, key, id); err != nil && !errors.Is(err, ErrNoSuchUpload) {
			return err
		}
	}
	if err := st.Delete(ctx, key); err != nil {
		return err
	}
	ok, err := st.Exists(ctx, key)
	if err != nil {
		return err
	}
	if ok {
		return fmt.Errorf("store: discard %s: object still present after delete", key)
	}
	return nil
}

// Reaper removes staging leftovers older than TTL (proposal 4.3, D12):
// unfinished multipart uploads (including ones core never recorded because
// humd died between create and insert) and staging objects of uploads that
// failed, were cancelled or expired. humd runs it on a timer, e.g. every
// 10 minutes:
//
//	r := &store.Reaper{Store: st, TTL: 24 * time.Hour, Live: liveUpload}
//	stats, err := r.Run(ctx)
//
// It only touches keys under Prefix (default StagingPrefix), never blobs/.
type Reaper struct {
	Store StagingStore
	// TTL: uploads initiated and objects written longer ago than this are
	// candidates. Must be longer than the upload session (at least
	// PartURLLifetime) so an upload still being sent is left alone.
	TTL time.Duration
	// Live is asked about every candidate key; true keeps it. humd should
	// answer true for keys whose uploads row is in state 1-4 and not past
	// expires_at, so verified uploads of an open draft and content not yet
	// archived survive.
	//
	// It is required: Run refuses to start without it. Age alone cannot
	// tell a leftover from an upload in use, because S3 stamps the object
	// that CompleteMultipartUpload makes with the time the multipart upload
	// was initiated, not when it was completed. A slow upload that took
	// longer than TTL to send, or an object completed and still waiting for
	// VerifyStaged, already looks older than TTL the moment it exists, and
	// an age-only pass would delete it.
	Live func(ctx context.Context, key string) (bool, error)
	// Prefix limits the scan; default StagingPrefix. Must be a staging
	// prefix.
	Prefix string
	// Limit caps the aborts plus deletes of one Run (default 1000), so one
	// run against a big backlog stays short; the next run continues.
	Limit int
	// Now is the clock (tests); nil means time.Now.
	Now func() time.Time
}

// ReapStats counts what one Run did.
type ReapStats struct {
	Aborted int // unfinished multipart uploads aborted
	Deleted int // staging objects deleted
	Kept    int // old candidates Live asked to keep
	// Errors are per-key failures; Run carries on past them and they are
	// retried on the next run.
	Errors []error
}

// Run does one pass. It returns an error only when listing fails or ctx
// ends; per-key failures are in ReapStats.Errors.
func (r *Reaper) Run(ctx context.Context) (ReapStats, error) {
	var stats ReapStats
	if r.Store == nil {
		return stats, errors.New("store: reaper has no store")
	}
	if r.Live == nil {
		// See Reaper.Live: by age alone a just-completed S3 object looks
		// as old as its multipart upload.
		return stats, errors.New("store: reaper has no Live check; age alone would delete uploads still in use")
	}
	if r.TTL < PartURLLifetime {
		return stats, fmt.Errorf("store: reaper TTL %s shorter than a part URL (%s)", r.TTL, PartURLLifetime)
	}
	prefix := r.Prefix
	if prefix == "" {
		prefix = StagingPrefix
	}
	if len(prefix) < len(StagingPrefix) || prefix[:len(StagingPrefix)] != StagingPrefix {
		return stats, fmt.Errorf("%w: reaper prefix %q outside %s", ErrBadKey, prefix, StagingPrefix)
	}
	limit := r.Limit
	if limit <= 0 {
		limit = 1000
	}
	now := time.Now
	if r.Now != nil {
		now = r.Now
	}
	cutoff := now().Add(-r.TTL)
	budget := func() bool { return stats.Aborted+stats.Deleted < limit }

	keep := func(key string) (bool, error) { return r.Live(ctx, key) }

	var km, im string
	for budget() {
		page, err := r.Store.ListMultipartUploads(ctx, prefix, km, im)
		if err != nil {
			return stats, err
		}
		for _, u := range page.Uploads {
			if !budget() {
				break
			}
			if !u.Initiated.Before(cutoff) || !IsStagingKey(u.Key) {
				continue
			}
			live, err := keep(u.Key)
			if err != nil {
				stats.Errors = append(stats.Errors, fmt.Errorf("store: reaper live %s: %w", u.Key, err))
				continue
			}
			if live {
				stats.Kept++
				continue
			}
			if err := r.Store.AbortMultipart(ctx, u.Key, u.ID); err != nil && !errors.Is(err, ErrNoSuchUpload) {
				stats.Errors = append(stats.Errors, err)
				continue
			}
			stats.Aborted++
		}
		if !page.Truncated {
			break
		}
		if page.NextKeyMarker == km && page.NextIDMarker == im {
			return stats, errors.New("store: reaper: upload list marker did not advance")
		}
		km, im = page.NextKeyMarker, page.NextIDMarker
	}

	after := ""
	for budget() {
		page, err := r.Store.ListObjects(ctx, prefix, after)
		if err != nil {
			return stats, err
		}
		for _, o := range page.Objects {
			if !budget() {
				break
			}
			if !o.Modified.Before(cutoff) || !IsStagingKey(o.Key) {
				continue
			}
			live, err := keep(o.Key)
			if err != nil {
				stats.Errors = append(stats.Errors, fmt.Errorf("store: reaper live %s: %w", o.Key, err))
				continue
			}
			if live {
				stats.Kept++
				continue
			}
			if err := r.Store.Delete(ctx, o.Key); err != nil {
				stats.Errors = append(stats.Errors, err)
				continue
			}
			stats.Deleted++
		}
		if !page.Truncated {
			break
		}
		if page.Next <= after {
			return stats, errors.New("store: reaper: object list marker did not advance")
		}
		after = page.Next
	}
	return stats, ctx.Err()
}
