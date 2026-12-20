package pgcore

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

// The reclassify job (#118 4.7, K-5). Levels are levelTestConfig: 0 public,
// 1 internal, 2 restricted (concealed, constant-time), 3 vault.

const vaultAt3 = "rules:\n  - prefix: /kb/vault/\n    classification: vault\n"

// jobState is one reclassify_jobs row as the job leaves it.
type jobState struct {
	id              string
	state           core.ReclassifyState
	phase           int16
	cursorPath      int64
	cursorText      *string
	copied, skipped int64
	lastError       *string
	finished        bool
}

func (p *policyEnv) job(prefix string) jobState {
	p.t.Helper()
	var j jobState
	var st int16
	var fin *time.Time
	must(p.t, p.pool.QueryRow(p.ctx, `SELECT job_id, state, phase, cursor_path, cursor_text, copied, skipped, last_error, finished_at
	  FROM reclassify_jobs WHERE prefix = $1 ORDER BY created_at DESC, job_id DESC LIMIT 1`, prefix).
		Scan(&j.id, &st, &j.phase, &j.cursorPath, &j.cursorText, &j.copied, &j.skipped, &j.lastError, &fin))
	j.state, j.finished = core.ReclassifyState(st), fin != nil
	return j
}

// step runs one ReclassifyStep.
func (p *policyEnv) step(budget int) (bool, error) {
	return p.svc.ReclassifyStep(p.ctx, time.Now(), budget)
}

// runJobs steps until no job is left and returns the number of steps.
func (p *policyEnv) runJobs(budget int) int {
	p.t.Helper()
	for i := 1; i < 1000; i++ {
		done, err := p.step(budget)
		must(p.t, err)
		if done {
			return i
		}
	}
	p.t.Fatal("reclassify jobs never finished")
	return 0
}

// stepUntil steps until cond holds for the job on prefix.
func (p *policyEnv) stepUntil(prefix string, budget int, cond func(jobState) bool) {
	p.t.Helper()
	for range 1000 {
		if cond(p.job(prefix)) {
			return
		}
		done, err := p.step(budget)
		must(p.t, err)
		if done {
			p.t.Fatalf("jobs done before the condition on %s held: %+v", prefix, p.job(prefix))
		}
	}
	p.t.Fatal("condition never held")
}

func (p *policyEnv) counting() *countingStore {
	st := &countingStore{memStore: p.obj, writes: map[string]int{}}
	p.svc.objects = st
	return st
}

func (p *policyEnv) blobRows() int {
	p.t.Helper()
	var n int
	must(p.t, p.pool.QueryRow(p.ctx, `SELECT count(*) FROM blobs`).Scan(&n))
	return n
}

// refs is the number of references under prefix, the unit of copied +
// skipped: each (path, content) of the history on every line, and each
// (draft, path, content) of the drafts' files, revisions and conflicts.
func (p *policyEnv) refs(prefix string) int64 {
	p.t.Helper()
	var hist, drafts int64
	must(p.t, p.pool.QueryRow(p.ctx, `SELECT count(*) FROM (SELECT DISTINCT pv.path_id, pv.blob FROM path_versions pv
	  JOIN paths x ON x.path_id = pv.path_id WHERE NOT x.is_dir AND x.path LIKE $1 || '%') y`, prefix).Scan(&hist))
	must(p.t, p.pool.QueryRow(p.ctx, `SELECT count(*) FROM (SELECT DISTINCT y.draft_id, y.path_id, y.h FROM (
	    SELECT draft_id, path_id, unnest(ARRAY[base_blob, new_blob]) AS h FROM draft_files
	    UNION ALL SELECT draft_id, path_id, unnest(ARRAY[base_blob, new_blob]) FROM draft_file_revs
	    UNION ALL SELECT draft_id, path_id, unnest(ARRAY[base_blob, target_blob, draft_blob]) FROM draft_conflicts
	  ) y JOIN paths x ON x.path_id = y.path_id WHERE y.h IS NOT NULL AND x.path LIKE $1 || '%') z`, prefix).Scan(&drafts))
	return hist + drafts
}

// hashArg is a hash as a query argument.
func hashArg(s string) []byte {
	sum := h(s)
	return sum[:]
}

