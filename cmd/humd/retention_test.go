package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
	"github.com/airingursb/hum/internal/core/pgcore"
	"github.com/airingursb/hum/internal/merge"
	"github.com/airingursb/hum/internal/store"
)

// ---------- configuration ----------

func TestLoadConfigRetentionDefaultOff(t *testing.T) {
	c, err := LoadConfig(env(map[string]string{"HUM_PG_DSN": "x", "HUM_FS_DIR": "/tmp/o"}))
	if err != nil {
		t.Fatal(err)
	}
	// MaxHold's default is pgcore's, not a copy kept in humd.
	if c.Retention != (RetentionEnv{MaxHold: pgcore.RetentionMaxHold}) || pgcore.RetentionMaxHold != 30*24*time.Hour {
		t.Fatalf("retention defaults: %+v (pgcore.RetentionMaxHold %v)", c.Retention, pgcore.RetentionMaxHold)
	}
}

// Every HUM_RETENTION_* value reaches pgcore.RetentionConfig, MaxHold
// included; unset, MaxHold is pgcore's default and the rest stay zero for
// pgcore to fill in.
func TestRetentionConfigForPgcore(t *testing.T) {
	c, err := LoadConfig(env(map[string]string{"HUM_PG_DSN": "x", "HUM_FS_DIR": "/tmp/o",
		"HUM_RETENTION": "on", "HUM_RETENTION_MIN_AGE": "1h30m", "HUM_RETENTION_GRACE": "72h",
		"HUM_RETENTION_SWEEP_PATHS": "250", "HUM_RETENTION_MAX_HOLD": "2h"}))
	if err != nil {
		t.Fatal(err)
	}
	want := pgcore.RetentionConfig{Enabled: true, MinAge: 90 * time.Minute, Grace: 72 * time.Hour, SweepPaths: 250, MaxHold: 2 * time.Hour}
	if got := retentionConfig(c.Retention); got == nil || *got != want {
		t.Fatalf("pgcore config %+v, want %+v", got, want)
	}
	c, err = LoadConfig(env(map[string]string{"HUM_PG_DSN": "x", "HUM_FS_DIR": "/tmp/o"}))
	if err != nil {
		t.Fatal(err)
	}
	if got := retentionConfig(c.Retention); *got != (pgcore.RetentionConfig{MaxHold: pgcore.RetentionMaxHold}) {
		t.Fatalf("pgcore config unset %+v", got)
	}
}

func TestLoadConfigRetentionValues(t *testing.T) {
	base := map[string]string{"HUM_PG_DSN": "x", "HUM_FS_DIR": "/tmp/o",
		"HUM_RETENTION": "on", "HUM_RETENTION_MIN_AGE": "1h30m", "HUM_RETENTION_GRACE": "168h", "HUM_RETENTION_SWEEP_PATHS": "250",
		"HUM_RETENTION_MAX_HOLD": "48h"}
	c, err := LoadConfig(env(base))
	if err != nil {
		t.Fatal(err)
	}
	want := RetentionEnv{Enabled: true, MinAge: 90 * time.Minute, Grace: 7 * 24 * time.Hour, SweepPaths: 250, MaxHold: 48 * time.Hour}
	if c.Retention != want {
		t.Fatalf("retention %+v, want %+v", c.Retention, want)
	}
	base["HUM_RETENTION"] = "off"
	if c, err := LoadConfig(env(base)); err != nil || c.Retention.Enabled {
		t.Fatalf("off: %+v %v", c.Retention, err)
	}
}

func TestLoadConfigRetentionInvalid(t *testing.T) {
	for _, tc := range []struct{ name, value string }{
		{"HUM_RETENTION", "yes"},
		{"HUM_RETENTION", "ON"},
		{"HUM_RETENTION", "true"},
		{"HUM_RETENTION_MIN_AGE", "soon"},
		{"HUM_RETENTION_MIN_AGE", "7d"},
		{"HUM_RETENTION_MIN_AGE", "0"},
		{"HUM_RETENTION_MIN_AGE", "-1h"},
		{"HUM_RETENTION_GRACE", "week"},
		{"HUM_RETENTION_GRACE", "0s"},
		{"HUM_RETENTION_GRACE", "-5m"},
		{"HUM_RETENTION_GRACE", "1ns"},
		{"HUM_RETENTION_GRACE", "59s"},
		{"HUM_RETENTION_SWEEP_PATHS", "0"},
		{"HUM_RETENTION_SWEEP_PATHS", "-3"},
		{"HUM_RETENTION_SWEEP_PATHS", "many"},
		{"HUM_RETENTION_SWEEP_PATHS", "1.5"},
		{"HUM_RETENTION_MAX_HOLD", "30d"},
		{"HUM_RETENTION_MAX_HOLD", "forever"},
		{"HUM_RETENTION_MAX_HOLD", "0"},
		{"HUM_RETENTION_MAX_HOLD", "-24h"},
	} {
		_, err := LoadConfig(env(map[string]string{"HUM_PG_DSN": "x", "HUM_FS_DIR": "/tmp/o", tc.name: tc.value}))
		if err == nil || !strings.Contains(err.Error(), tc.name) {
			t.Errorf("%s=%q: want an error naming it, got %v", tc.name, tc.value, err)
		}
	}
	// Every problem at once, like the other settings.
	_, err := LoadConfig(env(map[string]string{"HUM_PG_DSN": "x", "HUM_FS_DIR": "/tmp/o",
		"HUM_RETENTION": "maybe", "HUM_RETENTION_MIN_AGE": "x", "HUM_RETENTION_GRACE": "y", "HUM_RETENTION_SWEEP_PATHS": "z",
		"HUM_RETENTION_MAX_HOLD": "w"}))
	for _, name := range []string{"HUM_RETENTION:", "HUM_RETENTION_MIN_AGE", "HUM_RETENTION_GRACE", "HUM_RETENTION_SWEEP_PATHS", "HUM_RETENTION_MAX_HOLD"} {
		if err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("error does not mention %s: %v", name, err)
		}
	}
}

