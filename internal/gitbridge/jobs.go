package gitbridge

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/auth"
	"github.com/airingursb/hum/internal/core"
)

// JobKind mirrors bridge_jobs.kind.
type JobKind int16

const (
	JobImport JobKind = 1
	JobExport JobKind = 2
)

func (k JobKind) String() string {
	if k == JobImport {
		return "import"
	}
	return "export"
}

// JobState mirrors bridge_jobs.state.
type JobState int16

const (
	JobQueued    JobState = 1
	JobRunning   JobState = 2
	JobSucceeded JobState = 3
	JobFailed    JobState = 4
)

func (s JobState) String() string {
	switch s {
	case JobQueued:
		return "queued"
	case JobRunning:
		return "running"
	case JobSucceeded:
		return "succeeded"
	}
	return "failed"
}

// Job is one bridge_jobs row. Params, Progress and Result are the jsonb
// columns: ImportParams/ExportParams, ImportProgress/ExportProgress,
// ImportResult/ExportResult.
type Job struct {
	ID         string
	Kind       JobKind
	Repo       string
	State      JobState
	Params     json.RawMessage
	Progress   json.RawMessage
	Result     json.RawMessage
	ErrorCode  apierr.Code
	Error      string
	CreatedBy  string
	KeyID      string
	CreatedAt  time.Time
	StartedAt  *time.Time
	FinishedAt *time.Time
	UpdatedAt  time.Time
}

// ImportParams is bridge_jobs.params of an import (StartImportRequest).
type ImportParams struct {
	RemoteURL string `json:"remote_url"`
	Branch    string `json:"branch,omitempty"`
}

// ExportParams is bridge_jobs.params of an export (StartExportRequest).
type ExportParams struct {
	Push   bool   `json:"push"`
	Remote string `json:"remote,omitempty"`
}

// ErrLeaseLost: the job's lease (leases row "bridge:<job_id>", 6.8) is no
// longer held by the caller, because it ran out and another instance took
// the job over. The caller must stop working on the job and must not write
// its progress or result.
var ErrLeaseLost = errors.New("gitbridge: job lease lost")

// JobLeaseName is the leases row that says which runner owns a running job.
func JobLeaseName(jobID string) string { return "bridge:" + jobID }

// JobStore persists jobs (bridge_jobs in PG; MemJobStore for tests and a
// single process). Implementations must make ClaimJob safe across
// instances: hand out at most one running job per repo, and give a running
// job back only when its owner's lease has run out, so a restarted process
// resumes it. A running job belongs to the holder that claimed it: renewing,
// recording progress and finishing all name that holder and fail with
// ErrLeaseLost once someone else holds the job.
type JobStore interface {
	CreateJob(ctx context.Context, j Job) error
	// GetJob returns NOT_FOUND (*core.Error) for an unknown id.
	GetJob(ctx context.Context, id string) (Job, error)
	// ClaimJob moves the oldest runnable job to running, gives holder its
	// lease and returns it; ok = false when there is none.
	ClaimJob(ctx context.Context, now time.Time, holder string) (j Job, ok bool, err error)
	// RenewJob extends holder's lease on a running job (ErrLeaseLost if it
	// is someone else's now, NOT_FOUND for an unknown job).
	RenewJob(ctx context.Context, id, holder string, now time.Time) error
	// UpdateProgress renews the lease and records progress, atomically.
	UpdateProgress(ctx context.Context, id, holder string, progress json.RawMessage, now time.Time) error
	// FinishJob records the outcome and drops the lease, atomically; a
	// holder that lost the lease changes nothing.
	FinishJob(ctx context.Context, id, holder string, state JobState, result json.RawMessage, code apierr.Code, msg string, now time.Time) error
}

// LeaseTTLer is a JobStore that says how long a lease lasts, so the Runner
// renews in time. Without it the Runner renews every DefaultLeaseRenew.
type LeaseTTLer interface {
	LeaseTTL() time.Duration
}

