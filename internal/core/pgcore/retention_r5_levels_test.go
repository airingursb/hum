package pgcore

import (
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"testing"
	"time"

	"github.com/airingursb/hum/internal/core"
)

// R5 follow-up (review of #145): the truncated retention.pruned event and
// the branches of the per-level reference check (K-5 #177) the first R5
// tests did not reach.

// retention.pruned with more pruned files than core.EventFilesLimit:
// data.files is the first EventFilesLimit paths in order, files_truncated
// is set, and outbox.paths is cut to exactly the same list.
func TestRetentionPrunedPathsTruncated(t *testing.T) {
	e := newRetEnv(t)
	e.rules("retention:\n  - paths: [\"f/**\"]\n    keep_versions: 1\n")
	const n = core.EventFilesLimit + 5
	var all []string
	for i := 0; i < n; i++ {
		all = append(all, fmt.Sprintf("/kb/f/%03d.txt", i))
	}
	for v := 0; v < 2; v++ {
		var ch []core.Change
		for _, p := range all {
			c := fmt.Sprintf("%s v%d\n", p, v)
			if v == 0 {
				ch = append(ch, put(p, c))
			} else {
				ch = append(ch, modify(p, h(fmt.Sprintf("%s v%d\n", p, v-1)), c))
			}
		}
		e.commit(e.admin, ch...)
	}
	e.advance(2 * day)
	e.enqueue()
	if rep := e.prune(); rep.Rows != n || rep.Paths != n {
		t.Fatalf("prune %+v", rep)
	}
	var payload string
	var paths []string
	must(t, e.pool.QueryRow(e.ctx, `SELECT payload::text, paths FROM outbox WHERE type = 'retention.pruned'`).Scan(&payload, &paths))
	var pl retentionPrunedPayload
	must(t, json.Unmarshal([]byte(payload), &pl))
	sort.Strings(all)
	want := all[:core.EventFilesLimit]
	if !pl.FilesTruncated || pl.PathCount != n || !slices.Equal(pl.Files, want) {
		t.Fatalf("files: %d entries, truncated %v, path_count %d; want the first %d of %d",
			len(pl.Files), pl.FilesTruncated, pl.PathCount, core.EventFilesLimit, n)
	}
	if len(paths) != core.EventFilesLimit || !slices.Equal(paths, pl.Files) {
		t.Fatalf("outbox paths: %d entries, equal to files %v", len(paths), slices.Equal(paths, pl.Files))
	}
	e.checkInvariants()
}

// dropHistory deletes path's path_versions rows, so main no longer
// references what it held (as a prune of its whole history would).
func (e *env) dropHistory(path string) {
	e.t.Helper()
	_, err := e.pool.Exec(e.ctx, `DELETE FROM path_versions WHERE path_id = $1`, e.pathID(path))
	must(e.t, err)
}

type copyWant struct {
	level     int16
	reclaimed bool
}

// wantCopies checks each copy of content: reclaimed (row marked, object
// gone) or kept (reclaim_after cleared, object present).
func (e *env) wantCopies(content string, want ...copyWant) {
	e.t.Helper()
	for _, w := range want {
		marked, reclaimed, object := e.copyState(content, w.level)
		if marked || reclaimed != w.reclaimed || object == w.reclaimed {
			e.t.Errorf("(%q, %d): marked %v reclaimed %v object %v; want reclaimed %v",
				content, w.level, marked, reclaimed, object, w.reclaimed)
		}
	}
}

// One hash referenced from two paths at different levels: /kb/one.txt at
// level 1 and /kb/secret/two.txt at level 2 hold the same content.
func TestRetentionReclaimSameHashTwoLevels(t *testing.T) {
	const shared = "same content on a level 1 and a level 2 path\n"
	setup := func(t *testing.T) *env {
		e := newRetEnv(t)
		e.upsert("/kb/one.txt", shared)
		e.upsert("/kb/secret/two.txt", shared)
		e.svc.levelPolicy = mapLevels{def: 1, paths: map[string]int16{"/kb/secret/two.txt": 2}}
		return e
	}
	// Copies at 0, 1 and 2: the copies at levels 1 and 2 are each
	// referenced at their level; level 0 is referenced at none and both
	// referenced levels have a copy, so it goes.
	t.Run("both levels copied", func(t *testing.T) {
		e := setup(t)
		e.addLevel(shared, 0)
		e.addLevel(shared, 2)
		for _, l := range []int16{0, 1, 2} {
			e.markCopy(shared, l)
		}
		if rep := e.reclaim(); rep.Deleted != 1 || rep.Kept != 2 || rep.Failed != 0 {
			t.Fatalf("reclaim %+v", rep)
		}
		e.wantCopies(shared, copyWant{0, true}, copyWant{1, false}, copyWant{2, false})
	})
	// No level 2 copy yet: level 1 is kept for its own reference, level 0
	// as a possible regrade source for level 2 (the last-copy rule looks at
	// every referenced level, not only the copy's own).
	t.Run("level 2 not copied", func(t *testing.T) {
		e := setup(t)
		e.addLevel(shared, 0)
		e.markCopy(shared, 0)
		e.markCopy(shared, 1)
		if rep := e.reclaim(); rep.Deleted != 0 || rep.Kept != 2 {
			t.Fatalf("reclaim %+v", rep)
		}
		e.wantCopies(shared, copyWant{0, false}, copyWant{1, false})
	})
}