// History on every line is copied to the level of each path under the
// current policy; reclaimed and purged content is skipped; a sub-prefix
// that kept its own level gets nothing at the parent job's level; the job
// ends with its event and audit row; and running it again copies nothing.
func TestReclassifyHistory(t *testing.T) {
	p := newPolicyEnv(t)
	a := p.a3
	p.commit(a, modify("/kb/vault/v.md", h("v\n"), "v2\n"), put("/kb/vault/inner/i.md", "i\n"),
		put("/kb/vault/r.md", "r\n"), put("/kb/vault/p.md", "p\n"))
	p.commit(a, modify("/kb/vault/r.md", h("r\n"), "r2\n"), modify("/kb/vault/p.md", h("p\n"), "p2\n"))
	_, err := p.pool.Exec(p.ctx, `UPDATE blobs SET reclaimed_at = now() WHERE sha256 = $1`, hashArg("r\n"))
	must(t, err)
	_, err = p.pool.Exec(p.ctx, `UPDATE blobs SET purged_at = now() WHERE sha256 = $1`, hashArg("p\n"))
	must(t, err)

	// an imported legacy line holds another version of v.md
	_, _, err = p.svc.putBlob(p.ctx, p.pool, []byte("legacy\n"), 1)
	must(t, err)
	_, err = p.pool.Exec(p.ctx, `INSERT INTO refs (ref_id, name, kind, head_seq, head_hash) VALUES (7, 'legacy/kb', 3, 1, decode(repeat('00', 32), 'hex'))`)
	must(t, err)
	_, err = p.pool.Exec(p.ctx, `INSERT INTO path_versions (ref_id, path_id, from_seq, to_seq, parent_id, name_fold, blob, mode, size)
	  SELECT 7, path_id, 1, NULL, parent_id, name_fold, $1, mode, 7 FROM path_versions WHERE ref_id = 1 AND path_id =
	    (SELECT path_id FROM paths WHERE path = '/kb/vault/v.md' AND NOT is_dir) ORDER BY from_seq LIMIT 1`, hashArg("legacy\n"))
	must(t, err)

	// inner/ goes to 3 first and keeps it; then vault/ goes to 2 below it
	_, err = p.mergePolicyFile(a, "rules:\n  - prefix: /kb/vault/inner/\n    classification: vault\n")
	must(t, err)
	p.runJobs(0)
	p.wantStored(h("i\n"), "i\n", 1, 3)
	st := p.counting()
	m, err := p.mergePolicyFile(a, `rules:
  - prefix: /kb/vault/
    classification: restricted
  - prefix: /kb/vault/inner/
    classification: vault
`)
	must(t, err)
	if j := p.jobs(); len(j) != 3 || j[2] != (jobRow{"/kb/vault/", 1, 2, m.Seq, core.ReclassifyPending}) {
		t.Fatalf("jobs %+v", j)
	}
	p.runJobs(0)

	for _, c := range []string{"v\n", "v2\n", "legacy\n", "r2\n", "p2\n"} {
		p.wantStored(h(c), c, 1, 2)
		if n := st.written(blobKey(h(c), 2, 0)); n != 1 {
			t.Fatalf("%q copied to level 2 %d times", c, n)
		}
	}
	p.wantStored(h("i\n"), "i\n", 1, 3) // its path is at 3, not the job's 2
	if got := p.blobLevels(h("r\n")); !slices.Equal(got, []core.Level{1}) {
		t.Fatalf("reclaimed content stored at %v", got)
	}
	if got := p.blobLevels(h("p\n")); !slices.Equal(got, []core.Level{1}) {
		t.Fatalf("purged content stored at %v", got)
	}
	// phase 1: v, v2, legacy, r2, p2 copied; i (at 3), r, p skipped.
	// phase 2, the merged drafts under vault/: each of their references
	// skipped (already there, or nothing left to copy). copied + skipped
	// is every reference, each counted once.
	refs := p.refs("/kb/vault/")
	j := p.job("/kb/vault/")
	if j.state != core.ReclassifyDone || !j.finished || j.copied != 5 || j.copied+j.skipped != refs || j.lastError != nil {
		t.Fatalf("vault job %+v, %d references", j, refs)
	}
	if refs <= 8 {
		t.Fatalf("%d references: the drafts' should count besides the 8 of the history", refs)
	}

	// reclassify.done, filtered by the prefix; the audit row
	var payload []byte
	var paths []string
	var refID *int16
	must(t, p.pool.QueryRow(p.ctx, `SELECT payload, paths, ref_id FROM outbox WHERE type = 'reclassify.done' AND payload->>'job_id' = $1`, j.id).
		Scan(&payload, &paths, &refID))
	var ev map[string]any
	must(t, json.Unmarshal(payload, &ev))
	if len(ev) != 3 || ev["job_id"] != j.id || ev["prefix"] != "/kb/vault/" || ev["to"] != float64(2) ||
		!slices.Equal(paths, []string{"/kb/vault/"}) || refID != nil {
		t.Fatalf("reclassify.done %s paths %v", payload, paths)
	}
	var detail, principal string
	must(t, p.pool.QueryRow(p.ctx, `SELECT detail::text, principal FROM audit_log WHERE action = 'reclassify.done' AND target = '/kb/vault/'`).
		Scan(&detail, &principal))
	var ad map[string]any
	must(t, json.Unmarshal([]byte(detail), &ad))
	if principal != "app:humd" || ad["job_id"] != j.id || ad["copied"] != float64(5) || ad["skipped"] != float64(j.skipped) ||
		ad["from"] != float64(1) || ad["to"] != float64(2) || ad["source_seq"] != float64(m.Seq) {
		t.Fatalf("audit %s by %s", detail, principal)
	}
	if rep, err := p.svc.VerifyAudit(p.ctx, p.admin, core.VerifyOptions{AuditOnly: true}); err != nil || !rep.OK {
		t.Fatalf("audit chain: %+v %v", rep, err)
	}

	// the lease is given back once no job is left
	var leases int
	must(t, p.pool.QueryRow(p.ctx, `SELECT count(*) FROM leases WHERE name = 'reclassify'`).Scan(&leases))
	if leases != 0 {
		t.Fatal("reclassify lease kept with no job left")
	}

	// a rerun from the start copies nothing and adds no row
	rows := p.blobRows()
	_, err = p.pool.Exec(p.ctx, `UPDATE reclassify_jobs SET state = 1, phase = 1, cursor_path = 0, cursor_text = NULL,
	  copied = 0, skipped = 0, finished_at = NULL WHERE job_id = $1`, j.id)
	must(t, err)
	p.runJobs(0)
	if r := p.job("/kb/vault/"); r.state != core.ReclassifyDone || r.copied != 0 || r.skipped != refs {
		t.Fatalf("rerun %+v", r)
	}
	if p.blobRows() != rows {
		t.Fatal("rerun added blobs rows")
	}
	for _, c := range []string{"v\n", "v2\n", "legacy\n", "r2\n", "p2\n"} {
		if n := st.written(blobKey(h(c), 2, 0)); n != 1 {
			t.Fatalf("rerun copied %q again (%d)", c, n)
		}
	}
}

