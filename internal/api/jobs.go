package api

import (
	"context"
	"encoding/json"
	"net/http"
	"regexp"
	"time"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

// Git import and export jobs (12.2, 12.4) run in internal/gitbridge, so the
// API declares the interface it needs here; humd adapts the bridge's runner
// to it. Optional: a server built without it answers 503 UNAVAILABLE.

// Jobs starts and reads bridge jobs. Who may start one (admin) is checked
// here from x-hum-ops and again by the implementation.
type Jobs interface {
	// StartImport queues an import of r.RemoteURL into r.Repo. Whether the
	// URL or path is allowed is the implementation's (credentials and
	// allowed locations come from deployment config, 12.2).
	StartImport(ctx context.Context, c core.Caller, r ImportRequest) (Job, error)
	StartExport(ctx context.Context, c core.Caller, r ExportRequest) (Job, error)
	// Job returns NOT_FOUND for an unknown id.
	Job(ctx context.Context, c core.Caller, id string) (Job, error)
}

type ImportRequest struct {
	Repo      string
	RemoteURL string
	Branch    string // "" = the source's default branch
	Idem      *core.Idempotency
}

type ExportRequest struct {
	Repo   string
	Push   bool   // default true
	Remote string // "" = the repo's export_remote
	Idem   *core.Idempotency
}

// JobKind mirrors bridge_jobs.kind.
type JobKind int16

const (
	JobImport JobKind = 1
	JobExport JobKind = 2
)

// JobState mirrors bridge_jobs.state.
type JobState int16

const (
	JobQueued    JobState = 1
	JobRunning   JobState = 2
	JobSucceeded JobState = 3
	JobFailed    JobState = 4
)

// Job is one bridge job. Progress and Result are the stored JSON objects
// (ImportProgress/ExportProgress, ImportResult/ExportResult of
// api/openapi.yaml), sent as is.
type Job struct {
	ID           string
	Kind         JobKind
	Repo         string // repo name, without slashes
	State        JobState
	Progress     json.RawMessage
	Result       json.RawMessage
	ErrorCode    apierr.Code // failed jobs
	ErrorMessage string
	CreatedBy    string
	CreatedAt    time.Time
	StartedAt    time.Time // zero = null
	FinishedAt   time.Time // zero = null
}

// jobIDRE is the JobIdPath pattern of api/openapi.yaml.
var jobIDRE = regexp.MustCompile(`^j_[0-9A-HJKMNP-TV-Z]{26}$`)

type importReq struct {
	Repo      *string `json:"repo"`
	RemoteURL *string `json:"remote_url"`
	Branch    string  `json:"branch"`
}

type exportReq struct {
	Repo   *string `json:"repo"`
	Push   *bool   `json:"push"`
	Remote string  `json:"remote"`
}

func (rc *reqCtx) startImport() (writeOp, error) {
	if rc.s.jobs == nil {
		return writeOp{}, featureOff("git import")
	}
	var req importReq
	if err := rc.decodeBody(&req); err != nil {
		return writeOp{}, err
	}
	if req.Repo == nil {
		return writeOp{}, badArg("repo is required")
	}
	if err := validRepoName("repo", *req.Repo); err != nil {
		return writeOp{}, err
	}
	if req.RemoteURL == nil || *req.RemoteURL == "" {
		return writeOp{}, badArg("remote_url is required")
	}
	in := ImportRequest{Repo: *req.Repo, RemoteURL: *req.RemoteURL, Branch: req.Branch}
	return writeOp{
		status: http.StatusAccepted,
		run: func(ctx context.Context, idem *core.Idempotency) (any, error) {
			in.Idem = idem
			return rc.s.jobs.StartImport(ctx, rc.caller, in)
		},
		wire: wireAs(func(j Job) any { return toJob(j) }),
	}, nil
}

func (rc *reqCtx) startExport() (writeOp, error) {
	if rc.s.jobs == nil {
		return writeOp{}, featureOff("git export")
	}
	var req exportReq
	if err := rc.decodeBody(&req); err != nil {
		return writeOp{}, err
	}
	if req.Repo == nil {
		return writeOp{}, badArg("repo is required")
	}
	if err := validRepoName("repo", *req.Repo); err != nil {
		return writeOp{}, err
	}
	in := ExportRequest{Repo: *req.Repo, Push: req.Push == nil || *req.Push, Remote: req.Remote}
	return writeOp{
		status: http.StatusAccepted,
		run: func(ctx context.Context, idem *core.Idempotency) (any, error) {
			in.Idem = idem
			return rc.s.jobs.StartExport(ctx, rc.caller, in)
		},
		wire: wireAs(func(j Job) any { return toJob(j) }),
	}, nil
}

func (rc *reqCtx) getImport() (int, any, error) { return rc.getJob(JobImport) }
func (rc *reqCtx) getExport() (int, any, error) { return rc.getJob(JobExport) }

// getJob serves GET /imports/{job_id} and /exports/{job_id}; a job of the
// other kind is NOT_FOUND on this path.
func (rc *reqCtx) getJob(kind JobKind) (int, any, error) {
	if rc.s.jobs == nil {
		return 0, nil, featureOff("git import and export")
	}
	id := rc.r.PathValue("job_id")
	if !jobIDRE.MatchString(id) {
		// x-hum-errors lists no INVALID_ARGUMENT here: an id that can't
		// exist is simply not found.
		return 0, nil, &core.Error{Code: apierr.NotFound, Message: "no " + jobKindStr(kind) + " job " + id}
	}
	j, err := rc.s.jobs.Job(rc.r.Context(), rc.caller, id)
	if err != nil {
		return 0, nil, err
	}
	if j.Kind != kind {
		return 0, nil, &core.Error{Code: apierr.NotFound, Message: "no " + jobKindStr(kind) + " job " + id}
	}
	return http.StatusOK, toJob(j), nil
}

func jobKindStr(k JobKind) string {
	if k == JobImport {
		return "import"
	}
	return "export"
}

func jobStateStr(s JobState) string {
	switch s {
	case JobQueued:
		return "queued"
	case JobRunning:
		return "running"
	case JobSucceeded:
		return "succeeded"
	case JobFailed:
		return "failed"
	}
	return ""
}

type wireJob struct {
	JobID      string          `json:"job_id"`
	Kind       string          `json:"kind"`
	Repo       string          `json:"repo"`
	State      string          `json:"state"`
	Progress   json.RawMessage `json:"progress,omitempty"`
	Result     json.RawMessage `json:"result"`
	Error      *wireError      `json:"error"`
	CreatedBy  string          `json:"created_by,omitempty"`
	CreatedAt  string          `json:"created_at"`
	StartedAt  *string         `json:"started_at"`
	FinishedAt *string         `json:"finished_at"`
}

// toJob renders a job. A failed job's error is the 9.7 Error object
// without request_id: it belongs to the job, not to this request.
func toJob(j Job) wireJob {
	w := wireJob{JobID: j.ID, Kind: jobKindStr(j.Kind), Repo: j.Repo, State: jobStateStr(j.State),
		Progress: j.Progress, Result: rawOr(j.Result, "null"),
		CreatedBy: j.CreatedBy, CreatedAt: timeStr(j.CreatedAt), StartedAt: timeOmit(j.StartedAt), FinishedAt: timeOmit(j.FinishedAt)}
	if j.ErrorCode != "" {
		_, env := renderError(&core.Error{Code: j.ErrorCode, Message: j.ErrorMessage}, errorContext{})
		w.Error = &env.Error
	}
	return w
}
