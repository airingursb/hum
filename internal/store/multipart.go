package store

import (
	"bytes"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/airingursb/hum/internal/core"
)

// Multipart direct upload, storage side (proposal #181, 3a and 4).
//
// The client PUTs parts straight to the object store with short-lived signed
// URLs; humd never carries the bytes. After the parts are complete humd
// joins them into the upload's own staging key and streams the object back
// once (VerifyStaged) to check size and SHA-256 before the upload may be
// referenced. Nothing here holds more than one fixed buffer of file content.
//
// Who calls what (core owns the uploads row and its state; this package only
// touches objects):
//
//	start     key := StagingKey(...); id, _ := ms.CreateMultipart(ctx, key)      state 1, store id in multipart_id
//	sign      plan := PlanParts(size, partSize); ms.SignPart(ctx, key, id, plan, n, plan.PartLen(n), PartURLLifetime)
//	complete  FinishMultipart(ctx, ms, key, id, plan)                               1 -> 2, or stay 1 on ErrPartsMissing
//	verify    VerifyStaged(ctx, objs, key, size, sum)                               2 -> 3, or 5 when IsContentMismatch
//	abort     ms.AbortMultipart(ctx, key, id)                                       -> 5
//	reap      (&Reaper{...}).Run(ctx) on a timer                                    expired 1/2/5 leftovers

// Limits for multipart uploads. They are separate from core.MaxUploadSize so
// the single PUT and the git import keep their 100 MB limit.
const (
	// MaxMultipartSize is the largest file a multipart upload may carry
	// (roadmap: 2 GB per file).
	MaxMultipartSize = core.MaxMultipartSize
	// MinMultipartSize: smaller files use the single PUT.
	MinMultipartSize int64 = core.MaxUploadSize + 1
	// DefaultPartSize is what core should store in part_size for new
	// uploads: 128 parts for a 2 GB file, each small enough to resend
	// within one PartURLLifetime on a slow link.
	DefaultPartSize int64 = 16 << 20
	// MinPartSize is S3's lower bound for every part but the last.
	MinPartSize int64 = 5 << 20
	// MaxPartSize is S3's upper bound for one part.
	MaxPartSize int64 = 5 << 30
	// MaxParts is S3's limit on part numbers (1..10000).
	MaxParts = 10000
	// PartURLLifetime is how long a signed part URL works (7.3).
	PartURLLifetime = core.UploadPartURLLifetime
	// listPartsPage is how many parts one ListParts call returns at most.
	listPartsPage = 1000
	// verifyBuffer is the read buffer VerifyStaged uses; memory per
	// verification is this plus the hash states, whatever the file size.
	verifyBuffer = 256 << 10
)

// Multipart errors.
var (
	// ErrNoSuchUpload: the multipart upload id is unknown to the backend
	// (never created, already completed or aborted).
	ErrNoSuchUpload = errors.New("store: no such multipart upload")
	// ErrPartsMissing: FinishMultipart found gaps; see *PartsError.
	ErrPartsMissing = errors.New("store: multipart parts missing")
	// ErrBadParts: parts that cannot become the declared object (wrong
	// length, out of range, too large in total).
	ErrBadParts = errors.New("store: multipart parts do not match the plan")
	// ErrTooLarge: declared size above MaxMultipartSize or a plan that
	// needs more than MaxParts parts.
	ErrTooLarge = errors.New("store: multipart upload too large")
	// ErrContentMismatch: VerifyStaged read an object whose length or
	// SHA-256 is not what was declared. The staging object has been
	// deleted; the upload must go to state 5 (void).
	ErrContentMismatch = errors.New("store: staged content does not match")
)

// MultipartStore is core.MultipartStore (#207, D46): the optional storage
// interface for direct multipart uploads. FSStore and S3Store implement it
// (asserted below); core checks for it with a type assertion. Both
// implementations refuse keys outside StagingPrefix (ErrBadKey), so a
// multipart upload never writes archived content directly; SignPart refuses
// plans over MaxMultipartSize or MaxParts and parts whose size is not the
// plan's (ErrBadParts), and never signs for longer than PartURLLifetime.
type MultipartStore = core.MultipartStore

