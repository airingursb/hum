package gitbridge

import (
	"context"
	"time"

	"github.com/airingursb/hum/internal/api"
	"github.com/airingursb/hum/internal/core"
)

// APIJobs adapts a Runner to api.Jobs, the interface internal/api calls for
// POST /imports, POST /exports and GET /imports|exports/{job_id}.
//
// The request's core.Idempotency is not passed on: a queued job is one
// bridge_jobs row, and the HTTP layer stores the 202 reply under the
// Idempotency-Key itself (api.IdemStore.Complete) once StartImport or
// StartExport returns. Unlike core writes the two are not one transaction,
// so a crash between them can leave a job whose key a retry does not find;
// the retry then queues a second job for the same repo, which runs after
// the first and finds nothing left to do.
type APIJobs struct {
	Runner *Runner
}

var _ api.Jobs = APIJobs{}

// StartImport: see api.Jobs.
func (a APIJobs) StartImport(ctx context.Context, c core.Caller, r api.ImportRequest) (api.Job, error) {
	j, err := a.Runner.StartImport(ctx, c, r.Repo, ImportParams{RemoteURL: r.RemoteURL, Branch: r.Branch})
	if err != nil {
		return api.Job{}, err
	}
	return toAPIJob(j), nil
}

// StartExport: see api.Jobs.
func (a APIJobs) StartExport(ctx context.Context, c core.Caller, r api.ExportRequest) (api.Job, error) {
	j, err := a.Runner.StartExport(ctx, c, r.Repo, ExportParams{Push: r.Push, Remote: r.Remote})
	if err != nil {
		return api.Job{}, err
	}
	return toAPIJob(j), nil
}

// Job: see api.Jobs.
func (a APIJobs) Job(ctx context.Context, c core.Caller, id string) (api.Job, error) {
	j, err := a.Runner.Job(ctx, c, id)
	if err != nil {
		return api.Job{}, err
	}
	return toAPIJob(j), nil
}

// toAPIJob converts a job; the kind and state numbers are the same
// bridge_jobs values on both sides.
func toAPIJob(j Job) api.Job {
	return api.Job{ID: j.ID, Kind: api.JobKind(j.Kind), Repo: j.Repo, State: api.JobState(j.State),
		Progress: j.Progress, Result: j.Result, ErrorCode: j.ErrorCode, ErrorMessage: j.Error,
		CreatedBy: j.CreatedBy, CreatedAt: j.CreatedAt, StartedAt: deref(j.StartedAt), FinishedAt: deref(j.FinishedAt)}
}

func deref(t *time.Time) time.Time {
	if t == nil {
		return time.Time{}
	}
	return *t
}