// JobYielder is a JobStore that can hand a running job back before its
// lease runs out: YieldJob ends holder's lease now, so another instance's
// next ClaimJob resumes the job from its progress instead of waiting out
// the lease. A Runner whose context is cancelled (the process is stopping)
// yields the job it was running. Without it the job waits for its lease.
type JobYielder interface {
	YieldJob(ctx context.Context, id, holder string, now time.Time) error
}

// DefaultLeaseRenew is how often a Runner renews a job's lease when the
// store does not say how long leases last.
const DefaultLeaseRenew = time.Minute

// IdemJobStore is a JobStore that can also store the reply to the request
// that queues a job in the same transaction as the job's insert (D21), so a
// crash between the two cannot leave a job whose Idempotency-Key a retry does
// not find. The PG store implements it; MemJobStore does not need to, since
// nothing in memory survives a crash.
type IdemJobStore interface {
	JobStore
	// CreateJobIdem inserts j like CreateJob and, in the same transaction,
	// stores idem.Encode(result, nil) in the placeholder row the HTTP layer
	// reserved. A nil idem behaves like CreateJob.
	CreateJobIdem(ctx context.Context, j Job, idem *core.Idempotency, result any) error
}

// IdemReply ties a job being queued to the request's idempotency
// placeholder (D21). The zero value stores nothing.
type IdemReply struct {
	Idem *core.Idempotency
	// Result turns the queued job into the value Idem.Encode renders (for
	// internal/api an api.Job).
	Result func(Job) any
}

// Jobs is what internal/api calls for POST /imports, POST /exports and the
// GET endpoints.
type Jobs interface {
	StartImport(ctx context.Context, c core.Caller, repo string, p ImportParams) (Job, error)
	StartExport(ctx context.Context, c core.Caller, repo string, p ExportParams) (Job, error)
	Job(ctx context.Context, c core.Caller, id string) (Job, error)
}

// CallerFunc returns the Caller a job runs as (normally the key that created
// it, re-authenticated so revoked keys stop their jobs).
type CallerFunc func(ctx context.Context, j Job) (core.Caller, error)

// Runner queues and runs bridge jobs.
type Runner struct {
	bridge *Bridge
	store  JobStore
	ids    core.IDs
	caller CallerFunc
	now    func() time.Time
	// wake tells Run that a job was queued by this process, so it starts
	// without waiting for the poll interval.
	wake chan struct{}
	// holder names this Runner in job leases; random per process.
	holder string
	// renewEvery is how often a running job's lease is renewed.
	renewEvery time.Duration
}

var _ Jobs = (*Runner)(nil)

// NewRunner returns a Runner. now may be nil (time.Now).
func NewRunner(b *Bridge, store JobStore, ids core.IDs, caller CallerFunc, now func() time.Time) *Runner {
	if now == nil {
		now = time.Now
	}
	renew := DefaultLeaseRenew
	if lt, ok := store.(LeaseTTLer); ok && lt.LeaseTTL() >= 3*time.Millisecond {
		renew = lt.LeaseTTL() / 3
	}
	var rb [8]byte
	_, _ = rand.Read(rb[:])
	return &Runner{bridge: b, store: store, ids: ids, caller: caller, now: now, wake: make(chan struct{}, 1),
		holder: "runner:" + hex.EncodeToString(rb[:]), renewEvery: renew}
}

// Holder is the name this Runner uses in job leases.
func (r *Runner) Holder() string { return r.holder }

func requireAdmin(c core.Caller) error {
	for _, op := range c.Ops {
		if op == core.OpAdmin {
			return nil
		}
	}
	return &core.Error{Code: apierr.OpForbidden, Message: "imports and exports need the admin op",
		Details: &core.PathForbiddenDetails{Need: core.OpAdmin, KeyID: c.KeyID, KeyPaths: c.Paths, KeyOps: c.Ops}}
}

// refuseSession refuses an import or export by a session key. Both read the
// repo through core as the caller, and a session key's reads also hide
// paths whose policy rule has an agent condition it fails (13.3, DenyAgent).
// checkCallerLevel rules out hiding by level only; core.Bridge has no way to
// list the agent rules of a repo, so a hidden file would be left out of an
// export's commits, or stored by an import and then reported as a tree
// mismatch. Until the bridge can check that, session keys are refused.
func refuseSession(c core.Caller) error {
	if c.Kind != core.KeySession {
		return nil
	}
	return &core.Error{Code: apierr.OpForbidden,
		Message: "imports and exports are not open to session keys: their reads may hide files by the agent condition of the policy"}
}