// copyFailStore fails every Copy while fail is set.
type copyFailStore struct {
	core.ObjectStore
	fail atomic.Bool
}

func (s *copyFailStore) Copy(ctx context.Context, src, dst string) error {
	if s.fail.Load() {
		return errors.New("injected copy failure at https://objects.internal.example/bucket/" + dst)
	}
	return s.ObjectStore.Copy(ctx, src, dst)
}

// A small budget splits the job into batches; a failed batch leaves the
// cursor, records last_error and is redone by the next step without
// copying anything twice.
func TestReclassifyBatchesAndResume(t *testing.T) {
	p := newPolicyEnv(t)
	p.commit(p.a3, put("/kb/vault/b1.md", "b1\n"), put("/kb/vault/b2.md", "b2\n"), put("/kb/vault/b3.md", "b3\n"),
		put("/kb/vault/b4.md", "b4\n"))
	_, err := p.mergePolicyFile(p.a3, vaultAt3)
	must(t, err)
	st := p.counting()
	fs := &copyFailStore{ObjectStore: st}
	p.svc.objects = fs

	p.stepUntil("/kb/vault/", 1, func(j jobState) bool { return j.copied == 2 })
	before := p.job("/kb/vault/")
	if before.state != core.ReclassifyRunning || before.phase != 1 || before.cursorPath == 0 {
		t.Fatalf("after two batches %+v", before)
	}
	fs.fail.Store(true)
	for range 2 {
		if _, err := p.step(1); err == nil || !strings.Contains(err.Error(), "copy failed") {
			t.Fatalf("step with failing storage: %v", err)
		}
	}
	j := p.job("/kb/vault/")
	// last_error is the reason, without the cause (keys, endpoints)
	if j.cursorPath != before.cursorPath || j.copied != 2 || j.lastError == nil || *j.lastError != "UNAVAILABLE: object storage copy failed" ||
		j.state != core.ReclassifyRunning {
		t.Fatalf("after failures %+v (last_error %v)", j, deref(j.lastError))
	}
	fs.fail.Store(false)
	steps := p.runJobs(1)
	j = p.job("/kb/vault/")
	// phase 1: v, b1..b4 copied one path a batch; phase 2: the two drafts
	// that wrote them, everything already there. The failed batches added
	// nothing to the counts.
	if refs := p.refs("/kb/vault/"); j.state != core.ReclassifyDone || j.copied != 5 || j.skipped != refs-5 || j.lastError != nil {
		t.Fatalf("done %+v, %d references", j, refs)
	}
	if steps < 6 {
		t.Fatalf("%d steps; budget 1 should take a batch per path", steps)
	}
	for _, c := range []string{"v\n", "b1\n", "b2\n", "b3\n", "b4\n"} {
		p.wantStored(h(c), c, 1, 3)
		if n := st.written(blobKey(h(c), 3, 0)); n != 1 {
			t.Fatalf("%q copied %d times", c, n)
		}
	}
}

