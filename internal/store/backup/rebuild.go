package backup

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// rebuildChunk is how many changeset_files rows are read per query.
const rebuildChunk = 20000

// copyChunk is how many interval rows are buffered before a COPY.
const copyChunk = 10000

type pathInfo struct {
	parent int64 // 0 for the root
	fold   string
	depth  int16
}

type fileIv struct {
	from   int64
	parent int64
	fold   string
	blob   []byte
	mode   int16
	size   int64
}

type dirIv struct {
	from  int64
	count int
}

// Rebuild recomputes path_versions and dir_versions of every line from
// changesets and changeset_files, then drops the intervals pruned_ranges
// says were reclaimed (6.13). It replays each changeset exactly as the merge
// path writes it (pgcore writeLineFiles and applyDirDeltas, 7.4 step 10):
// a file with old_blob closes its live interval at seq, a file with
// new_blob opens one at seq; adds and deletes change the live-children
// count of the parent directory, and a directory whose count changes gets a
// new row, recursively up to the top-level directory. It also checks that
// every line's changesets run 1..head_seq without gaps.
//
// tx must see a consistent change log; the two tables are emptied first.
func Rebuild(ctx context.Context, tx pgx.Tx) error {
	if err := checkLines(ctx, tx); err != nil {
		return err
	}
	paths, err := loadPaths(ctx, tx)
	if err != nil {
		return err
	}
	sizes, err := loadSizes(ctx, tx)
	if err != nil {
		return err
	}
	for _, t := range []string{"path_versions", "dir_versions"} {
		if _, err := tx.Exec(ctx, `DELETE FROM `+t); err != nil {
			return fmt.Errorf("backup: clear %s: %w", t, err)
		}
	}
	rows, err := tx.Query(ctx, `SELECT DISTINCT ref_id FROM changeset_files ORDER BY ref_id`)
	if err != nil {
		return fmt.Errorf("backup: list lines: %w", err)
	}
	refs, err := pgx.CollectRows(rows, pgx.RowTo[int16])
	if err != nil {
		return fmt.Errorf("backup: list lines: %w", err)
	}
	for _, ref := range refs {
		r := &replay{tx: tx, ref: ref, paths: paths, sizes: sizes, files: map[int64]*fileIv{}, dirs: map[int64]*dirIv{}, delta: map[int64]int{}}
		if err := r.run(ctx); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(ctx, `DELETE FROM path_versions pv USING pruned_ranges pr
	  WHERE pv.ref_id = pr.ref_id AND pv.path_id = pr.path_id
	    AND pv.from_seq >= pr.from_seq AND pv.to_seq IS NOT NULL AND pv.to_seq <= pr.to_seq`); err != nil {
		return fmt.Errorf("backup: apply pruned ranges: %w", err)
	}
	return nil
}

// checkLines: every line's changesets are 1..head_seq and its head hash is
// the hash of the head changeset.
func checkLines(ctx context.Context, tx pgx.Tx) error {
	rows, err := tx.Query(ctx, `SELECT r.name, r.head_seq, r.head_hash = COALESCE(c.hash, r.head_hash),
	    (SELECT count(*) FROM changesets x WHERE x.ref_id = r.ref_id), (SELECT COALESCE(max(seq), 0) FROM changesets x WHERE x.ref_id = r.ref_id)
	  FROM refs r LEFT JOIN changesets c ON c.ref_id = r.ref_id AND c.seq = r.head_seq ORDER BY r.ref_id`)
	if err != nil {
		return fmt.Errorf("backup: check lines: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		var head, n, top int64
		var hashOK bool
		if err := rows.Scan(&name, &head, &hashOK, &n, &top); err != nil {
			return fmt.Errorf("backup: check lines: %w", err)
		}
		if n != head || top != head || !hashOK {
			return fmt.Errorf("backup: line %s: head %d, but %d changesets up to %d (or head hash differs)", name, head, n, top)
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("backup: check lines: %w", err)
	}
	var orphans int64
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM changesets c WHERE NOT EXISTS (SELECT 1 FROM refs r WHERE r.ref_id = c.ref_id)`).Scan(&orphans); err != nil {
		return fmt.Errorf("backup: check lines: %w", err)
	}
	if orphans > 0 {
		return fmt.Errorf("backup: %d changesets belong to no line", orphans)
	}
	return nil
}

func loadPaths(ctx context.Context, tx pgx.Tx) (map[int64]pathInfo, error) {
	rows, err := tx.Query(ctx, `SELECT path_id, COALESCE(parent_id, 0), name_fold, depth FROM paths`)
	if err != nil {
		return nil, fmt.Errorf("backup: read paths: %w", err)
	}
	defer rows.Close()
	out := map[int64]pathInfo{}
	for rows.Next() {
		var id int64
		var p pathInfo
		if err := rows.Scan(&id, &p.parent, &p.fold, &p.depth); err != nil {
			return nil, fmt.Errorf("backup: read paths: %w", err)
		}
		out[id] = p
	}
	return out, rows.Err()
}

// loadSizes maps sha256 to size, lowest level first like pgcore blobMetas.
func loadSizes(ctx context.Context, tx pgx.Tx) (map[[32]byte]int64, error) {
	rows, err := tx.Query(ctx, `SELECT DISTINCT ON (sha256) sha256, size FROM blobs ORDER BY sha256, level`)
	if err != nil {
		return nil, fmt.Errorf("backup: read blobs: %w", err)
	}
	defer rows.Close()
	out := map[[32]byte]int64{}
	for rows.Next() {
		var h []byte
		var n int64
		if err := rows.Scan(&h, &n); err != nil {
			return nil, fmt.Errorf("backup: read blobs: %w", err)
		}
		if len(h) == 32 {
			out[[32]byte(h)] = n
		}
	}
	return out, rows.Err()
}

type cfRow struct {
	seq    int64
	pathID int64
	old    []byte
	new    []byte
	mode   *int16
}

// replay rebuilds one line.
type replay struct {
	tx    pgx.Tx
	ref   int16
	paths map[int64]pathInfo
	sizes map[[32]byte]int64

	files map[int64]*fileIv
	dirs  map[int64]*dirIv
	delta map[int64]int // directory path_id -> change in live children in cur
	cur   int64

	pvOut [][]any
	dvOut [][]any
}

func (r *replay) run(ctx context.Context) error {
	lastSeq, lastPath := int64(0), int64(0)
	for {
		rows, err := r.tx.Query(ctx, `SELECT seq, path_id, old_blob, new_blob, new_mode FROM changeset_files
		  WHERE ref_id = $1 AND (seq, path_id) > ($2, $3) ORDER BY seq, path_id LIMIT $4`, r.ref, lastSeq, lastPath, rebuildChunk)
		if err != nil {
			return fmt.Errorf("backup: read changeset files: %w", err)
		}
		chunk, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (cfRow, error) {
			var c cfRow
			err := row.Scan(&c.seq, &c.pathID, &c.old, &c.new, &c.mode)
			return c, err
		})
		if err != nil {
			return fmt.Errorf("backup: read changeset files: %w", err)
		}
		for _, c := range chunk {
			if err := r.apply(c); err != nil {
				return err
			}
		}
		if err := r.flush(ctx, copyChunk); err != nil {
			return err
		}
		if len(chunk) < rebuildChunk {
			break
		}
		lastSeq, lastPath = chunk[len(chunk)-1].seq, chunk[len(chunk)-1].pathID
	}
	if err := r.applyDirs(); err != nil {
		return err
	}
	for id, iv := range r.files {
		r.pvOut = append(r.pvOut, r.pvRow(id, iv, nil))
	}
	for id, iv := range r.dirs {
		r.dvOut = append(r.dvOut, r.dvRow(id, iv, nil))
	}
	return r.flush(ctx, 0)
}

func (r *replay) apply(c cfRow) error {
	if c.seq != r.cur {
		if err := r.applyDirs(); err != nil {
			return err
		}
		r.cur = c.seq
	}
	p, ok := r.paths[c.pathID]
	if !ok {
		return fmt.Errorf("backup: changeset file %d@%d names path_id %d, which is not in paths", r.ref, c.seq, c.pathID)
	}
	if c.old != nil {
		iv, ok := r.files[c.pathID]
		if !ok {
			return fmt.Errorf("backup: changeset file %d@%d changes path_id %d, which is not live", r.ref, c.seq, c.pathID)
		}
		to := c.seq
		r.pvOut = append(r.pvOut, r.pvRow(c.pathID, iv, &to))
		delete(r.files, c.pathID)
	}
	if c.new != nil {
		if c.mode == nil {
			return fmt.Errorf("backup: changeset file %d@%d path_id %d has new_blob without new_mode", r.ref, c.seq, c.pathID)
		}
		var size int64
		if len(c.new) == 32 {
			size = r.sizes[[32]byte(c.new)]
		}
		r.files[c.pathID] = &fileIv{from: c.seq, parent: p.parent, fold: p.fold, blob: c.new, mode: *c.mode, size: size}
	}
	switch {
	case c.old == nil && c.new != nil:
		r.delta[p.parent]++
	case c.old != nil && c.new == nil:
		r.delta[p.parent]--
	}
	return nil
}

// applyDirs applies the directory deltas of changeset r.cur deepest first
// (pgcore applyDirDeltas).
func (r *replay) applyDirs() error {
	for len(r.delta) > 0 {
		var deepest int64
		dep := int16(-1)
		for d := range r.delta {
			p := r.paths[d]
			if p.depth > dep || (p.depth == dep && d < deepest) {
				deepest, dep = d, p.depth
			}
		}
		dlt := r.delta[deepest]
		delete(r.delta, deepest)
		p, ok := r.paths[deepest]
		if !ok {
			return fmt.Errorf("backup: directory path_id %d is not in paths", deepest)
		}
		if p.depth == 0 || dlt == 0 {
			continue
		}
		old, had := r.dirs[deepest]
		n := dlt
		if had {
			n += old.count
			to := r.cur
			r.dvOut = append(r.dvOut, r.dvRow(deepest, old, &to))
			delete(r.dirs, deepest)
		}
		if n < 0 {
			n = 0
		}
		if n > 0 {
			r.dirs[deepest] = &dirIv{from: r.cur, count: n}
		}
		wasLive, isLive := had && old.count > 0, n > 0
		if wasLive != isLive {
			if isLive {
				r.delta[p.parent]++
			} else {
				r.delta[p.parent]--
			}
		}
	}
	return nil
}

func (r *replay) pvRow(id int64, iv *fileIv, to *int64) []any {
	return []any{r.ref, id, iv.from, to, iv.parent, iv.fold, iv.blob, iv.mode, iv.size}
}

func (r *replay) dvRow(id int64, iv *dirIv, to *int64) []any {
	p := r.paths[id]
	return []any{r.ref, id, iv.from, to, p.parent, p.fold, int32(iv.count)}
}

// flush copies the buffered rows once more than min are waiting.
func (r *replay) flush(ctx context.Context, min int) error {
	if len(r.pvOut) > min {
		if _, err := r.tx.CopyFrom(ctx, pgx.Identifier{"path_versions"},
			[]string{"ref_id", "path_id", "from_seq", "to_seq", "parent_id", "name_fold", "blob", "mode", "size"}, pgx.CopyFromRows(r.pvOut)); err != nil {
			return fmt.Errorf("backup: write path_versions: %w", err)
		}
		r.pvOut = r.pvOut[:0]
	}
	if len(r.dvOut) > min {
		if _, err := r.tx.CopyFrom(ctx, pgx.Identifier{"dir_versions"},
			[]string{"ref_id", "dir_id", "from_seq", "to_seq", "parent_id", "name_fold", "live_children"}, pgx.CopyFromRows(r.dvOut)); err != nil {
			return fmt.Errorf("backup: write dir_versions: %w", err)
		}
		r.dvOut = r.dvOut[:0]
	}
	return nil
}