func TestAddRetentionOnlyWhenEnabled(t *testing.T) {
	f := &features{}
	var logs bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logs, nil))
	f.addRetention(Config{}, nil, &fakeJobs{}, log)
	if f.retention != nil || strings.Contains(f.String(), "retention=true") {
		t.Fatalf("off built a loop: %s", f.String())
	}
	if logs.Len() != 0 {
		t.Fatalf("off logged: %s", logs.String())
	}
	f.addRetention(Config{Retention: RetentionEnv{Enabled: true}}, nil, &fakeJobs{}, log)
	if f.retention == nil || !strings.Contains(f.String(), "retention=true") {
		t.Fatalf("on built no loop: %s", f.String())
	}
	// On, a warning that R3 and R4 must be merged first.
	if s := logs.String(); !strings.Contains(s, "level=WARN") || !strings.Contains(s, "R3") || !strings.Contains(s, "R4") {
		t.Fatalf("no R3/R4 warning when on: %s", s)
	}
	if !strings.HasPrefix(f.retention.holder, "humd:") || f.retention.tick != core.RetentionTick || f.retention.ttl != core.RetentionLeaseTTL {
		t.Fatalf("loop defaults: %+v", f.retention)
	}
}

// ---------- loop control flow, with fakes ----------

func quietLog() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// fakeLeases is one leases row shared by several fake instances.
type fakeLeases struct {
	mu       sync.Mutex
	holder   string
	acquires int
	releases []string
	fail     error
}

func (f *fakeLeases) Acquire(_ context.Context, name, holder string, _ time.Duration) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.acquires++
	if name != pgcore.RetentionLeaseName {
		return false, fmt.Errorf("lease %q", name)
	}
	if f.fail != nil {
		return false, f.fail
	}
	if f.holder == "" || f.holder == holder {
		f.holder = holder
		return true, nil
	}
	return false, nil
}

func (f *fakeLeases) Release(_ context.Context, name, holder string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.releases = append(f.releases, holder)
	if f.holder == holder {
		f.holder = ""
	}
	return nil
}

// fakeJobs scripts RetentionJobs and records the calls.
type fakeJobs struct {
	mu      sync.Mutex
	calls   []string
	repos   []string
	prune   map[string][]core.PruneReport // per repo, one per call; past the end: Drained
	reclaim []core.ReclaimReport          // one per call; past the end: empty
	errs    map[string]error              // by call name ("enqueue", "repos", "prune:a", "reclaim")
	onCall  func(name string)
}

func (f *fakeJobs) record(name string) error {
	f.mu.Lock()
	f.calls = append(f.calls, name)
	hook := f.onCall
	err := f.errs[name]
	f.mu.Unlock()
	if hook != nil {
		hook(name)
	}
	return err
}

func (f *fakeJobs) EnqueueRetention(context.Context, core.RetentionRun, int) (core.EnqueueReport, error) {
	return core.EnqueueReport{}, f.record("enqueue")
}

func (f *fakeJobs) RetentionRepos(context.Context, core.RetentionRun) ([]string, error) {
	return f.repos, f.record("repos")
}

func (f *fakeJobs) PruneBatch(_ context.Context, _ core.RetentionRun, repo string, _ int) (core.PruneReport, error) {
	if err := f.record("prune:" + repo); err != nil {
		return core.PruneReport{}, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	rs := f.prune[repo]
	if len(rs) == 0 {
		return core.PruneReport{Repo: repo, Drained: true}, nil
	}
	f.prune[repo] = rs[1:]
	return rs[0], nil
}

func (f *fakeJobs) ReclaimBlobs(context.Context, core.RetentionRun, int) (core.ReclaimReport, error) {
	if err := f.record("reclaim"); err != nil {
		return core.ReclaimReport{}, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.reclaim) == 0 {
		return core.ReclaimReport{}, nil
	}
	r := f.reclaim[0]
	f.reclaim = f.reclaim[1:]
	return r, nil
}

func (f *fakeJobs) callList() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return strings.Join(f.calls, " ")
}

func testLoop(jobs core.RetentionJobs, leases retentionLeases, holder string) *retentionLoop {
	l := newRetentionLoop(jobs, leases, quietLog())
	l.holder = holder
	l.pause = 0
	l.pruneLimit, l.reclaimLimit = 2, 2
	return l
}

// One round in 4.1's order: lease, enqueue, prune each repo until Drained,
// reclaim until a batch takes fewer rows than the limit.
func TestRetentionRoundOrder(t *testing.T) {
	jobs := &fakeJobs{repos: []string{"a", "b"},
		prune:   map[string][]core.PruneReport{"a": {{Rows: 2}, {Rows: 1}}, "b": {{Rows: 1, Drained: true}}},
		reclaim: []core.ReclaimReport{{Deleted: 2}, {Deleted: 1, Kept: 1}, {Deleted: 1}}}
	leases := &fakeLeases{}
	l := testLoop(jobs, leases, "h1")
	l.round(context.Background())
	want := "enqueue repos prune:a prune:a prune:a prune:b reclaim reclaim reclaim"
	if got := jobs.callList(); got != want {
		t.Fatalf("calls\n got %s\nwant %s", got, want)
	}
	if leases.holder != "h1" {
		t.Fatalf("lease holder %q", leases.holder)
	}
}

// Held from PruneBatch: go to the next repo, do not loop on the held one.
func TestRetentionHeldRepoSkipped(t *testing.T) {
	jobs := &fakeJobs{repos: []string{"a", "b"},
		prune: map[string][]core.PruneReport{"a": {{Held: true}, {Rows: 9}}, "b": {{Rows: 1}, {Drained: true}}}}
	testLoop(jobs, &fakeLeases{}, "h1").round(context.Background())
	if got, want := jobs.callList(), "enqueue repos prune:a prune:b prune:b reclaim"; got != want {
		t.Fatalf("calls\n got %s\nwant %s", got, want)
	}
}

