package main

import (
	"bytes"
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/airingursb/hum/tools/genrepo/retinv"
)

// expect and ranges without a server: the classes split rows as 6.13 says.
func TestRetentionExpect(t *testing.T) {
	r := &retRun{o: retOpts{keepVersions: 2, keepDays: 1, hugeDays: 36500, ahead: 72 * time.Hour}}
	vers := func(seqs ...int64) []retVersion {
		var v []retVersion
		for _, s := range seqs {
			v = append(v, retVersion{Seq: s, Content: fmt.Sprint("c", s)})
		}
		return v
	}
	froms := func(rs []row) []int64 {
		var out []int64
		for _, x := range rs {
			out = append(out, x.From)
		}
		return out
	}
	for _, tc := range []struct {
		class        string
		versions     []retVersion
		kept, pruned string
		ranges       string
	}{
		{"kv", vers(1, 2, 3, 4, 5), "[4 5]", "[1 2 3]", "[[1 4 3]]"},
		{"kd", vers(1, 2, 3, 4, 5), "[5]", "[1 2 3 4]", "[[1 5 4]]"},
		{"both", vers(1, 2, 3, 4, 5), "[4 5]", "[1 2 3]", "[[1 4 3]]"},
		{"forever", vers(1, 2, 3, 4, 5), "[1 2 3 4 5]", "[]", "[]"},
		{"plain", vers(1, 2, 3, 4, 5), "[1 2 3 4 5]", "[]", "[]"},
		{"kv", vers(7), "[7]", "[]", "[]"},
		// Deleted at 4, added again at 5: the delete splits the ranges.
		{"kd", append(append(vers(1, 2, 3), retVersion{Seq: 4, Deleted: true}), vers(5, 6, 7)...), "[7]", "[1 2 3 5 6]", "[[1 4 3] [5 7 2]]"},
	} {
		f := &retFile{Path: "/r/x", Class: tc.class, Versions: tc.versions}
		kept, pruned := r.expect(f)
		if g := fmt.Sprint(froms(kept)); g != tc.kept {
			t.Errorf("%s %v: kept %s, want %s", tc.class, tc.versions, g, tc.kept)
		}
		if g := fmt.Sprint(froms(pruned)); g != tc.pruned {
			t.Errorf("%s %v: pruned %s, want %s", tc.class, tc.versions, g, tc.pruned)
		}
		if g := fmt.Sprint(ranges(pruned)); g != tc.ranges {
			t.Errorf("%s %v: ranges %s, want %s", tc.class, tc.versions, g, tc.ranges)
		}
	}
	// A protected version (open draft base) keeps the row covering it.
	r.data.Protected = []int64{2}
	_, pruned := r.expect(&retFile{Path: "/r/x", Class: "kd", Versions: vers(1, 2, 3, 4)})
	if g := fmt.Sprint(froms(pruned)); g != "[1 3]" {
		t.Errorf("protected 2: pruned %s, want [1 3]", g)
	}
}

func TestRetentionBadFlags(t *testing.T) {
	for _, args := range [][]string{
		{"--versions", "3"},
		{"--keep-versions", "8"},
		{"--keep-days", "5"}, // --clock-ahead 72h does not pass 5 days
		{"--huge-keep-days", "2"},
		{"--min-age", "100h"},
		{"--grace", "0s"},
		{},                            // --prune without --pg-dsn
		{"--huge-keep-days", "40000"}, // past merge.MaxKeepDays
	} {
		var out, errb bytes.Buffer
		full := append([]string{"retention", "--repo", "demo", "--server", "http://127.0.0.1:1", "--key-file", "/nonexistent"}, args...)
		if code := run(context.Background(), full, func(string) string { return "" }, &out, &errb); code != 2 {
			t.Errorf("%v: exit %d, want 2\n%s", args, code, errb.String())
		}
	}
}

