package pgcore

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

// PruneBatch / EnqueueRetention / ReclaimBlobs / RetentionAdmin on a real
// PostgreSQL (#144, R5). The service clock is pinned so changeset times are
// known; every job call passes the same clock as RetentionRun.Now.

var retT0 = time.Date(2027, 3, 1, 0, 0, 0, 0, time.UTC)

const day = 24 * time.Hour

func newRetEnv(t *testing.T) *env {
	t.Helper()
	e := newEnv(t)
	e.clock.t = retT0
	e.svc.clock = e.clock
	e.svc.ret = RetentionConfig{Enabled: true, MinAge: day, Grace: 7 * day, SweepPaths: core.RetentionSweepPaths, MaxHold: RetentionMaxHold}
	_, err := e.pool.Exec(e.ctx, `INSERT INTO leases (name, holder, until) VALUES ($1, 'h1', $2)`, RetentionLeaseName, retT0.Add(time.Minute))
	must(t, err)
	e.repo("kb")
	return e
}

func (e *env) advance(d time.Duration) {
	e.clock.mu.Lock()
	e.clock.t = e.clock.t.Add(d)
	e.clock.mu.Unlock()
}

func (e *env) run() core.RetentionRun {
	return core.RetentionRun{Holder: "h1", Now: e.clock.Now(), LeaseTTL: time.Minute}
}

// upsert writes content to path on main as root (add or modify).
func (e *env) upsert(path, content string) int64 {
	e.t.Helper()
	f := e.read(e.admin, "main", path)
	if f.Exists {
		return e.commit(e.admin, modify(path, f.Blob, content)).Seq
	}
	return e.commit(e.admin, put(path, content)).Seq
}

func (e *env) rules(yaml string) int64 {
	e.t.Helper()
	return e.upsert("/kb/.hum/merge.yaml", yaml)
}

// versions writes n versions of path, one every step.
func (e *env) versions(path string, n int, step time.Duration) []int64 {
	e.t.Helper()
	var seqs []int64
	for i := 0; i < n; i++ {
		seqs = append(seqs, e.upsert(path, fmt.Sprintf("%s v%d\n", path, i)))
		e.advance(step)
	}
	return seqs
}

func (e *env) enqueue() core.EnqueueReport {
	e.t.Helper()
	r, err := e.svc.EnqueueRetention(e.ctx, e.run(), 0)
	must(e.t, err)
	return r
}

func (e *env) prune() core.PruneReport {
	e.t.Helper()
	r, err := e.svc.PruneBatch(e.ctx, e.run(), "kb", 0)
	must(e.t, err)
	return r
}

func (e *env) pathID(p string) int64 {
	e.t.Helper()
	var id int64
	must(e.t, e.pool.QueryRow(e.ctx, `SELECT path_id FROM paths WHERE path = $1 AND NOT is_dir`, p).Scan(&id))
	return id
}

// intervals lists main path_versions [from, to) of a path (to 0 = live).
func (e *env) intervals(p string) [][2]int64 {
	e.t.Helper()
	rows, err := e.pool.Query(e.ctx, `SELECT from_seq, coalesce(to_seq, 0) FROM path_versions WHERE ref_id = 1 AND path_id = $1 ORDER BY from_seq`, e.pathID(p))
	must(e.t, err)
	defer rows.Close()
	var out [][2]int64
	for rows.Next() {
		var a, b int64
		must(e.t, rows.Scan(&a, &b))
		out = append(out, [2]int64{a, b})
	}
	return out
}

type prunedRangeRow struct {
	from, to, count int64
	firstAt, lastAt time.Time
	bytes, ruleSet  int64
	prunedAt        time.Time
	parentID        int64
	nameFold        string
}

func (e *env) pruned(p string) []prunedRangeRow {
	e.t.Helper()
	rows, err := e.pool.Query(e.ctx, `SELECT from_seq, to_seq, change_count, first_at, last_at, reclaimed_bytes, rule_set_seq, pruned_at, parent_id, name_fold
	  FROM pruned_ranges WHERE ref_id = 1 AND path_id = $1 ORDER BY from_seq`, e.pathID(p))
	must(e.t, err)
	defer rows.Close()
	var out []prunedRangeRow
	for rows.Next() {
		var r prunedRangeRow
		must(e.t, rows.Scan(&r.from, &r.to, &r.count, &r.firstAt, &r.lastAt, &r.bytes, &r.ruleSet, &r.prunedAt, &r.parentID, &r.nameFold))
		r.firstAt, r.lastAt, r.prunedAt = r.firstAt.UTC(), r.lastAt.UTC(), r.prunedAt.UTC()
		out = append(out, r)
	}
	return out
}

func (e *env) csTime(seq int64) time.Time {
	e.t.Helper()
	var at time.Time
	must(e.t, e.pool.QueryRow(e.ctx, `SELECT created_at FROM changesets WHERE ref_id = 1 AND seq = $1`, seq).Scan(&at))
	return at.UTC()
}

func (e *env) queueRow(p string) (due time.Time, reason int16, ok bool) {
	e.t.Helper()
	err := e.pool.QueryRow(e.ctx, `SELECT due_at, reason FROM retention_queue WHERE path_id = $1`, e.pathID(p)).Scan(&due, &reason)
	if isNoRows(err) {
		return due, 0, false
	}
	must(e.t, err)
	return due.UTC(), reason, true
}

