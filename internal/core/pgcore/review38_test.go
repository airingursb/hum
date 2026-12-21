package pgcore

import (
	"context"
	"crypto/sha256"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

// Findings from the review of #38.

// A draft.conflict event goes to every key covering the path, so it carries
// the hunks' line ranges but not the unmerged text (review of #66).
func TestConflictEventHasNoHunkText(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	a, b := e.agent("/kb/"), e.agent("/kb/")
	e.commit(a, put("/kb/x.md", "base\n"))
	da, db := e.open(a, "A"), e.open(b, "B")
	wa := e.write(a, da.Draft.ID, 0, modify("/kb/x.md", h("base\n"), "secret a\n"))
	wb := e.write(b, db.Draft.ID, 0, modify("/kb/x.md", h("base\n"), "secret b\n"))
	_, err := e.svc.Merge(e.ctx, a, core.MergeRequest{DraftID: da.Draft.ID, Rev: wa.Rev})
	must(t, err)
	_, err = e.svc.Merge(e.ctx, b, core.MergeRequest{DraftID: db.Draft.ID, Rev: wb.Rev})
	wantCode(t, err, apierr.MergeConflict)
	var payload string
	must(t, e.pool.QueryRow(e.ctx, `SELECT payload::text FROM outbox WHERE type = 'draft.conflict'`).Scan(&payload))
	if strings.Contains(payload, "secret") || strings.Contains(payload, "base\\n") {
		t.Fatalf("conflict event carries file text: %s", payload)
	}
	if !strings.Contains(payload, `"draft_lines"`) || !strings.Contains(payload, wHash(h("secret b\n"))) {
		t.Fatalf("conflict event lost the line ranges or hashes: %s", payload)
	}
	// The owner still gets the text from the conflicts read.
	got, err := e.svc.Conflicts(e.ctx, b, db.Draft.ID)
	must(t, err)
	if got.Conflicts[0].Hunks[0].Draft != "secret b\n" {
		t.Fatalf("stored conflict lost its text: %+v", got.Conflicts[0].Hunks[0])
	}
}

// A narrower key of the same person must not see or act on that person's
// drafts outside its paths; a session key only owns its own session's drafts.
func TestDraftOwnerNeedsPathsAndSession(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	wide := e.agent("/kb/")
	narrow := e.agent("/kb/docs/") // same principal (user:root), fewer paths
	d := e.open(wide, "secret", "/kb/secret/")
	e.write(wide, d.Draft.ID, 0, put("/kb/secret/plan.md", "plan\n"))

	_, err := e.svc.GetDraft(e.ctx, narrow, d.Draft.ID)
	wantCode(t, err, apierr.NotFound)
	page, err := e.svc.ListDrafts(e.ctx, narrow, core.ListDraftsRequest{})
	must(t, err)
	for _, x := range page.Drafts {
		if x.ID == d.Draft.ID {
			t.Fatal("narrow key lists the draft outside its paths")
		}
	}
	_, err = e.svc.Abandon(e.ctx, narrow, d.Draft.ID, nil)
	wantCode(t, err, apierr.NotFound)
	_, err = e.svc.WriteChanges(e.ctx, narrow, core.WriteChangesRequest{DraftID: d.Draft.ID, ExpectedRev: 1, Changes: []core.Change{put("/kb/docs/x.md", "x")}})
	wantCode(t, err, apierr.OpForbidden)
	_, err = e.svc.Merge(e.ctx, narrow, core.MergeRequest{DraftID: d.Draft.ID, Rev: 1})
	if err == nil {
		t.Fatal("narrow key merged a draft outside its paths")
	}
	// the wide key still owns its draft, and also the narrow key's
	own := e.open(narrow, "docs", "/kb/docs/")
	e.draft(narrow, own.Draft.ID)
	e.draft(wide, own.Draft.ID)

	sess := func(name string) core.Caller {
		c, _ := e.key(core.IssueKeyRequest{Kind: core.KeySession, AgentSession: name, ExpiresIn: time.Hour,
			Paths: []string{"/kb/"}, Ops: []core.Op{core.OpRead, core.OpWrite, core.OpMerge}})
		return c
	}
	s1, s2 := sess("s1"), sess("s2")
	sd := e.open(s1, "s1 work", "/kb/docs/")
	_, err = e.svc.WriteChanges(e.ctx, s2, core.WriteChangesRequest{DraftID: sd.Draft.ID, ExpectedRev: 0, Changes: []core.Change{put("/kb/docs/s.md", "s")}})
	wantCode(t, err, apierr.OpForbidden)
	if _, err = e.svc.Abandon(e.ctx, s2, sd.Draft.ID, nil); err == nil {
		t.Fatal("another session abandoned the draft")
	}
	e.write(s1, sd.Draft.ID, 0, put("/kb/docs/s.md", "s"))
}

// 7.9: hints only cover paths the caller can read, whatever it asks for.
func TestActiveChangesStayInScope(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	wide := e.agent("/kb/")
	other, _ := e.key(core.IssueKeyRequest{Principal: "user:other", Paths: []string{"/kb/"}, Ops: []core.Op{core.OpRead, core.OpWrite, core.OpMerge}})
	narrow := e.agent("/kb/docs/")
	secret := e.open(other, "secret", "/kb/secret/")
	e.write(other, secret.Draft.ID, 0, put("/kb/secret/plan.md", "plan\n"))
	whole := e.open(other, "everything", "/kb/")
	_ = wide

	for _, ask := range [][]string{{"/"}, {"/kb/"}, {"/kb/secret/"}, {"/kb/secret/plan.md"}} {
		got, err := e.svc.ActiveChanges(e.ctx, narrow, ask, "")
		must(t, err)
		for _, a := range got {
			if a.DraftID == secret.Draft.ID {
				t.Fatalf("ask %v: narrow key sees %+v", ask, a)
			}
		}
	}
	// a draft declaring all of /kb/ does overlap /kb/docs/: that one is shown
	got, err := e.svc.ActiveChanges(e.ctx, narrow, []string{"/kb/docs/"}, "")
	must(t, err)
	seen := false
	for _, a := range got {
		seen = seen || a.DraftID == whole.Draft.ID
	}
	if !seen {
		t.Fatalf("draft declaring /kb/ should be a hint for /kb/docs/: %+v", got)
	}
}

// Revocation walks the chain at most 64 deep, so issuing stops well before.
func TestKeyChainDepthCapped(t *testing.T) {
	e := newEnv(t)
	chain := []core.Caller{e.admin}
	var secrets []string
	for len(chain) < MaxKeyChain {
		c, k := e.keyFrom(chain[len(chain)-1], core.IssueKeyRequest{Paths: []string{"/"}, Ops: []core.Op{core.OpRead, core.OpWrite, core.OpMerge, core.OpIssue}})
		chain = append(chain, c)
		secrets = append(secrets, k.Secret)
	}
	_, err := e.svc.IssueKey(e.ctx, chain[len(chain)-1], core.IssueKeyRequest{Kind: core.KeyService, Name: "too deep", Paths: []string{"/"}, Ops: []core.Op{core.OpRead}})
	wantCode(t, err, apierr.InvalidArgument)
	// the deepest key dies with its root's child
	_, err = e.svc.RevokeKey(e.ctx, e.admin, chain[1].KeyID, "test", nil)
	must(t, err)
	_, err = e.svc.Authenticate(e.ctx, secrets[len(secrets)-1])
	wantCode(t, err, apierr.KeyExpired)
}

// A request that outlived its lease and its retry share one placeholder:
// only one of them may commit.
func TestIdempotentWriteCommitsOnce(t *testing.T) {
	e := newEnv(t)
	scope := sha256.Sum256([]byte("user:root\nPOST\n/keys\nk-1"))
	_, err := e.pool.Exec(e.ctx, `INSERT INTO idempotency_keys (scope_hash, principal, method, route, idem_key, request_sha256, state, locked_until, created_at)
	  VALUES ($1, 'user:root', 'POST', '/keys', 'k-1', $2, 1, now() + interval '1 minute', now())`, scope[:], scope[:])
	must(t, err)
	idem := &core.Idempotency{Key: "k-1", ScopeHash: scope[:], Encode: func(result any, err error) (int, []byte, error) {
		if err != nil {
			return 400, []byte(`{}`), nil
		}
		return 201, []byte(`{}`), nil
	}}
	req := core.IssueKeyRequest{Kind: core.KeyService, Name: "once", Paths: []string{"/"}, Ops: []core.Op{core.OpRead}, Idem: idem}
	_, err = e.svc.IssueKey(e.ctx, e.admin, req)
	must(t, err)
	_, err = e.svc.IssueKey(e.ctx, e.admin, req)
	wantCode(t, err, apierr.IdemInProgress)
	var n int
	must(t, e.pool.QueryRow(e.ctx, `SELECT count(*) FROM access_keys WHERE name = 'once'`).Scan(&n))
	if n != 1 {
		t.Fatalf("%d keys issued", n)
	}
}

// The check reads one snapshot: writes landing meanwhile are not tampering.
func TestVerifyAuditUnderWrites(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	a := e.agent("/kb/")
	const (
		wantChecks = 40               // checks to aim for; a slow machine may stop short
		minChecks  = 5                // checks that must run: the check was repeated
		minOverlap = 3                // merges that must land while a check runs
		limit      = 20 * time.Second // give up instead of hanging
	)
	ctx, cancel := context.WithCancel(e.ctx)
	var wg sync.WaitGroup
	// Stop the writers before newEnv's cleanup closes the pool, also when
	// the test fails half way.
	stop := sync.OnceFunc(func() { cancel(); wg.Wait() })
	defer stop()
	var writes atomic.Int64
	merged := make(chan struct{}) // closed once the first merge lands
	var first sync.Once
	for w := 0; w < 3; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; ctx.Err() == nil; i++ {
				d, err := e.svc.OpenDraft(ctx, a, core.OpenDraftRequest{Title: "w"})
				if err != nil {
					continue
				}
				r, err := e.svc.WriteChanges(ctx, a, core.WriteChangesRequest{DraftID: d.Draft.ID, Changes: []core.Change{put(fmt.Sprintf("/kb/w%d/%d.md", w, i), "x")}})
				if err != nil {
					continue
				}
				if _, err := e.svc.Merge(ctx, a, core.MergeRequest{DraftID: d.Draft.ID, Rev: r.Rev}); err == nil {
					writes.Add(1)
					first.Do(func() { close(merged) })
				}
			}
		}(w)
	}
	deadline := time.Now().Add(limit)
	select {
	case <-merged:
	case <-time.After(time.Until(deadline)):
		t.Fatal("writers made no progress")
	}
	head := func() int64 {
		var id int64
		must(t, e.pool.QueryRow(e.ctx, `SELECT id FROM audit_chain_head`).Scan(&id))
		return id
	}
	// Check until enough merges have landed while a check was running: a
	// busy machine may need more rounds than an idle one. grew counts checks
	// after which the chain head had moved past the rows the check read:
	// audited writes committed while its snapshot was open. A check gets
	// slower as the chain grows, so wantChecks is only a target: running
	// out of time short of it is logged, not failed.
	start := time.Now()
	checks, overlap, grew, bad := 0, int64(0), 0, 0
	for checks < wantChecks || overlap < minOverlap || grew == 0 {
		if time.Now().After(deadline) {
			break
		}
		before, headBefore := writes.Load(), head()
		rep, err := e.svc.VerifyAudit(e.ctx, e.admin, core.VerifyOptions{})
		must(t, err)
		overlap += writes.Load() - before
		if headAfter := head(); headAfter > headBefore && headAfter > rep.AuditChecked {
			grew++
		}
		if !rep.OK {
			bad++
			t.Logf("verify %d: %+v", checks, rep.FirstFailure)
		}
		checks++
	}
	took := time.Since(start)
	stop()
	if checks < wantChecks {
		t.Logf("ran %d of %d checks in %v", checks, wantChecks, took)
	}
	if checks < minChecks || overlap < minOverlap || grew == 0 {
		t.Fatalf("not enough concurrency in %v: %d checks (want %d), %d merges during checks (want %d), %d checks outrun by the chain head (want 1)",
			took, checks, minChecks, overlap, minOverlap, grew)
	}
	if bad > 0 {
		t.Fatalf("%d of %d checks reported tampering", bad, checks)
	}
}

