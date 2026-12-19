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

	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/sync/errgroup"

	"github.com/airingursb/hum/internal/core"
	"github.com/airingursb/hum/internal/store"
)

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
// 2). Rows whose content was deleted on purpose (purged, reclaimed by
// retention) are not part of the population.
func checkContent(ctx context.Context, pool *pgxpool.Pool, objects core.ObjectStore, opts Options, c *checker) error {
	const live = `purged_at IS NULL AND reclaimed_at IS NULL`
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM blobs WHERE `+live).Scan(&c.res.Total); err != nil {
		return fmt.Errorf("count blobs: %w", err)
	}
	if c.res.Total == 0 {
		return nil
	}
	const cols = `SELECT sha256, level, size, stored_size, compression, git_sha1 FROM blobs WHERE ` + live
	var q string
	var args []any
	if opts.Full {
		q = cols + ` ORDER BY sha256, level`
	} else {
		k := int64(math.Ceil(opts.Ratio * float64(c.res.Total)))
		if k < 1 {
			k = 1
		}
		// md5 keyed by the seed: a stable pseudo-random order, so a seed picks
		// the same rows again over the same table.
		q = cols + ` ORDER BY md5($1 || ':' || encode(sha256, 'hex') || ':' || level::text), sha256, level LIMIT $2`
		args = []any{strconv.FormatInt(opts.Seed, 10), k}
	}
	rows, err := pool.Query(ctx, q, args...)
	if err != nil {
		return fmt.Errorf("sample blobs: %w", err)
	}
	var picked []blobRow
	for rows.Next() {
		var b blobRow
		var sum []byte
		if err := rows.Scan(&sum, &b.level, &b.size, &b.storedSize, &b.compression, &b.gitSHA1); err != nil {
			rows.Close()
			return fmt.Errorf("scan blob: %w", err)
		}
		if len(sum) != len(b.sum) {
			c.add(Problem{Kind: ProblemHashMismatch, Blob: hashText(sum), Detail: fmt.Sprintf("blobs.sha256 has %d bytes", len(sum))})
			continue
		}
		copy(b.sum[:], sum)
		picked = append(picked, b)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return fmt.Errorf("sample blobs: %w", err)
	}

	var mu sync.Mutex
	var found []Problem
	var checked, skipped int64
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(opts.Parallel)
	for _, b := range picked {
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
	c.res.Checked, c.res.Skipped = checked, skipped
	if skipped > 0 {
		c.res.Note = "compressed (zstd) blobs: only the stored length is checked; this build has no zstd decoder"
	}
	return nil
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
