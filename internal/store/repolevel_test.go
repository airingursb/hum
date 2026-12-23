package store_test

import (
	"context"
	"crypto/sha256"
	"fmt"
	"path"
	"strings"
	"testing"

	"github.com/airingursb/hum/internal/core"
	"github.com/airingursb/hum/internal/store"
	"github.com/airingursb/hum/internal/store/pgtest"
)

func TestLikePrefix(t *testing.T) {
	for in, want := range map[string]string{
		"/cli/":    "/cli/%",
		"/a_b/":    `/a\_b/%`,
		"/100%/":   `/100\%/%`,
		`/back\x/`: `/back\\x/%`,
		`/_%\/`:    `/\_\%\\/%`,
	} {
		if got := store.LikePrefix(in); got != want {
			t.Errorf("LikePrefix(%q) = %q, want %q", in, got, want)
		}
	}
}

// levelFixture writes paths, path_versions and blobs rows straight into the
// tables, the three RepoLevel reads.
type levelFixture struct {
	t    *testing.T
	ctx  context.Context
	pool store.Querier
	seq  int64
}

// blob registers content at each of levels and returns its sha256.
func (f *levelFixture) blob(content string, levels ...core.Level) []byte {
	f.t.Helper()
	sum := sha256.Sum256([]byte(content))
	for _, lv := range levels {
		if _, err := f.pool.Exec(f.ctx, `INSERT INTO blobs (sha256, level, size, stored_size, compression, git_sha1, is_text, created_at)
			VALUES ($1, $2, $3, $3, 0, $4, true, now())`, sum[:], int16(lv), len(content), make([]byte, 20)); err != nil {
			f.t.Fatalf("blob %q at level %d: %v", content, lv, err)
		}
	}
	return sum[:]
}

// file gives file p (an absolute path) an interval row on line ref with
// content sum; closed when closed is set.
func (f *levelFixture) file(ref int16, p string, sum []byte, closed bool) {
	f.t.Helper()
	var id int64
	if err := f.pool.QueryRow(f.ctx, `INSERT INTO paths (path, is_dir, parent_id, name, name_fold, depth)
		VALUES ($1, false, 1, $2, $2, $3)
		ON CONFLICT (path, is_dir) DO UPDATE SET name = EXCLUDED.name
		RETURNING path_id`, p, path.Base(p), int16(strings.Count(p, "/"))).Scan(&id); err != nil {
		f.t.Fatalf("path %s: %v", p, err)
	}
	// The line itself: RepoLevel reads every refs row's interval rows.
	if _, err := f.pool.Exec(f.ctx, `INSERT INTO refs (ref_id, name, kind, head_hash)
		VALUES ($1, $2, 3, '\x00') ON CONFLICT (ref_id) DO NOTHING`, ref, fmt.Sprintf("legacy/line%d", ref)); err != nil {
		f.t.Fatalf("line %d: %v", ref, err)
	}
	f.seq++
	var to *int64
	if closed {
		end := f.seq + 1
		to = &end
	}
	if _, err := f.pool.Exec(f.ctx, `INSERT INTO path_versions (ref_id, path_id, from_seq, to_seq, parent_id, name_fold, blob, mode, size)
		VALUES ($1, $2, $3, $4, 1, $5, $6, 0, 0)`, ref, id, f.seq, to, p, sum); err != nil { // name_fold p: every row has parent 1, keep pv_live_name unique
		f.t.Fatalf("interval of %s: %v", p, err)
	}
}