// checkInvariants is the part of #140's verify --full that concerns the
// prune job (internal/store/verify is not on this branch): per path, live
// interval rows and pruned ranges do not overlap, ranges are well formed and
// do not overlap each other, change_count equals the changeset_files rows of
// the path in the range, and every blob a path_versions row uses has a blobs
// row not reclaimed. The audit and changeset chains are verified too.
func (e *env) checkInvariants() {
	e.t.Helper()
	bad := func(sql string, what string) {
		if n := e.count64(sql); n != 0 {
			e.t.Fatalf("invariant %s: %d violations", what, n)
		}
	}
	bad(`SELECT count(*) FROM pruned_ranges pr JOIN path_versions pv ON pv.ref_id = pr.ref_id AND pv.path_id = pr.path_id
	  AND pv.from_seq < pr.to_seq AND coalesce(pv.to_seq, 9223372036854775807) > pr.from_seq`, "interval/pruned overlap")
	bad(`SELECT count(*) FROM pruned_ranges WHERE from_seq >= to_seq OR change_count < 1`, "range shape")
	bad(`SELECT count(*) FROM pruned_ranges a JOIN pruned_ranges b ON a.ref_id = b.ref_id AND a.path_id = b.path_id
	  AND a.from_seq < b.from_seq AND a.to_seq > b.from_seq`, "range overlap")
	bad(`SELECT count(*) FROM pruned_ranges pr WHERE change_count <> (SELECT count(*) FROM changeset_files cf
	  WHERE cf.ref_id = pr.ref_id AND cf.path_id = pr.path_id AND cf.seq >= pr.from_seq AND cf.seq < pr.to_seq)`, "change_count")
	bad(`SELECT count(*) FROM pruned_ranges pr WHERE EXISTS (SELECT 1 FROM changeset_files cf
	  WHERE cf.ref_id = pr.ref_id AND cf.path_id = pr.path_id AND cf.seq > pr.from_seq AND cf.seq < pr.to_seq AND cf.op IN (1, 3))`, "delete inside a range")
	bad(`SELECT count(*) FROM (SELECT DISTINCT blob FROM path_versions) pv
	  WHERE NOT EXISTS (SELECT 1 FROM blobs b WHERE b.sha256 = pv.blob AND b.reclaimed_at IS NULL AND b.purged_at IS NULL)`, "live content reclaimed")
	rep, err := e.svc.VerifyAudit(e.ctx, e.admin, core.VerifyOptions{})
	must(e.t, err)
	if !rep.OK {
		e.t.Fatalf("verify: %+v", rep.FirstFailure)
	}
}

const kv2 = "retention:\n  - paths: [\"state/**\"]\n    keep_versions: 2\n"

// keep_versions: the oldest rows go, one range, reclaim_after, one audit
// entry and one event; a second batch deletes nothing and writes neither.
func TestRetentionPruneKeepVersions(t *testing.T) {
	e := newRetEnv(t)
	ruleSeq := e.rules(kv2)
	seqs := e.versions("/kb/state/a.json", 5, time.Hour)
	e.upsert("/kb/other.md", "x") // not under a rule
	e.advance(2 * day)
	en := e.enqueue()
	if en.Paths != 1 || en.LastSeq != seqs[4]+1 {
		t.Fatalf("enqueue %+v", en)
	}
	repos, err := e.svc.RetentionRepos(e.ctx, e.run())
	must(t, err)
	if len(repos) != 1 || repos[0] != "kb" {
		t.Fatalf("repos %v", repos)
	}
	rep := e.prune()
	if rep.Rows != 3 || rep.Paths != 1 || rep.Ranges != 1 || rep.RuleSetSeq != ruleSeq || !rep.Drained || rep.Repo != "/kb/" {
		t.Fatalf("prune %+v", rep)
	}
	if got := e.intervals("/kb/state/a.json"); len(got) != 2 || got[0][0] != seqs[3] || got[1][1] != 0 {
		t.Fatalf("intervals %v", got)
	}
	pr := e.pruned("/kb/state/a.json")
	if len(pr) != 1 || pr[0].from != seqs[0] || pr[0].to != seqs[3] || pr[0].count != 3 || pr[0].ruleSet != ruleSeq ||
		!pr[0].firstAt.Equal(e.csTime(seqs[0])) || !pr[0].lastAt.Equal(e.csTime(seqs[2])) || !pr[0].prunedAt.Equal(e.clock.Now()) ||
		pr[0].bytes != rep.Bytes || rep.Bytes == 0 {
		t.Fatalf("pruned %+v (bytes %d)", pr, rep.Bytes)
	}
	for i := 0; i < 3; i++ {
		var ra *time.Time
		hh := h(fmt.Sprintf("/kb/state/a.json v%d\n", i))
		must(t, e.pool.QueryRow(e.ctx, `SELECT reclaim_after FROM blobs WHERE sha256 = $1`, hh[:]).Scan(&ra))
		if ra == nil || !ra.Equal(e.clock.Now().Add(7*day)) {
			t.Fatalf("reclaim_after v%d = %v", i, ra)
		}
	}
	if _, _, ok := e.queueRow("/kb/state/a.json"); ok {
		t.Fatal("queue row should be gone")
	}
	// audit
	var detail string
	var principal, target string
	must(t, e.pool.QueryRow(e.ctx, `SELECT principal, target, detail::text FROM audit_log WHERE action = 'retention.prune'`).Scan(&principal, &target, &detail))
	if principal != "app:humd" || target != "repo/kb" || strings.Contains(detail, "state") || !strings.Contains(detail, `"rows": 3`) ||
		!strings.Contains(detail, wHash(rep.ListSHA256)) {
		t.Fatalf("audit %s %s %s", principal, target, detail)
	}
	wantList := sha256.Sum256([]byte(fmt.Sprintf("hum-retention-list-v1\n/kb/state/a.json\t%d\t%d\t3\n", seqs[0], seqs[3])))
	if rep.ListSHA256 != wantList {
		t.Fatal("list sha256")
	}
	// event
	var typ, actor, payload string
	var paths []string
	must(t, e.pool.QueryRow(e.ctx, `SELECT type, actor::text, payload::text, paths FROM outbox WHERE type = 'retention.pruned'`).Scan(&typ, &actor, &payload, &paths))
	var pl map[string]any
	must(t, json.Unmarshal([]byte(payload), &pl))
	if pl["repo"] != "/kb/" || pl["rule_set_seq"] != float64(ruleSeq) || pl["path_count"] != float64(1) || pl["version_count"] != float64(3) ||
		pl["bytes"] != float64(rep.Bytes) || pl["from_seq"] != float64(seqs[0]) || pl["to_seq"] != float64(seqs[3]) ||
		pl["files_truncated"] != false || fmt.Sprint(pl["files"]) != "[/kb/state/a.json]" || len(paths) != 1 {
		t.Fatalf("payload %s paths %v", payload, paths)
	}
	var act map[string]any
	must(t, json.Unmarshal([]byte(actor), &act))
	if act["principal"] != "app:humd" || act["key_id"] != nil {
		t.Fatalf("actor %s", actor)
	}
	// nothing more to do: no audit, no event
	e.advance(time.Hour)
	_ = e.enqueue()
	must(t, e.pool.QueryRow(e.ctx, `SELECT 1`).Scan(new(int)))
	_, err = e.pool.Exec(e.ctx, `INSERT INTO retention_queue (repo_id, path_id, due_at, reason) VALUES (1, $1, $2, 1)`, e.pathID("/kb/state/a.json"), e.clock.Now())
	must(t, err)
	rep = e.prune()
	if rep.Rows != 0 || !rep.Drained {
		t.Fatalf("second prune %+v", rep)
	}
	if n := e.count64(`SELECT count(*) FROM audit_log WHERE action = 'retention.prune'`); n != 1 {
		t.Fatalf("audit rows %d", n)
	}
	if n := e.count64(`SELECT count(*) FROM outbox WHERE type = 'retention.pruned'`); n != 1 {
		t.Fatalf("events %d", n)
	}
	e.checkInvariants()
}

