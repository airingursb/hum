package verify_test

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/airingursb/hum/internal/store/verify"
)

// Content still used by drafts and uploads must not be reclaimed (6.13 step
// 4). Retention itself is v0.2: drafts, uploads and reclaimed blobs rows are
// written by hand. The content they name is not in path_versions, so only
// blob_reclaimed_draft_ref can fire.

// draftSources are the places draftRefsSQL reads, as they appear at the
// start of Problem.Detail.
var draftSources = []string{
	"draft_files.base_blob", "draft_files.new_blob",
	"draft_file_revs.base_blob", "draft_file_revs.new_blob",
	"draft_conflicts.base_blob", "draft_conflicts.target_blob", "draft_conflicts.draft_blob",
	"uploads.sha256",
}

// blobRow registers content at level with reclaimed_at set or not. No
// object is written: these tests run the tree check only.
func (e *env) blobRow(content string, level int16, reclaimed bool) {
	e.t.Helper()
	b := h(content)
	var at *time.Time
	if reclaimed {
		now := time.Now()
		at = &now
	}
	e.exec(`INSERT INTO blobs (sha256, level, size, stored_size, compression, git_sha1, is_text, reclaimed_at, created_at)
	  VALUES ($1, $2, $3, $3, 0, $4, true, $5, now())`, b[:], level, len(content), make([]byte, 20), at)
}

// gone registers content whose only row is reclaimed (a violation when a
// counted draft names it); kept registers content with a reclaimed row at
// level 1 and an unreclaimed one at level 0 (fine: one row not reclaimed).
func (e *env) gone(content string) { e.blobRow(content, 1, true) }
func (e *env) kept(content string) {
	e.blobRow(content, 1, true)
	e.blobRow(content, 0, false)
}

// draftRow inserts a draft on main in state; closedAgo > 0 sets closed_at
// that long ago.
func (e *env) draftRow(id string, state int, closedAgo time.Duration) {
	e.t.Helper()
	now := time.Now()
	var closed *time.Time
	if closedAgo > 0 {
		c := now.Add(-closedAgo)
		closed = &c
	}
	e.exec(`INSERT INTO drafts (draft_id, ref_id, base_seq, base_from, rev, state, owner, key_id,
	    last_active_at, expires_at, closed_at, created_at, updated_at)
	  VALUES ($1, 1, 0, 1, 3, $2, 'user:root', 'k', $3, $4, $5, $3, $3)`,
		id, state, now, now.Add(14*24*time.Hour), closed)
}

// draftRef makes draft id name content in src (one of draftSources) at
// revision 3 on /kb/a.md; the other content columns of the row are NULL.
// An upload is in state 3 and expires in a day.
func (e *env) draftRef(id, src, content string) {
	e.t.Helper()
	b := h(content)
	pathID, _, _ := e.fileRow("/kb/a.md")
	table, col, _ := strings.Cut(src, ".")
	switch table {
	case "draft_files":
		e.exec(`INSERT INTO draft_files (draft_id, path_id, rev, `+col+`) VALUES ($1, $2, 3, $3)`, id, pathID, b[:])
	case "draft_file_revs":
		e.exec(`INSERT INTO draft_file_revs (draft_id, path_id, rev, `+col+`) VALUES ($1, $2, 3, $3)`, id, pathID, b[:])
	case "draft_conflicts":
		e.exec(`INSERT INTO draft_conflicts (draft_id, path_id, rev, kind, against, `+col+`, created_at)
		  VALUES ($1, $2, 3, 1, 'main@1', $3, now())`, id, pathID, b[:])
	case "uploads":
		e.upload("u_"+id, id, content, 3, 24*time.Hour)
	default:
		e.t.Fatalf("unknown source %s", src)
	}
}

// upload inserts an upload of draft in state that expires expiresIn from
// now (negative: already expired).
func (e *env) upload(uploadID, draft, content string, state int, expiresIn time.Duration) {
	e.t.Helper()
	b := h(content)
	now := time.Now()
	e.exec(`INSERT INTO uploads (upload_id, draft_id, key_id, sha256, size, state, staging_key, created_at, expires_at)
	  VALUES ($1, $2, 'k', $3, $4, $5, $6, $7, $8)`,
		uploadID, draft, b[:], len(content), state, "staging/"+draft+"/"+uploadID, now, now.Add(expiresIn))
}

