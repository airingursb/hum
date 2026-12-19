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

// idemJobs is a MemJobStore that records what CreateJobIdem was given.
type idemJobs struct {
	*MemJobStore
	idem   *core.Idempotency
	result any
	calls  int
}

func (s *idemJobs) CreateJobIdem(ctx context.Context, j Job, idem *core.Idempotency, result any) error {
	s.calls++
	s.idem, s.result = idem, result
	return s.CreateJob(ctx, j)
}

// The request's Idempotency reaches the store with the api.Job that the
// HTTP layer renders, so the store can keep the 202 reply in the insert's
// transaction (D21).
func TestAPIJobsPassReplyToStore(t *testing.T) {
	fc := newFakeCore()
	seedHistory(fc)
	st := &idemJobs{MemJobStore: NewMemJobStore()}
	a := APIJobs{Runner: newRunner(t, fc, st)}
	ctx := context.Background()
	idem := &core.Idempotency{Key: "k1", ScopeHash: []byte("scope"),
		Encode: func(any, error) (int, []byte, error) { return 202, nil, nil }}

	for _, start := range []func() (api.Job, error){
		func() (api.Job, error) {
			return a.StartImport(ctx, admin, api.ImportRequest{Repo: "kb", RemoteURL: "/src", Idem: idem})
		},
		func() (api.Job, error) {
			return a.StartExport(ctx, admin, api.ExportRequest{Repo: "kb", Push: false, Idem: idem})
		},
	} {
		before := st.calls
		j, err := start()
		if err != nil {
			t.Fatal(err)
		}
		got, ok := st.result.(api.Job)
		if st.calls != before+1 || st.idem != idem || !ok || got.ID != j.ID || got.Kind != j.Kind || !got.CreatedAt.Equal(j.CreatedAt) {
			t.Fatalf("store got idem %v result %#v (calls %d), want the returned job %+v", st.idem, st.result, st.calls, j)
		}
	}

	// Without an Idempotency (git bridge callers other than the API) the
	// plain CreateJob runs.
	before := st.calls
	if _, err := a.StartImport(ctx, admin, api.ImportRequest{Repo: "kb", RemoteURL: "/src"}); err != nil {
		t.Fatal(err)
	}
	if st.calls != before {
		t.Fatalf("CreateJobIdem called without an Idempotency")
	}
}
