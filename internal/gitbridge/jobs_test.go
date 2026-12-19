package gitbridge

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"testing"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

type seqIDs struct{ n int }

func (s *seqIDs) New(prefix string) string {
	s.n++
	return prefix + "_" + strconv.Itoa(s.n)
}

func newRunner(t *testing.T, fc Core, store JobStore) *Runner {
	return NewRunner(newBridge(t, fc), store, &seqIDs{}, func(context.Context, Job) (core.Caller, error) { return admin, nil }, nil)
}

func TestRunnerExportJob(t *testing.T) {
	needGit(t)
	fc := newFakeCore()
	seedHistory(fc)
	store := NewMemJobStore()
	r := newRunner(t, fc, store)
	remote := bareRemote(t)
	j, err := r.StartExport(context.Background(), admin, "kb", ExportParams{Push: true, Remote: remote})
	if err != nil {
		t.Fatal(err)
	}
	if j.State != JobQueued || j.Kind != JobExport || j.CreatedBy != "user:test" {
		t.Fatalf("queued job %+v", j)
	}
	ran, err := r.RunOnce(context.Background())
	if err != nil || !ran {
		t.Fatalf("RunOnce %v %v", ran, err)
	}
	got, _ := r.Job(context.Background(), admin, j.ID)
	if got.State != JobSucceeded || got.FinishedAt == nil {
		t.Fatalf("job %+v", got)
	}
	var res ExportResult
	if err := json.Unmarshal(got.Result, &res); err != nil || res.CommitsWritten != 3 || !res.Pushed {
		t.Fatalf("result %s %v", got.Result, err)
	}
	var p ExportProgress
	if err := json.Unmarshal(got.Progress, &p); err != nil || p.Done != 3 || p.LastGitSHA != res.Head {
		t.Fatalf("progress %s", got.Progress)
	}
	if ran, _ := r.RunOnce(context.Background()); ran {
		t.Fatal("queue should be empty")
	}
}

func TestRunnerImportJobResumes(t *testing.T) {
	src := buildSourceRepo(t)
	fc := newFakeCore()
	fc.addRepo("hum")
	fc.failAppendAt = 5
	store := NewMemJobStore()
	r := newRunner(t, fc, store)
	j, err := r.StartImport(context.Background(), admin, "hum", ImportParams{RemoteURL: src.dir})
	if err != nil {
		t.Fatal(err)
	}
	// Simulate a crash mid-job: claim it, run it ourselves (it fails at
	// commit 5 after saving progress), then hand it back to the queue.
	claimed, ok, _ := store.ClaimJob(context.Background(), r.now())
	if !ok {
		t.Fatal("nothing to claim")
	}
	if _, err := r.execute(context.Background(), claimed); err == nil {
		t.Fatal("expected injected failure")
	}
	store.Requeue(j.ID)
	if ran, err := r.RunOnce(context.Background()); !ran || err != nil {
		t.Fatalf("RunOnce %v %v", ran, err)
	}
	got, _ := store.GetJob(context.Background(), j.ID)
	if got.State != JobSucceeded {
		t.Fatalf("job %+v", got)
	}
	var res ImportResult
	json.Unmarshal(got.Result, &res)
	chain := strings.Fields(src.git("rev-list", "--first-parent", "--reverse", "main"))
	if res.CommitsImported != len(chain)-4 || res.TreeMismatches != 0 || len(fc.lines["legacy/hum"].sets) != len(chain) {
		t.Fatalf("resumed import %+v", res)
	}
}

func TestRunnerFailuresAndAuth(t *testing.T) {
	fc := newFakeCore()
	fc.addRepo("kb")
	store := NewMemJobStore()
	r := newRunner(t, fc, store)
	reader := core.Caller{KeyID: "k_r", Principal: "user:r", Ops: []core.Op{core.OpRead}}
	_, err := r.StartExport(context.Background(), reader, "kb", ExportParams{})
	var ce *core.Error
	if !errors.As(err, &ce) || ce.Code != apierr.OpForbidden {
		t.Fatalf("want OP_FORBIDDEN, got %v", err)
	}
	if _, err := r.StartImport(context.Background(), admin, "nope", ImportParams{RemoteURL: "/tmp/x"}); !isNotFound(err) {
		t.Fatalf("want NOT_FOUND, got %v", err)
	}
	if _, err := r.StartImport(context.Background(), admin, "kb", ImportParams{RemoteURL: "https://u:p@example.com/x"}); err == nil {
		t.Fatal("credentials in URL accepted")
	}
	// A push without any remote fails on the job, not on submit.
	j, err := r.StartExport(context.Background(), admin, "kb", ExportParams{Push: true})
	if err != nil {
		t.Fatal(err)
	}
	r.RunOnce(context.Background())
	got, _ := store.GetJob(context.Background(), j.ID)
	if got.State != JobFailed || got.ErrorCode != apierr.InvalidArgument {
		t.Fatalf("job %+v", got)
	}
}

