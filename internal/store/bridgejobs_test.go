package store_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/gitbridge"
	"github.com/airingursb/hum/internal/store"
	"github.com/airingursb/hum/internal/store/pgtest"
)

func TestJobStore(t *testing.T) {
	ctx := context.Background()
	db := pgtest.New(t)
	for i, name := range []string{"alpha", "beta"} {
		if _, err := db.Pool.Exec(ctx, `INSERT INTO repos (repo_id, prefix, name, mode, created_at) VALUES ($1, $2, $3, 1, now())`,
			i+1, "/"+name+"/", name); err != nil {
			t.Fatal(err)
		}
	}
	s := store.NewJobStore(db.Pool, time.Minute)
	t0 := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
	job := func(id, repo string, at time.Time) gitbridge.Job {
		return gitbridge.Job{ID: id, Kind: gitbridge.JobImport, Repo: repo, State: gitbridge.JobQueued,
			Params: json.RawMessage(`{"remote_url":"/src"}`), CreatedBy: "user:a", KeyID: "k_a", CreatedAt: at, UpdatedAt: at}
	}
	for i, j := range []gitbridge.Job{job("j_1", "alpha", t0), job("j_2", "alpha", t0.Add(time.Second)), job("j_3", "beta", t0.Add(2*time.Second))} {
		if err := s.CreateJob(ctx, j); err != nil {
			t.Fatalf("create %d: %v", i, err)
		}
	}
	if err := s.CreateJob(ctx, job("j_1", "alpha", t0)); !isCode(err, apierr.AlreadyExists) {
		t.Fatalf("duplicate: %v", err)
	}
	if err := s.CreateJob(ctx, job("j_9", "nope", t0)); !isCode(err, apierr.NotFound) {
		t.Fatalf("unknown repo: %v", err)
	}
	if _, err := s.GetJob(ctx, "j_none"); !isCode(err, apierr.NotFound) {
		t.Fatalf("get unknown: %v", err)
	}
	g, err := s.GetJob(ctx, "j_1")
	if err != nil || g.Repo != "alpha" || g.State != gitbridge.JobQueued || string(g.Params) != `{"remote_url": "/src"}` ||
		g.Progress != nil || g.StartedAt != nil || !g.CreatedAt.Equal(t0) {
		t.Fatalf("get: %+v %v", g, err)
	}

	now := t0.Add(time.Hour)
	claim := func(holder, want string) gitbridge.Job {
		t.Helper()
		j, ok, err := s.ClaimJob(ctx, now, holder)
		if err != nil {
			t.Fatal(err)
		}
		got := ""
		if ok {
			got = j.ID
		}
		if got != want {
			t.Fatalf("claim got %q, want %q", got, want)
		}
		return j
	}
	j1 := claim("A", "j_1")
	if j1.State != gitbridge.JobRunning || j1.StartedAt == nil || !j1.StartedAt.Equal(now) {
		t.Fatalf("claimed %+v", j1)
	}
	claim("A", "j_3") // j_2 waits: alpha has a live running job
	claim("B", "")
	if err := s.UpdateProgress(ctx, "j_1", "A", json.RawMessage(`{"done":1,"total":3,"last_git_sha":"ab"}`), now); err != nil {
		t.Fatal(err)
	}
	// Only the holder renews or records progress.
	if err := s.RenewJob(ctx, "j_1", "B", now); !errors.Is(err, gitbridge.ErrLeaseLost) {
		t.Fatalf("renew by a non-holder: %v", err)
	}
	if err := s.RenewJob(ctx, "j_none", "A", now); !isCode(err, apierr.NotFound) {
		t.Fatalf("renew unknown: %v", err)
	}
	// Renewing keeps the job: just before the first lease would have run
	// out A renews, so at +90s (past the first lease, inside the renewed
	// one) nobody can take it.
	now = now.Add(50 * time.Second)
	if err := s.RenewJob(ctx, "j_1", "A", now); err != nil {
		t.Fatal(err)
	}
	now = now.Add(40 * time.Second)
	claim("B", "j_3") // j_3's lease (never renewed) ran out; j_1's did not

	// A lease that ran out but that nobody took is still A's: A can record
	// progress (which renews it) and nothing is lost.
	now = now.Add(70 * time.Second) // j_1's lease ended at +110s
	if err := s.UpdateProgress(ctx, "j_1", "A", json.RawMessage(`{"done":2,"total":3,"last_git_sha":"cd"}`), now); err != nil {
		t.Fatalf("progress on an expired, untaken lease: %v", err)
	}

	// A stalls past its lease: B takes j_1 over, with its progress, ahead of j_2.
	now = now.Add(2 * time.Minute)
	again := claim("B", "j_1")
	if string(again.Progress) == "" || !again.StartedAt.Equal(t0.Add(time.Hour)) {
		t.Fatalf("resumed %+v", again)
	}
	// A wakes up: it can neither record progress nor finish the job.
	if err := s.UpdateProgress(ctx, "j_1", "A", json.RawMessage(`{"done":3}`), now); !errors.Is(err, gitbridge.ErrLeaseLost) {
		t.Fatalf("progress by the old holder: %v", err)
	}
	if err := s.FinishJob(ctx, "j_1", "A", gitbridge.JobSucceeded, json.RawMessage(`{"commits_imported":3}`), "", "", now); !errors.Is(err, gitbridge.ErrLeaseLost) {
		t.Fatalf("finish by the old holder: %v", err)
	}
	if g, _ := s.GetJob(ctx, "j_1"); g.State != gitbridge.JobRunning || g.FinishedAt != nil || string(g.Progress) != string(again.Progress) {
		t.Fatalf("old holder changed the job: %+v", g)
	}
	if err := s.FinishJob(ctx, "j_1", "B", gitbridge.JobFailed, json.RawMessage(`{"commits_imported":1}`), apierr.Internal, "boom", now); err != nil {
		t.Fatal(err)
	}
	var leases int
	if err := db.Pool.QueryRow(ctx, `SELECT count(*) FROM leases WHERE name = 'bridge:j_1'`).Scan(&leases); err != nil || leases != 0 {
		t.Fatalf("lease after finish: %d %v", leases, err)
	}
	f, _ := s.GetJob(ctx, "j_1")
	if f.State != gitbridge.JobFailed || f.ErrorCode != apierr.Internal || f.Error != "boom" || f.FinishedAt == nil || len(f.Result) == 0 {
		t.Fatalf("finished %+v", f)
	}
	claim("B", "j_2")
	if err := s.FinishJob(ctx, "j_none", "B", gitbridge.JobSucceeded, nil, "", "", now); !isCode(err, apierr.NotFound) {
		t.Fatalf("finish unknown: %v", err)
	}
}

