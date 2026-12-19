package store_test

import (
	"context"
	"encoding/json"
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
	claim := func(want string) gitbridge.Job {
		t.Helper()
		j, ok, err := s.ClaimJob(ctx, now)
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
	j1 := claim("j_1")
	if j1.State != gitbridge.JobRunning || j1.StartedAt == nil || !j1.StartedAt.Equal(now) {
		t.Fatalf("claimed %+v", j1)
	}
	claim("j_3") // j_2 waits: alpha has a live running job
	claim("")
	if err := s.UpdateProgress(ctx, "j_1", json.RawMessage(`{"done":1,"total":3,"last_git_sha":"ab"}`), now); err != nil {
		t.Fatal(err)
	}
	// j_1's process dies: after the stale window it is handed out again,
	// with its progress, ahead of j_2.
	now = now.Add(2 * time.Minute)
	again := claim("j_1")
	if string(again.Progress) == "" || !again.StartedAt.Equal(t0.Add(time.Hour)) {
		t.Fatalf("resumed %+v", again)
	}
	if err := s.FinishJob(ctx, "j_1", gitbridge.JobFailed, json.RawMessage(`{"commits_imported":1}`), apierr.Internal, "boom", now); err != nil {
		t.Fatal(err)
	}
	f, _ := s.GetJob(ctx, "j_1")
	if f.State != gitbridge.JobFailed || f.ErrorCode != apierr.Internal || f.Error != "boom" || f.FinishedAt == nil || len(f.Result) == 0 {
		t.Fatalf("finished %+v", f)
	}
	claim("j_2")
	if err := s.FinishJob(ctx, "j_none", gitbridge.JobSucceeded, nil, "", "", now); !isCode(err, apierr.NotFound) {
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