// A job superseded by a newer job on the same prefix stops where it is,
// also when that happens in the middle of a batch.
func TestReclassifySuperseded(t *testing.T) {
	p := newPolicyEnv(t)
	p.commit(p.a3, put("/kb/vault/b1.md", "b1\n"), put("/kb/vault/b2.md", "b2\n"))
	_, err := p.mergePolicyFile(p.a3, vaultAt3)
	must(t, err)
	p.stepUntil("/kb/vault/", 1, func(j jobState) bool { return j.copied == 1 })
	old := p.job("/kb/vault/")
	_, err = p.mergePolicyFile(p.a3, "rules:\n  - prefix: /kb/vault/\n    classification: restricted\n")
	must(t, err)
	p.runJobs(0)
	var st int16
	var cursor, copied int64
	must(t, p.pool.QueryRow(p.ctx, `SELECT state, cursor_path, copied FROM reclassify_jobs WHERE job_id = $1`, old.id).Scan(&st, &cursor, &copied))
	if core.ReclassifyState(st) != core.ReclassifySuperseded || cursor != old.cursorPath || copied != 1 {
		t.Fatalf("superseded job moved: state %d cursor %d copied %d", st, cursor, copied)
	}
	if j := p.job("/kb/vault/"); j.state != core.ReclassifyDone || j.id == old.id {
		t.Fatalf("new job %+v", j)
	}
	for _, c := range []string{"v\n", "b1\n", "b2\n"} {
		if !slices.Contains(p.blobLevels(h(c)), 2) {
			t.Fatalf("%q not at 2: %v", c, p.blobLevels(h(c)))
		}
	}

	// superseded between its copy and its transaction: nothing registered
	_, err = p.mergePolicyFile(p.a3, vaultAt3)
	must(t, err)
	p.stepUntil("/kb/.hum/", 0, func(j jobState) bool { return j.state == core.ReclassifyDone })
	j := p.job("/kb/vault/")
	if j.state != core.ReclassifyPending {
		t.Fatalf("vault job started early: %+v", j)
	}
	p.svc.afterReclassifyCopy = func() {
		_, err := p.pool.Exec(p.ctx, `UPDATE reclassify_jobs SET state = 4, finished_at = now() WHERE job_id = $1`, j.id)
		must(t, err)
	}
	done, err := p.step(0)
	p.svc.afterReclassifyCopy = nil
	if err != nil || done {
		t.Fatalf("superseded batch: done %v err %v", done, err)
	}
	if got := p.job("/kb/vault/"); got.state != core.ReclassifySuperseded || got.copied != 0 || got.cursorPath != 0 {
		t.Fatalf("superseded mid-batch %+v", got)
	}
	// v.md went to 3 in the first job; b1 and b2 were copied by the
	// superseded batch but not registered
	for _, c := range []string{"b1\n", "b2\n"} {
		if slices.Contains(p.blobLevels(h(c)), 3) {
			t.Fatalf("%q registered at 3 by a superseded batch", c)
		}
	}
	if done, err := p.step(0); err != nil || !done {
		t.Fatalf("no job should be left: done %v err %v", done, err)
	}
}

