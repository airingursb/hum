package verify

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"path"
	"sort"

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
}

// checkTree rebuilds sampled versions of the line from changeset_files
// (replaying every change in version order) and compares each with what the
// interval tables say about that version: the files with their blob and
// mode (path_versions), and the directories with their direct-child counts
// (dir_versions). With Full it also checks every interval row against the
// change log, which covers versions that were not sampled (16.4 row 4).
func checkTree(ctx context.Context, pool *pgxpool.Pool, opts Options, c *checker) error {
	t := &treeCheck{pool: pool, c: c, names: map[int64]string{}}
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
	registered bool
}

// compare checks the interval tables at version v against the replayed state.
func (t *treeCheck) compare(ctx context.Context, v int64, expected map[int64]fileState) error {
	rows, err := t.pool.Query(ctx, `SELECT pv.path_id, p.path, pv.blob, pv.mode,
	       EXISTS (SELECT 1 FROM blobs b WHERE b.sha256 = pv.blob)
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
		if err := rows.Scan(&id, &name, &a.blob, &a.mode, &a.registered); err != nil {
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

	for id, a := range actual {
		if !a.registered {
			probs = append(probs, Problem{Kind: ProblemBlobUnknown, Seq: v, Path: t.name(id), Blob: hashText(a.blob)})
		}
		e, ok := expected[id]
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
		if _, ok := actual[id]; !ok {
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
// and every change opens and closes the matching intervals.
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
	          AND pv.blob = cf.new_blob AND pv.mode = cf.new_mode)`},
	{ProblemChangeNoClose, `SELECT cf.seq, cf.path_id, 'change replaces ' || encode(cf.old_blob, 'hex')
	  FROM changeset_files cf
	 WHERE cf.ref_id = $1 AND cf.old_blob IS NOT NULL AND NOT EXISTS (SELECT 1 FROM path_versions pv
	        WHERE pv.ref_id = cf.ref_id AND pv.path_id = cf.path_id AND pv.to_seq = cf.seq AND pv.blob = cf.old_blob)`},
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
