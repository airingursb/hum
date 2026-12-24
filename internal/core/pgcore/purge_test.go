package pgcore

import (
	"bytes"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

// The secret is made up and only looks like a token.
const fakeSecret = "token = hum_fake_0123456789abcdefABCDEF\n"

// purgeEnv commits the fake secret to /kb/conf.txt (main@1), then replaces
// it (main@2), the usual "committed a key by mistake, then removed it".
func purgeEnv(t *testing.T) (*env, core.Caller) {
	e := newEnv(t)
	e.repo("kb")
	a := e.agent("/kb/")
	e.commit(a, put("/kb/conf.txt", fakeSecret), put("/kb/other.txt", "keep\n"))
	e.commit(a, modify("/kb/conf.txt", h(fakeSecret), "token = <from env>\n"))
	return e, a
}

// objectsWith lists the store's keys that hold data or a key naming hash x.
func (e *env) objectsWith(x core.Hash, data string) []string {
	e.obj.mu.Lock()
	defer e.obj.mu.Unlock()
	var out []string
	hx := hex.EncodeToString(x[:])
	for k, v := range e.obj.m {
		if strings.Contains(k, hx) || bytes.Contains(v, []byte(data)) {
			out = append(out, k)
		}
	}
	return out
}

func (e *env) purge(c core.Caller, x core.Hash) core.PurgeResult {
	e.t.Helper()
	r, err := e.svc.Purge(e.ctx, c, core.PurgeRequest{Target: core.PurgeTarget{Blob: &x}, Reason: "leaked a token"})
	if err != nil {
		e.t.Fatalf("purge: %v", err)
	}
	return r
}

func TestPurgeReadsAfterwards(t *testing.T) {
	e, a := purgeEnv(t)
	x := h(fakeSecret)
	if len(e.objectsWith(x, fakeSecret)) == 0 {
		t.Fatal("setup: secret not stored")
	}

	// Preview by path at a version: nothing changes.
	plan, err := e.svc.PreviewPurge(e.ctx, e.admin, core.PurgeTarget{Path: "/kb/conf.txt", Version: "main@1"})
	must(t, err)
	if plan.Blob != x || len(plan.Blocked) != 0 || len(plan.Versions) != 1 || plan.Versions[0].FromSeq != 1 || plan.Versions[0].ToSeq != 2 || plan.Purged != nil {
		t.Fatalf("plan %+v", plan)
	}
	if f := e.read(a, "main@1", "/kb/conf.txt"); string(f.Content) != fakeSecret {
		t.Fatalf("preview changed something: %+v", f)
	}

	res := e.purge(e.admin, x)
	if res.Record.ID == 0 || !res.Record.Done || res.Already || res.Deleted.Objects == 0 {
		t.Fatalf("result %+v", res)
	}
	if left := e.objectsWith(x, fakeSecret); len(left) != 0 {
		t.Fatalf("objects left: %v", left)
	}

	// Whole read, line read, batch read: marked, no content.
	r, err := e.svc.ReadFiles(e.ctx, a, core.ReadFilesRequest{Version: "main@1", Files: []core.FileReadSpec{
		{Path: "/kb/conf.txt"}, {Path: "/kb/conf.txt", Lines: []core.LineRange{{From: 1, To: 1}}}, {Path: "/kb/other.txt"}}})
	must(t, err)
	for _, f := range r.Files[:2] {
		if f.Purged == nil || !f.Exists || f.Content != nil || f.Ranges != nil || f.Purged.Record != res.Record.ID || f.Purged.Version != "main@1" {
			t.Fatalf("purged item %+v", f)
		}
	}
	if string(r.Files[2].Content) != "keep\n" {
		t.Fatalf("other file %+v", r.Files[2])
	}
	// Head of main still reads.
	if f := e.read(a, "main", "/kb/conf.txt"); string(f.Content) != "token = <from env>\n" {
		t.Fatalf("head %+v", f)
	}
	// Tree, history, changeset, diff: no failure, no content.
	if _, err := e.svc.ListTree(e.ctx, a, core.ListTreeRequest{Path: "/kb/", Version: "main@1"}); err != nil {
		t.Fatal(err)
	}
	hist, err := e.svc.History(e.ctx, a, core.HistoryRequest{Path: "/kb/conf.txt"})
	must(t, err)
	if len(hist.Entries) != 2 {
		t.Fatalf("history %+v", hist.Entries)
	}
	if _, err := e.svc.Changeset(e.ctx, a, "main", 1); err != nil {
		t.Fatal(err)
	}
	d, err := e.svc.Diff(e.ctx, a, core.DiffRequest{From: "main@1", To: "main@2", Prefix: "/kb/"})
	must(t, err)
	if len(d.Entries) != 1 || !d.Entries[0].Purged {
		t.Fatalf("diff %+v", d.Entries)
	}
	// The chains are untouched.
	rep, err := e.svc.VerifyAudit(e.ctx, e.admin, core.VerifyOptions{})
	must(t, err)
	if !rep.OK {
		t.Fatalf("verify %+v", rep.FirstFailure)
	}
	// One audit entry with the reason, one event with the paths.
	var action, detail string
	must(t, e.pool.QueryRow(e.ctx, `SELECT action, detail::text FROM audit_log WHERE id = $1`, res.Record.ID).Scan(&action, &detail))
	if action != "blob.purge" || !strings.Contains(detail, "leaked a token") || strings.Contains(detail, "/kb/") {
		t.Fatalf("audit %s %s", action, detail)
	}
	var payload string
	var paths []string
	must(t, e.pool.QueryRow(e.ctx, `SELECT payload::text, paths FROM outbox WHERE type = 'blob.purged'`).Scan(&payload, &paths))
	if len(paths) != 1 || paths[0] != "/kb/conf.txt" || !strings.Contains(payload, hex.EncodeToString(x[:])) {
		t.Fatalf("event %s %v", payload, paths)
	}
	// Preview now shows the record.
	plan, err = e.svc.PreviewPurge(e.ctx, e.admin, core.PurgeTarget{Blob: &x})
	must(t, err)
	if plan.Purged == nil || plan.Purged.ID != res.Record.ID || plan.Purged.Reason != "leaked a token" {
		t.Fatalf("plan after %+v", plan.Purged)
	}
}

func TestPurgeBlockedByHeadOfMain(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	a := e.agent("/kb/")
	e.commit(a, put("/kb/a.txt", fakeSecret), put("/kb/b.txt", fakeSecret))
	x := h(fakeSecret)
	plan, err := e.svc.PreviewPurge(e.ctx, e.admin, core.PurgeTarget{Blob: &x})
	must(t, err)
	if len(plan.Blocked) != 2 {
		t.Fatalf("plan %+v", plan)
	}
	_, err = e.svc.Purge(e.ctx, e.admin, core.PurgeRequest{Target: core.PurgeTarget{Blob: &x}, Reason: "r"})
	ce := wantCode(t, err, apierr.ContentInUse)
	if d, ok := ce.Details.(*core.ContentInUseDetails); !ok || len(d.Paths) != 2 || d.Paths[0] != "/kb/a.txt" {
		t.Fatalf("details %+v", ce.Details)
	}
	if f := e.read(a, "main", "/kb/a.txt"); string(f.Content) != fakeSecret {
		t.Fatal("refused purge changed content")
	}
	// After removing one, still blocked by the other; after both, fine.
	e.commit(a, core.Change{Path: "/kb/a.txt", Op: core.OpDelete, BaseBlob: &x})
	_, err = e.svc.Purge(e.ctx, e.admin, core.PurgeRequest{Target: core.PurgeTarget{Blob: &x}, Reason: "r"})
	wantCode(t, err, apierr.ContentInUse)
	e.commit(a, modify("/kb/b.txt", x, "clean\n"))
	e.purge(e.admin, x)
}

func TestPurgeRefusesTheContentAgain(t *testing.T) {
	e, a := purgeEnv(t)
	x := h(fakeSecret)
	// A draft opened before the purge that holds the content.
	early := e.open(a, "early")
	w := e.write(a, early.Draft.ID, 0, put("/kb/copy.txt", fakeSecret))
	res := e.purge(e.admin, x)

	// Reading the draft: purged.
	if f := e.read(a, "draft/"+early.Draft.ID, "/kb/copy.txt"); f.Purged == nil || f.Purged.Record != res.Record.ID {
		t.Fatalf("draft read %+v", f)
	}
	// Merging it: refused, main unchanged.
	_, err := e.svc.Merge(e.ctx, a, core.MergeRequest{DraftID: early.Draft.ID, Rev: w.Rev})
	ce := wantCode(t, err, apierr.Purged)
	if d, ok := ce.Details.(*core.PurgedDetails); !ok || d.Record != res.Record.ID {
		t.Fatalf("details %+v", ce.Details)
	}
	// Writing it inline into a new draft: refused.
	d := e.open(a, "again")
	_, err = e.svc.WriteChanges(e.ctx, a, core.WriteChangesRequest{DraftID: d.Draft.ID, Changes: []core.Change{put("/kb/new.txt", fakeSecret)}})
	wantCode(t, err, apierr.Purged)
	// Uploading it: refused before anything is staged.
	_, err = e.svc.Upload(e.ctx, a, d.Draft.ID, x, int64(len(fakeSecret)), strings.NewReader(fakeSecret))
	wantCode(t, err, apierr.Purged)
	// copy_from an old version that had it: refused.
	_, err = e.svc.WriteChanges(e.ctx, a, core.WriteChangesRequest{DraftID: d.Draft.ID, Changes: []core.Change{
		{Path: "/kb/c2.txt", Op: core.OpAdd, CopyFrom: &core.CopySource{Path: "/kb/conf.txt", Version: "main@1"}}}})
	wantCode(t, err, apierr.Purged)
	e.svc.WaitHeals()
	if left := e.objectsWith(x, fakeSecret); len(left) != 0 {
		t.Fatalf("objects after refused writes: %v", left)
	}
	// Other content still writes.
	e.write(a, d.Draft.ID, 0, put("/kb/new.txt", "fine\n"))
}

func TestPurgeRepeatAndCrash(t *testing.T) {
	e, a := purgeEnv(t)
	x := h(fakeSecret)
	// Crash right after the mark: reads already answer PURGED, objects are
	// still there, the record is unfinished.
	e.svc.purgeHook = func(stage string) error {
		if stage == "purge:marked" {
			return errors.New("killed")
		}
		return nil
	}
	if _, err := e.svc.Purge(e.ctx, e.admin, core.PurgeRequest{Target: core.PurgeTarget{Blob: &x}, Reason: "leaked"}); err == nil {
		t.Fatal("hook did not stop the purge")
	}
	if f := e.read(a, "main@1", "/kb/conf.txt"); f.Purged == nil {
		t.Fatalf("read after mark %+v", f)
	}
	if len(e.objectsWith(x, fakeSecret)) == 0 {
		t.Fatal("objects gone before the object step")
	}
	var state int16
	must(t, e.pool.QueryRow(e.ctx, `SELECT state FROM purges WHERE sha256 = $1`, x[:]).Scan(&state))
	if state != 1 {
		t.Fatalf("state %d", state)
	}
	// The next purge finishes it, without a second mark.
	e.svc.purgeHook = nil
	res := e.purge(e.admin, x)
	if res.Already || !res.Record.Done || len(e.objectsWith(x, fakeSecret)) != 0 {
		t.Fatalf("resume %+v", res)
	}
	// Once more: already purged, logged as unchanged.
	again := e.purge(e.admin, x)
	if !again.Already || again.Record.ID != res.Record.ID {
		t.Fatalf("again %+v", again)
	}
	var marks, unchanged int
	must(t, e.pool.QueryRow(e.ctx, `SELECT count(*) FILTER (WHERE result = 1), count(*) FILTER (WHERE result = 3) FROM audit_log WHERE action = 'blob.purge'`).Scan(&marks, &unchanged))
	if marks != 1 || unchanged != 1 {
		t.Fatalf("audit marks %d unchanged %d", marks, unchanged)
	}
	rep, err := e.svc.VerifyAudit(e.ctx, e.admin, core.VerifyOptions{})
	must(t, err)
	if !rep.OK {
		t.Fatalf("verify %+v", rep.FirstFailure)
	}
}

func TestPurgeAccess(t *testing.T) {
	e, a := purgeEnv(t)
	x := h(fakeSecret)
	// No admin op.
	_, err := e.svc.Purge(e.ctx, a, core.PurgeRequest{Target: core.PurgeTarget{Blob: &x}, Reason: "r"})
	wantCode(t, err, apierr.OpForbidden)
	_, err = e.svc.PreviewPurge(e.ctx, a, core.PurgeTarget{Blob: &x})
	wantCode(t, err, apierr.OpForbidden)
	// Admin over one repo only.
	kbAdmin, _ := e.key(core.IssueKeyRequest{Paths: []string{"/kb/"}, Ops: []core.Op{core.OpRead, core.OpAdmin}})
	_, err = e.svc.Purge(e.ctx, kbAdmin, core.PurgeRequest{Target: core.PurgeTarget{Blob: &x}, Reason: "r"})
	wantCode(t, err, apierr.PathForbidden)
	// Bad requests.
	_, err = e.svc.Purge(e.ctx, e.admin, core.PurgeRequest{Target: core.PurgeTarget{Blob: &x}, Reason: "  "})
	wantCode(t, err, apierr.InvalidArgument)
	_, err = e.svc.Purge(e.ctx, e.admin, core.PurgeRequest{Target: core.PurgeTarget{Blob: &x, Path: "/kb/conf.txt"}, Reason: "r"})
	wantCode(t, err, apierr.InvalidArgument)
	unknown := h("never stored")
	_, err = e.svc.Purge(e.ctx, e.admin, core.PurgeRequest{Target: core.PurgeTarget{Blob: &unknown}, Reason: "r"})
	wantCode(t, err, apierr.NotFound)
	// Refusals for permission are logged.
	var denied int
	must(t, e.pool.QueryRow(e.ctx, `SELECT count(*) FROM audit_log WHERE action = 'blob.purge' AND result = 2`).Scan(&denied))
	if denied != 2 {
		t.Fatalf("denied entries %d", denied)
	}
	if f := e.read(a, "main@1", "/kb/conf.txt"); string(f.Content) != fakeSecret {
		t.Fatal("refused purge changed content")
	}
}

// A purge racing a merge that puts the content back on main: exactly one of
// them wins. Either the merge lands and the purge says CONTENT_IN_USE, or
// the purge lands and the merge says PURGED. Main never names purged
// content.
func TestPurgeRacesMerge(t *testing.T) {
	e, a := purgeEnv(t)
	x := h(fakeSecret)
	for i := 0; i < 8; i++ {
		path := fmt.Sprintf("/kb/race%d.txt", i)
		d := e.open(a, "race")
		w := e.write(a, d.Draft.ID, 0, put(path, fakeSecret))
		var wg sync.WaitGroup
		var mergeErr, purgeErr error
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, mergeErr = e.svc.Merge(e.ctx, a, core.MergeRequest{DraftID: d.Draft.ID, Rev: w.Rev})
		}()
		go func() {
			defer wg.Done()
			_, purgeErr = e.svc.Purge(e.ctx, e.admin, core.PurgeRequest{Target: core.PurgeTarget{Blob: &x}, Reason: "race"})
		}()
		wg.Wait()
		switch {
		case mergeErr == nil && purgeErr != nil:
			wantCode(t, purgeErr, apierr.ContentInUse)
			// put main back as it was
			e.commit(a, core.Change{Path: path, Op: core.OpDelete, BaseBlob: &x})
		case mergeErr != nil && purgeErr == nil:
			wantCode(t, mergeErr, apierr.Purged)
			var n int
			must(t, e.pool.QueryRow(e.ctx, `SELECT count(*) FROM path_versions pv JOIN blobs b ON b.sha256 = pv.blob WHERE pv.to_seq IS NULL AND pv.ref_id = 1 AND b.purged_at IS NOT NULL`).Scan(&n))
			if n != 0 {
				t.Fatalf("main names purged content")
			}
			e.svc.WaitHeals()
			if left := e.objectsWith(x, fakeSecret); len(left) != 0 {
				t.Fatalf("objects left: %v", left)
			}
			return
		default:
			t.Fatalf("round %d: merge %v, purge %v", i, mergeErr, purgeErr)
		}
	}
}