// SkippedHeld ends the reclaim step even if a full batch came back.
func TestRetentionReclaimSkippedHeld(t *testing.T) {
	jobs := &fakeJobs{reclaim: []core.ReclaimReport{{SkippedHeld: true}, {Deleted: 2}}}
	testLoop(jobs, &fakeLeases{}, "h1").round(context.Background())
	if got, want := jobs.callList(), "enqueue repos reclaim"; got != want {
		t.Fatalf("calls %s, want %s", got, want)
	}
}

// A full batch where every delete failed would take the same rows again:
// the step ends and they wait for the next round.
func TestRetentionReclaimAllFailedStops(t *testing.T) {
	jobs := &fakeJobs{reclaim: []core.ReclaimReport{{Failed: 2}, {Failed: 2}}}
	testLoop(jobs, &fakeLeases{}, "h1").round(context.Background())
	if got, want := jobs.callList(), "enqueue repos reclaim"; got != want {
		t.Fatalf("calls %s, want %s", got, want)
	}
}

// ErrRetentionLeaseLost at any step ends the round at once.
func TestRetentionLeaseLostStopsRound(t *testing.T) {
	for _, tc := range []struct{ at, want string }{
		{"enqueue", "enqueue"},
		{"repos", "enqueue repos"},
		{"prune:a", "enqueue repos prune:a"},
		{"reclaim", "enqueue repos prune:a prune:b reclaim"},
	} {
		jobs := &fakeJobs{repos: []string{"a", "b"},
			prune:   map[string][]core.PruneReport{"a": {{Rows: 1, Drained: true}}},
			reclaim: []core.ReclaimReport{{Deleted: 2}, {Deleted: 2}},
			errs:    map[string]error{tc.at: fmt.Errorf("wrapped: %w", core.ErrRetentionLeaseLost)}}
		testLoop(jobs, &fakeLeases{}, "h1").round(context.Background())
		if got := jobs.callList(); got != tc.want {
			t.Errorf("lost at %s: calls %q, want %q", tc.at, got, tc.want)
		}
	}
}

// Any other error is logged and ends only its step: a failing repo does
// not stop the other repos, nor the reclaim step.
func TestRetentionOtherErrorsLogged(t *testing.T) {
	jobs := &fakeJobs{repos: []string{"a", "b"},
		prune: map[string][]core.PruneReport{"a": {{Rows: 1}}},
		errs:  map[string]error{"prune:a": errors.New("boom")}}
	var logs bytes.Buffer
	l := testLoop(jobs, &fakeLeases{}, "h1")
	l.log = slog.New(slog.NewTextHandler(&logs, nil))
	l.round(context.Background())
	if got, want := jobs.callList(), "enqueue repos prune:a prune:b reclaim"; got != want {
		t.Fatalf("calls %s, want %s", got, want)
	}
	if !strings.Contains(logs.String(), "boom") {
		t.Fatalf("error not logged: %s", logs.String())
	}
	// An enqueue error ends the round (the queue is not known to be current).
	jobs = &fakeJobs{errs: map[string]error{"enqueue": errors.New("db down")}}
	testLoop(jobs, &fakeLeases{}, "h1").round(context.Background())
	if got := jobs.callList(); got != "enqueue" {
		t.Fatalf("calls after enqueue error: %s", got)
	}
}

// The grace period has a floor of one minute; exactly the floor is fine.
func TestLoadConfigRetentionGraceFloor(t *testing.T) {
	c, err := LoadConfig(env(map[string]string{"HUM_PG_DSN": "x", "HUM_FS_DIR": "/tmp/o", "HUM_RETENTION_GRACE": "1m"}))
	if err != nil || c.Retention.Grace != time.Minute {
		t.Fatalf("1m: grace %v, err %v", c.Retention.Grace, err)
	}
	_, err = LoadConfig(env(map[string]string{"HUM_PG_DSN": "x", "HUM_FS_DIR": "/tmp/o", "HUM_RETENTION_GRACE": "1ns"}))
	if err == nil || !strings.Contains(err.Error(), "at least") {
		t.Fatalf("1ns: want an error naming the floor, got %v", err)
	}
	// A value that is not a duration is reported once, not also as too small.
	_, err = LoadConfig(env(map[string]string{"HUM_PG_DSN": "x", "HUM_FS_DIR": "/tmp/o", "HUM_RETENTION_GRACE": "-1s"}))
	if err == nil || strings.Count(err.Error(), "HUM_RETENTION_GRACE") != 1 {
		t.Fatalf("-1s: want one error, got %v", err)
	}
}

// A RetentionRepos error ends only the prune step: reclaim still runs. A
// lost lease there still ends the whole round.
func TestRetentionReposErrorEndsOnlyPrune(t *testing.T) {
	jobs := &fakeJobs{repos: []string{"a"}, errs: map[string]error{"repos": errors.New("db hiccup")}}
	var logs bytes.Buffer
	l := testLoop(jobs, &fakeLeases{}, "h1")
	l.log = slog.New(slog.NewTextHandler(&logs, nil))
	l.round(context.Background())
	if got, want := jobs.callList(), "enqueue repos reclaim"; got != want {
		t.Fatalf("calls %s, want %s", got, want)
	}
	if !strings.Contains(logs.String(), "db hiccup") {
		t.Fatalf("error not logged: %s", logs.String())
	}

	jobs = &fakeJobs{repos: []string{"a"}, errs: map[string]error{"repos": fmt.Errorf("renew: %w", core.ErrRetentionLeaseLost)}}
	testLoop(jobs, &fakeLeases{}, "h1").round(context.Background())
	if got, want := jobs.callList(), "enqueue repos"; got != want {
		t.Fatalf("lease lost: calls %s, want %s", got, want)
	}
}

// No lease, or an error taking it: no job call at all.
func TestRetentionNoLeaseNoWork(t *testing.T) {
	leases := &fakeLeases{holder: "other"}
	jobs := &fakeJobs{repos: []string{"a"}}
	l := testLoop(jobs, leases, "h1")
	l.round(context.Background())
	leases.fail = errors.New("db down")
	leases.holder = ""
	l.round(context.Background())
	if got := jobs.callList(); got != "" {
		t.Fatalf("worked without the lease: %q", got)
	}
}