// Opening a draft on another one locks the one below: it can't close
// in between and leave the new draft stacked on a closed draft.
func TestStackLocksDraftBelow(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	a := e.agent("/kb/")
	below := e.open(a, "below", "/kb/")
	tx, err := e.pool.Begin(e.ctx)
	must(t, err)
	defer func() { _ = tx.Rollback(context.Background()) }()
	_, err = tx.Exec(e.ctx, `SELECT 1 FROM drafts WHERE draft_id = $1 FOR UPDATE`, below.Draft.ID)
	must(t, err)
	done := make(chan error, 1)
	go func() {
		_, err := e.svc.OpenDraft(e.ctx, a, core.OpenDraftRequest{Title: "on top", StackedOn: below.Draft.ID})
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatalf("stacking did not wait for the draft below: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	_, err = tx.Exec(e.ctx, `UPDATE drafts SET state = $2, closed_at = now() WHERE draft_id = $1`, below.Draft.ID, int16(core.DraftAbandoned))
	must(t, err)
	must(t, tx.Commit(e.ctx))
	wantCode(t, <-done, apierr.DraftClosed)
}

// The final sync of 12.8 step 3: new commits imported after the snapshot
// reach main while main hasn't moved; after hum writes, they can't.
func TestSnapshotToMainFinalSync(t *testing.T) {
	e := newEnv(t)
	e.importChain()
	first, err := e.svc.SnapshotToMain(e.ctx, e.admin, "kb", fakeSHA("c3"), core.ImportSource{})
	must(t, err)
	again, err := e.svc.SnapshotToMain(e.ctx, e.admin, "kb", fakeSHA("c3"), core.ImportSource{})
	must(t, err)
	if again.Seq != first.Seq {
		t.Fatalf("same head should return the same snapshot: %+v %+v", first, again)
	}
	_, err = e.svc.AppendImported(e.ctx, e.admin, e.imported("c4", []string{"c3"}, addFile("/kb/new.md", e.blob("new\n"), core.ModeFile)))
	must(t, err)
	second, err := e.svc.SnapshotToMain(e.ctx, e.admin, "kb", fakeSHA("c4"), core.ImportSource{})
	must(t, err)
	if second.Seq != first.Seq+1 {
		t.Fatalf("final sync snapshot %+v after %+v", second, first)
	}
	a := e.agent("/kb/")
	if got := e.content(a, "main", "/kb/new.md"); got != "new\n" {
		t.Fatalf("new.md on main: %q", got)
	}
	repos, err := e.svc.ListRepos(e.ctx, e.admin)
	must(t, err)
	if r := repos[0]; r.CutoverSeq != second.Seq || r.LastExportedSHA == nil || *r.LastExportedSHA != fakeSHA("c4") {
		t.Fatalf("repo %+v", r)
	}
	// hum has written since: a later snapshot would overwrite that
	e.commit(a, put("/kb/hum.md", "written in hum\n"))
	_, err = e.svc.AppendImported(e.ctx, e.admin, e.imported("c5", []string{"c4"}, addFile("/kb/late.md", e.blob("late\n"), core.ModeFile)))
	must(t, err)
	_, err = e.svc.SnapshotToMain(e.ctx, e.admin, "kb", fakeSHA("c5"), core.ImportSource{})
	wantCode(t, err, apierr.AlreadyExists)
}

// ExpireDrafts skips drafts another transaction holds instead of waiting.
func TestExpireDraftsSkipsLocked(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	a := e.agent("/kb/")
	held := e.open(a, "held", "/kb/a/")
	free := e.open(a, "free", "/kb/b/")
	_, err := e.pool.Exec(e.ctx, `UPDATE drafts SET expires_at = now() - interval '1 hour'`)
	must(t, err)
	tx, err := e.pool.Begin(e.ctx)
	must(t, err)
	defer func() { _ = tx.Rollback(context.Background()) }()
	_, err = tx.Exec(e.ctx, `SELECT 1 FROM drafts WHERE draft_id = $1 FOR UPDATE`, held.Draft.ID)
	must(t, err)
	ctx, cancel := context.WithTimeout(e.ctx, 5*time.Second)
	defer cancel()
	n, err := e.svc.ExpireDrafts(ctx, time.Now())
	must(t, err)
	if n != 1 {
		t.Fatalf("expired %d", n)
	}
	if st := e.draft(a, free.Draft.ID).State; st != core.DraftExpired {
		t.Fatalf("free draft %v", st)
	}
	must(t, tx.Commit(e.ctx))
	if st := e.draft(a, held.Draft.ID).State; st != core.DraftOpen {
		t.Fatalf("held draft %v", st)
	}
}

// Merge rules match with merge's patterns (merge.StrategyFor), the same
// semantics as retention rules (D42): a trailing ** needs a segment, ? and
// [ are literal, and ** does not blow up.
func TestMergeRulePatterns(t *testing.T) {
	repos := []repoRow{{id: 1, name: "kb", prefix: "/kb/"}}
	rules := map[int16][]ruleRow{1: {
		{MergeRule: core.MergeRule{Pattern: "logs/**", Strategy: core.StrategyAppend}},
		{MergeRule: core.MergeRule{Pattern: "a/**/c", Strategy: core.StrategyNone}},
		{MergeRule: core.MergeRule{Pattern: "**/*.md", Strategy: core.StrategyNone}},
		{MergeRule: core.MergeRule{Pattern: "q?.txt", Strategy: core.StrategyAppend}},
	}}
	cases := []struct {
		p    string
		want core.Strategy
	}{
		{"/kb/logs/x.log", core.StrategyAppend},
		{"/kb/logs", core.StrategyText}, // a file named logs
		{"/kb/a/c", core.StrategyNone},
		{"/kb/a/x/y/c", core.StrategyNone},
		{"/kb/a/x/y/d", core.StrategyText},
		{"/kb/x/y.md", core.StrategyNone},
		{"/kb/q?.txt", core.StrategyAppend},
		{"/kb/q1.txt", core.StrategyText},
		{"/other/logs/x.log", core.StrategyText},
	}
	for _, c := range cases {
		if got := pathStrategy(repos, rules, c.p); got != c.want {
			t.Errorf("pathStrategy(%q) = %v, want %v", c.p, got, c.want)
		}
	}
	deep := map[int16][]ruleRow{1: {{MergeRule: core.MergeRule{Pattern: strings.Repeat("**/", 8) + "nomatch", Strategy: core.StrategyNone}}}}
	start := time.Now()
	if got := pathStrategy(repos, deep, "/kb/"+strings.Repeat("d/", 24)+"file"); got != core.StrategyText {
		t.Fatalf("matched: %v", got)
	}
	if d := time.Since(start); d > 100*time.Millisecond {
		t.Fatalf("took %v", d)
	}
}

// Abandon and restore check ownership on their own transaction: a path-scoped
// key must not need a second connection (Codex review on #64).
func TestAbandonRestoreOnOneConnection(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	cfg := e.pool.Config()
	cfg.MaxConns = 1
	one, err := pgxpool.NewWithConfig(e.ctx, cfg)
	must(t, err)
	defer one.Close()
	svc, err := New(Config{Pool: one, Objects: e.obj, Merger: &testMerger{}, Notifier: e.note})
	must(t, err)
	a := e.agent("/kb/docs/")
	d := e.open(a, "one conn", "/kb/docs/")
	ctx, cancel := context.WithTimeout(e.ctx, 5*time.Second)
	defer cancel()
	_, err = svc.Abandon(ctx, a, d.Draft.ID, nil)
	must(t, err)
	_, err = svc.Restore(ctx, a, d.Draft.ID, nil)
	must(t, err)
}