// Only the holder of the reclassify lease works: a lease held by another
// instance means no work; an expired one is taken over; a lease lost in
// the middle of a batch rolls the batch back.
func TestReclassifyLease(t *testing.T) {
	p := newPolicyEnv(t)
	_, err := p.mergePolicyFile(p.a3, vaultAt3)
	must(t, err)
	now := time.Now().UTC()
	_, err = p.pool.Exec(p.ctx, `INSERT INTO leases (name, holder, until) VALUES ('reclassify', 'other', $1)`, now.Add(time.Hour))
	must(t, err)
	done, err := p.step(0)
	if err != nil || !done {
		t.Fatalf("step under another holder's lease: done %v err %v", done, err)
	}
	if j := p.job("/kb/vault/"); j.state != core.ReclassifyPending || j.copied != 0 {
		t.Fatalf("job moved under another holder's lease: %+v", j)
	}
	if got := p.blobLevels(h("v\n")); !slices.Equal(got, []core.Level{1}) {
		t.Fatalf("content copied under another holder's lease: %v", got)
	}

	// expired: taken over
	_, err = p.pool.Exec(p.ctx, `UPDATE leases SET until = $1 WHERE name = 'reclassify'`, now.Add(-time.Second))
	must(t, err)
	p.stepUntil("/kb/.hum/", 0, func(j jobState) bool { return j.state == core.ReclassifyDone })
	var holder string
	must(t, p.pool.QueryRow(p.ctx, `SELECT holder FROM leases WHERE name = 'reclassify'`).Scan(&holder))
	if holder == "other" || holder != p.svc.holder {
		t.Fatalf("lease holder %q", holder)
	}

	// lost between the copy and the transaction
	var once atomic.Bool
	p.svc.afterReclassifyCopy = func() {
		if once.CompareAndSwap(false, true) {
			_, err := p.pool.Exec(p.ctx, `UPDATE leases SET holder = 'other', until = $1 WHERE name = 'reclassify'`, now.Add(time.Hour))
			must(t, err)
		}
	}
	done, err = p.step(0)
	p.svc.afterReclassifyCopy = nil
	if err != nil || !done {
		t.Fatalf("step that lost the lease: done %v err %v", done, err)
	}
	if j := p.job("/kb/vault/"); j.copied != 0 || j.cursorPath != 0 {
		t.Fatalf("batch committed without the lease: %+v", j)
	}
	if got := p.blobLevels(h("v\n")); !slices.Equal(got, []core.Level{1}) {
		t.Fatalf("rows registered without the lease: %v", got)
	}
	_, err = p.pool.Exec(p.ctx, `UPDATE leases SET until = $1 WHERE name = 'reclassify'`, now.Add(-time.Second))
	must(t, err)
	p.runJobs(0)
	p.wantStored(h("v\n"), "v\n", 1, 3)
}

// Phase 2: draft content (files, revisions, conflicts) is copied to the
// new level, so the merge-time check of K-1 that refused content held only
// at a higher level passes once the job ran; unattached uploads stay where
// they were staged.
func TestReclassifyDraftsLetMergePass(t *testing.T) {
	p := newPolicyEnv(t)
	_, err := p.mergePolicyFile(p.a3, vaultAt3)
	must(t, err)
	p.runJobs(0)
	a := p.leveled(3, core.IssueKeyRequest{Paths: []string{"/kb/"}, Ops: []core.Op{core.OpRead, core.OpWrite, core.OpMerge}})

	// a draft writes new content at 3
	d := p.open(a, "new file")
	w := p.write(a, d.Draft.ID, 0, put("/kb/vault/x.md", "x\n"))
	p.wantStored(h("x\n"), "x\n", 3)
	// a draft in conflict on v.md
	dc := p.open(a, "conflict")
	wc := p.write(a, dc.Draft.ID, 0, modify("/kb/vault/v.md", h("v\n"), "mine\n"))
	p.commit(a, modify("/kb/vault/v.md", h("v\n"), "theirs\n"))
	_, err = p.svc.Merge(p.ctx, a, core.MergeRequest{DraftID: dc.Draft.ID, Rev: wc.Rev})
	wantCode(t, err, apierr.MergeConflict)
	// an upload not attached yet, staged under l3
	du := p.open(a, "upload", "/kb/vault/")
	up, err := p.svc.Upload(p.ctx, a, du.Draft.ID, h("u\n"), 2, strings.NewReader("u\n"))
	must(t, err)
	staged := p.stagingKeyOf(up.UploadID)

	// vault back to internal
	_, err = p.mergePolicyFile(p.a3, "rules:\n  - prefix: /kb/vault/\n    classification: internal\n")
	must(t, err)
	_, err = p.svc.Merge(p.ctx, a, core.MergeRequest{DraftID: d.Draft.ID, Rev: w.Rev})
	wantWriteForbidden(t, err, "/kb/vault/x.md", lv(3), lv(1))

	p.runJobs(0)
	if j := p.job("/kb/vault/"); j.state != core.ReclassifyDone || j.copied == 0 {
		t.Fatalf("job %+v", j)
	}
	p.wantStored(h("x\n"), "x\n", 1, 3)
	for _, c := range []string{"mine\n", "theirs\n"} {
		p.wantStored(h(c), c, 1, 3)
	}
	if got := p.blobLevels(h("u\n")); len(got) != 0 || p.stagingKeyOf(up.UploadID) != staged || p.obj.m[staged] == nil {
		t.Fatalf("upload touched: rows %v, key %s", got, p.stagingKeyOf(up.UploadID))
	}

	// the merge K-1 refused passes now, and the content reads at level 1
	_, err = p.svc.Merge(p.ctx, a, core.MergeRequest{DraftID: d.Draft.ID, Rev: w.Rev})
	must(t, err)
	r1 := p.leveled(1, core.IssueKeyRequest{Paths: []string{"/kb/"}, Ops: []core.Op{core.OpRead}})
	if f := p.read(r1, "main", "/kb/vault/x.md"); string(f.Content) != "x\n" {
		t.Fatalf("read at 1: %q", f.Content)
	}
}

