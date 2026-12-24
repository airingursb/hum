package verify

import (
	"bytes"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"math"
	"sort"
	"strconv"
	"sync"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/sync/errgroup"

	"github.com/airingursb/hum/internal/core"
	"github.com/airingursb/hum/internal/store"
)

// batchSize is how many rows one keyset page reads (content check) and how
// many hashes one blob lookup sends (tree check). A variable so tests can
// page with a few rows.
var batchSize = 10000

// liveBlobs are the blobs rows the content check samples from: rows whose
// content was deleted on purpose (purged, reclaimed by retention) are not
// part of the population.
const liveBlobs = `purged_at IS NULL AND reclaimed_at IS NULL`

// blobRow is one blobs row picked for re-reading.
type blobRow struct {
	sum         core.Hash
	level       int16
	size        int64
	storedSize  int64
	compression int16
	gitSHA1     []byte
}

// checkContent re-reads a sample of blobs (all of them when Full) and checks
// each object's length, sha256 and git blob sha1 against its row (16.4 row
// 2).
//
// Rows are read in keyset pages of batchSize ordered by (sha256, level).
// Each page's objects are read concurrently (Options.Parallel) and its
// problems recorded before the next page is read, so memory is one page
// whatever the size of the table. The sample is the ceil(Ratio*total) rows
// with the smallest seeded md5 key (a stable pseudo-random order, so a seed
// picks the same rows again over the same table): one query finds the k-th
// smallest key, and the pages keep only rows at or below it.
func checkContent(ctx context.Context, pool *pgxpool.Pool, objects core.ObjectStore, opts Options, c *checker) error {
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM blobs WHERE `+liveBlobs).Scan(&c.res.Total); err != nil {
		return fmt.Errorf("count blobs: %w", err)
	}
	if c.res.Total == 0 {
		return nil
	}
	seed := strconv.FormatInt(opts.Seed, 10)
	threshold := "" // "" keeps every row
	if !opts.Full {
		k := int64(math.Ceil(opts.Ratio * float64(c.res.Total)))
		if k < 1 {
			k = 1
		}
		if k < c.res.Total {
			// LIMIT/OFFSET lets PostgreSQL keep only k keys while sorting.
			err := pool.QueryRow(ctx, `SELECT md5($1 || ':' || encode(sha256, 'hex') || ':' || level::text) AS k
			  FROM blobs WHERE `+liveBlobs+` ORDER BY k LIMIT 1 OFFSET $2`, seed, k-1).Scan(&threshold)
			if err != nil && !errors.Is(err, pgx.ErrNoRows) { // no rows: some went away since the count; take all
				return fmt.Errorf("sample blobs: %w", err)
			}
		}
	}

	var checked, skipped int64
	afterSum, afterLevel := []byte{}, int16(math.MinInt16)
	for {
		page, err := readBlobPage(ctx, pool, seed, threshold, afterSum, afterLevel, c)
		if err != nil {
			return err
		}
		var mu sync.Mutex
		var found []Problem
		g, gctx := errgroup.WithContext(ctx)
		g.SetLimit(opts.Parallel)
		for _, b := range page.rows {
			g.Go(func() error {
				ps, skip, err := checkObject(gctx, objects, b)
				if err != nil {
					return err
				}
				mu.Lock()
				defer mu.Unlock()
				found = append(found, ps...)
				if skip {
					skipped++
				} else {
					checked++
				}
				return nil
			})
		}
		if err := g.Wait(); err != nil {
			return err
		}
		sort.Slice(found, func(i, j int) bool {
			if found[i].Blob != found[j].Blob {
				return found[i].Blob < found[j].Blob
			}
			return found[i].Kind < found[j].Kind
		})
		for _, p := range found {
			c.add(p)
		}
		if !page.more {
			break
		}
		afterSum, afterLevel = page.lastSum, page.lastLevel
	}
	c.res.Checked, c.res.Skipped = checked, skipped
	if skipped > 0 {
		c.res.Note = fmt.Sprintf("%d compressed (zstd) blob(s) not hash-checked: this build has no zstd decoder, only their stored length was checked", skipped)
	}
	return checkPurged(ctx, pool, objects, opts, c)
}

// checkPurged looks, for every purged content (13.9, purges rows; all of
// them, not a sample: there are few), for an object hum would still name:
// the blob under every level ever written (levels_used) and every level a
// blobs row of it has, in both compressions, and its staging uploads. Any
// such object is purged_object_present: a write that raced the purge left
// it, or a purge stopped before its object step (purges.state 1). Running
// the purge again deletes it.
func checkPurged(ctx context.Context, pool *pgxpool.Pool, objects core.ObjectStore, opts Options, c *checker) error {
	rows, err := pool.Query(ctx, `SELECT p.sha256, p.state,
	    ARRAY(SELECT level FROM levels_used UNION SELECT level FROM blobs b WHERE b.sha256 = p.sha256 ORDER BY 1),
	    ARRAY(SELECT staging_key FROM uploads u WHERE u.sha256 = p.sha256 ORDER BY 1)
	  FROM purges p ORDER BY p.sha256`)
	if err != nil {
		return fmt.Errorf("read purges: %w", err)
	}
	type purged struct {
		sum   []byte
		state int16
		keys  []string
	}
	var all []purged
	for rows.Next() {
		var p purged
		var levels []int16
		var staging []string
		if err := rows.Scan(&p.sum, &p.state, &levels, &staging); err != nil {
			rows.Close()
			return fmt.Errorf("scan purge: %w", err)
		}
		var sum core.Hash
		copy(sum[:], p.sum)
		for _, l := range levels {
			p.keys = append(p.keys, store.BlobKey(l, sum, false), store.BlobKey(l, sum, true))
		}
		p.keys = append(p.keys, staging...)
		all = append(all, p)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return fmt.Errorf("read purges: %w", err)
	}
	var mu sync.Mutex
	var found []Problem
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(opts.Parallel)
	for _, p := range all {
		for _, k := range p.keys {
			g.Go(func() error {
				ok, err := objects.Exists(gctx, k)
				if err != nil {
					if gctx.Err() != nil {
						return gctx.Err()
					}
					mu.Lock()
					found = append(found, Problem{Kind: ProblemObjectRead, Blob: hashText(p.sum), Detail: k + ": " + err.Error()})
					mu.Unlock()
					return nil
				}
				if ok {
					detail := k
					if p.state == 1 {
						detail += " (purge not finished)"
					}
					mu.Lock()
					found = append(found, Problem{Kind: ProblemPurgedObject, Blob: hashText(p.sum), Detail: detail})
					mu.Unlock()
				}
				return nil
			})
		}
	}
	if err := g.Wait(); err != nil {
		return err
	}
	sort.Slice(found, func(i, j int) bool {
		if found[i].Blob != found[j].Blob {
			return found[i].Blob < found[j].Blob
		}
		return found[i].Detail < found[j].Detail
	})
	for _, p := range found {
		c.add(p)
	}
	return nil
}

// blobPage is one keyset page of blobs rows.
type blobPage struct {
	rows      []blobRow
	more      bool // the page was full: rows after (lastSum, lastLevel) may follow
	lastSum   []byte
	lastLevel int16
}

// readBlobPage reads the next batchSize live rows after (afterSum,
// afterLevel) in (sha256, level) order; with a threshold only rows whose
// seeded md5 key is <= threshold. A sha256 value of the wrong length is
// reported on c and left out of the page.
func readBlobPage(ctx context.Context, pool *pgxpool.Pool, seed, threshold string, afterSum []byte, afterLevel int16, c *checker) (blobPage, error) {
	q := `SELECT sha256, level, size, stored_size, compression, git_sha1 FROM blobs
	 WHERE ` + liveBlobs + ` AND (sha256, level) > ($1, $2)`
	args := []any{afterSum, afterLevel, batchSize}
	if threshold != "" {
		q += ` AND md5($4 || ':' || encode(sha256, 'hex') || ':' || level::text) <= $5`
		args = append(args, seed, threshold)
	}
	q += ` ORDER BY sha256, level LIMIT $3`
	rows, err := pool.Query(ctx, q, args...)
	if err != nil {
		return blobPage{}, fmt.Errorf("read blobs: %w", err)
	}
	defer rows.Close()
	var page blobPage
	n := 0
	for rows.Next() {
		var b blobRow
		var sum []byte
		if err := rows.Scan(&sum, &b.level, &b.size, &b.storedSize, &b.compression, &b.gitSHA1); err != nil {
			return blobPage{}, fmt.Errorf("scan blob: %w", err)
		}
		n++
		page.lastSum, page.lastLevel = sum, b.level
		if len(sum) != len(b.sum) {
			c.add(Problem{Kind: ProblemHashMismatch, Blob: hashText(sum), Detail: fmt.Sprintf("blobs.sha256 has %d bytes", len(sum))})
			continue
		}
		copy(b.sum[:], sum)
		page.rows = append(page.rows, b)
	}
	if err := rows.Err(); err != nil {
		return blobPage{}, fmt.Errorf("read blobs: %w", err)
	}
	page.more = n == batchSize
	return page, nil
}

// checkObject reads one object. skip is true when its content could not be
// decoded (the stored length is still checked). err is only for a cancelled
// context; object store failures become problems.
func checkObject(ctx context.Context, objects core.ObjectStore, b blobRow) (ps []Problem, skip bool, err error) {
	blob := hashText(b.sum[:])
	at := func(kind, detail string) {
		ps = append(ps, Problem{Kind: kind, Blob: blob, Detail: detail})
	}
	if b.compression != 0 && b.compression != 1 {
		at(ProblemUnknownCompr, fmt.Sprintf("compression %d", b.compression))
		return ps, false, nil
	}
	key := store.BlobKey(b.level, b.sum, b.compression == 1)
	rc, err := objects.Get(ctx, key)
	if err != nil {
		if ctx.Err() != nil {
			return nil, false, ctx.Err()
		}
		if errors.Is(err, store.ErrNotFound) {
			at(ProblemObjectMissing, key)
		} else {
			at(ProblemObjectRead, err.Error())
		}
		return ps, false, nil
	}
	defer rc.Close()

	if b.compression == 1 {
		// No zstd decoder yet (none is written in v0.1, and verify does not
		// pull in a dependency for it): only the stored length can be
		// checked. Decode and hash here when compression lands.
		n, err := io.Copy(io.Discard, rc)
		if err != nil {
			if ctx.Err() != nil {
				return nil, false, ctx.Err()
			}
			at(ProblemObjectRead, err.Error())
			return ps, false, nil
		}
		if n != b.storedSize {
			at(ProblemSizeMismatch, fmt.Sprintf("%s: stored %d bytes, blobs.stored_size %d", key, n, b.storedSize))
			return ps, false, nil
		}
		return ps, true, nil
	}

	sh := sha256.New()
	gh := sha1.New()
	fmt.Fprintf(gh, "blob %d\x00", b.size)
	n, err := io.Copy(io.MultiWriter(sh, gh), rc)
	if err != nil {
		if ctx.Err() != nil {
			return nil, false, ctx.Err()
		}
		at(ProblemObjectRead, err.Error())
		return ps, false, nil
	}
	if n != b.size {
		at(ProblemSizeMismatch, fmt.Sprintf("%s: object %d bytes, blobs.size %d", key, n, b.size))
	}
	if got := sh.Sum(nil); !bytes.Equal(got, b.sum[:]) {
		at(ProblemHashMismatch, fmt.Sprintf("%s: object hashes to %s", key, hashText(got)))
		return ps, false, nil
	}
	if n == b.size {
		if got := gh.Sum(nil); !bytes.Equal(got, b.gitSHA1) {
			at(ProblemGitSHA1, fmt.Sprintf("object %x, blobs.git_sha1 %x", got, b.gitSHA1))
		}
	}
	if b.storedSize != b.size {
		at(ProblemSizeMismatch, fmt.Sprintf("uncompressed blob with stored_size %d != size %d", b.storedSize, b.size))
	}
	return ps, false, nil
}