var (
	_ MultipartStore = (*FSStore)(nil)
	_ MultipartStore = (*S3Store)(nil)
)

// ObjectLister pages through stored objects by key; the Reaper uses it to
// find staging objects that outlived their upload.
type ObjectLister interface {
	// ListObjects returns objects whose key starts with prefix, in key
	// order, after the key "after" (exclusive; "" = from the start).
	ListObjects(ctx context.Context, prefix, after string) (ObjectPage, error)
}

// SignedPart is core.SignedPart (#207).
type SignedPart = core.SignedPart

// Part is core.Part (#207).
type Part = core.Part

// PartPage is core.PartPage (#207).
type PartPage = core.PartPage

// CompletedPart is core.CompletedPart (#207).
type CompletedPart = core.CompletedPart

// PendingUpload is core.PendingUpload (#207).
type PendingUpload = core.PendingUpload

// UploadPage is core.UploadPage (#207).
type UploadPage = core.UploadPage

// ObjectInfo describes a stored object.
type ObjectInfo struct {
	Key      string
	Size     int64
	Modified time.Time
}

// ObjectPage is one page of ListObjects.
type ObjectPage struct {
	Objects   []ObjectInfo
	Truncated bool
	// Next is the "after" for the next page when Truncated.
	Next string
}

// PartPlan is core.PartPlan (#207): how a file of Size bytes is cut.
type PartPlan = core.PartPlan

// PlanParts cuts size into parts of partSize (0 = DefaultPartSize). It
// refuses sizes outside [MinMultipartSize, MaxMultipartSize] and part sizes
// S3 would not accept.
func PlanParts(size, partSize int64) (PartPlan, error) {
	if partSize == 0 {
		partSize = DefaultPartSize
	}
	if partSize < MinPartSize || partSize > MaxPartSize {
		return PartPlan{}, fmt.Errorf("%w: part size %d outside [%d, %d]", ErrBadParts, partSize, MinPartSize, MaxPartSize)
	}
	if size > MaxMultipartSize {
		return PartPlan{}, fmt.Errorf("%w: %d bytes, limit %d", ErrTooLarge, size, MaxMultipartSize)
	}
	if size < MinMultipartSize {
		return PartPlan{}, fmt.Errorf("%w: %d bytes fit a single PUT (multipart starts at %d)", ErrBadParts, size, MinMultipartSize)
	}
	count := (size + partSize - 1) / partSize
	if count > MaxParts {
		return PartPlan{}, fmt.Errorf("%w: %d parts, limit %d", ErrTooLarge, count, MaxParts)
	}
	return PartPlan{Size: size, PartSize: partSize, Count: int(count), Last: size - (count-1)*partSize}, nil
}

// checkPlan refuses plans that do not describe one file within the multipart
// limits: 1..MaxParts parts, at most MaxMultipartSize bytes in total, parts
// of at most MaxPartSize, and Size, PartSize, Count and Last agreeing with
// each other. It does not apply MinMultipartSize or MinPartSize (S3 enforces
// the latter itself at Complete), so small plans stay usable in tests; core
// builds real plans with PlanParts, which does.
func checkPlan(p PartPlan) error {
	if p.Size > MaxMultipartSize {
		return fmt.Errorf("%w: %w: plan for %d bytes, limit %d", ErrBadParts, ErrTooLarge, p.Size, MaxMultipartSize)
	}
	if p.Count > MaxParts {
		return fmt.Errorf("%w: %w: plan of %d parts, limit %d", ErrBadParts, ErrTooLarge, p.Count, MaxParts)
	}
	if p.Count < 1 || p.Size < 1 || p.PartSize < 1 || p.PartSize > MaxPartSize ||
		p.Last < 1 || p.Last > p.PartSize || int64(p.Count-1)*p.PartSize+p.Last != p.Size {
		return fmt.Errorf("%w: inconsistent plan %+v", ErrBadParts, p)
	}
	return nil
}