// draftRefProblems returns the blob_reclaimed_draft_ref problems of rep.
func draftRefProblems(rep verify.Report) []verify.Problem {
	return findProblem(rep, verify.CheckTree, verify.ProblemBlobReclaimedDraft, nil)
}

// Each source: an open draft naming reclaimed-only content is reported with
// the draft, revision, path, blob and source; the same source naming
// content with one unreclaimed row is not. Nothing is reported without
// Full, and nothing else fires.
func TestDraftRefReclaimedEachSource(t *testing.T) {
	e := newEnv(t)
	e.history()
	want := map[string]string{} // draft id -> source
	for i, src := range draftSources {
		bad, ok := fmt.Sprintf("d_bad%d", i), fmt.Sprintf("d_ok%d", i)
		e.draftRow(bad, 1, 0)
		e.draftRow(ok, 1, 0)
		e.gone("gone " + src)
		e.kept("kept " + src)
		e.draftRef(bad, src, "gone "+src)
		e.draftRef(ok, src, "kept "+src)
		want["draft/"+bad] = src
	}

	rep := e.fullTree()
	ps := draftRefProblems(rep)
	if len(ps) != len(draftSources) || rep.OK {
		t.Fatalf("want %d problems:\n%s", len(draftSources), dump(t, rep))
	}
	for _, p := range ps {
		src, ok := want[p.Chain]
		if !ok {
			t.Fatalf("unexpected %s:\n%s", p.Chain, dump(t, rep))
		}
		delete(want, p.Chain)
		if p.Blob != blobText("gone "+src) || !strings.HasPrefix(p.Detail, src) || !strings.Contains(p.Detail, "draft open") {
			t.Fatalf("%s: blob %s detail %q", src, p.Blob, p.Detail)
		}
		if src == "uploads.sha256" {
			if p.Seq != 0 || p.Path != "" || !strings.Contains(p.Detail, "u_"+strings.TrimPrefix(p.Chain, "draft/")) {
				t.Fatalf("upload problem %+v", p)
			}
		} else if p.Seq != 3 || p.Path != "/kb/a.md" {
			t.Fatalf("%s: problem %+v", src, p)
		}
	}
	noProblem(t, rep, verify.ProblemBlobReclaimed, verify.ProblemInPrunedRange, verify.ProblemPrunedLatest)
	if tr := rep.Check(verify.CheckTree); len(tr.Problems) != len(draftSources) {
		t.Fatalf("other problems:\n%s", dump(t, rep))
	}

	// Sample mode does not run it.
	wantOK(t, e.run(verify.Options{Versions: -1, Seed: 5, Checks: []string{verify.CheckTree}}))

	// Purged content (an admin hard delete) is not a retention error.
	for _, src := range draftSources {
		b := h("gone " + src)
		e.exec(`UPDATE blobs SET purged_at = now() WHERE sha256 = $1`, b[:])
	}
	wantOK(t, e.fullTree())
}