// keep_days with requeue by timer, then the next prune joins the left range:
// from/first_at of the left, to/last_at of the new piece, counts summed,
// pruned_at kept from the first prune.
func TestRetentionKeepDaysRequeueAndJoin(t *testing.T) {
	e := newRetEnv(t)
	e.rules("retention:\n  - paths: [\"state/**\"]\n    keep_days: 2\n")
	seqs := e.versions("/kb/state/a.json", 5, day) // replaced at +1d .. +4d
	// now = (written at d0..d4) + 1h after the last advance -> d5 + 1h
	e.advance(time.Hour - day) // now d4 + 1h
	e.enqueue()
	rep := e.prune()
	if rep.Rows != 2 || rep.Requeued != 1 {
		t.Fatalf("prune %+v", rep)
	}
	first := e.clock.Now()
	due, reason, ok := e.queueRow("/kb/state/a.json")
	// rows replaced at d3 and d4 are kept by keep_days; d3 + 2d = d5
	if !ok || reason != queueTimer || !due.Equal(e.csTime(seqs[3]).Add(2*day)) {
		t.Fatalf("queue %v %d %v", due, reason, ok)
	}
	// Before due: nothing.
	repos, err := e.svc.RetentionRepos(e.ctx, e.run())
	must(t, err)
	if len(repos) != 0 {
		t.Fatalf("repos before due %v", repos)
	}
	e.advance(day) // d5 + 1h: row [s2,s3) expires
	e.enqueue()
	rep = e.prune()
	if rep.Rows != 1 || rep.Ranges != 1 {
		t.Fatalf("second prune %+v", rep)
	}
	pr := e.pruned("/kb/state/a.json")
	if len(pr) != 1 || pr[0].from != seqs[0] || pr[0].to != seqs[3] || pr[0].count != 3 ||
		!pr[0].firstAt.Equal(e.csTime(seqs[0])) || !pr[0].lastAt.Equal(e.csTime(seqs[2])) || !pr[0].prunedAt.Equal(first) {
		t.Fatalf("joined %+v first %v", pr, first)
	}
	e.checkInvariants()
}

// A protected version (open draft base) keeps its row; the ranges on both
// sides are written; once the draft is gone the middle row is pruned and the
// three pieces become one row (joined left and right).
func TestRetentionProtectedAndJoinBothSides(t *testing.T) {
	e := newRetEnv(t)
	e.rules("retention:\n  - paths: [\"state/**\"]\n    keep_versions: 1\n")
	seqs := e.versions("/kb/state/a.json", 2, time.Hour)
	// a draft based on seqs[1] (head now), then more versions
	d, err := e.svc.OpenDraft(e.ctx, e.admin, core.OpenDraftRequest{Title: "old base", Base: fmt.Sprintf("main@%d", seqs[1])})
	must(t, err)
	seqs = append(seqs, e.versions("/kb/state/a.json", 3, time.Hour)...)
	e.advance(2 * day)
	e.enqueue()
	rep := e.prune()
	// rows: [s0,s1) [s1,s2)* [s2,s3) [s3,s4) [s4,-) ; * covers the base
	if rep.Rows != 3 || rep.Ranges != 2 || rep.Deferred != 1 || rep.Requeued != 1 {
		t.Fatalf("prune %+v", rep)
	}
	due, reason, _ := e.queueRow("/kb/state/a.json")
	if reason != queueProtected || !due.Equal(e.clock.Now().Add(core.RetentionDeferRecheck)) {
		t.Fatalf("queue %v %d", due, reason)
	}
	if got := e.intervals("/kb/state/a.json"); len(got) != 2 || got[0] != [2]int64{seqs[1], seqs[2]} {
		t.Fatalf("intervals %v", got)
	}
	firstPrune := e.clock.Now()
	_, err = e.svc.Abandon(e.ctx, e.admin, d.Draft.ID, nil)
	must(t, err)
	e.advance(core.RetentionDeferRecheck)
	rep = e.prune()
	if rep.Rows != 1 || rep.Ranges != 1 || rep.Deferred != 0 {
		t.Fatalf("second prune %+v", rep)
	}
	pr := e.pruned("/kb/state/a.json")
	if len(pr) != 1 || pr[0].from != seqs[0] || pr[0].to != seqs[4] || pr[0].count != 4 ||
		!pr[0].firstAt.Equal(e.csTime(seqs[0])) || !pr[0].lastAt.Equal(e.csTime(seqs[3])) || !pr[0].prunedAt.Equal(firstPrune) {
		t.Fatalf("joined %+v", pr)
	}
	e.checkInvariants()
}

// Of two matching rules the lowest Ord wins (D42): "a/**" (first) keeps 1,
// "**" (second) keeps 3.
func TestRetentionRuleOrd(t *testing.T) {
	e := newRetEnv(t)
	e.rules("retention:\n  - paths: [\"a/**\"]\n    keep_versions: 1\n  - paths: [\"**\"]\n    keep_versions: 3\n")
	e.versions("/kb/a/x", 5, time.Hour)
	e.versions("/kb/b/x", 5, time.Hour)
	e.advance(2 * day)
	e.enqueue()
	e.prune()
	if n := len(e.intervals("/kb/a/x")); n != 1 {
		t.Fatalf("a/x kept %d", n)
	}
	if n := len(e.intervals("/kb/b/x")); n != 3 {
		t.Fatalf("b/x kept %d", n)
	}
	e.checkInvariants()
}