// A job whose batch read targets under a policy that changed before its
// transaction redoes the batch under the new one.
func TestReclassifyPolicyMovedMidBatch(t *testing.T) {
	p := newPolicyEnv(t)
	_, err := p.mergePolicyFile(p.a3, vaultAt3)
	must(t, err)
	p.stepUntil("/kb/.hum/", 0, func(j jobState) bool { return j.state == core.ReclassifyDone })
	var once atomic.Bool
	p.svc.afterReclassifyCopy = func() {
		if once.CompareAndSwap(false, true) {
			p.bumpPolicy(p.policyHead() + 1000)
		}
	}
	done, err := p.step(0)
	p.svc.afterReclassifyCopy = nil
	if err != nil || done {
		t.Fatalf("stale batch: done %v err %v", done, err)
	}
	if j := p.job("/kb/vault/"); j.copied != 0 || j.cursorPath != 0 || j.lastError != nil {
		t.Fatalf("stale batch committed: %+v", j)
	}
	p.runJobs(0)
	p.wantStored(h("v\n"), "v\n", 1, 3)
}

func deref(s *string) string {
	if s == nil {
		return "<nil>"
	}
	return *s
}

// The batch transaction renews the lease from when it runs, not from when
// the step began: a long copy does not leave the lease short.
func TestReclassifyLeaseRenewedAtTransaction(t *testing.T) {
	p := newPolicyEnv(t)
	_, err := p.mergePolicyFile(p.a3, vaultAt3)
	must(t, err)
	p.stepUntil("/kb/.hum/", 0, func(j jobState) bool { return j.state == core.ReclassifyDone })
	const copyTook = 300 * time.Millisecond
	p.svc.afterReclassifyCopy = func() { time.Sleep(copyTook) }
	base := time.Now().UTC().Truncate(time.Microsecond)
	done, err := p.svc.ReclassifyStep(p.ctx, base, 0)
	p.svc.afterReclassifyCopy = nil
	if err != nil || done {
		t.Fatalf("step: done %v err %v", done, err)
	}
	if j := p.job("/kb/vault/"); j.copied != 1 {
		t.Fatalf("batch did not commit: %+v", j)
	}
	var until time.Time
	must(t, p.pool.QueryRow(p.ctx, `SELECT until FROM leases WHERE name = 'reclassify'`).Scan(&until))
	if got := until.Sub(base); got < ReclassifyLeaseTTL+copyTook {
		t.Fatalf("lease renewed until base+%v, want at least TTL+%v", got, copyTook)
	}
}