// budgetLoop is a loop whose clock moves 10s per PruneBatch call, with a
// 30s prune budget: three batches per round.
func budgetLoop(jobs *fakeJobs) *retentionLoop {
	var mu sync.Mutex
	now := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	jobs.onCall = func(name string) {
		if strings.HasPrefix(name, "prune:") {
			mu.Lock()
			now = now.Add(10 * time.Second)
			mu.Unlock()
		}
	}
	l := testLoop(jobs, &fakeLeases{}, "h1")
	l.now = func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	l.budget = 30 * time.Second
	return l
}

// roundCalls runs one round and returns its calls.
func roundCalls(l *retentionLoop, jobs *fakeJobs) string {
	jobs.mu.Lock()
	jobs.calls = nil
	jobs.mu.Unlock()
	l.round(context.Background())
	return jobs.callList()
}

// The prune budget is shared by all repos of a round; the reclaim step gets
// its own. A repo with a backlog larger than the budget sorting first does
// not starve the others: the next round starts after it, and the round
// after that starts where that one ran out.
func TestRetentionPruneBudget(t *testing.T) {
	endless := make([]core.PruneReport, 100)
	for i := range endless {
		endless[i] = core.PruneReport{Rows: 1}
	}
	jobs := &fakeJobs{repos: []string{"a", "b", "c"},
		prune:   map[string][]core.PruneReport{"a": endless, "b": {{Rows: 1}, {Rows: 1}}},
		reclaim: []core.ReclaimReport{{Deleted: 1}}}
	l := budgetLoop(jobs)
	for i, want := range []string{
		"enqueue repos prune:a prune:a prune:a reclaim", // a uses the whole budget
		"enqueue repos prune:b prune:b prune:b reclaim", // b gets its turn, drains on the 3rd call; c gets none
		"enqueue repos prune:c prune:a prune:a reclaim", // c first (it got no batch), then round to a
		"enqueue repos prune:b prune:c prune:a reclaim", // after a: b and c are drained, back to a
	} {
		if got := roundCalls(l, jobs); got != want {
			t.Fatalf("round %d calls\n got %s\nwant %s", i+1, got, want)
		}
	}
}

// A walk that visits every repo within the budget starts the next round at
// the first repo again.
func TestRetentionPruneFullWalkResetsStart(t *testing.T) {
	jobs := &fakeJobs{repos: []string{"a", "b", "c"},
		prune: map[string][]core.PruneReport{"a": {{Rows: 1}, {Rows: 1}, {Rows: 1}}}}
	l := budgetLoop(jobs)
	if got, want := roundCalls(l, jobs), "enqueue repos prune:a prune:a prune:a reclaim"; got != want {
		t.Fatalf("round 1 calls %s, want %s", got, want)
	}
	if l.next != "b" {
		t.Fatalf("next after round 1: %q", l.next)
	}
	if got, want := roundCalls(l, jobs), "enqueue repos prune:b prune:c prune:a reclaim"; got != want {
		t.Fatalf("round 2 calls %s, want %s", got, want)
	}
	if l.next != "" {
		t.Fatalf("next after a full walk: %q", l.next)
	}
	if got, want := roundCalls(l, jobs), "enqueue repos prune:a prune:b prune:c reclaim"; got != want {
		t.Fatalf("round 3 calls %s, want %s", got, want)
	}
}

// The start repo is found by name, so it holds when the repo list changes
// between rounds: a vanished start repo is replaced by the next name, and a
// start past the last name wraps to the first.
func TestRetentionPruneStartRepoGone(t *testing.T) {
	jobs := &fakeJobs{repos: []string{"a", "c"}}
	l := testLoop(jobs, &fakeLeases{}, "h1")
	l.next = "b"
	if got, want := roundCalls(l, jobs), "enqueue repos prune:c prune:a reclaim"; got != want {
		t.Fatalf("calls %s, want %s", got, want)
	}
	l.next = "z"
	if got, want := roundCalls(l, jobs), "enqueue repos prune:a prune:c reclaim"; got != want {
		t.Fatalf("calls %s, want %s", got, want)
	}
}

// A batch that deleted no rows but did not drain the repo (it only
// requeued or dropped queue rows) ends that repo's turn instead of
// spinning on it until the budget is gone.
func TestRetentionPruneNoRowsMovesOn(t *testing.T) {
	jobs := &fakeJobs{repos: []string{"a", "b"},
		prune: map[string][]core.PruneReport{"a": {{Requeued: 2}, {Rows: 5}}, "b": {{Rows: 1}, {Drained: true}}}}
	testLoop(jobs, &fakeLeases{}, "h1").round(context.Background())
	if got, want := jobs.callList(), "enqueue repos prune:a prune:b prune:b reclaim"; got != want {
		t.Fatalf("calls\n got %s\nwant %s", got, want)
	}
}

// endlessRows is a repo that always has another full batch to delete.
func endlessRows() []core.PruneReport {
	rs := make([]core.PruneReport, 100)
	for i := range rs {
		rs[i] = core.PruneReport{Rows: 1}
	}
	return rs
}

