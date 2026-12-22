package verify

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"path"
	"sort"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// fileState is one file at one version: content hash and mode
// (changeset_files.new_mode / path_versions.mode values).
type fileState struct {
	blob []byte
	mode int16
}

// treeCheck carries the tree check through one run.
type treeCheck struct {
	pool  *pgxpool.Pool
	c     *checker
	refID int16
	names map[int64]string // paths.path_id -> path
	// reclaimedSeen is every (blob, file) of Options.Ref that compare
	// reported as blob_reclaimed: retention does not report them again.
	reclaimedSeen blobPaths
}

// checkTree rebuilds sampled versions of the line from changeset_files
// (replaying every change in version order) and compares each with what the
// interval tables say about that version: the files with their blob and
// mode (path_versions), and the directories with their direct-child counts
// (dir_versions). With Full it also checks every interval row against the
// change log, which covers versions that were not sampled (16.4 row 4).
// Full does not rebuild more directory trees: that is opts.Versions.
//
// Files in a pruned_ranges row at a version are not expected in
// path_versions there (retention removed those rows, 6.13); blobs reclaimed
// by retention keep their blobs row and so are still registered, but a file
// whose blob has only reclaimed, unpurged rows is blob_reclaimed. With Full it also
// runs retentionChecks over every line, and draftRefs over every draft that
// still counts for the reclaim.
func checkTree(ctx context.Context, pool *pgxpool.Pool, opts Options, c *checker) error {
	t := &treeCheck{pool: pool, c: c, names: map[int64]string{}, reclaimedSeen: blobPaths{}}
	if err := t.line(ctx, opts); err != nil {
		return err
	}
	if opts.Full {
		if err := t.retention(ctx); err != nil {
			return err
		}
		return t.draftRefs(ctx, time.Now())
	}
	return nil
}

// line is the part of checkTree on opts.Ref.
func (t *treeCheck) line(ctx context.Context, opts Options) error {
	pool, c := t.pool, t.c
	var head int64
	err := pool.QueryRow(ctx, `SELECT ref_id, head_seq FROM refs WHERE name = $1`, opts.Ref).Scan(&t.refID, &head)
	if errors.Is(err, pgx.ErrNoRows) {
		c.add(Problem{Kind: ProblemRefMissing, Chain: opts.Ref, Detail: "no such line in refs"})
		return nil
	}
	if err != nil {
		return fmt.Errorf("read ref %s: %w", opts.Ref, err)
	}
	c.res.Total = head
	if head == 0 {
		return nil
	}
	versions := pickVersions(head, opts.Versions, opts.Seed)
	c.res.Versions = versions

	expected := map[int64]fileState{}
	var done int64
	for _, v := range versions {
		if err := t.replay(ctx, expected, done, v); err != nil {
			return err
		}
		done = v
		if err := t.compare(ctx, v, expected); err != nil {
			return err
		}
		c.res.Checked++
	}
	if opts.Full {
		if err := t.intervals(ctx, head); err != nil {
			return err
		}
	}
	return nil
}