// A source that retention reclaims or a purge removes after the batch
// copied it is not registered: its pairs are skipped. The batch locks its
// sources FOR SHARE in the batch transaction, so it waits for a reclaim
// that holds a source row and then reads it as the reclaim left it, and a
// reclaim that comes while the batch holds a source skips it (R5 locks FOR
// UPDATE SKIP LOCKED).
func TestReclassifySourceGoneBeforeRegister(t *testing.T) {
	p := newPolicyEnv(t)
	p.commit(p.a3, put("/kb/vault/b1.md", "b1\n"), put("/kb/vault/b2.md", "b2\n"), put("/kb/vault/b3.md", "b3\n"))
	_, err := p.mergePolicyFile(p.a3, vaultAt3)
	must(t, err)
	p.stepUntil("/kb/.hum/", 0, func(j jobState) bool { return j.state == core.ReclassifyDone })

	committed := make(chan error, 1)
	p.svc.afterReclassifyCopy = func() {
		p.svc.afterReclassifyCopy = nil
		_, err := p.pool.Exec(p.ctx, `UPDATE blobs SET reclaimed_at = now() WHERE sha256 = $1 AND level = 1`, hashArg("b1\n"))
		must(t, err)
		_, err = p.pool.Exec(p.ctx, `UPDATE blobs SET purged_at = now() WHERE sha256 = $1 AND level = 1`, hashArg("b2\n"))
		must(t, err)
		// a reclaim of v holds its row while the batch transaction starts
		tx, err := p.pool.Begin(p.ctx)
		must(t, err)
		_, err = tx.Exec(p.ctx, `SELECT 1 FROM blobs WHERE sha256 = $1 AND level = 1 FOR UPDATE`, hashArg("v\n"))
		must(t, err)
		_, err = tx.Exec(p.ctx, `UPDATE blobs SET reclaimed_at = now() WHERE sha256 = $1 AND level = 1`, hashArg("v\n"))
		must(t, err)
		go func() {
			time.Sleep(100 * time.Millisecond)
			committed <- tx.Commit(p.ctx)
		}()
	}
	var skippedByReclaim atomic.Int64
	skippedByReclaim.Store(-1)
	p.svc.afterReclassifyLock = func() {
		// what R5's reclaim does: the source the batch holds is skipped
		var n int64
		err := p.pool.QueryRow(p.ctx, `SELECT count(*) FROM (SELECT 1 FROM blobs b WHERE b.sha256 = $1 AND b.level = 1
		  ORDER BY b.sha256, b.level FOR UPDATE OF b SKIP LOCKED) x`, hashArg("b3\n")).Scan(&n)
		must(t, err)
		skippedByReclaim.Store(n)
	}
	done, err := p.step(0)
	p.svc.afterReclassifyLock = nil
	must(t, <-committed)
	if err != nil || done {
		t.Fatalf("batch: done %v err %v", done, err)
	}
	if n := skippedByReclaim.Load(); n != 0 {
		t.Fatalf("a reclaim locked the source the batch held (%d rows)", n)
	}
	j := p.job("/kb/vault/")
	if j.copied != 1 || j.skipped != 3 || j.cursorPath == 0 {
		t.Fatalf("after the batch %+v", j)
	}
	for _, c := range []string{"v\n", "b1\n", "b2\n"} {
		if got := p.blobLevels(h(c)); !slices.Equal(got, []core.Level{1}) {
			t.Fatalf("%q registered at %v after its source went", c, got)
		}
	}
	p.wantStored(h("b3\n"), "b3\n", 1, 3)
	p.runJobs(0)
	if j := p.job("/kb/vault/"); j.state != core.ReclassifyDone || j.copied != 1 || j.copied+j.skipped != p.refs("/kb/vault/") {
		t.Fatalf("done %+v", j)
	}
}