// Which drafts count: state 1-4 always; abandoned/expired (6/7) only while
// closed_at is within the restore window + 1 day (31 days); merged (5) and
// folded (8) never. Every draft names the same reclaimed content through
// draft_files.new_blob.
func TestDraftRefReclaimedWindow(t *testing.T) {
	e := newEnv(t)
	e.history()
	e.gone("gone")
	day := 24 * time.Hour
	cases := []struct {
		id        string
		state     int
		closedAgo time.Duration
		reported  bool
	}{
		{"d_open", 1, 0, true},
		{"d_review", 2, 0, true},
		{"d_mergeable", 3, 0, true},
		{"d_conflicted", 4, 0, true},
		{"d_abandoned_10d", 6, 10 * day, true},
		{"d_expired_30d12h", 7, 30*day + 12*time.Hour, true}, // past the 30-day restore, inside the extra day
		{"d_abandoned_31d1h", 6, 31*day + time.Hour, false},
		{"d_expired_60d", 7, 60 * day, false},
		{"d_merged", 5, day, false},
		{"d_folded", 8, day, false},
	}
	for _, c := range cases {
		e.draftRow(c.id, c.state, c.closedAgo)
		e.draftRef(c.id, "draft_files.new_blob", "gone")
	}
	rep := e.fullTree()
	got := map[string]bool{}
	for _, p := range draftRefProblems(rep) {
		got[p.Chain] = true
	}
	for _, c := range cases {
		if got["draft/"+c.id] != c.reported {
			t.Fatalf("%s: reported %v, want %v:\n%s", c.id, got["draft/"+c.id], c.reported, dump(t, rep))
		}
	}
	p := findProblem(rep, verify.CheckTree, verify.ProblemBlobReclaimedDraft, func(p verify.Problem) bool {
		return p.Chain == "draft/d_abandoned_10d"
	})
	if len(p) != 1 || !strings.Contains(p[0].Detail, "draft abandoned at ") {
		t.Fatalf("closed draft detail:\n%s", dump(t, rep))
	}
}

// Which uploads count: state 1-4 and not expired, of a draft that counts.
// Voided (5) and expired uploads, and uploads of a draft closed outside the
// window or merged, are not reported.
func TestDraftRefReclaimedUploads(t *testing.T) {
	e := newEnv(t)
	e.history()
	e.gone("gone")
	day := 24 * time.Hour
	e.draftRow("d_open", 1, 0)
	e.draftRow("d_old", 6, 40*day)
	e.draftRow("d_merged", 5, day)
	cases := []struct {
		id, draft string
		state     int
		expiresIn time.Duration
		reported  bool
	}{
		{"u_receiving", "d_open", 1, day, true},
		{"u_received", "d_open", 2, day, true},
		{"u_verified", "d_open", 3, day, true},
		{"u_attached", "d_open", 4, day, true},
		{"u_void", "d_open", 5, day, false},
		{"u_expired", "d_open", 3, -time.Hour, false},
		{"u_old_draft", "d_old", 3, day, false},
		{"u_merged_draft", "d_merged", 4, day, false},
	}
	for _, c := range cases {
		e.upload(c.id, c.draft, "gone", c.state, c.expiresIn)
	}
	rep := e.fullTree()
	got := map[string]bool{}
	for _, p := range draftRefProblems(rep) {
		if !strings.HasPrefix(p.Detail, "uploads.sha256 of ") || p.Blob != blobText("gone") {
			t.Fatalf("problem %+v", p)
		}
		id, _, _ := strings.Cut(strings.TrimPrefix(p.Detail, "uploads.sha256 of "), " ")
		got[id] = true
	}
	for _, c := range cases {
		if got[c.id] != c.reported {
			t.Fatalf("%s: reported %v, want %v:\n%s", c.id, got[c.id], c.reported, dump(t, rep))
		}
	}
}

// The draft-ref problems share MaxProblems with the rest of the tree check.
func TestDraftRefReclaimedTruncated(t *testing.T) {
	e := newEnv(t)
	e.history()
	e.gone("gone")
	for i := 0; i < 3; i++ {
		id := fmt.Sprintf("d_%d", i)
		e.draftRow(id, 1, 0)
		e.draftRef(id, "draft_files.base_blob", "gone")
	}
	rep := e.run(verify.Options{Full: true, Versions: 1, Seed: 5, MaxProblems: 2, Checks: []string{verify.CheckTree}})
	tr := rep.Check(verify.CheckTree)
	if tr.Status != verify.StatusFailed || len(tr.Problems) != 2 || tr.Truncated != 1 {
		t.Fatalf("want 2 problems and 1 truncated:\n%s", dump(t, rep))
	}
	if tr.Problems[0].Chain != "draft/d_0" || tr.Problems[1].Chain != "draft/d_1" {
		t.Fatalf("want the first two drafts in order:\n%s", dump(t, rep))
	}
}