// The rotation holds over several rounds while repos come and go: the repo
// next points at is deleted (the walk starts at the name after it), a repo
// is added at the end (it gets its turn in the same walk), and both at
// once. a always has more work than the budget, so every round ends early
// and the start matters.
func TestRetentionPruneRotationRepoListChanges(t *testing.T) {
	jobs := &fakeJobs{repos: []string{"a", "b", "c"}, prune: map[string][]core.PruneReport{"a": endlessRows()}}
	l := budgetLoop(jobs)
	for i, step := range []struct {
		repos     []string // the list for this round
		want      string
		wantNext  string
		reasoning string
	}{
		{[]string{"a", "b", "c"}, "prune:a prune:a prune:a", "b", "a uses the whole budget"},
		{[]string{"a", "c"}, "prune:c prune:a prune:a", "c", "b (next) deleted: start at c, round to a"},
		{[]string{"a", "c", "d"}, "prune:c prune:d prune:a", "c", "d added at the end: visited after c, before a"},
		{[]string{"a", "d", "e"}, "prune:d prune:e prune:a", "d", "c (next) deleted and e added: start at d, e in turn"},
		{[]string{"a", "d", "e", "f"}, "prune:d prune:e prune:f", "a", "f added: all three before a, a is next"},
		{[]string{"a", "d", "e", "f"}, "prune:a prune:a prune:a", "d", "a's turn again"},
	} {
		jobs.mu.Lock()
		jobs.repos = step.repos
		jobs.mu.Unlock()
		got := roundCalls(l, jobs)
		if want := "enqueue repos " + step.want + " reclaim"; got != want {
			t.Fatalf("round %d (%s)\n got %s\nwant %s", i+1, step.reasoning, got, want)
		}
		if l.next != step.wantNext {
			t.Fatalf("round %d (%s): next %q, want %q", i+1, step.reasoning, l.next, step.wantNext)
		}
	}
}

// The database sorts repo names by its collation, which can put "ab"
// before "a-c" where Go's byte order puts it after. The start search must
// not depend on that order: from next = "ab" the walk is ab, b, then round
// to a-c, whatever order RetentionRepos used.
func TestRetentionPruneStartIgnoresListOrder(t *testing.T) {
	for _, repos := range [][]string{{"ab", "a-c", "b"}, {"a-c", "ab", "b"}, {"b", "ab", "a-c"}} {
		jobs := &fakeJobs{repos: repos}
		l := testLoop(jobs, &fakeLeases{}, "h1")
		l.next = "ab"
		if got, want := roundCalls(l, jobs), "enqueue repos prune:ab prune:b prune:a-c reclaim"; got != want {
			t.Fatalf("list %v\n got %s\nwant %s", repos, got, want)
		}
	}
}

// A repo whose batches delete nothing and never drain it (every due path
// requeued or deferred) gets one PruneBatch per round, does not sleep the
// pause and does not use up the budget: the repos after it are reached in
// the same round, round after round.
func TestRetentionPruneNoRowsNoSpin(t *testing.T) {
	stuck := make([]core.PruneReport, 100)
	for i := range stuck {
		stuck[i] = core.PruneReport{Requeued: 3, Deferred: 1}
	}
	jobs := &fakeJobs{repos: []string{"a", "b", "c"}, prune: map[string][]core.PruneReport{"a": stuck}}
	l := budgetLoop(jobs)
	l.pause = time.Hour // a sleep after a no-rows batch would hang the test
	for i := 1; i <= 3; i++ {
		done := make(chan string, 1)
		go func() { done <- roundCalls(l, jobs) }()
		select {
		case got := <-done:
			if want := "enqueue repos prune:a prune:b prune:c reclaim"; got != want {
				t.Fatalf("round %d\n got %s\nwant %s", i, got, want)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("round %d paused after a batch that deleted nothing", i)
		}
		if l.next != "" {
			t.Fatalf("round %d: next %q, want a full walk", i, l.next)
		}
	}
	jobs.mu.Lock()
	left := len(jobs.prune["a"])
	jobs.mu.Unlock()
	if left != 100-3 {
		t.Fatalf("a got %d batches over 3 rounds, want 3", 100-left)
	}
}

// Two instances on one lease: only the holder works; when it stops and
// releases, the other takes over on its next tick.
func TestRetentionTwoInstancesFake(t *testing.T) {
	leases := &fakeLeases{}
	a, b := &fakeJobs{}, &fakeJobs{}
	la, lb := testLoop(a, leases, "A"), testLoop(b, leases, "B")
	la.round(context.Background())
	lb.round(context.Background())
	if a.callList() == "" || b.callList() != "" {
		t.Fatalf("a=%q b=%q", a.callList(), b.callList())
	}
	la.release(context.Background())
	lb.round(context.Background())
	if b.callList() == "" {
		t.Fatal("b did not take over after a released")
	}
}

// ctx cancelled: Run returns context.Canceled promptly and releases the
// lease it held, even in the middle of a pause.
func TestRetentionRunCancel(t *testing.T) {
	leases := &fakeLeases{}
	jobs := &fakeJobs{repos: []string{"a"}, prune: map[string][]core.PruneReport{"a": {{Rows: 1}, {Rows: 1}, {Rows: 1}}}}
	l := testLoop(jobs, leases, "h1")
	l.tick = time.Hour
	l.pause = time.Hour
	ctx, cancel := context.WithCancel(context.Background())
	jobs.onCall = func(name string) {
		if name == "prune:a" {
			cancel()
		}
	}
	done := make(chan error, 1)
	go func() { done <- l.Run(ctx) }()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Run returned %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not stop")
	}
	if leases.holder != "" || len(leases.releases) != 1 || leases.releases[0] != "h1" {
		t.Fatalf("lease not released: holder=%q releases=%v", leases.holder, leases.releases)
	}
	if got := jobs.callList(); got != "enqueue repos prune:a" {
		t.Fatalf("calls after cancel: %s", got)
	}
}

// Never holding the lease, Run still calls Release on exit, as its own
// holder; another instance's lease is left alone.
func TestRetentionRunNeverHeldKeepsOthersLease(t *testing.T) {
	leases := &fakeLeases{holder: "other"}
	l := testLoop(&fakeJobs{}, leases, "h1")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := l.Run(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("Run returned %v", err)
	}
	if len(leases.releases) != 1 || leases.releases[0] != "h1" || leases.holder != "other" {
		t.Fatalf("releases %v, holder %q", leases.releases, leases.holder)
	}
}

// commitThenCancel takes the lease and then reports ctx's error, as an
// Acquire whose transaction committed while ctx was being cancelled does.
type commitThenCancel struct {
	*fakeLeases
	cancel context.CancelFunc
}

func (c commitThenCancel) Acquire(ctx context.Context, name, holder string, ttl time.Duration) (bool, error) {
	if _, err := c.fakeLeases.Acquire(ctx, name, holder, ttl); err != nil {
		return false, err
	}
	c.cancel()
	return false, ctx.Err()
}