// A path whose rule is gone from the head rule set is not pruned; its queue
// row is dropped.
func TestRetentionHeadWithoutRule(t *testing.T) {
	e := newRetEnv(t)
	e.rules(kv2)
	e.versions("/kb/state/a.json", 5, time.Hour)
	e.rules("retention:\n  - paths: [\"other/**\"]\n    keep_versions: 1\n")
	e.advance(2 * day)
	e.enqueue()
	if _, _, ok := e.queueRow("/kb/state/a.json"); !ok {
		t.Fatal("not queued")
	}
	rep := e.prune()
	if rep.Rows != 0 || len(e.intervals("/kb/state/a.json")) != 5 {
		t.Fatalf("prune %+v", rep)
	}
	if _, _, ok := e.queueRow("/kb/state/a.json"); ok {
		t.Fatal("queue row kept")
	}
	if n := e.count64(`SELECT count(*) FROM audit_log WHERE action = 'retention.prune'`); n != 0 {
		t.Fatalf("audit %d", n)
	}
}

// Versions written before the rule existed are never pruned (12.11 item 4).
func TestRetentionVersionsBeforeRuleKept(t *testing.T) {
	e := newRetEnv(t)
	old := e.versions("/kb/state/a.json", 3, time.Hour)
	e.rules("retention:\n  - paths: [\"state/**\"]\n    keep_versions: 1\n")
	seqs := e.versions("/kb/state/a.json", 3, time.Hour)
	e.advance(2 * day)
	e.enqueue()
	rep := e.prune()
	// [o0,o1) [o1,o2) [o2,s0) carry pre-rule versions; [s0,s1) [s1,s2) go.
	if rep.Rows != 2 {
		t.Fatalf("prune %+v", rep)
	}
	got := e.intervals("/kb/state/a.json")
	if len(got) != 4 || got[0][0] != old[0] || got[3][0] != seqs[2] {
		t.Fatalf("intervals %v", got)
	}
	e.checkInvariants()
}

// Incremental pass reads at most maxSeqs seqs per call and resumes; the rule
// change sweep runs in slices of SweepPaths with a path_id cursor
// (sweep_after_id, rising from slice to slice), moves swept_rule_set_seq
// only at the end, and runs again for a rule set merged mid-sweep. Enqueue
// is idempotent.
func TestRetentionEnqueueIncrementalAndSweep(t *testing.T) {
	e := newRetEnv(t)
	// Names whose byte order differs from most locales' order: the path_id
	// cursor must visit each of them once whatever the collation.
	names := []string{"/kb/s/B", "/kb/s/a", "/kb/s/_x", "/kb/s/Z", "/kb/s/é"}
	for _, n := range names {
		e.upsert(n, "1")
	}
	head := e.rules("retention:\n  - paths: [\"s/**\"]\n    keep_versions: 1\n")
	for _, n := range names {
		e.upsert(n, "2")
	}
	// Sweep in slices of 2 file paths. Files under /kb/: 5 + merge.yaml.
	e.svc.ret.SweepPaths = 2
	r1, err := e.svc.EnqueueRetention(e.ctx, e.run(), 2)
	must(t, err)
	if r1.Changesets != 2 || r1.LastSeq != head+1 {
		t.Fatalf("first enqueue %+v (rules at %d)", r1, head)
	}
	var last int64
	must(t, e.pool.QueryRow(e.ctx, `SELECT last_seq FROM retention_progress WHERE repo_id = 1`).Scan(&last))
	if last != head+1 {
		t.Fatalf("last_seq %d", last)
	}
	total := int(e.count64(`SELECT count(*) FROM paths WHERE NOT is_dir AND path LIKE '/kb/%'`))
	if total != 6 {
		t.Fatalf("files %d", total)
	}
	swept := r1.SweptPaths
	calls := 1
	var prevCursor int64
	for {
		var target, cursor *int64
		must(t, e.pool.QueryRow(e.ctx, `SELECT sweep_target_seq, sweep_after_id FROM retention_progress WHERE repo_id = 1`).Scan(&target, &cursor))
		if target == nil {
			if cursor != nil {
				t.Fatalf("sweep ended with cursor %d", *cursor)
			}
			break
		}
		if cursor == nil || *cursor <= prevCursor {
			t.Fatalf("mid-sweep cursor %v after %d", cursor, prevCursor)
		}
		prevCursor = *cursor
		var sweptSeq int64
		must(t, e.pool.QueryRow(e.ctx, `SELECT swept_rule_set_seq FROM retention_progress WHERE repo_id = 1`).Scan(&sweptSeq))
		if sweptSeq != 0 {
			t.Fatalf("swept_rule_set_seq moved mid-sweep: %d", sweptSeq)
		}
		r, err := e.svc.EnqueueRetention(e.ctx, e.run(), 2)
		must(t, err)
		swept += r.SweptPaths
		calls++
		if calls > 10 {
			t.Fatal("sweep does not end")
		}
	}
	if swept != total || calls != 4 { // 2+2+2, then an empty slice ends it
		t.Fatalf("swept %d in %d calls", swept, calls)
	}
	var sweptSeq int64
	must(t, e.pool.QueryRow(e.ctx, `SELECT swept_rule_set_seq FROM retention_progress WHERE repo_id = 1`).Scan(&sweptSeq))
	if sweptSeq != head {
		t.Fatalf("swept_rule_set_seq %d want %d", sweptSeq, head)
	}
	if n := e.count64(`SELECT count(*) FROM retention_queue`); n != 5 {
		t.Fatalf("queued %d", n)
	}
	// Idempotent: nothing new.
	r, err := e.svc.EnqueueRetention(e.ctx, e.run(), 100)
	must(t, err)
	if r.Paths != 0 || r.SweptPaths != 0 {
		t.Fatalf("re-enqueue %+v", r)
	}
	// A rule set merged mid-sweep triggers another sweep after this one.
	_, err = e.pool.Exec(e.ctx, `DELETE FROM retention_queue`)
	must(t, err)
	head2 := e.rules("retention:\n  - paths: [\"s/**\"]\n    keep_versions: 2\n")
	_, err = e.svc.EnqueueRetention(e.ctx, e.run(), 100) // starts sweep for head2, slice 1
	must(t, err)
	head3 := e.rules("retention:\n  - paths: [\"s/**\"]\n    keep_versions: 3\n")
	for i := 0; i < 10; i++ {
		_, err = e.svc.EnqueueRetention(e.ctx, e.run(), 100)
		must(t, err)
	}
	must(t, e.pool.QueryRow(e.ctx, `SELECT swept_rule_set_seq FROM retention_progress WHERE repo_id = 1`).Scan(&sweptSeq))
	if sweptSeq != head3 || head3 <= head2 {
		t.Fatalf("swept %d, rule sets %d %d", sweptSeq, head2, head3)
	}
	if n := e.count64(`SELECT count(*) FROM retention_queue WHERE reason = 3`); n != 5 {
		t.Fatalf("swept queue rows %d", n)
	}
}