// checkCallerLevel refuses an import or export when the caller's max_level
// is below the highest level the repo's policy uses: its classification and
// the level of every rule, or the deployment default level when the repo
// has no policy. Both read the repo through core as the caller (the export
// to build its trees, the import to verify them), and reads hide paths
// under a prefix above the caller's max_level (K-3): an export would leave
// them out of its commits, an import would store them and then report a
// tree mismatch. No path of the repo is above that level, so a caller at it
// sees the whole repo. A caller below the highest level of the level config
// is fine as long as this repo uses no such level (the default deployment:
// levels 0/1/2, keys at 1, no policy).
//
// That level is LevelOf of /<repo>/.hum/policy.yaml: core.PolicySnapshot
// defines it as the highest level the repo's current policy file names, and
// never below what the rules give (D43 Q2). core.Bridge has no listing of a
// repo's rules, so this is the one question that answers it. The error
// names only levels and the repo, never a path. what is "import" or
// "export".
func checkCallerLevel(ctx context.Context, cc Core, c core.Caller, repo core.Repo, what string) error {
	need, err := cc.LevelOf(ctx, "/"+repo.Name+"/"+core.HumPolicyFile)
	if err != nil {
		return err
	}
	if c.MaxLevel < need {
		return &core.Error{Code: apierr.PathForbidden,
			Message: fmt.Sprintf("%s refused: caller max_level %d is below %d, the highest level the policy of repo %s uses; "+
				"the %s reads the repo as the caller and must see every file", what, c.MaxLevel, need, repo.Name, what)}
	}
	return nil
}

// requireRepoScope refuses an import or export unless the caller's paths
// cover the whole repo root "/<repo>/" (12.12). Both read the repo through
// core as the caller: a key limited to part of it (say /hum/docs/) would see
// a partial tree, and an export would then delete everything else from the
// mirror and push that as a fast-forward.
func requireRepoScope(c core.Caller, repo core.Repo) error {
	root := repo.Prefix
	if !strings.HasSuffix(root, "/") {
		root += "/"
	}
	if auth.Covers(c.Paths, root) {
		return nil
	}
	return &core.Error{Code: apierr.PathForbidden,
		Message: "imports and exports need a key whose paths cover the whole repo " + root,
		Details: &core.PathForbiddenDetails{Path: root, Need: core.OpAdmin, KeyID: c.KeyID, KeyPaths: c.Paths, KeyOps: c.Ops}}
}

func (r *Runner) create(ctx context.Context, c core.Caller, kind JobKind, repo string, params any, rep IdemReply) (Job, error) {
	if err := requireAdmin(c); err != nil {
		return Job{}, err
	}
	if err := refuseSession(c); err != nil {
		return Job{}, err
	}
	rp, err := findRepo(ctx, r.bridge.core, c, repo)
	if err != nil {
		return Job{}, err
	}
	if err := requireRepoScope(c, rp); err != nil {
		return Job{}, err
	}
	raw, err := json.Marshal(params)
	if err != nil {
		return Job{}, err
	}
	now := r.now().UTC()
	j := Job{ID: r.ids.New("j"), Kind: kind, Repo: repo, State: JobQueued, Params: raw,
		CreatedBy: c.Principal, KeyID: c.KeyID, CreatedAt: now, UpdatedAt: now}
	if err := r.insert(ctx, j, rep); err != nil {
		return Job{}, err
	}
	select {
	case r.wake <- struct{}{}:
	default:
	}
	return j, nil
}

// insert stores a new job, with the request's reply when the store can
// keep both in one transaction.
func (r *Runner) insert(ctx context.Context, j Job, rep IdemReply) error {
	if is, ok := r.store.(IdemJobStore); ok && rep.Idem != nil && rep.Result != nil {
		return is.CreateJobIdem(ctx, j, rep.Idem, rep.Result(j))
	}
	return r.store.CreateJob(ctx, j)
}