// Acquire took the lease but returned an error because ctx ended: Run
// releases it on exit anyway, so no other instance waits out the TTL.
func TestRetentionRunReleasesAfterAcquireError(t *testing.T) {
	leases := &fakeLeases{}
	ctx, cancel := context.WithCancel(context.Background())
	jobs := &fakeJobs{}
	l := testLoop(jobs, commitThenCancel{leases, cancel}, "h1")
	l.tick = time.Hour
	if err := l.Run(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("Run returned %v", err)
	}
	if leases.holder != "" || len(leases.releases) != 1 || leases.releases[0] != "h1" {
		t.Fatalf("lease left behind: holder=%q releases=%v", leases.holder, leases.releases)
	}
	if got := jobs.callList(); got != "" {
		t.Fatalf("worked after a failed Acquire: %s", got)
	}
}

// ---------- real PostgreSQL ----------

// retEnv is a migrated database with one repo "kb" whose state/** keeps one
// version, and a pgcore service with the prune job's ages at 1ns so the
// versions written are prunable and their content reclaimable at once.
type retEnv struct {
	t     *testing.T
	ctx   context.Context
	pool  *pgxpool.Pool
	svc   *pgcore.Service
	admin core.Caller
}

func newRetEnvPG(t *testing.T) *retEnv {
	t.Helper()
	dsn := freshDB(t)
	ctx := context.Background()
	pool, err := openDB(ctx, Config{PGDSN: dsn, Migrate: true}, quietLog())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	objects, err := store.NewFSStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	svc, err := pgcore.New(pgcore.Config{
		Pool: pool, Objects: objects, IDs: store.NewULIDs(nil, nil),
		Merger: merge.Merger{}, ConfigParser: merge.ConfigParser{},
		Retention: &pgcore.RetentionConfig{Enabled: true, MinAge: time.Nanosecond, Grace: time.Nanosecond},
	})
	if err != nil {
		t.Fatal(err)
	}
	k, err := svc.Bootstrap(ctx, core.BootstrapRequest{Principal: "user:root", Name: "root", AuthorName: "Root", AuthorEmail: "root@example.com"})
	if err != nil {
		t.Fatal(err)
	}
	admin, err := svc.Authenticate(ctx, k.Secret)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.CreateRepo(ctx, admin, core.CreateRepoRequest{Name: "kb"}); err != nil {
		t.Fatal(err)
	}
	e := &retEnv{t: t, ctx: ctx, pool: pool, svc: svc, admin: admin}
	e.upsert("/kb/.hum/merge.yaml", "retention:\n  - paths: [\"state/**\"]\n    keep_versions: 1\n")
	return e
}

// upsert writes content to path on main (add or modify).
func (e *retEnv) upsert(path, content string) {
	e.t.Helper()
	r, err := e.svc.ReadFiles(e.ctx, e.admin, core.ReadFilesRequest{Version: "main", Files: []core.FileReadSpec{{Path: path}}})
	if err != nil {
		e.t.Fatal(err)
	}
	ch := core.Change{Path: path, Op: core.OpAdd, Content: []byte(content)}
	if f := r.Files[0]; f.Exists {
		b := f.Blob
		ch.Op, ch.BaseBlob = core.OpModify, &b
	}
	d, err := e.svc.OpenDraft(e.ctx, e.admin, core.OpenDraftRequest{Title: "w"})
	if err != nil {
		e.t.Fatal(err)
	}
	w, err := e.svc.WriteChanges(e.ctx, e.admin, core.WriteChangesRequest{DraftID: d.Draft.ID, Changes: []core.Change{ch}})
	if err != nil {
		e.t.Fatal(err)
	}
	if _, err := e.svc.Merge(e.ctx, e.admin, core.MergeRequest{DraftID: d.Draft.ID, Rev: w.Rev}); err != nil {
		e.t.Fatal(err)
	}
}

func (e *retEnv) versions(path string, n int) {
	e.t.Helper()
	for i := 0; i < n; i++ {
		e.upsert(path, fmt.Sprintf("%s v%d\n", path, i))
	}
}

func (e *retEnv) count(sql string, args ...any) int64 {
	e.t.Helper()
	var n int64
	if err := e.pool.QueryRow(e.ctx, sql, args...).Scan(&n); err != nil {
		e.t.Fatal(err)
	}
	return n
}

// leaseHolder is the retention-prune holder, "" when there is no row.
func (e *retEnv) leaseHolder() string {
	e.t.Helper()
	var h string
	err := e.pool.QueryRow(e.ctx, `SELECT holder FROM leases WHERE name = $1`, pgcore.RetentionLeaseName).Scan(&h)
	if errors.Is(err, pgx.ErrNoRows) {
		return ""
	}
	if err != nil {
		e.t.Fatal(err)
	}
	return h
}

func (e *retEnv) loop() *retentionLoop {
	l := newRetentionLoop(e.svc, store.NewLeases(e.pool), quietLog())
	l.tick = 50 * time.Millisecond
	l.pause = time.Millisecond
	l.pruneLimit, l.reclaimLimit = 1, 1 // several batches per step
	return l
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func startLoop(l *retentionLoop) (stop func() error) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- l.Run(ctx) }()
	return func() error {
		cancel()
		select {
		case err := <-done:
			return err
		case <-time.After(20 * time.Second):
			return errors.New("Run did not stop")
		}
	}
}

const prunedSQL = `SELECT count(*) FROM pruned_ranges`
const reclaimedSQL = `SELECT count(*) FROM blobs WHERE reclaimed_at IS NOT NULL`