// stagingRoots are the key prefixes a backend accepts multipart uploads
// under: StagingPrefix, and for a backend a LevelRouter level uses with a
// key prefix, that prefix + StagingPrefix (the router passes keys with the
// route's prefix in front). It never includes blobs/, so a multipart upload
// still cannot write archived content directly.
type stagingRoots struct{ extra []string }

// allowStagingRoot adds root (ending in StagingPrefix) to the accepted
// prefixes. Only newLevelRouter calls it, while it builds the router,
// before the store is in use.
func (s *stagingRoots) allowStagingRoot(root string) {
	for _, r := range s.extra {
		if r == root {
			return
		}
	}
	s.extra = append(s.extra, root)
}

// checkStaging is checkStagingKey that also accepts the extra roots.
func (s *stagingRoots) checkStaging(key string) error {
	if err := checkKey(key); err != nil {
		return err
	}
	if IsStagingKey(key) {
		return nil
	}
	for _, r := range s.extra {
		if strings.HasPrefix(key, r) && len(key) > len(r) {
			return nil
		}
	}
	return fmt.Errorf("%w: multipart upload to %q, not a staging key", ErrBadKey, key)
}

// checkStagingKey refuses keys outside StagingPrefix for multipart uploads:
// their content is unverified until VerifyStaged, so it must never land
// where archived content lives, whatever the caller passes.
func checkStagingKey(key string) error {
	if err := checkKey(key); err != nil {
		return err
	}
	if !IsStagingKey(key) {
		return fmt.Errorf("%w: multipart upload to %q, not a staging key", ErrBadKey, key)
	}
	return nil
}

// checkPartArgs validates a SignPart request against its plan and returns
// the ttl to sign with, capped at PartURLLifetime.
func checkPartArgs(plan PartPlan, partNumber int, size int64, ttl time.Duration) (time.Duration, error) {
	if err := checkPlan(plan); err != nil {
		return 0, err
	}
	if partNumber < 1 || partNumber > plan.Count {
		return 0, fmt.Errorf("%w: part number %d outside 1..%d", ErrBadParts, partNumber, plan.Count)
	}
	if want := plan.PartLen(partNumber); size != want {
		return 0, fmt.Errorf("%w: part %d is %d bytes in the plan, asked to sign %d", ErrBadParts, partNumber, want, size)
	}
	if ttl < time.Second {
		return 0, fmt.Errorf("store: sign ttl %s out of range", ttl)
	}
	return min(ttl, PartURLLifetime), nil
}

// PartsError lists what is missing when FinishMultipart cannot complete;
// errors.Is(err, ErrPartsMissing). The upload stays open for the client to
// send the missing parts.
type PartsError struct {
	Missing []int
}

func (e *PartsError) Error() string {
	const show = 20
	ns := make([]string, 0, show)
	for i, n := range e.Missing {
		if i == show {
			ns = append(ns, "...")
			break
		}
		ns = append(ns, strconv.Itoa(n))
	}
	return fmt.Sprintf("store: %d multipart parts missing: %s", len(e.Missing), strings.Join(ns, ","))
}

func (e *PartsError) Unwrap() error { return ErrPartsMissing }

// CheckParts matches what the backend holds against the plan: every part
// 1..Count present once with its planned length, nothing outside the range.
// It returns the list to complete with, or *PartsError for gaps, or
// ErrBadParts for parts that can never fit (resend them).
func CheckParts(plan PartPlan, parts []Part) ([]CompletedPart, error) {
	sorted := append([]Part(nil), parts...)
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].Number < sorted[j].Number })
	out := make([]CompletedPart, 0, plan.Count)
	var missing []int
	var bad []string
	next := 1
	for i, p := range sorted {
		if i > 0 && p.Number == sorted[i-1].Number {
			bad = append(bad, fmt.Sprintf("part %d listed twice", p.Number))
			continue
		}
		if p.Number < 1 || p.Number > plan.Count {
			bad = append(bad, fmt.Sprintf("part %d outside 1..%d", p.Number, plan.Count))
			continue
		}
		for ; next < p.Number; next++ {
			missing = append(missing, next)
		}
		next = p.Number + 1
		if want := plan.PartLen(p.Number); p.Size != want {
			bad = append(bad, fmt.Sprintf("part %d is %d bytes, want %d", p.Number, p.Size, want))
			continue
		}
		out = append(out, CompletedPart{Number: p.Number, ETag: p.ETag})
	}
	for ; next <= plan.Count; next++ {
		missing = append(missing, next)
	}
	if len(bad) > 0 {
		return nil, fmt.Errorf("%w: %s", ErrBadParts, strings.Join(bad, "; "))
	}
	if len(missing) > 0 {
		return nil, &PartsError{Missing: missing}
	}
	return out, nil
}