// TestRetentionAgainstRealHumd writes the retention shape to a real humd
// (HUM_RETENTION off), runs the prune job from genrepo and checks the
// result; then it breaks the database on purpose and checks that the
// invariants see it.
func TestRetentionAgainstRealHumd(t *testing.T) {
	h := startHumd(t)
	ctx := context.Background()
	out := filepath.Join(t.TempDir(), "retention.json")
	fsDir := filepath.Join(h.home, "objects")
	code, stdout, stderr := h.genrepo(ctx, "retention", "--pg-dsn", h.dsn, "--fs-dir", fsDir,
		"--files", "2", "--versions", "6", "--keep-versions", "2", "--allow-skip", "--out", out)
	// Each failed check is reported below on its own; a failure must not
	// stop the lie detector at the end.
	if code != 0 {
		t.Errorf("retention exit %d\n%s\n%s", code, stdout, stderr)
	}
	rep := readReport(t, out)
	got := map[string]string{}
	for _, c := range rep.Checks {
		got[c.ID] = c.Status
		want := Pass
		if c.ID == "R.read.pruned" && c.Status == Skipped {
			// R3 not merged: the read path answers NOT_FOUND, not 410.
			if !strings.Contains(c.Detail, "R3") {
				t.Errorf("R.read.pruned skipped without naming R3: %s", c.Detail)
			}
			t.Logf("R.read.pruned skipped: %s", c.Detail)
			continue
		}
		if c.ID == "R.revive" && c.Status == Skipped {
			// TODO(R4): the write path does not revive reclaimed content yet
			// (Q11, Airing's R4); the gap is reported, not failed. Once R4 is
			// in this check must pass.
			if !strings.Contains(c.Detail, "R4, Airing") {
				t.Errorf("R.revive skipped without naming R4, Airing: %s", c.Detail)
			}
			t.Logf("R.revive skipped (gap): %s", c.Detail)
			continue
		}
		if c.Status != want {
			t.Errorf("%s %s: %s %s %v", c.ID, c.Name, c.Status, c.Detail, c.Evidence)
		}
	}
	for _, id := range []string{"R.history", "R.rules", "R.job", "R.read.kept", "R.read.latest", "R.read.pruned",
		"R.state", "R.forever", "R.invariants", "R.reclaim", "R.revive"} {
		if _, ok := got[id]; !ok {
			t.Errorf("check %s missing from the report", id)
		}
	}
	var d retData
	remarshal(t, rep.Data, &d)
	// 5 classes x 2 files + gap, once, shared, twin; 6 versions each.
	// Pruned rows: kv 2x4, kd 2x5, both 2x4; gap (kv, 5 rows: deleted at
	// 3) 3; shared (kv) 4; 0 elsewhere.
	if d.Job.PrunedRows != 8+10+8+3+4 {
		t.Errorf("job pruned %d rows, want 33: %+v", d.Job.PrunedRows, d.Job)
	}
	if d.Job.Reclaimed == 0 || d.Job.KeptOnReclaim == 0 {
		t.Errorf("job reclaimed %d, kept %d; want both > 0 (shared content kept)", d.Job.Reclaimed, d.Job.KeptOnReclaim)
	}
	if code == 0 {
		t.Logf("genrepo retention output:\n%s", stdout)
		if !strings.Contains(stdout, "genrepo retention: PASS") {
			t.Errorf("summary:\n%s", stdout)
		}
	}

	// Lie detector: break two invariants and see them reported.
	pool, err := pgxpool.New(ctx, h.dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	// Before breaking: what R.revive left if it failed (an interval on
	// reclaimed content); nothing once the write path stores it again.
	before, err := retinv.Check(ctx, pool, 20)
	if err != nil {
		t.Fatal(err)
	}
	tag, err := pool.Exec(ctx, `UPDATE pruned_ranges SET change_count = change_count + 1
		WHERE (ref_id, path_id, from_seq) = (SELECT ref_id, path_id, from_seq FROM pruned_ranges ORDER BY 1, 2, 3 LIMIT 1)`)
	if err != nil || tag.RowsAffected() != 1 {
		t.Fatalf("break change_count: %v %v", tag, err)
	}
	tag, err = pool.Exec(ctx, `UPDATE blobs SET reclaimed_at = now()
		WHERE sha256 = (SELECT blob FROM path_versions pv JOIN paths p ON p.path_id = pv.path_id
		                 WHERE p.path LIKE '%/forever/%' ORDER BY pv.from_seq LIMIT 1)`)
	if err != nil || tag.RowsAffected() == 0 {
		t.Fatalf("break a kept blob: %v %v", tag, err)
	}
	bad, err := retinv.Check(ctx, pool, 20)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, b := range before {
		seen[b] = true
	}
	var added []string
	for _, b := range bad {
		if !seen[b] {
			added = append(added, b)
		}
	}
	all := strings.Join(added, "\n")
	if len(added) != 2 || !strings.Contains(all, "pruned_change_count: ") || !strings.Contains(all, "blob_reclaimed: ") ||
		!strings.Contains(all, "/forever/") {
		t.Fatalf("broken database: want a new pruned_change_count and a new blob_reclaimed under forever/, got:\n%s", all)
	}
}