// StartImport validates and queues an import.
func (r *Runner) StartImport(ctx context.Context, c core.Caller, repo string, p ImportParams) (Job, error) {
	return r.StartImportIdem(ctx, c, repo, p, IdemReply{})
}

// StartImportIdem is StartImport that also stores the request's reply with
// the job (see IdemJobStore).
func (r *Runner) StartImportIdem(ctx context.Context, c core.Caller, repo string, p ImportParams, rep IdemReply) (Job, error) {
	p.RemoteURL = NormalizeRemote(p.RemoteURL)
	if err := ValidateRemote(p.RemoteURL, false); err != nil {
		return Job{}, err
	}
	if p.Branch != "" {
		if err := ValidateBranch(p.Branch); err != nil {
			return Job{}, err
		}
	}
	return r.create(ctx, c, JobImport, repo, p, rep)
}

// StartExport validates and queues an export.
func (r *Runner) StartExport(ctx context.Context, c core.Caller, repo string, p ExportParams) (Job, error) {
	return r.StartExportIdem(ctx, c, repo, p, IdemReply{})
}

// StartExportIdem is StartExport that also stores the request's reply with
// the job (see IdemJobStore).
func (r *Runner) StartExportIdem(ctx context.Context, c core.Caller, repo string, p ExportParams, rep IdemReply) (Job, error) {
	if p.Remote != "" {
		p.Remote = NormalizeRemote(p.Remote)
		if err := ValidateRemote(p.Remote, true); err != nil {
			return Job{}, err
		}
	}
	return r.create(ctx, c, JobExport, repo, p, rep)
}

// Job returns a job; admin only, like the endpoints.
func (r *Runner) Job(ctx context.Context, c core.Caller, id string) (Job, error) {
	if err := requireAdmin(c); err != nil {
		return Job{}, err
	}
	return r.store.GetJob(ctx, id)
}

// RunOnce claims and runs one job. ran = false when the queue is empty. The
// job's own failure is recorded on the job, not returned.
//
// While the job runs, a separate goroutine renews its lease every
// renewEvery, so a fetch or push that makes no progress for longer than the
// lease does not get the job taken over. If the lease is lost anyway (this
// process stalled past it), the job's context is cancelled, nothing more is
// written for it, and RunOnce returns ErrLeaseLost: the new holder owns the
// job and its result.
func (r *Runner) RunOnce(ctx context.Context) (ran bool, err error) {
	j, ok, err := r.store.ClaimJob(ctx, r.now().UTC(), r.holder)
	if err != nil || !ok {
		return false, err
	}
	jctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var lost sync.Once
	lostCh := make(chan struct{})
	onLost := func() { lost.Do(func() { close(lostCh); cancel() }) }
	renewDone := make(chan struct{})
	go func() {
		defer close(renewDone)
		r.keepLease(jctx, j.ID, onLost)
	}()

	result, jerr := r.executeLeased(jctx, j, onLost)
	cancel()
	<-renewDone
	select {
	case <-lostCh:
		return true, ErrLeaseLost
	default:
	}
	now := r.now().UTC()
	// The outcome is written even when ctx ended meanwhile: a job that
	// finished must not run again elsewhere.
	fctx := context.WithoutCancel(ctx)
	if jerr != nil && ctx.Err() != nil {
		// Stopping (rolling restart): the job did not finish; hand it to
		// another instance now rather than when the lease runs out.
		if y, ok := r.store.(JobYielder); ok {
			if err := y.YieldJob(fctx, j.ID, r.holder, now); err != nil && !errors.Is(err, ErrLeaseLost) {
				return true, err
			}
		}
		return true, ctx.Err()
	}
	if jerr != nil {
		code, msg := jobError(jerr)
		return true, r.store.FinishJob(fctx, j.ID, r.holder, JobFailed, result, code, msg, now)
	}
	return true, r.store.FinishJob(fctx, j.ID, r.holder, JobSucceeded, result, "", "", now)
}