// A merge of the same path completes while a prune batch holds its locks
// (the live row is never locked); the batch then keeps one more row, which
// a later batch prunes. Two connections: the batch's and the merge's.
func TestRetentionConcurrentMerge(t *testing.T) {
	e := newRetEnv(t)
	e.rules("retention:\n  - paths: [\"state/**\"]\n    keep_versions: 1\n")
	seqs := e.versions("/kb/state/a.json", 3, time.Hour)
	e.advance(2 * day)
	e.enqueue()
	var mergeErr error
	var mergedSeq int64
	e.svc.retentionHook = func(string) {
		e.svc.retentionHook = nil
		ctx, cancel := context.WithTimeout(e.ctx, 10*time.Second)
		defer cancel()
		d, err := e.svc.OpenDraft(ctx, e.admin, core.OpenDraftRequest{Title: "concurrent"})
		if err != nil {
			mergeErr = err
			return
		}
		cur := h("/kb/state/a.json v2\n")
		w, err := e.svc.WriteChanges(ctx, e.admin, core.WriteChangesRequest{DraftID: d.Draft.ID, Changes: []core.Change{modify("/kb/state/a.json", cur, "new\n")}})
		if err != nil {
			mergeErr = err
			return
		}
		m, err := e.svc.Merge(ctx, e.admin, core.MergeRequest{DraftID: d.Draft.ID, Rev: w.Rev})
		mergeErr, mergedSeq = err, m.Seq
	}
	rep := e.prune()
	if mergeErr != nil {
		t.Fatalf("merge during prune: %v", mergeErr)
	}
	// The batch saw seqs[2] as the live row: it kept it, pruned [s0,s2).
	if rep.Rows != 2 {
		t.Fatalf("prune %+v", rep)
	}
	got := e.intervals("/kb/state/a.json")
	if len(got) != 2 || got[0] != [2]int64{seqs[2], mergedSeq} || got[1][0] != mergedSeq {
		t.Fatalf("intervals %v", got)
	}
	e.advance(2 * day)
	e.enqueue()
	rep = e.prune()
	if rep.Rows != 1 || len(e.intervals("/kb/state/a.json")) != 1 {
		t.Fatalf("later prune %+v", rep)
	}
	e.checkInvariants()
}

// Lease lost: another holder -> ErrRetentionLeaseLost and nothing changes;
// a takeover waits for the batch holding the lease row.
func TestRetentionLeaseLost(t *testing.T) {
	e := newRetEnv(t)
	e.rules(kv2)
	e.versions("/kb/state/a.json", 5, time.Hour)
	e.advance(2 * day)
	e.enqueue()
	// takeover attempted while a batch runs: it waits until the batch commits
	takeover := make(chan error, 1)
	var waited bool
	e.svc.retentionHook = func(string) {
		e.svc.retentionHook = nil
		go func() {
			_, err := e.pool.Exec(e.ctx, `INSERT INTO leases AS l (name, holder, until) VALUES ($1, 'h2', $2)
			  ON CONFLICT (name) DO UPDATE SET holder = EXCLUDED.holder, until = EXCLUDED.until, version = l.version + 1`,
				RetentionLeaseName, retT0.Add(365*day))
			takeover <- err
		}()
		select {
		case <-takeover:
		case <-time.After(300 * time.Millisecond):
			waited = true
		}
	}
	rep := e.prune()
	if !waited || rep.Rows != 3 {
		t.Fatalf("takeover did not wait (%v) or prune %+v", waited, rep)
	}
	must(t, <-takeover)
	// h1 lost the lease: every method refuses and changes nothing
	e.upsert("/kb/state/a.json", "again\n")
	e.advance(2 * day)
	before := e.count64(`SELECT count(*) FROM path_versions`)
	_, err := e.svc.EnqueueRetention(e.ctx, e.run(), 0)
	if !errors.Is(err, core.ErrRetentionLeaseLost) {
		t.Fatalf("enqueue: %v", err)
	}
	_, err = e.svc.PruneBatch(e.ctx, e.run(), "kb", 0)
	if !errors.Is(err, core.ErrRetentionLeaseLost) {
		t.Fatalf("prune: %v", err)
	}
	_, err = e.svc.ReclaimBlobs(e.ctx, e.run(), 0)
	if !errors.Is(err, core.ErrRetentionLeaseLost) {
		t.Fatalf("reclaim: %v", err)
	}
	_, err = e.svc.RetentionRepos(e.ctx, e.run())
	if !errors.Is(err, core.ErrRetentionLeaseLost) {
		t.Fatalf("repos: %v", err)
	}
	if after := e.count64(`SELECT count(*) FROM path_versions`); after != before {
		t.Fatalf("rows %d -> %d", before, after)
	}
	// h2 can go on
	r := e.run()
	r.Holder = "h2"
	_, err = e.svc.EnqueueRetention(e.ctx, r, 0)
	must(t, err)
	rr, err := e.svc.PruneBatch(e.ctx, r, "kb", 0)
	must(t, err)
	if rr.Rows != 1 {
		t.Fatalf("h2 prune %+v", rr)
	}
	var version int64
	must(t, e.pool.QueryRow(e.ctx, `SELECT version FROM leases WHERE name = $1`, RetentionLeaseName).Scan(&version))
	if version < 3 {
		t.Fatalf("lease version %d", version)
	}
}

