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
// The request's core.Idempotency goes on to the job store: when the store is
// an IdemJobStore (bridge_jobs in PG) the 202 reply is stored in the same
// transaction as the job's insert, as core does for its writes (D21), so a
// retry with the same Idempotency-Key replays that job even if the process
// died before the HTTP layer settled the key.
type APIJobs struct {
	Runner *Runner
}

var _ api.Jobs = APIJobs{}

// StartImport: see api.Jobs.
func (a APIJobs) StartImport(ctx context.Context, c core.Caller, r api.ImportRequest) (api.Job, error) {
	j, err := a.Runner.StartImportIdem(ctx, c, r.Repo, ImportParams{RemoteURL: r.RemoteURL, Branch: r.Branch}, apiReply(r.Idem))
	if err != nil {
		return api.Job{}, err
	}
	return toAPIJob(j), nil
}

// StartExport: see api.Jobs.
func (a APIJobs) StartExport(ctx context.Context, c core.Caller, r api.ExportRequest) (api.Job, error) {
	j, err := a.Runner.StartExportIdem(ctx, c, r.Repo, ExportParams{Push: r.Push, Remote: r.Remote}, apiReply(r.Idem))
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

// apiReply makes the stored reply the api.Job that StartImport and
// StartExport return, which is what idem.Encode renders.
func apiReply(idem *core.Idempotency) IdemReply {
	if idem == nil {
		return IdemReply{}
	}
	return IdemReply{Idem: idem, Result: func(j Job) any { return toAPIJob(j) }}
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