// keepLease renews the job's lease until ctx ends; on ErrLeaseLost it calls
// lost and stops. Other errors (store briefly down) are retried next tick.
//
// On shutdown (ctx cancelled) the lease is not released: the job is
// handed out again once it runs out, as with updated_at before leases.
func (r *Runner) keepLease(ctx context.Context, id string, lost func()) {
	every := r.renewEvery
	if every <= 0 {
		every = DefaultLeaseRenew
	}
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if err := r.store.RenewJob(ctx, id, r.holder, r.now().UTC()); errors.Is(err, ErrLeaseLost) {
				lost()
				return
			}
		}
	}
}

// Run processes jobs until ctx is done. When idle it waits for a job queued
// by this Runner or, for jobs queued by other instances, the poll interval.
func (r *Runner) Run(ctx context.Context, interval time.Duration) error {
	for {
		ran, err := r.RunOnce(ctx)
		if err != nil && ctx.Err() == nil && !errors.Is(err, ErrLeaseLost) {
			// Store trouble: back off and try again. A lost lease is not:
			// another instance has the job, so look for the next one now.
			ran = false
		}
		if ran {
			continue
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-r.wake:
		case <-time.After(interval):
		}
	}
}

func (r *Runner) execute(ctx context.Context, j Job) (json.RawMessage, error) {
	return r.executeLeased(ctx, j, nil)
}

// executeLeased runs j; lost (may be nil) is called when recording progress
// finds the lease gone.
func (r *Runner) executeLeased(ctx context.Context, j Job, lost func()) (json.RawMessage, error) {
	c, err := r.caller(ctx, j)
	if err != nil {
		return nil, err
	}
	progress := func(v any) {
		if raw, err := json.Marshal(v); err == nil {
			if err := r.store.UpdateProgress(ctx, j.ID, r.holder, raw, r.now().UTC()); errors.Is(err, ErrLeaseLost) && lost != nil {
				lost()
			}
		}
	}
	switch j.Kind {
	case JobImport:
		var p ImportParams
		if err := json.Unmarshal(j.Params, &p); err != nil {
			return nil, err
		}
		req := ImportRequest{Repo: j.Repo, RemoteURL: p.RemoteURL, Branch: p.Branch,
			Progress: func(ip ImportProgress) { progress(ip) }}
		if len(j.Progress) > 0 {
			// A restarted job resumes after the last imported commit (12.2).
			var ip ImportProgress
			if json.Unmarshal(j.Progress, &ip) == nil && ip.LastGitSHA != "" {
				if id, err := ParseSHA(ip.LastGitSHA); err == nil {
					req.Resume = &id
				}
			}
		}
		res, err := r.bridge.Import(ctx, c, req)
		raw, _ := json.Marshal(res)
		return raw, err
	case JobExport:
		var p ExportParams
		if err := json.Unmarshal(j.Params, &p); err != nil {
			return nil, err
		}
		res, err := r.bridge.Export(ctx, c, ExportRequest{Repo: j.Repo, Push: p.Push, Remote: p.Remote,
			Progress: func(ep ExportProgress) { progress(ep) }})
		raw, _ := json.Marshal(res)
		return raw, err
	}
	return nil, errors.New("gitbridge: unknown job kind")
}

// jobError maps an error to bridge_jobs.error_code / error. Bridge-specific
// failures have no code of their own yet and are INTERNAL with a message.
func jobError(err error) (apierr.Code, string) {
	var ce *core.Error
	if errors.As(err, &ce) {
		return ce.Code, ce.Message
	}
	return apierr.Internal, err.Error()
}

// MemJobStore is an in-memory JobStore for tests and single-process setups.
// Leases work as in the PG store, with TTL as their length.
type MemJobStore struct {
	mu     sync.Mutex
	jobs   map[string]*Job
	leases map[string]memJobLease
	// TTL is how long a lease lasts; DefaultMemLeaseTTL when zero.
	TTL time.Duration
}

type memJobLease struct {
	holder string
	until  time.Time
}

// DefaultMemLeaseTTL is MemJobStore's lease length when TTL is zero.
const DefaultMemLeaseTTL = 10 * time.Minute

// NewMemJobStore returns an empty store.
func NewMemJobStore() *MemJobStore {
	return &MemJobStore{jobs: map[string]*Job{}, leases: map[string]memJobLease{}}
}