// A crash between the copy and the transaction (here: shutdown cancels the
// step) leaves no row and no last_error; the rerun copies that batch's
// objects once more, registers each pair once, and counts each reference
// once.
func TestReclassifyCrashAfterCopy(t *testing.T) {
	p := newPolicyEnv(t)
	p.commit(p.a3, put("/kb/vault/b1.md", "b1\n"), put("/kb/vault/b2.md", "b2\n"))
	_, err := p.mergePolicyFile(p.a3, vaultAt3)
	must(t, err)
	st := p.counting()
	rows := p.blobRows()
	p.stepUntil("/kb/vault/", 1, func(j jobState) bool { return j.copied == 1 })
	before := p.job("/kb/vault/")

	ctx, cancel := context.WithCancel(p.ctx)
	p.svc.afterReclassifyCopy = cancel
	_, err = p.svc.ReclassifyStep(ctx, time.Now(), 1)
	p.svc.afterReclassifyCopy = nil
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled step: %v", err)
	}
	j := p.job("/kb/vault/")
	if j.cursorPath != before.cursorPath || j.copied != 1 || j.skipped != before.skipped || j.lastError != nil {
		t.Fatalf("after the crash %+v (last_error %v)", j, deref(j.lastError))
	}
	var crashed []string // copied by the crashed batch, not registered
	for _, c := range []string{"v\n", "b1\n", "b2\n"} {
		if st.written(blobKey(h(c), 3, 0)) == 1 && !slices.Contains(p.blobLevels(h(c)), 3) {
			crashed = append(crashed, c)
		}
	}
	if len(crashed) != 1 {
		t.Fatalf("crashed batch copied %v", crashed)
	}

	p.runJobs(1)
	j = p.job("/kb/vault/")
	if j.state != core.ReclassifyDone || j.copied != 3 || j.copied+j.skipped != p.refs("/kb/vault/") || j.lastError != nil {
		t.Fatalf("done %+v", j)
	}
	if got := p.blobRows() - rows; got != 3 {
		t.Fatalf("%d rows added, want 3", got)
	}
	for _, c := range []string{"v\n", "b1\n", "b2\n"} {
		p.wantStored(h(c), c, 1, 3)
		want := 1
		if c == crashed[0] {
			want = 2 // the redone batch copies it again
		}
		if n := st.written(blobKey(h(c), 3, 0)); n != want {
			t.Fatalf("%q copied %d times, want %d", c, n, want)
		}
	}
}

// Two instances step the job at once. The second runs three minutes
// ahead, so it sees the first one's lease as expired and takes it over in
// the middle of the job. Each batch commits under one holder only: no row
// is added twice, every reference is counted once, and both stop cleanly
// once the job is done.
func TestReclassifyTwoInstances(t *testing.T) {
	p := newPolicyEnv(t)
	var chs []core.Change
	var contents []string
	for i := range 12 {
		c := "f" + string(rune('a'+i)) + "\n"
		contents = append(contents, c)
		chs = append(chs, put("/kb/vault/f"+string(rune('a'+i))+".md", c))
	}
	p.commit(p.a3, chs...)
	_, err := p.mergePolicyFile(p.a3, vaultAt3)
	must(t, err)
	st := p.counting()
	rows := p.blobRows()
	lc := levelTestConfig()
	other, err := New(Config{Pool: p.pool, Objects: st, Merger: &testMerger{}, Levels: &lc, LeaseHolder: "other-instance"})
	must(t, err)

	allDone := func() (bool, error) {
		var open int
		err := p.pool.QueryRow(p.ctx, `SELECT count(*) FROM reclassify_jobs WHERE state IN (1, 2)`).Scan(&open)
		return open == 0, err
	}
	run := func(svc *Service, skew time.Duration) error {
		for range 5000 {
			done, err := svc.ReclassifyStep(p.ctx, time.Now().Add(skew), 1)
			if err != nil {
				return err
			}
			if done {
				if ok, err := allDone(); err != nil || ok {
					return err
				}
				time.Sleep(time.Millisecond)
			}
		}
		return errors.New("never finished")
	}
	errs := make(chan error, 2)
	go func() { errs <- run(p.svc, 0) }()
	go func() { errs <- run(other, 3*time.Minute) }()
	for range 2 {
		must(t, <-errs)
	}

	j := p.job("/kb/vault/")
	if j.state != core.ReclassifyDone || j.lastError != nil || j.copied != int64(len(contents))+1 ||
		j.copied+j.skipped != p.refs("/kb/vault/") {
		t.Fatalf("job %+v, %d references", j, p.refs("/kb/vault/"))
	}
	if got := p.blobRows() - rows; int64(got) != j.copied {
		t.Fatalf("%d rows added, copied %d", got, j.copied)
	}
	for _, c := range append(contents, "v\n") {
		p.wantStored(h(c), c, 1, 3)
		// at most the batch the takeover cut short is copied twice
		if n := st.written(blobKey(h(c), 3, 0)); n < 1 || n > 2 {
			t.Fatalf("%q copied %d times", c, n)
		}
	}
	var leases int
	must(t, p.pool.QueryRow(p.ctx, `SELECT count(*) FROM leases WHERE name = 'reclassify'`).Scan(&leases))
	if leases != 0 {
		t.Fatal("reclassify lease kept with no job left")
	}
}
