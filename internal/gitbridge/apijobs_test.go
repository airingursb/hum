package gitbridge

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/airingursb/hum/internal/api"
	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

func TestAPIJobsExportThroughRun(t *testing.T) {
	needGit(t)
	fc := newFakeCore()
	seedHistory(fc)
	r := newRunner(t, fc, NewMemJobStore())
	a := APIJobs{Runner: r}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	// An hour's poll: only the wake from StartExport can start the job.
	go func() { done <- r.Run(ctx, time.Hour) }()

	j, err := a.StartExport(ctx, admin, api.ExportRequest{Repo: "kb", Push: true, Remote: bareRemote(t)})
	if err != nil {
		t.Fatal(err)
	}
	if j.Kind != api.JobExport || j.State != api.JobQueued || j.Repo != "kb" || j.CreatedBy != "user:test" ||
		!j.StartedAt.IsZero() || j.CreatedAt.IsZero() {
		t.Fatalf("queued %+v", j)
	}
	deadline := time.Now().Add(30 * time.Second)
	for j.State != api.JobSucceeded && j.State != api.JobFailed {
		if time.Now().After(deadline) {
			t.Fatalf("job still %v", j.State)
		}
		time.Sleep(20 * time.Millisecond)
		if j, err = a.Job(ctx, admin, j.ID); err != nil {
			t.Fatal(err)
		}
	}
	var res ExportResult
	if j.State != api.JobSucceeded || j.StartedAt.IsZero() || j.FinishedAt.IsZero() || json.Unmarshal(j.Result, &res) != nil || res.CommitsWritten != 3 {
		t.Fatalf("finished %+v (%s)", j, j.Result)
	}
	cancel()
	<-done
}

func TestAPIJobsErrors(t *testing.T) {
	fc := newFakeCore()
	seedHistory(fc)
	a := APIJobs{Runner: newRunner(t, fc, NewMemJobStore())}
	ctx := context.Background()
	reader := core.Caller{KeyID: "k_r", Principal: "user:r", Paths: []string{"/"}, Ops: []core.Op{core.OpRead}}
	if _, err := a.StartImport(ctx, reader, api.ImportRequest{Repo: "kb", RemoteURL: "/src"}); !isCode(err, apierr.OpForbidden) {
		t.Fatalf("import without admin: %v", err)
	}
	if _, err := a.StartImport(ctx, admin, api.ImportRequest{Repo: "kb", RemoteURL: "http://example.com/x"}); !isCode(err, apierr.InvalidArgument) {
		t.Fatalf("http remote: %v", err)
	}
	if _, err := a.Job(ctx, admin, "j_404"); !isCode(err, apierr.NotFound) {
		t.Fatalf("unknown job: %v", err)
	}
	j, err := a.StartImport(ctx, admin, api.ImportRequest{Repo: "kb", RemoteURL: "/src", Branch: "main"})
	if err != nil || j.Kind != api.JobImport {
		t.Fatalf("import %+v %v", j, err)
	}
}

func isCode(err error, code apierr.Code) bool {
	ce, ok := err.(*core.Error)
	return ok && ce.Code == code
}