// Reads racing a purge only ever see the content or PURGED.
func TestPurgeRacesReads(t *testing.T) {
	e, a := purgeEnv(t)
	x := h(fakeSecret)
	stop := make(chan struct{})
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				r, err := e.svc.ReadFiles(e.ctx, a, core.ReadFilesRequest{Version: "main@1", Files: []core.FileReadSpec{{Path: "/kb/conf.txt"}}})
				if err != nil {
					errs <- err
					return
				}
				if f := r.Files[0]; f.Purged == nil && string(f.Content) != fakeSecret {
					errs <- fmt.Errorf("read %+v", f)
					return
				}
			}
		}()
	}
	e.purge(e.admin, x)
	close(stop)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	if f := e.read(a, "main@1", "/kb/conf.txt"); f.Purged == nil {
		t.Fatalf("after %+v", f)
	}
}

// Writers storing the content while it is purged: once everything settles
// no object of it is left, whatever the interleaving, and every draft that
// got it reads PURGED.
func TestPurgeRacesWrites(t *testing.T) {
	e, a := purgeEnv(t)
	x := h(fakeSecret)
	var wg sync.WaitGroup
	start := make(chan struct{})
	drafts := make([]string, 6)
	for i := range drafts {
		d := e.open(a, "w")
		drafts[i] = d.Draft.ID
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, err := e.svc.WriteChanges(e.ctx, a, core.WriteChangesRequest{DraftID: drafts[i], Changes: []core.Change{put(fmt.Sprintf("/kb/w%d.txt", i), fakeSecret)}})
			if err != nil && !isPurged(err) {
				t.Errorf("write %d: %v", i, err)
			}
		}()
	}
	close(start)
	e.purge(e.admin, x)
	wg.Wait()
	e.svc.WaitHeals()
	// Each write either took the purge lock first (committed before the
	// mark; the object step then deleted its object) or after (refused;
	// healLater deleted what it had stored).
	if left := e.objectsWith(x, fakeSecret); len(left) != 0 {
		t.Fatalf("objects left: %v", left)
	}
	for i, id := range drafts {
		r, err := e.svc.ReadFiles(e.ctx, a, core.ReadFilesRequest{Version: "draft/" + id, Files: []core.FileReadSpec{{Path: fmt.Sprintf("/kb/w%d.txt", i)}}})
		must(t, err)
		if f := r.Files[0]; f.Exists && f.Purged == nil {
			t.Fatalf("draft %d reads content: %+v", i, f)
		}
	}
}

// A crash after the objects were deleted but before the record was
// finished: reads say PURGED, the next purge only finishes the record.
func TestPurgeCrashAfterObjects(t *testing.T) {
	e, a := purgeEnv(t)
	x := h(fakeSecret)
	e.svc.purgeHook = func(stage string) error {
		if stage == "purge:objects" {
			return errors.New("killed")
		}
		return nil
	}
	if _, err := e.svc.Purge(e.ctx, e.admin, core.PurgeRequest{Target: core.PurgeTarget{Blob: &x}, Reason: "leaked"}); err == nil {
		t.Fatal("hook did not stop the purge")
	}
	if len(e.objectsWith(x, fakeSecret)) != 0 {
		t.Fatal("objects not deleted before the crash point")
	}
	if f := e.read(a, "main@1", "/kb/conf.txt"); f.Purged == nil {
		t.Fatalf("read %+v", f)
	}
	e.svc.purgeHook = nil
	res := e.purge(e.admin, x)
	if res.Already || !res.Record.Done || res.Deleted.Objects != 0 {
		t.Fatalf("finish %+v", res)
	}
}