// ListAllParts pages through ListParts. It stops with ErrBadParts once more
// than maxParts parts come back, so a hostile or broken backend cannot grow
// the list without bound.
func ListAllParts(ctx context.Context, ms MultipartStore, key, id string, maxParts int) ([]Part, error) {
	var all []Part
	marker := 0
	for {
		page, err := ms.ListParts(ctx, key, id, marker)
		if err != nil {
			return nil, err
		}
		all = append(all, page.Parts...)
		if len(all) > maxParts {
			return nil, fmt.Errorf("%w: more than %d parts listed", ErrBadParts, maxParts)
		}
		if !page.Truncated {
			return all, nil
		}
		if page.NextMarker <= marker {
			return nil, fmt.Errorf("store: list parts %s: marker did not advance", key)
		}
		marker = page.NextMarker
	}
}

// FinishMultipart lists the parts, checks them against plan (core rebuilds
// it with PlanParts from the stored size and part_size) and completes the
// upload into key. The result is only "received" (state 2): call
// VerifyStaged before the upload may be referenced.
//
// On *PartsError (ErrPartsMissing) the upload is still open. On
// ErrNoSuchUpload the upload may already have been completed by an earlier
// call whose answer was lost: check Exists(key) and verify that object.
func FinishMultipart(ctx context.Context, ms MultipartStore, key, id string, plan PartPlan) error {
	if err := checkPlan(plan); err != nil {
		return err
	}
	parts, err := ListAllParts(ctx, ms, key, id, plan.Count+listPartsPage)
	if err != nil {
		return err
	}
	done, err := CheckParts(plan, parts)
	if err != nil {
		return err
	}
	return ms.CompleteMultipart(ctx, key, id, done)
}

// Verified is what a successful VerifyStaged measured; core writes it into
// the uploads row with state 3 (compression 0, stored_size = Size).
type Verified struct {
	Size      int64
	SHA256    core.Hash
	GitSHA1   []byte // sha1("blob <size>\x00" + content)
	IsText    bool   // git's rule: no NUL in the first 8000 bytes
	LineCount int64  // number of '\n' bytes; meaningful when IsText
}

// ContentError says why VerifyStaged rejected an object;
// errors.Is(err, ErrContentMismatch).
type ContentError struct {
	Key string
	// Reason is "too_long", "too_short" or "hash_mismatch".
	Reason   string
	Declared int64
	// Read is how many bytes were read (at most Declared+1 for too_long).
	Read   int64
	Actual core.Hash // set for hash_mismatch
	// DeleteErr is set when removing the rejected object failed; retry the
	// delete later (the Reaper will).
	DeleteErr error
}

func (e *ContentError) Error() string {
	s := fmt.Sprintf("store: staged %s: %s (declared %d bytes, read %d)", e.Key, e.Reason, e.Declared, e.Read)
	if e.DeleteErr != nil {
		s += "; delete failed: " + e.DeleteErr.Error()
	}
	return s
}

func (e *ContentError) Unwrap() error { return ErrContentMismatch }

// Getter is the part of core.ObjectStore VerifyStaged needs.
type Getter interface {
	Get(ctx context.Context, key string) (io.ReadCloser, error)
}

// Deleter is the part of core.ObjectStore used to drop rejected objects.
type Deleter interface {
	Delete(ctx context.Context, key string) error
}