// failStore fails Delete while fail is set.
type failStore struct {
	*memStore
	mu   sync.Mutex
	fail bool
}

func (f *failStore) Delete(ctx context.Context, key string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail {
		return errors.New("delete failed")
	}
	return f.memStore.Delete(ctx, key)
}

// ReclaimBlobs: after the grace period unreferenced content is deleted;
// content that got a new reference (another path on main, an open draft) is
// kept and its reclaim_after cleared; a failed delete leaves reclaimed_at
// NULL for the next round. Merged drafts' references do not count.
//
// The references are made before the prune marks the content: one a normal
// write makes after the mark is revived by R4 (#162) at write time and never
// reaches the job (see reclaimSetupRef).
func TestRetentionReclaim(t *testing.T) {
	e := newRetEnv(t)
	fs := &failStore{memStore: e.obj}
	e.svc.objects = fs
	e.rules("retention:\n  - paths: [\"state/**\"]\n    keep_versions: 1\n")
	e.versions("/kb/state/a.json", 5, time.Hour) // v0..v3 pruned
	content := func(i int) string { return fmt.Sprintf("/kb/state/a.json v%d\n", i) }
	key := func(i int) string { return blobKey(h(content(i)), blobLevel, 0) }
	// references the reclaim will find: v1 on another path, v2 in an open draft
	e.upsert("/kb/copy.txt", content(1))
	d := e.open(e.admin, "holds v2")
	e.write(e.admin, d.Draft.ID, 0, put("/kb/draft.txt", content(2)))
	e.advance(2 * day)
	e.enqueue()
	if rep := e.prune(); rep.Rows != 4 {
		t.Fatalf("prune %+v", rep)
	}
	for i := 0; i < 4; i++ {
		e.mustBeMarked(content(i))
	}
	// before the grace period: nothing due
	if rep, err := e.svc.ReclaimBlobs(e.ctx, e.run(), 0); err != nil || rep.Deleted+rep.Kept+rep.Failed != 0 {
		t.Fatalf("early reclaim %+v %v", rep, err)
	}
	e.advance(7*day + time.Minute)
	fs.mu.Lock()
	fs.fail = true
	fs.mu.Unlock()
	rep, err := e.svc.ReclaimBlobs(e.ctx, e.run(), 0)
	must(t, err)
	if rep.Failed != 2 || rep.Kept != 2 || rep.Deleted != 0 {
		t.Fatalf("failing reclaim %+v", rep)
	}
	for _, i := range []int{0, 3} {
		var ra, rd *time.Time
		hh := h(content(i))
		must(t, e.pool.QueryRow(e.ctx, `SELECT reclaim_after, reclaimed_at FROM blobs WHERE sha256 = $1`, hh[:]).Scan(&ra, &rd))
		if ra == nil || rd != nil {
			t.Fatalf("v%d after failed delete: reclaim_after %v reclaimed_at %v", i, ra, rd)
		}
	}
	fs.mu.Lock()
	fs.fail = false
	fs.mu.Unlock()
	rep, err = e.svc.ReclaimBlobs(e.ctx, e.run(), 0)
	must(t, err)
	if rep.Deleted != 2 || rep.Kept != 0 || rep.Failed != 0 || rep.Bytes != int64(len(content(0))+len(content(3))) {
		t.Fatalf("reclaim %+v", rep)
	}
	for i := 0; i < 5; i++ {
		ok, _ := e.obj.Exists(e.ctx, key(i))
		if want := i != 0 && i != 3; ok != want {
			t.Fatalf("object v%d exists=%v", i, ok)
		}
	}
	var n int64
	hh := h(content(1))
	must(t, e.pool.QueryRow(e.ctx, `SELECT count(*) FROM blobs WHERE sha256 = $1 AND reclaim_after IS NULL AND reclaimed_at IS NULL`, hh[:]).Scan(&n))
	if n != 1 {
		t.Fatal("kept blob still has reclaim_after")
	}
	st, err := e.svc.RetentionStatus(e.ctx, e.admin, "kb")
	must(t, err)
	if st.Reclaimed != 2 || st.ReclaimPending != 0 || st.PrunedRanges != 1 || st.PrunedChanges != 4 || !st.Enabled || st.ReclaimHeld {
		t.Fatalf("status %+v", st)
	}
	e.checkInvariants()
}

// Reclaim counts drafts abandoned within the 30-day restore window plus
// one day for clock skew between instances, not older ones.
func TestRetentionReclaimRestoreWindow(t *testing.T) {
	e := newRetEnv(t)
	e.rules("retention:\n  - paths: [\"state/**\"]\n    keep_versions: 1\n")
	e.versions("/kb/state/a.json", 2, time.Hour)
	d := e.open(e.admin, "abandoned")
	e.write(e.admin, d.Draft.ID, 0, put("/kb/draft.txt", "/kb/state/a.json v0\n"))
	_, err := e.svc.Abandon(e.ctx, e.admin, d.Draft.ID, nil)
	must(t, err)
	e.advance(2 * day)
	e.enqueue()
	e.prune()
	e.advance(8 * day)
	rep, err := e.svc.ReclaimBlobs(e.ctx, e.run(), 0)
	must(t, err)
	if rep.Kept != 1 || rep.Deleted != 0 {
		t.Fatalf("within window %+v", rep)
	}
	// The draft was closed 10 days ago. Mark it again and come back one
	// minute past the restore window: another instance's clock may still
	// let the draft be restored, so the content is kept.
	hh := h("/kb/state/a.json v0\n")
	remark := func() {
		_, err := e.pool.Exec(e.ctx, `UPDATE blobs SET reclaim_after = $2 WHERE sha256 = $1`, hh[:], e.clock.Now())
		must(t, err)
	}
	remark()
	e.advance(core.DraftRestoreWindow - 10*day + time.Minute)
	rep, err = e.svc.ReclaimBlobs(e.ctx, e.run(), 0)
	must(t, err)
	if rep.Kept != 1 || rep.Deleted != 0 {
		t.Fatalf("within the skew day %+v", rep)
	}
	// One minute before window + 1 day: still kept.
	remark()
	e.advance(day - 2*time.Minute)
	rep, err = e.svc.ReclaimBlobs(e.ctx, e.run(), 0)
	must(t, err)
	if rep.Kept != 1 || rep.Deleted != 0 {
		t.Fatalf("just inside window + 1 day %+v", rep)
	}
	// One minute past window + 1 day: deleted.
	remark()
	e.advance(2 * time.Minute)
	rep, err = e.svc.ReclaimBlobs(e.ctx, e.run(), 0)
	must(t, err)
	if rep.Deleted != 1 {
		t.Fatalf("after window + 1 day %+v", rep)
	}
}