// LeaseTTL: see LeaseTTLer.
func (m *MemJobStore) LeaseTTL() time.Duration {
	if m.TTL > 0 {
		return m.TTL
	}
	return DefaultMemLeaseTTL
}

// live reports whether job id has an unexpired lease at now. Caller holds mu.
func (m *MemJobStore) live(id string, now time.Time) bool {
	l, ok := m.leases[id]
	return ok && now.Before(l.until)
}

// held checks that holder holds job id's lease (expired or not, as long as
// nobody took it over). Caller holds mu.
func (m *MemJobStore) held(id, holder string) error {
	if _, ok := m.jobs[id]; !ok {
		return &core.Error{Code: apierr.NotFound, Message: "job not found"}
	}
	if l, ok := m.leases[id]; !ok || l.holder != holder {
		return ErrLeaseLost
	}
	return nil
}

func (m *MemJobStore) CreateJob(_ context.Context, j Job) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.jobs[j.ID]; ok {
		return &core.Error{Code: apierr.AlreadyExists, Message: "job exists"}
	}
	cp := j
	m.jobs[j.ID] = &cp
	return nil
}

func (m *MemJobStore) GetJob(_ context.Context, id string) (Job, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	j, ok := m.jobs[id]
	if !ok {
		return Job{}, &core.Error{Code: apierr.NotFound, Message: "job not found"}
	}
	return *j, nil
}

func (m *MemJobStore) ClaimJob(_ context.Context, now time.Time, holder string) (Job, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	busy := map[string]bool{}
	var queued []*Job
	for _, j := range m.jobs {
		switch {
		case j.State == JobRunning && m.live(j.ID, now):
			busy[j.Repo] = true
		case j.State == JobQueued, j.State == JobRunning:
			// a running job whose lease ran out is runnable again
			queued = append(queued, j)
		}
	}
	sort.Slice(queued, func(a, b int) bool {
		if !queued[a].CreatedAt.Equal(queued[b].CreatedAt) {
			return queued[a].CreatedAt.Before(queued[b].CreatedAt)
		}
		return queued[a].ID < queued[b].ID
	})
	for _, j := range queued {
		if busy[j.Repo] {
			continue
		}
		j.State = JobRunning
		if j.StartedAt == nil {
			t := now
			j.StartedAt = &t
		}
		j.UpdatedAt = now
		m.leases[j.ID] = memJobLease{holder: holder, until: now.Add(m.LeaseTTL())}
		return *j, true, nil
	}
	return Job{}, false, nil
}

func (m *MemJobStore) RenewJob(_ context.Context, id, holder string, now time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.held(id, holder); err != nil {
		return err
	}
	m.leases[id] = memJobLease{holder: holder, until: now.Add(m.LeaseTTL())}
	return nil
}

func (m *MemJobStore) UpdateProgress(_ context.Context, id, holder string, progress json.RawMessage, now time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.held(id, holder); err != nil {
		return err
	}
	m.leases[id] = memJobLease{holder: holder, until: now.Add(m.LeaseTTL())}
	j := m.jobs[id]
	j.Progress = append(json.RawMessage(nil), progress...)
	j.UpdatedAt = now
	return nil
}

func (m *MemJobStore) FinishJob(_ context.Context, id, holder string, state JobState, result json.RawMessage, code apierr.Code, msg string, now time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.held(id, holder); err != nil {
		return err
	}
	delete(m.leases, id)
	j := m.jobs[id]
	j.State, j.Result, j.ErrorCode, j.Error = state, result, code, msg
	t := now
	j.FinishedAt = &t
	j.UpdatedAt = now
	return nil
}

// YieldJob: see JobYielder.
func (m *MemJobStore) YieldJob(_ context.Context, id, holder string, now time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.held(id, holder); err != nil {
		return err
	}
	m.leases[id] = memJobLease{holder: holder, until: now}
	return nil
}

// Requeue makes a running job's lease run out now, as if its owner had
// stopped renewing (used in tests of resume and takeover).
func (m *MemJobStore) Requeue(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if l, ok := m.leases[id]; ok {
		l.until = time.Time{}
		m.leases[id] = l
	}
}