// A crash after CreateJobIdem commits but before the HTTP layer stores the
// 202 reply: the retry with the same Idempotency-Key finds the reply with
// the first job's id, and bridge_jobs has one row (D21).
func TestJobStoreCreateJobIdemCrashWindow(t *testing.T) {
	ctx := context.Background()
	db := pgtest.New(t)
	if _, err := db.Pool.Exec(ctx, `INSERT INTO repos (repo_id, prefix, name, mode, created_at) VALUES (1, '/alpha/', 'alpha', 1, now())`); err != nil {
		t.Fatal(err)
	}
	s := store.NewJobStore(db.Pool, time.Minute)
	idems := store.NewIdemStore(db.Pool)
	t0 := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
	job := gitbridge.Job{ID: "j_1", Kind: gitbridge.JobImport, Repo: "alpha", State: gitbridge.JobQueued,
		Params: json.RawMessage(`{"remote_url":"/src"}`), CreatedBy: "user:a", KeyID: "k_a", CreatedAt: t0, UpdatedAt: t0}
	reply := map[string]string{"job_id": "j_1", "state": "queued"}

	cw, idem := newCrashWindow(t, idems, "imp-1", 202)
	if err := s.CreateJobIdem(ctx, job, idem, reply); err != nil {
		t.Fatal(err)
	}
	got := cw.replay()
	if got.StatusCode != 202 || string(got.Response) != `{"job_id":"j_1","state":"queued"}` {
		t.Fatalf("stored reply %d %s", got.StatusCode, got.Response)
	}
	cw.complete(202, []byte(`{"job_id":"j_other"}`))
	if again := cw.replay(); string(again.Response) != string(got.Response) {
		t.Fatalf("Complete after the store's write changed the reply to %s", again.Response)
	}
	var n int
	if err := db.Pool.QueryRow(ctx, `SELECT count(*) FROM bridge_jobs`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("bridge_jobs rows = %d (%v), want 1", n, err)
	}

	// A failed insert stores nothing: the key stays in progress for the
	// HTTP layer to settle.
	cw2, idem2 := newCrashWindow(t, idems, "imp-2", 202)
	bad := job
	bad.ID, bad.Repo = "j_2", "nope"
	if err := s.CreateJobIdem(ctx, bad, idem2, reply); !isCode(err, apierr.NotFound) {
		t.Fatalf("unknown repo: %v", err)
	}
	cw2.pending()

	// No Idempotency: a plain insert.
	plain := job
	plain.ID = "j_3"
	if err := s.CreateJobIdem(ctx, plain, nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetJob(ctx, "j_3"); err != nil {
		t.Fatal(err)
	}
}

// A job left running by a process from before leases has no leases row:
// it stays its owner's while updated_at is recent and is taken over after
// staleAfter, as before.
func TestJobStorePreLeaseRunningJob(t *testing.T) {
	ctx := context.Background()
	db := pgtest.New(t)
	if _, err := db.Pool.Exec(ctx, `INSERT INTO repos (repo_id, prefix, name, mode, created_at) VALUES (1, '/alpha/', 'alpha', 1, now())`); err != nil {
		t.Fatal(err)
	}
	s := store.NewJobStore(db.Pool, time.Minute)
	t0 := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
	for _, id := range []string{"j_old", "j_next"} {
		j := gitbridge.Job{ID: id, Kind: gitbridge.JobImport, Repo: "alpha", State: gitbridge.JobQueued,
			Params: json.RawMessage(`{}`), CreatedBy: "user:a", KeyID: "k_a", CreatedAt: t0, UpdatedAt: t0}
		if id == "j_next" {
			j.CreatedAt = t0.Add(time.Second)
		}
		if err := s.CreateJob(ctx, j); err != nil {
			t.Fatal(err)
		}
	}
	// j_old was claimed the old way: running, no lease row.
	if _, err := db.Pool.Exec(ctx, `UPDATE bridge_jobs SET state = 2, started_at = $1, updated_at = $1 WHERE job_id = 'j_old'`, t0); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := s.ClaimJob(ctx, t0.Add(30*time.Second), "B"); ok || err != nil {
		t.Fatalf("claimed while the pre-lease job is fresh: %v %v", ok, err)
	}
	j, ok, err := s.ClaimJob(ctx, t0.Add(2*time.Minute), "B")
	if err != nil || !ok || j.ID != "j_old" {
		t.Fatalf("takeover of the stale pre-lease job: %+v %v %v", j, ok, err)
	}
	if err := s.RenewJob(ctx, "j_old", "B", t0.Add(2*time.Minute)); err != nil {
		t.Fatalf("new holder renews: %v", err)
	}
}

// YieldJob ends the holder's lease now: another instance resumes the job
// at once; a non-holder cannot yield it.
func TestJobStoreYield(t *testing.T) {
	ctx := context.Background()
	db := pgtest.New(t)
	if _, err := db.Pool.Exec(ctx, `INSERT INTO repos (repo_id, prefix, name, mode, created_at) VALUES (1, '/alpha/', 'alpha', 1, now())`); err != nil {
		t.Fatal(err)
	}
	s := store.NewJobStore(db.Pool, 10*time.Minute)
	t0 := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
	if err := s.CreateJob(ctx, gitbridge.Job{ID: "j_1", Kind: gitbridge.JobImport, Repo: "alpha", State: gitbridge.JobQueued,
		Params: json.RawMessage(`{"remote_url":"/src"}`), CreatedBy: "user:a", KeyID: "k_a", CreatedAt: t0, UpdatedAt: t0}); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := s.ClaimJob(ctx, t0, "A"); err != nil || !ok {
		t.Fatalf("claim: %v %v", ok, err)
	}
	now := t0.Add(time.Second)
	if _, ok, _ := s.ClaimJob(ctx, now, "B"); ok {
		t.Fatal("B claimed a job under a live lease")
	}
	if err := s.YieldJob(ctx, "j_1", "B", now); !errors.Is(err, gitbridge.ErrLeaseLost) {
		t.Fatalf("yield by a non-holder: %v", err)
	}
	if err := s.YieldJob(ctx, "j_1", "A", now); err != nil {
		t.Fatal(err)
	}
	j, ok, err := s.ClaimJob(ctx, now, "B")
	if err != nil || !ok || j.ID != "j_1" {
		t.Fatalf("B after yield: %+v %v %v", j, ok, err)
	}
}

// The placeholder is gone by the time the job row commits: nothing is
// queued and the caller gets IDEM_IN_PROGRESS, so a retry with the same key
// cannot queue a second job (#60).
func TestJobStoreCreateJobIdemLost(t *testing.T) {
	ctx := context.Background()
	db := pgtest.New(t)
	if _, err := db.Pool.Exec(ctx, `INSERT INTO repos (repo_id, prefix, name, mode, created_at) VALUES (1, '/alpha/', 'alpha', 1, now())`); err != nil {
		t.Fatal(err)
	}
	s := store.NewJobStore(db.Pool, time.Minute)
	idems := store.NewIdemStore(db.Pool)
	t0 := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
	job := gitbridge.Job{ID: "j_1", Kind: gitbridge.JobImport, Repo: "alpha", State: gitbridge.JobQueued,
		Params: json.RawMessage(`{"remote_url":"/src"}`), CreatedBy: "user:a", KeyID: "k_a", CreatedAt: t0, UpdatedAt: t0}

	cw, idem := newCrashWindow(t, idems, "imp-lost", 202)
	cw.lose()
	if err := s.CreateJobIdem(ctx, job, idem, map[string]string{"job_id": "j_1"}); !isCode(err, apierr.IdemInProgress) {
		t.Fatalf("create with a lost placeholder: %v, want IDEM_IN_PROGRESS", err)
	}
	var n int
	if err := db.Pool.QueryRow(ctx, `SELECT count(*) FROM bridge_jobs`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("bridge_jobs rows = %d (%v), want 0", n, err)
	}
}