// pickVersions returns n distinct versions in [1, head], ascending, always
// including head; n < 0 or n >= head means all of them.
func pickVersions(head int64, n int, seed int64) []int64 {
	if n < 0 || int64(n) >= head {
		out := make([]int64, head)
		for i := range out {
			out[i] = int64(i) + 1
		}
		return out
	}
	r := newRand(seed, 2)
	set := map[int64]bool{head: true}
	for len(set) < n {
		set[1+r.Int64N(head-1)] = true
	}
	out := make([]int64, 0, n)
	for v := range set {
		out = append(out, v)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

// replay applies the changes of versions (from, to] to state.
func (t *treeCheck) replay(ctx context.Context, state map[int64]fileState, from, to int64) error {
	rows, err := t.pool.Query(ctx, `SELECT path_id, new_blob, new_mode FROM changeset_files
	  WHERE ref_id = $1 AND seq > $2 AND seq <= $3 ORDER BY seq, path_id`, t.refID, from, to)
	if err != nil {
		return fmt.Errorf("read change log: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var blob []byte
		var mode *int16
		if err := rows.Scan(&id, &blob, &mode); err != nil {
			return fmt.Errorf("scan change log: %w", err)
		}
		if blob == nil {
			delete(state, id)
			continue
		}
		st := fileState{blob: blob}
		if mode != nil {
			st.mode = *mode
		}
		state[id] = st
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("read change log: %w", err)
	}
	return nil
}

// actualFile is a path_versions row covering the compared version.
type actualFile struct {
	fileState
	registered bool // the blob has a blobs row
	live       bool // ... and one of them is not reclaimed, or is purged
}

// compare checks the interval tables at version v against the replayed state.
func (t *treeCheck) compare(ctx context.Context, v int64, expected map[int64]fileState) error {
	rows, err := t.pool.Query(ctx, `SELECT pv.path_id, p.path, pv.blob, pv.mode
	  FROM path_versions pv LEFT JOIN paths p ON p.path_id = pv.path_id
	 WHERE pv.ref_id = $1 AND pv.from_seq <= $2 AND (pv.to_seq IS NULL OR pv.to_seq > $2)
	 ORDER BY pv.path_id, pv.from_seq`, t.refID, v)
	if err != nil {
		return fmt.Errorf("read path_versions at %d: %w", v, err)
	}
	actual := map[int64]actualFile{}
	var probs []Problem
	for rows.Next() {
		var id int64
		var name *string
		var a actualFile
		if err := rows.Scan(&id, &name, &a.blob, &a.mode); err != nil {
			rows.Close()
			return fmt.Errorf("scan path_versions: %w", err)
		}
		if name != nil {
			t.names[id] = *name
		}
		if _, dup := actual[id]; dup {
			probs = append(probs, Problem{Kind: ProblemOverlap, Seq: v, Path: t.name(id), Detail: "two path_versions rows cover this version"})
			continue
		}
		actual[id] = a
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return fmt.Errorf("read path_versions at %d: %w", v, err)
	}
	if err := t.loadNames(ctx, expected); err != nil {
		return err
	}
	if err := t.markRegistered(ctx, actual); err != nil {
		return err
	}
	pruned, err := t.prunedAt(ctx, v)
	if err != nil {
		return err
	}

	for id, a := range actual {
		switch {
		case !a.registered:
			probs = append(probs, Problem{Kind: ProblemBlobUnknown, Seq: v, Path: t.name(id), Blob: hashText(a.blob)})
		case !a.live:
			t.reclaimedSeen[blobPath{string(a.blob), id}] = true
			probs = append(probs, Problem{Kind: ProblemBlobReclaimed, Seq: v, Path: t.name(id), Blob: hashText(a.blob),
				Detail: "every blobs row of its content is reclaimed"})
		}
		e, ok := expected[id]
		if pruned[id] {
			ok = false // a pruned file has no interval row: any row is extra
		}
		switch {
		case !ok:
			probs = append(probs, Problem{Kind: ProblemFileExtra, Seq: v, Path: t.name(id), Blob: hashText(a.blob),
				Detail: "path_versions has the file, the change log does not"})
		case !bytes.Equal(e.blob, a.blob):
			probs = append(probs, Problem{Kind: ProblemBlobMismatch, Seq: v, Path: t.name(id),
				Detail: fmt.Sprintf("change log %s, path_versions %s", hashText(e.blob), hashText(a.blob))})
		case e.mode != a.mode:
			probs = append(probs, Problem{Kind: ProblemModeMismatch, Seq: v, Path: t.name(id),
				Detail: fmt.Sprintf("change log mode %d, path_versions mode %d", e.mode, a.mode)})
		}
	}
	for id, e := range expected {
		if _, ok := actual[id]; !ok && !pruned[id] {
			probs = append(probs, Problem{Kind: ProblemFileMissing, Seq: v, Path: t.name(id), Blob: hashText(e.blob),
				Detail: "the change log has the file, path_versions does not"})
		}
	}

	dirProbs, err := t.compareDirs(ctx, v, expected)
	if err != nil {
		return err
	}
	probs = append(probs, dirProbs...)
	sortProblems(probs)
	for _, p := range probs {
		t.c.add(p)
	}
	return nil
}

// markRegistered sets registered on the files whose blob has a blobs row,
// looking the distinct hashes up batchSize at a time. Every row counts,
// including purged and reclaimed ones: the content may be gone on purpose,
// but the blob was registered. live is set when one of the rows (any level)
// has reclaimed_at NULL or purged_at set: retention must not reclaim content
// a version still shows, but a purged row (an admin hard delete, before or
// after a reclaim) is not a retention problem, so it counts as live.
func (t *treeCheck) markRegistered(ctx context.Context, files map[int64]actualFile) error {
	var hashes [][]byte
	seen := map[string]bool{}
	for _, a := range files {
		if !seen[string(a.blob)] {
			seen[string(a.blob)] = true
			hashes = append(hashes, a.blob)
		}
	}
	known := map[string]bool{} // hash -> has a row not reclaimed, or purged
	for len(hashes) > 0 {
		n := min(len(hashes), batchSize)
		batch := hashes[:n]
		hashes = hashes[n:]
		rows, err := t.pool.Query(ctx, `SELECT sha256, bool_or(reclaimed_at IS NULL OR purged_at IS NOT NULL) FROM blobs
		 WHERE sha256 = ANY($1) GROUP BY sha256`, batch)
		if err != nil {
			return fmt.Errorf("look up blobs: %w", err)
		}
		for rows.Next() {
			var sum []byte
			var live bool
			if err := rows.Scan(&sum, &live); err != nil {
				rows.Close()
				return fmt.Errorf("scan blobs: %w", err)
			}
			known[string(sum)] = live
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return fmt.Errorf("look up blobs: %w", err)
		}
	}
	for id, a := range files {
		a.live, a.registered = known[string(a.blob)]
		files[id] = a
	}
	return nil
}

// prunedAt returns the files whose version v lies in a pruned_ranges row
// (6.13): the retention prune removed their interval rows, so the change
// log still has them but path_versions must not. They still count as
// directory children (a pruned file is listed, marked pruned).
func (t *treeCheck) prunedAt(ctx context.Context, v int64) (map[int64]bool, error) {
	rows, err := t.pool.Query(ctx, `SELECT path_id FROM pruned_ranges
	 WHERE ref_id = $1 AND from_seq <= $2 AND to_seq > $2`, t.refID, v)
	if err != nil {
		return nil, fmt.Errorf("read pruned_ranges at %d: %w", v, err)
	}
	defer rows.Close()
	out := map[int64]bool{}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scan pruned_ranges: %w", err)
		}
		out[id] = true
	}
	return out, rows.Err()
}

// compareDirs checks dir_versions at v against the directories implied by
// the replayed files: every ancestor of a file except the root exists, with
// live_children = its direct files plus subdirectories.
func (t *treeCheck) compareDirs(ctx context.Context, v int64, expected map[int64]fileState) ([]Problem, error) {
	children := map[string]map[string]bool{}
	for id := range expected {
		p, ok := t.names[id]
		if !ok {
			continue // reported as a file problem already, or unnamed
		}
		for child, dir := p, path.Dir(p); ; child, dir = dir, path.Dir(dir) {
			if children[dir] == nil {
				children[dir] = map[string]bool{}
			}
			children[dir][child] = true
			if dir == "/" || dir == "." {
				break
			}
		}
	}
	delete(children, "/")
	delete(children, ".")

	rows, err := t.pool.Query(ctx, `SELECT dv.dir_id, p.path, dv.live_children
	  FROM dir_versions dv LEFT JOIN paths p ON p.path_id = dv.dir_id
	 WHERE dv.ref_id = $1 AND dv.from_seq <= $2 AND (dv.to_seq IS NULL OR dv.to_seq > $2)
	 ORDER BY dv.dir_id, dv.from_seq`, t.refID, v)
	if err != nil {
		return nil, fmt.Errorf("read dir_versions at %d: %w", v, err)
	}
	defer rows.Close()
	var probs []Problem
	seen := map[string]bool{}
	for rows.Next() {
		var id int64
		var name *string
		var n int
		if err := rows.Scan(&id, &name, &n); err != nil {
			return nil, fmt.Errorf("scan dir_versions: %w", err)
		}
		p := fmt.Sprintf("dir path_id %d", id)
		if name != nil {
			p = *name
		}
		if seen[p] {
			probs = append(probs, Problem{Kind: ProblemDirOverlap, Seq: v, Path: p, Detail: "two dir_versions rows cover this version"})
			continue
		}
		seen[p] = true
		want, ok := children[p]
		switch {
		case !ok:
			probs = append(probs, Problem{Kind: ProblemDirExtra, Seq: v, Path: p, Detail: fmt.Sprintf("live_children %d, nothing under it in the change log", n)})
		case len(want) != n:
			probs = append(probs, Problem{Kind: ProblemDirCount, Seq: v, Path: p, Detail: fmt.Sprintf("dir_versions live_children %d, change log %d", n, len(want))})
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read dir_versions at %d: %w", v, err)
	}
	for d, want := range children {
		if !seen[d] {
			probs = append(probs, Problem{Kind: ProblemDirMissing, Seq: v, Path: d, Detail: fmt.Sprintf("%d entries under it in the change log", len(want))})
		}
	}
	return probs, nil
}

// loadNames fills t.names for path ids not seen yet.
func (t *treeCheck) loadNames(ctx context.Context, ids map[int64]fileState) error {
	var missing []int64
	for id := range ids {
		if _, ok := t.names[id]; !ok {
			missing = append(missing, id)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	rows, err := t.pool.Query(ctx, `SELECT path_id, path FROM paths WHERE path_id = ANY($1)`, missing)
	if err != nil {
		return fmt.Errorf("read paths: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var p string
		if err := rows.Scan(&id, &p); err != nil {
			return fmt.Errorf("scan paths: %w", err)
		}
		t.names[id] = p
	}
	return rows.Err()
}

func (t *treeCheck) name(id int64) string {
	if p, ok := t.names[id]; ok {
		return p
	}
	return fmt.Sprintf("path_id %d", id)
}

// intervalChecks are the Full checks of every interval row against the
// change log. Together with the empty start state they imply that every
// version, sampled or not, matches the replay: each interval starts where a
// change writes exactly that content and ends where a change replaces it,
// and every change opens and closes the matching intervals. Changes whose
// interval falls in a pruned_ranges row (6.13) are exempt: the prune removed
// that interval on purpose. A change at s opens [s, ...), pruned when
// from_seq <= s < to_seq; it closes an interval ending at s, pruned when
// from_seq < s <= to_seq.
var intervalChecks = []struct{ kind, sql string }{
	{ProblemOverlap, `SELECT x.from_seq, x.path_id, 'previous interval from ' || x.pfrom || ' to ' || coalesce(x.pto::text, 'now')
	  FROM (SELECT path_id, from_seq, lag(from_seq) OVER w AS pfrom, lag(to_seq) OVER w AS pto
	          FROM path_versions WHERE ref_id = $1 WINDOW w AS (PARTITION BY path_id ORDER BY from_seq)) x
	 WHERE x.pfrom IS NOT NULL AND (x.pto IS NULL OR x.pto > x.from_seq)`},
	{ProblemBadInterval, `SELECT from_seq, path_id, 'interval ' || from_seq || ' to ' || coalesce(to_seq::text, 'now') || ', head ' || $2::bigint
	  FROM path_versions WHERE ref_id = $1 AND (from_seq < 1 OR from_seq > $2::bigint OR to_seq <= from_seq OR to_seq > $2::bigint)`},
	{ProblemOpenWithout, `SELECT pv.from_seq, pv.path_id, 'interval from ' || pv.from_seq || ': ' || encode(pv.blob, 'hex') || ' mode ' || pv.mode
	  FROM path_versions pv
	 WHERE pv.ref_id = $1 AND NOT EXISTS (SELECT 1 FROM changeset_files cf
	        WHERE cf.ref_id = pv.ref_id AND cf.seq = pv.from_seq AND cf.path_id = pv.path_id
	          AND cf.new_blob = pv.blob AND cf.new_mode = pv.mode)`},
	{ProblemCloseWithout, `SELECT pv.to_seq, pv.path_id, 'interval from ' || pv.from_seq || ' closed at ' || pv.to_seq
	  FROM path_versions pv
	 WHERE pv.ref_id = $1 AND pv.to_seq IS NOT NULL AND NOT EXISTS (SELECT 1 FROM changeset_files cf
	        WHERE cf.ref_id = pv.ref_id AND cf.seq = pv.to_seq AND cf.path_id = pv.path_id AND cf.old_blob = pv.blob)`},
	{ProblemChangeNoOpen, `SELECT cf.seq, cf.path_id, 'change writes ' || encode(cf.new_blob, 'hex') || ' mode ' || coalesce(cf.new_mode::text, '-')
	  FROM changeset_files cf
	 WHERE cf.ref_id = $1 AND cf.new_blob IS NOT NULL AND NOT EXISTS (SELECT 1 FROM path_versions pv
	        WHERE pv.ref_id = cf.ref_id AND pv.path_id = cf.path_id AND pv.from_seq = cf.seq
	          AND pv.blob = cf.new_blob AND pv.mode = cf.new_mode)
	   AND NOT EXISTS (SELECT 1 FROM pruned_ranges pr
	        WHERE pr.ref_id = cf.ref_id AND pr.path_id = cf.path_id AND pr.from_seq <= cf.seq AND cf.seq < pr.to_seq)`},
	{ProblemChangeNoClose, `SELECT cf.seq, cf.path_id, 'change replaces ' || encode(cf.old_blob, 'hex')
	  FROM changeset_files cf
	 WHERE cf.ref_id = $1 AND cf.old_blob IS NOT NULL AND NOT EXISTS (SELECT 1 FROM path_versions pv
	        WHERE pv.ref_id = cf.ref_id AND pv.path_id = cf.path_id AND pv.to_seq = cf.seq AND pv.blob = cf.old_blob)
	   AND NOT EXISTS (SELECT 1 FROM pruned_ranges pr
	        WHERE pr.ref_id = cf.ref_id AND pr.path_id = cf.path_id AND pr.from_seq < cf.seq AND cf.seq <= pr.to_seq)`},
	{ProblemDirOverlap, `SELECT x.from_seq, x.dir_id, 'previous interval from ' || x.pfrom || ' to ' || coalesce(x.pto::text, 'now')
	  FROM (SELECT dir_id, from_seq, lag(from_seq) OVER w AS pfrom, lag(to_seq) OVER w AS pto
	          FROM dir_versions WHERE ref_id = $1 WINDOW w AS (PARTITION BY dir_id ORDER BY from_seq)) x
	 WHERE x.pfrom IS NOT NULL AND (x.pto IS NULL OR x.pto > x.from_seq)`},
}

func (t *treeCheck) intervals(ctx context.Context, head int64) error {
	var probs []Problem
	ids := map[int64]fileState{}
	type hit struct {
		kind, detail string
		seq, id      int64
	}
	var hits []hit
	for _, ic := range intervalChecks {
		q := ic.sql + fmt.Sprintf(" LIMIT %d", t.c.max+1)
		args := []any{t.refID}
		if ic.kind == ProblemBadInterval {
			args = append(args, head)
		}
		rows, err := t.pool.Query(ctx, q, args...)
		if err != nil {
			return fmt.Errorf("interval check %s: %w", ic.kind, err)
		}
		for rows.Next() {
			var h hit
			h.kind = ic.kind
			if err := rows.Scan(&h.seq, &h.id, &h.detail); err != nil {
				rows.Close()
				return fmt.Errorf("interval check %s: %w", ic.kind, err)
			}
			hits = append(hits, h)
			ids[h.id] = fileState{}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return fmt.Errorf("interval check %s: %w", ic.kind, err)
		}
	}
	if err := t.loadNames(ctx, ids); err != nil {
		return err
	}
	for _, h := range hits {
		probs = append(probs, Problem{Kind: h.kind, Seq: h.seq, Path: t.name(h.id), Detail: h.detail})
	}
	sortProblems(probs)
	for _, p := range probs {
		t.c.add(p)
	}
	return nil
}

func sortProblems(ps []Problem) {
	sort.Slice(ps, func(i, j int) bool {
		a, b := ps[i], ps[j]
		if a.Seq != b.Seq {
			return a.Seq < b.Seq
		}
		if a.Path != b.Path {
			return a.Path < b.Path
		}
		return a.Kind < b.Kind
	})
}