// A live upload references a hash with no path (blobRefs.every): every
// level's copy is kept, whatever the policy. Once the upload expires the
// content has no reference and goes at every level.
func TestRetentionReclaimUploadKeepsEveryLevel(t *testing.T) {
	e := newRetEnv(t)
	const up = "uploaded, no path yet\n"
	e.upsert("/kb/up.txt", up)
	e.dropHistory("/kb/up.txt")
	d := e.open(e.admin, "upload")
	hh := h(up)
	_, err := e.pool.Exec(e.ctx, `INSERT INTO uploads (upload_id, draft_id, key_id, sha256, size, state, staging_key, created_at, expires_at)
	  VALUES ('u_r5', $1, 'k_r5', $2, $3, 3, 'staging/x/u_r5', $4, $5)`,
		d.Draft.ID, hh[:], len(up), e.clock.Now(), e.clock.Now().Add(day))
	must(t, err)
	e.onlyRef(up, "uploads")
	e.svc.levelPolicy = mapLevels{def: 1, paths: map[string]int16{"/kb/secret/x.txt": 2}}
	e.addLevel(up, 0)
	e.addLevel(up, 2)
	for _, l := range []int16{0, 1, 2} {
		e.markCopy(up, l)
	}
	if rep := e.reclaim(); rep.Kept != 3 || rep.Deleted != 0 {
		t.Fatalf("live upload: %+v", rep)
	}
	e.wantCopies(up, copyWant{0, false}, copyWant{1, false}, copyWant{2, false})

	e.advance(day + time.Minute) // the upload expires; the draft is still open
	for _, l := range []int16{0, 1, 2} {
		e.markCopy(up, l)
	}
	if rep := e.reclaim(); rep.Deleted != 3 || rep.Kept != 0 {
		t.Fatalf("expired upload: %+v", rep)
	}
	e.wantCopies(up, copyWant{0, true}, copyWant{1, true}, copyWant{2, true})
}

// The draft_file_revs and draft_conflicts parts of reclaimRefPathsSQL: a
// reference found only there is at the level of that row's path. The path
// is at level 2 and the content has copies at 1 and 2: the level 2 copy is
// kept, the level 1 copy (referenced at no level, level 2 alive) goes. Had
// the reference been missed both would go; had its path been taken at the
// default level 1, level 1 would be kept and level 2 deleted.
func TestRetentionReclaimPerLevelDraftTables(t *testing.T) {
	check := func(t *testing.T, e *env, content string) {
		t.Helper()
		e.addLevel(content, 2)
		e.markCopy(content, 1)
		e.markCopy(content, 2)
		if rep := e.reclaim(); rep.Deleted != 1 || rep.Kept != 1 || rep.Failed != 0 {
			t.Fatalf("reclaim %+v", rep)
		}
		e.wantCopies(content, copyWant{1, true}, copyWant{2, false})
	}
	policy := mapLevels{def: 1, paths: map[string]int16{"/kb/secret/r.txt": 2, "/kb/secret/c.txt": 2}}

	// An open draft wrote rev 1 then replaced it in rev 2: only
	// draft_file_revs still holds rev 1's content.
	t.Run("draft_file_revs", func(t *testing.T) {
		e := newRetEnv(t)
		const rev1 = "rev 1 of a level 2 path\n"
		d := e.open(e.admin, "revs")
		w := e.write(e.admin, d.Draft.ID, 0, put("/kb/secret/r.txt", rev1))
		e.write(e.admin, d.Draft.ID, w.Rev, modify("/kb/secret/r.txt", h(rev1), "rev 2\n"))
		e.onlyRef(rev1, "draft_file_revs")
		e.svc.levelPolicy = policy
		check(t, e, rev1)
	})

	// A conflict row of an open draft on a level 2 path.
	t.Run("draft_conflicts", func(t *testing.T) {
		e := newRetEnv(t)
		const target = "conflict target on a level 2 path\n"
		e.upsert("/kb/secret/c.txt", target)
		e.dropHistory("/kb/secret/c.txt")
		d := e.open(e.admin, "conflict")
		hh := h(target)
		_, err := e.pool.Exec(e.ctx, `INSERT INTO draft_conflicts (draft_id, path_id, rev, kind, against, base_blob, target_blob, draft_blob, created_at)
		  VALUES ($1, $2, 0, 1, 'main@1', NULL, $3, NULL, $4)`, d.Draft.ID, e.pathID("/kb/secret/c.txt"), hh[:], e.clock.Now())
		must(t, err)
		e.onlyRef(target, "draft_conflicts")
		e.svc.levelPolicy = policy
		check(t, e, target)
	})
}