// Hold: the repo is skipped by RetentionRepos and PruneBatch, the whole
// reclaim step is skipped; a hold waits for a batch in flight; release
// resumes.
func TestRetentionHold(t *testing.T) {
	e := newRetEnv(t)
	e.rules(kv2)
	e.versions("/kb/state/a.json", 5, time.Hour)
	e.advance(2 * day)
	e.enqueue()
	// hold called while a batch holds the repos row: returns after commit
	holdDone := make(chan error, 1)
	var blocked bool
	e.svc.retentionHook = func(string) {
		e.svc.retentionHook = nil
		go func() {
			_, err := e.svc.HoldRetention(e.ctx, e.admin, core.RetentionHoldRequest{Repo: "kb", Until: e.clock.Now().Add(3 * day), Reason: "fixing rule"})
			holdDone <- err
		}()
		select {
		case <-holdDone:
		case <-time.After(300 * time.Millisecond):
			blocked = true
		}
	}
	rep := e.prune()
	if !blocked || rep.Rows != 3 {
		t.Fatalf("hold did not wait (%v), prune %+v", blocked, rep)
	}
	must(t, <-holdDone)
	// more work for the repo, now on hold
	e.upsert("/kb/state/a.json", "more\n")
	e.advance(2 * day)
	e.enqueue()
	repos, err := e.svc.RetentionRepos(e.ctx, e.run())
	must(t, err)
	if len(repos) != 0 {
		t.Fatalf("held repo listed %v", repos)
	}
	before := e.count64(`SELECT count(*) FROM path_versions`)
	rep = e.prune()
	if !rep.Held || rep.Rows != 0 || e.count64(`SELECT count(*) FROM path_versions`) != before {
		t.Fatalf("held prune %+v", rep)
	}
	e.advance(6 * day) // past grace, hold ended at +3d from the hold... re-hold
	_, err = e.svc.HoldRetention(e.ctx, e.admin, core.RetentionHoldRequest{Repo: "kb", Until: e.clock.Now().Add(day)})
	must(t, err)
	rr, err := e.svc.ReclaimBlobs(e.ctx, e.run(), 0)
	must(t, err)
	if !rr.SkippedHeld || rr.Deleted != 0 {
		t.Fatalf("reclaim during hold %+v", rr)
	}
	st, err := e.svc.RetentionStatus(e.ctx, e.admin, "/kb/")
	must(t, err)
	if !st.ReclaimHeld || st.HoldUntil == nil || st.QueueDue != 1 || st.ReclaimPending != 3 {
		t.Fatalf("status %+v", st)
	}
	st, err = e.svc.ReleaseRetention(e.ctx, e.admin, core.RetentionReleaseRequest{Repo: "kb"})
	must(t, err)
	if st.HoldUntil != nil || st.ReclaimHeld {
		t.Fatalf("released status %+v", st)
	}
	if rep = e.prune(); rep.Held || rep.Rows != 1 {
		t.Fatalf("after release %+v", rep)
	}
	rr, err = e.svc.ReclaimBlobs(e.ctx, e.run(), 0)
	must(t, err)
	if rr.SkippedHeld || rr.Deleted != 3 {
		t.Fatalf("reclaim after release %+v", rr)
	}
	// release with no hold: ok, audit held=false
	_, err = e.svc.ReleaseRetention(e.ctx, e.admin, core.RetentionReleaseRequest{Repo: "kb"})
	must(t, err)
	if n := e.count64(`SELECT count(*) FROM audit_log WHERE action = 'retention.release' AND detail->>'held' = 'false'`); n != 1 {
		t.Fatalf("release audit %d", n)
	}
	if n := e.count64(`SELECT count(*) FROM audit_log WHERE action = 'retention.hold'`); n != 2 {
		t.Fatalf("hold audit %d", n)
	}
	e.checkInvariants()
}