func wantPathForbidden(t *testing.T, what string, err error) {
	t.Helper()
	var ce *core.Error
	if !errors.As(err, &ce) || ce.Code != apierr.PathForbidden {
		t.Fatalf("%s: want PATH_FORBIDDEN, got %v", what, err)
	}
	d, ok := ce.Details.(*core.PathForbiddenDetails)
	if !ok || d.Path != "/kb/" {
		t.Fatalf("%s: details %#v", what, ce.Details)
	}
}

// A key whose paths cover only part of the repo would read a partial tree
// through core, and an export would then delete the rest from the mirror, so
// imports and exports need the whole repo root (12.12).
func TestRunnerNeedsWholeRepoScope(t *testing.T) {
	fc := newFakeCore()
	seedHistory(fc)
	store := NewMemJobStore()
	r := newRunner(t, fc, store)
	ctx := context.Background()
	scoped := func(paths ...string) core.Caller {
		c := admin
		c.KeyID = "k_scoped"
		c.Paths = paths
		return c
	}
	for _, paths := range [][]string{{"/kb/docs/"}, {"/kb"}, {"/other/"}, {"/kb/docs/", "/kb/notes/"}} {
		c := scoped(paths...)
		_, err := r.StartExport(ctx, c, "kb", ExportParams{})
		wantPathForbidden(t, "export "+strings.Join(paths, ","), err)
		_, err = r.StartImport(ctx, c, "kb", ImportParams{RemoteURL: "/tmp/x"})
		wantPathForbidden(t, "import "+strings.Join(paths, ","), err)
		_, err = r.bridge.Export(ctx, c, ExportRequest{Repo: "kb"})
		wantPathForbidden(t, "Bridge.Export "+strings.Join(paths, ","), err)
		_, err = r.bridge.Import(ctx, c, ImportRequest{Repo: "kb", RemoteURL: "/tmp/x"})
		wantPathForbidden(t, "Bridge.Import "+strings.Join(paths, ","), err)
	}
	for _, paths := range [][]string{{"/kb/"}, {"/"}, {"/kb/docs/", "/kb/"}} {
		if _, err := r.StartExport(ctx, scoped(paths...), "kb", ExportParams{}); err != nil {
			t.Fatalf("export with %v: %v", paths, err)
		}
	}
	if len(store.jobs) != 3 {
		t.Fatalf("queued %d jobs, want 3", len(store.jobs))
	}
}

// The scope is checked again when a queued job runs, as its key
// re-authenticated: a key narrowed after the job was queued stops it before
// anything is read or pushed.
func TestRunnerRechecksScopeWhenJobRuns(t *testing.T) {
	needGit(t)
	fc := newFakeCore()
	seedHistory(fc)
	store := NewMemJobStore()
	narrowed := admin
	narrowed.Paths = []string{"/kb/docs/"}
	r := NewRunner(newBridge(t, fc), store, &seqIDs{},
		func(context.Context, Job) (core.Caller, error) { return narrowed, nil }, nil)
	remote := bareRemote(t)
	j, err := r.StartExport(context.Background(), admin, "kb", ExportParams{Push: true, Remote: remote})
	if err != nil {
		t.Fatal(err)
	}
	if ran, err := r.RunOnce(context.Background()); !ran || err != nil {
		t.Fatalf("RunOnce %v %v", ran, err)
	}
	got, _ := store.GetJob(context.Background(), j.ID)
	if got.State != JobFailed || got.ErrorCode != apierr.PathForbidden {
		t.Fatalf("job %+v", got)
	}
	if out := gitIn(t, remote, nil, "", "for-each-ref"); strings.TrimSpace(out) != "" {
		t.Fatalf("remote was written: %q", out)
	}
	if fc.repos["kb"].LastExportedSHA != nil {
		t.Fatal("export recorded")
	}
}