// The loop on: one round prunes the old versions of state/** (several
// batches of one path), reclaims their content, holds the lease while
// running and releases it on exit.
func TestRetentionLoopEndToEnd(t *testing.T) {
	e := newRetEnvPG(t)
	e.versions("/kb/state/a.json", 4)
	e.versions("/kb/state/b.json", 3)
	e.versions("/kb/notes.md", 3) // no rule: every version stays

	l := e.loop()
	stop := startLoop(l)
	waitFor(t, "pruned ranges for both paths", func() bool { return e.count(prunedSQL) == 2 })
	// a: 3 old versions, b: 2; each has its own content.
	waitFor(t, "content reclaimed", func() bool { return e.count(reclaimedSQL) == 5 })
	if h := e.leaseHolder(); h != l.holder {
		t.Fatalf("lease holder %q while running, want %q", h, l.holder)
	}
	if err := stop(); !errors.Is(err, context.Canceled) {
		t.Fatalf("Run returned %v", err)
	}
	if h := e.leaseHolder(); h != "" {
		t.Fatalf("lease still held by %q after exit", h)
	}
	if n := e.count(`SELECT count(*) FROM path_versions pv JOIN paths p USING (path_id) WHERE p.path = '/kb/state/a.json'`); n != 1 {
		t.Fatalf("a.json keeps %d interval rows, want 1", n)
	}
	if n := e.count(`SELECT count(*) FROM path_versions pv JOIN paths p USING (path_id) WHERE p.path = '/kb/notes.md'`); n != 3 {
		t.Fatalf("notes.md keeps %d interval rows, want 3", n)
	}
	if n := e.count(`SELECT count(*) FROM audit_log WHERE action = 'retention.prune'`); n < 1 {
		t.Fatalf("no retention.prune audit entry")
	}
	// Writing more after a round: the next tick picks it up. New content:
	// writing a reclaimed blob again needs R4 (re-put on reuse), not here.
	stop = startLoop(l)
	e.upsert("/kb/state/a.json", "round two, first\n")
	e.upsert("/kb/state/a.json", "round two, second\n")
	waitFor(t, "second round reclaims the new old version", func() bool { return e.count(reclaimedSQL) == 7 })
	if err := stop(); !errors.Is(err, context.Canceled) {
		t.Fatalf("Run returned %v", err)
	}
}

// Two humd instances: only the one holding retention-prune runs jobs; the
// other takes over after the first exits and releases.
func TestRetentionLoopTwoInstances(t *testing.T) {
	e := newRetEnvPG(t)
	a, b := e.loop(), e.loop()
	var bCalls sync.Mutex
	bWorked := false
	b.jobs = countingJobs{RetentionJobs: e.svc, hit: func() { bCalls.Lock(); bWorked = true; bCalls.Unlock() }}

	stopA := startLoop(a)
	waitFor(t, "a holds the lease", func() bool { return e.leaseHolder() == a.holder })
	stopB := startLoop(b)
	e.versions("/kb/state/a.json", 3)
	waitFor(t, "a prunes", func() bool { return e.count(prunedSQL) == 1 })
	time.Sleep(5 * b.tick) // b has had several ticks
	bCalls.Lock()
	worked := bWorked
	bCalls.Unlock()
	if worked {
		t.Fatal("b ran a job while a held the lease")
	}
	if h := e.leaseHolder(); h != a.holder {
		t.Fatalf("holder %q, want a %q", h, a.holder)
	}

	if err := stopA(); !errors.Is(err, context.Canceled) {
		t.Fatalf("a: %v", err)
	}
	waitFor(t, "b takes over", func() bool { return e.leaseHolder() == b.holder })
	e.versions("/kb/state/c.json", 2)
	waitFor(t, "b prunes", func() bool { return e.count(prunedSQL) == 2 })
	if err := stopB(); !errors.Is(err, context.Canceled) {
		t.Fatalf("b: %v", err)
	}
	if h := e.leaseHolder(); h != "" {
		t.Fatalf("lease left with %q", h)
	}
}

// countingJobs reports every job call.
type countingJobs struct {
	core.RetentionJobs
	hit func()
}

func (c countingJobs) EnqueueRetention(ctx context.Context, run core.RetentionRun, n int) (core.EnqueueReport, error) {
	c.hit()
	return c.RetentionJobs.EnqueueRetention(ctx, run, n)
}

// A lease taken over mid-round (another instance after ours expired):
// the next job call returns ErrRetentionLeaseLost, the round stops and the
// loop does not release the new holder's lease on exit.
func TestRetentionLoopLeaseTakenOver(t *testing.T) {
	e := newRetEnvPG(t)
	e.versions("/kb/state/a.json", 3)
	l := e.loop()
	l.tick = time.Hour
	var once sync.Once
	l.jobs = hookJobs{RetentionJobs: e.svc, before: func(name string) {
		if name == "repos" {
			once.Do(func() {
				if _, err := e.pool.Exec(e.ctx, `UPDATE leases SET holder = 'thief' WHERE name = $1`, pgcore.RetentionLeaseName); err != nil {
					t.Error(err)
				}
			})
		}
	}}
	l.round(e.ctx)
	if n := e.count(prunedSQL); n != 0 {
		t.Fatalf("pruned %d ranges after losing the lease", n)
	}
	l.release(e.ctx)
	if h := e.leaseHolder(); h != "thief" {
		t.Fatalf("holder %q, want thief", h)
	}
}

type hookJobs struct {
	core.RetentionJobs
	before func(name string)
}

func (h hookJobs) RetentionRepos(ctx context.Context, run core.RetentionRun) ([]string, error) {
	h.before("repos")
	return h.RetentionJobs.RetentionRepos(ctx, run)
}

// A repo on hold is skipped: nothing pruned while the hold lasts, and
// ReclaimBlobs deletes nothing anywhere (Q15).
func TestRetentionLoopHoldSkipsRepo(t *testing.T) {
	e := newRetEnvPG(t)
	e.versions("/kb/state/a.json", 3)
	if _, err := e.svc.HoldRetention(e.ctx, e.admin, core.RetentionHoldRequest{Repo: "kb", Until: time.Now().Add(time.Hour), Reason: "test"}); err != nil {
		t.Fatal(err)
	}
	l := e.loop()
	l.round(e.ctx)
	l.round(e.ctx)
	if n := e.count(prunedSQL); n != 0 {
		t.Fatalf("pruned %d ranges on a held repo", n)
	}
	if n := e.count(`SELECT count(*) FROM retention_queue`); n == 0 {
		t.Fatal("enqueue did not run")
	}
	if _, err := e.svc.ReleaseRetention(e.ctx, e.admin, core.RetentionReleaseRequest{Repo: "kb"}); err != nil {
		t.Fatal(err)
	}
	l.round(e.ctx)
	if n := e.count(prunedSQL); n != 1 {
		t.Fatalf("pruned %d ranges after release, want 1", n)
	}
	l.release(e.ctx)
}