// HoldRetention: 400 for until <= now, OP_FORBIDDEN without admin,
// PATH_FORBIDDEN for a key that does not cover the repo, NOT_FOUND for an
// unknown repo, the idempotent result stored in the same transaction.
func TestRetentionHoldErrorsAndIdem(t *testing.T) {
	e := newRetEnv(t)
	now := e.clock.Now()
	_, err := e.svc.HoldRetention(e.ctx, e.admin, core.RetentionHoldRequest{Repo: "kb", Until: now})
	wantCode(t, err, apierr.InvalidArgument)
	_, err = e.svc.HoldRetention(e.ctx, e.admin, core.RetentionHoldRequest{Repo: "kb", Until: now.Add(time.Hour), Reason: strings.Repeat("x", 501)})
	wantCode(t, err, apierr.InvalidArgument)
	noAdmin := e.agent("/")
	_, err = e.svc.HoldRetention(e.ctx, noAdmin, core.RetentionHoldRequest{Repo: "kb", Until: now.Add(time.Hour)})
	wantCode(t, err, apierr.OpForbidden)
	_, err = e.svc.RetentionStatus(e.ctx, noAdmin, "kb")
	wantCode(t, err, apierr.OpForbidden)
	partial, _ := e.key(core.IssueKeyRequest{Paths: []string{"/kb/docs/"}, Ops: []core.Op{core.OpRead, core.OpAdmin}})
	_, err = e.svc.HoldRetention(e.ctx, partial, core.RetentionHoldRequest{Repo: "kb", Until: now.Add(time.Hour)})
	ce := wantCode(t, err, apierr.PathForbidden)
	if ce.Details.(*core.PathForbiddenDetails).Path != "/kb/" {
		t.Fatalf("details %+v", ce.Details)
	}
	_, err = e.svc.ReleaseRetention(e.ctx, partial, core.RetentionReleaseRequest{Repo: "kb"})
	wantCode(t, err, apierr.PathForbidden)
	_, err = e.svc.RetentionStatus(e.ctx, partial, "kb")
	wantCode(t, err, apierr.PathForbidden)
	_, err = e.svc.HoldRetention(e.ctx, e.admin, core.RetentionHoldRequest{Repo: "nope", Until: now.Add(time.Hour)})
	wantCode(t, err, apierr.NotFound)
	if n := e.count64(`SELECT count(*) FROM audit_log WHERE action IN ('retention.hold', 'retention.release') AND result = 2`); n != 3 {
		t.Fatalf("denied audit rows %d", n)
	}
	if n := e.count64(`SELECT count(*) FROM repos WHERE retention_hold_until IS NOT NULL`); n != 0 {
		t.Fatal("refused hold changed the repo")
	}
	scope := sha256.Sum256([]byte("hold-1"))
	_, err = e.pool.Exec(e.ctx, `INSERT INTO idempotency_keys (scope_hash, principal, method, route, idem_key, request_sha256, state, locked_until, created_at)
	  VALUES ($1, 'user:root', 'POST', '/admin/retention:hold', 'hold-1', $2, 1, now() + interval '1 minute', now())`, scope[:], scope[:])
	must(t, err)
	idem := &core.Idempotency{Key: "hold-1", ScopeHash: scope[:], Encode: func(result any, err error) (int, []byte, error) {
		if err != nil {
			return 400, []byte(`{}`), nil
		}
		st := result.(core.RetentionStatus)
		return 200, []byte(fmt.Sprintf(`{"until":%q}`, st.HoldUntil.Format(time.RFC3339))), nil
	}}
	until := now.Add(48 * time.Hour)
	st, err := e.svc.HoldRetention(e.ctx, e.admin, core.RetentionHoldRequest{Repo: "kb", Until: until, Reason: "rollback window", Idem: idem})
	must(t, err)
	if st.HoldUntil == nil || !st.HoldUntil.Equal(until) || st.HoldReason != "rollback window" || !st.ReclaimHeld || st.Repo != "/kb/" {
		t.Fatalf("status %+v", st)
	}
	var state int16
	var body []byte
	must(t, e.pool.QueryRow(e.ctx, `SELECT state, response FROM idempotency_keys WHERE scope_hash = $1`, scope[:]).Scan(&state, &body))
	if state != 2 || string(body) != fmt.Sprintf(`{"until":%q}`, until.Format(time.RFC3339)) {
		t.Fatalf("idem %d %s", state, body)
	}
	// the same key again (finished): refused, nothing written twice
	_, err = e.svc.HoldRetention(e.ctx, e.admin, core.RetentionHoldRequest{Repo: "kb", Until: until.Add(time.Hour), Idem: idem})
	wantCode(t, err, apierr.IdemInProgress)
	if n := e.count64(`SELECT count(*) FROM audit_log WHERE action = 'retention.hold' AND result = 1`); n != 1 {
		t.Fatalf("hold audit %d", n)
	}
	var stored time.Time
	must(t, e.pool.QueryRow(e.ctx, `SELECT retention_hold_until FROM repos WHERE name = 'kb'`).Scan(&stored))
	if !stored.Equal(until) {
		t.Fatalf("hold until %v", stored)
	}
	// a passed hold no longer shows
	e.advance(49 * time.Hour)
	st, err = e.svc.RetentionStatus(e.ctx, e.admin, "kb")
	must(t, err)
	if st.HoldUntil != nil || st.ReclaimHeld {
		t.Fatalf("expired hold %+v", st)
	}
}

// More than EventFilesLimit pruned paths: files truncated to 200, sorted;
// the counts keep the whole batch. outbox.paths is cut to the same 200
// paths as files (R5, conservative): delivery decides visibility on exactly
// the paths the event names, so a key that can read only /kb/s/200, past
// the cut, does not get this event at all (it would have seen only counts).
func TestRetentionEventTruncated(t *testing.T) {
	e := newRetEnv(t)
	e.rules("retention:\n  - paths: [\"s/**\"]\n    keep_versions: 1\n")
	const n = core.EventFilesLimit + 1
	for v := 0; v < 2; v++ {
		ch := make([]core.Change, 0, n)
		for i := 0; i < n; i++ {
			p := fmt.Sprintf("/kb/s/%03d", i)
			if v == 0 {
				ch = append(ch, put(p, "a"))
			} else {
				ch = append(ch, modify(p, h("a"), "b"))
			}
		}
		e.commit(e.admin, ch...)
	}
	e.advance(2 * day)
	e.enqueue()
	rep := e.prune()
	if rep.Rows != n || rep.Paths != n {
		t.Fatalf("prune %+v", rep)
	}
	var payload string
	var paths []string
	must(t, e.pool.QueryRow(e.ctx, `SELECT payload::text, paths FROM outbox WHERE type = 'retention.pruned'`).Scan(&payload, &paths))
	var pl retentionPrunedPayload
	must(t, json.Unmarshal([]byte(payload), &pl))
	if !pl.FilesTruncated || len(pl.Files) != core.EventFilesLimit || pl.PathCount != n || pl.VersionCount != n || !slices.Equal(paths, pl.Files) ||
		!sort.StringsAreSorted(pl.Files) || pl.Files[0] != "/kb/s/000" || slices.Contains(paths, "/kb/s/200") {
		t.Fatalf("payload truncated=%v files=%d count=%d paths=%d", pl.FilesTruncated, len(pl.Files), pl.PathCount, len(paths))
	}
	e.checkInvariants()
}

// count64 is env.count as an int64, as the retention tests compare counts
// with int64 values.
func (e *env) count64(sql string, args ...any) int64 {
	e.t.Helper()
	return int64(e.count(sql, args...))
}