// VerifyStaged streams the object at key once with a fixed buffer, counting
// bytes and computing SHA-256, git's blob SHA-1 and the text flag, and
// stops reading as soon as it has more than size bytes. Memory does not
// depend on the object's size.
//
// If the object is longer, shorter or hashes differently from (size, sum),
// it deletes the object (when objs is also a Deleter) and returns a
// *ContentError: the upload is void. Any other error (missing object, read
// failure, cancelled context) leaves the object alone and the upload in
// state 2 for a retry; never treat those as a hash mismatch.
func VerifyStaged(ctx context.Context, objs Getter, key string, size int64, sum core.Hash) (Verified, error) {
	if size < 0 {
		return Verified{}, fmt.Errorf("store: verify %s: negative size", key)
	}
	rc, err := objs.Get(ctx, key)
	if err != nil {
		return Verified{}, err
	}
	defer rc.Close()

	sh := sha256.New()
	gh := sha1.New()
	fmt.Fprintf(gh, "blob %d\x00", size)
	text := true
	var lines, n int64
	buf := make([]byte, verifyBuffer)
	src := ctxReader{ctx, io.LimitReader(rc, size+1)}
	for {
		k, rerr := src.Read(buf)
		if k > 0 {
			b := buf[:k]
			if n+int64(k) > size {
				// One byte past the declaration is enough to reject; do
				// not read the rest of an oversized object.
				n += int64(k)
				return Verified{}, rejectStaged(ctx, objs, &ContentError{Key: key, Reason: "too_long", Declared: size, Read: n})
			}
			if text && n < 8000 {
				head := b
				if rem := 8000 - n; int64(len(head)) > rem {
					head = head[:rem]
				}
				text = bytes.IndexByte(head, 0) < 0
			}
			lines += int64(bytes.Count(b, newline))
			sh.Write(b)
			gh.Write(b)
			n += int64(k)
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return Verified{}, fmt.Errorf("store: verify %s: read after %d bytes: %w", key, n, rerr)
		}
	}
	if n < size {
		return Verified{}, rejectStaged(ctx, objs, &ContentError{Key: key, Reason: "too_short", Declared: size, Read: n})
	}
	var got core.Hash
	copy(got[:], sh.Sum(nil))
	if got != sum {
		return Verified{}, rejectStaged(ctx, objs, &ContentError{Key: key, Reason: "hash_mismatch", Declared: size, Read: n, Actual: got})
	}
	return Verified{Size: n, SHA256: got, GitSHA1: gh.Sum(nil), IsText: text, LineCount: lines}, nil
}

var newline = []byte{'\n'}

func rejectStaged(ctx context.Context, objs Getter, e *ContentError) error {
	if d, ok := objs.(Deleter); ok {
		// The read may have been cut by ctx; the delete should still run.
		dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		e.DeleteErr = d.Delete(dctx, e.Key)
	}
	return e
}

// IsStagingKey reports whether key is under the staging prefix (both the
// v0.1 layout staging/{draft}/{upload} and the per-level layout
// staging/l{level}/{draft}/{upload}).
func IsStagingKey(key string) bool { return strings.HasPrefix(key, StagingPrefix) && ValidKey(key) }

// StagingPrefix is the prefix every staging key starts with.
const StagingPrefix = "staging/"

// LevelStagingKey is the per-level staging layout agreed for K-2
// (staging/l{level}/{draft_id}/{upload_id}): the level is the highest one
// the draft may touch, chosen by core when the upload starts, so a level
// router can send the multipart upload to that level's backend and every
// later call (sign, list, complete, verify, abort, delete) finds the same
// backend from the stored key.
func LevelStagingKey(level int16, draftID, uploadID string) string {
	return "staging/l" + strconv.Itoa(int(level)) + "/" + draftID + "/" + uploadID
}

// StagingLevel returns the level of a LevelStagingKey; ok is false for the
// v0.1 layout or anything else.
func StagingLevel(key string) (level int16, ok bool) {
	rest, found := strings.CutPrefix(key, "staging/l")
	if !found {
		return 0, false
	}
	seg, _, found := strings.Cut(rest, "/")
	if !found || seg == "" || (len(seg) > 1 && seg[0] == '0') {
		return 0, false
	}
	v, err := strconv.ParseInt(seg, 10, 16)
	if err != nil || v < 0 {
		return 0, false
	}
	return int16(v), true
}