// HUM_RETENTION_MAX_HOLD reaches pgcore through newService, the constructor
// serve uses: with 2h a 3-hour hold is refused with INVALID_ARGUMENT naming
// the setting and nothing is held; a 1-hour hold is accepted. Unset, the
// same 3-hour hold is accepted and pgcore's 30-day default applies.
func TestServeMaxHoldReachesPgcore(t *testing.T) {
	dsn := freshDB(t)
	ctx := context.Background()
	pool, err := openDB(ctx, Config{PGDSN: dsn, Migrate: true}, quietLog())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	objects, err := store.NewFSStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	service := func(envm map[string]string) *pgcore.Service {
		t.Helper()
		envm["HUM_PG_DSN"], envm["HUM_FS_DIR"] = dsn, "/unused"
		cfg, err := LoadConfig(env(envm))
		if err != nil {
			t.Fatal(err)
		}
		svc, err := newService(cfg, pool, objects, store.NewULIDs(nil, nil), nil)
		if err != nil {
			t.Fatal(err)
		}
		return svc
	}
	capped := service(map[string]string{"HUM_RETENTION_MAX_HOLD": "2h"})
	k, err := capped.Bootstrap(ctx, core.BootstrapRequest{Principal: "user:root", Name: "root", AuthorName: "Root", AuthorEmail: "root@example.com"})
	if err != nil {
		t.Fatal(err)
	}
	admin, err := capped.Authenticate(ctx, k.Secret)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := capped.CreateRepo(ctx, admin, core.CreateRepoRequest{Name: "kb"}); err != nil {
		t.Fatal(err)
	}
	hold := func(svc *pgcore.Service, d time.Duration) error {
		_, err := svc.HoldRetention(ctx, admin, core.RetentionHoldRequest{Repo: "kb", Until: time.Now().Add(d), Reason: "test"})
		return err
	}
	held := func() bool {
		return countRows(t, pool, `SELECT count(*) FROM repos WHERE name = 'kb' AND retention_hold_until IS NOT NULL`) == 1
	}

	err = hold(capped, 3*time.Hour)
	var ce *core.Error
	if !errors.As(err, &ce) || ce.Code != apierr.InvalidArgument {
		t.Fatalf("3h hold with HUM_RETENTION_MAX_HOLD=2h: %v, want INVALID_ARGUMENT", err)
	}
	if !strings.Contains(ce.Message, "HUM_RETENTION_MAX_HOLD") || !strings.Contains(ce.Message, "2h0m0s") {
		t.Fatalf("message does not name the 2h limit: %q", ce.Message)
	}
	if held() {
		t.Fatal("a refused hold was stored")
	}
	if err := hold(capped, time.Hour); err != nil {
		t.Fatalf("1h hold under a 2h cap: %v", err)
	}

	def := service(map[string]string{})
	if err := hold(def, 3*time.Hour); err != nil {
		t.Fatalf("3h hold with the default cap: %v", err)
	}
	err = hold(def, pgcore.RetentionMaxHold+time.Hour)
	if !errors.As(err, &ce) || ce.Code != apierr.InvalidArgument || !strings.Contains(ce.Message, "30 days") {
		t.Fatalf("hold past the default cap: %v, want INVALID_ARGUMENT naming 30 days", err)
	}
}

func countRows(t *testing.T, pool *pgxpool.Pool, sql string) int64 {
	t.Helper()
	var n int64
	if err := pool.QueryRow(context.Background(), sql).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// serve with HUM_RETENTION=on starts the loop (the lease appears with a
// humd: holder) and releases the lease on shutdown; with the default (off)
// it never touches the leases table.
func TestServeRetentionSwitch(t *testing.T) {
	for _, on := range []bool{false, true} {
		t.Run(fmt.Sprintf("on=%t", on), func(t *testing.T) {
			dsn := freshDB(t)
			addr := freePort(t)
			envm := map[string]string{"HUM_PG_DSN": dsn, "HUM_FS_DIR": t.TempDir(), "HUM_LISTEN": addr,
				"HUM_PUBLIC_URL": "http://" + addr, "HUM_LOG_LEVEL": "error"}
			if on {
				envm["HUM_RETENTION"] = "on"
			}
			cfg, err := LoadConfig(env(envm))
			if err != nil {
				t.Fatal(err)
			}
			ctx, stop := context.WithCancel(context.Background())
			done := make(chan error, 1)
			go func() { done <- serve(ctx, cfg, quietLog()) }()
			waitReady(t, "http://"+addr)

			pool, err := pgxpool.New(context.Background(), dsn)
			if err != nil {
				t.Fatal(err)
			}
			defer pool.Close()
			holder := func() string {
				var h string
				err := pool.QueryRow(context.Background(), `SELECT holder FROM leases WHERE name = $1`, pgcore.RetentionLeaseName).Scan(&h)
				if err != nil && !errors.Is(err, pgx.ErrNoRows) {
					t.Fatal(err)
				}
				return h
			}
			if on {
				waitFor(t, "retention lease", func() bool { return strings.HasPrefix(holder(), "humd:") })
			} else {
				time.Sleep(500 * time.Millisecond)
				if h := holder(); h != "" {
					t.Fatalf("retention off but lease held by %q", h)
				}
			}
			stop()
			select {
			case err := <-done:
				if err != nil {
					t.Fatalf("serve returned %v", err)
				}
			case <-time.After(30 * time.Second):
				t.Fatal("serve did not stop")
			}
			if h := holder(); h != "" {
				t.Fatalf("lease left with %q after shutdown", h)
			}
		})
	}
}