func TestRepoLevel(t *testing.T) {
	ctx := context.Background()
	db := pgtest.New(t)
	f := &levelFixture{t: t, ctx: ctx, pool: db.Pool}

	// A blob at level 2 under a directory whose name the escaped wildcards
	// would match: /axb/ for _, /1000/ for %, /back/ for \ (unescaped, `\/`
	// is just /).
	l2 := f.blob("restricted", 2)
	f.file(1, "/axb/s.txt", l2, false)
	f.file(1, "/1000/s.txt", l2, false)
	f.file(1, "/back/s.txt", l2, false)
	f.file(1, "/kbx/s.txt", l2, false) // a sibling whose name starts with the repo's

	// Repos with level 1 content only.
	l1 := f.blob("internal", 1)
	f.file(1, "/a_b/a.txt", l1, false)
	f.file(1, "/100%/a.txt", l1, false)
	f.file(1, `/back\/a.txt`, l1, false)
	f.file(1, "/kb/a.txt", l1, false)

	// /multi/: files at levels 0 and 1, plus one content stored at both 1
	// and 2 (counts with 2), only on a closed interval of another line.
	l0 := f.blob("public", 0)
	both := f.blob("moved up", 1, 2)
	f.file(1, "/multi/pub.txt", l0, false)
	f.file(1, "/multi/int.txt", l1, false)
	f.file(2, "/multi/old.txt", both, true)

	// /low/: everything below the default.
	f.file(1, "/low/pub.txt", l0, false)

	// /lines/: level 1 on main, level 3 only on a third line, still open.
	l3 := f.blob("secret", 3)
	f.file(1, "/lines/a.txt", l1, false)
	f.file(3, "/lines/a.txt", l3, false)

	for _, tc := range []struct {
		prefix string
		def    core.Level
		want   core.Level
	}{
		{"/a_b/", 0, 1},   // _ is not a wildcard: /axb/ (level 2) is not in
		{"/100%/", 0, 1},  // % is not a wildcard: /1000/ is not in
		{`/back\/`, 0, 1}, // \ is a plain character: /back/ is not in
		{"/kb/", 0, 1},    // /kbx/ is not under /kb/
		{"/multi/", 1, 2}, // highest of 0, 1 and {1, 2}, any line, closed too
		{"/low/", 1, 1},   // never under the default: level 0 content, default 1
		{"/low/", 0, 0},   // the content's level when the default is lower
		{"/kb/", 2, 2},    // level 1 content, default 2: the default
		{"/lines/", 0, 3}, // the highest over every line, not main's
		{"/empty/", 1, 1}, // no interval row: the default
		{"/empty/", 2, 2},
		{"/nope_/", 0, 0},
	} {
		got, err := store.RepoLevel(ctx, db.Pool, tc.prefix, tc.def)
		if err != nil {
			t.Fatalf("RepoLevel(%q, %d): %v", tc.prefix, tc.def, err)
		}
		if got != tc.want {
			t.Errorf("RepoLevel(%q, default %d) = %d, want %d", tc.prefix, tc.def, got, tc.want)
		}
	}

	// It runs inside a transaction too (store.Querier).
	tx, err := db.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // read only
	if got, err := store.RepoLevel(ctx, tx, "/multi/", 1); err != nil || got != 2 {
		t.Fatalf("RepoLevel in a tx = %d, %v; want 2", got, err)
	}

	// path_versions is read through its primary key with ref_id, its first
	// column, in the condition: with path_id alone the whole index is read.
	if _, err := tx.Exec(ctx, `SET LOCAL enable_seqscan = off`); err != nil {
		t.Fatal(err)
	}
	rows, err := tx.Query(ctx, "EXPLAIN "+store.RepoLevelSQL, store.LikePrefix("/multi/"))
	if err != nil {
		t.Fatal(err)
	}
	var plan []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		plan = append(plan, s)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	probe := false
	for i, s := range plan {
		if strings.Contains(s, "using path_versions_pkey") && i+1 < len(plan) &&
			strings.Contains(plan[i+1], "Index Cond:") && strings.Contains(plan[i+1], "ref_id") && strings.Contains(plan[i+1], "path_id") {
			probe = true
		}
	}
	if p := strings.Join(plan, "\n"); !probe || strings.Contains(p, "Seq Scan on path_versions") {
		t.Fatalf("path_versions not probed by (ref_id, path_id) on its primary key:\n%s", p)
	}
}
