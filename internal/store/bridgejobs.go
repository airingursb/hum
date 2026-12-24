package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
	"github.com/airingursb/hum/internal/gitbridge"
)

// claimLock is the transaction-level advisory lock ClaimJob takes so two
// humd instances never both start a job of the same repo (the ASCII of
// "humbrjob").
const claimLock int64 = 0x68756d62726a6f62

// DefaultJobStaleAfter is how long a job lease lasts: a running job whose
// holder has not renewed for this long is taken over by another instance
// and resumed (12.2). Initial value. The Runner renews every third of it.
const DefaultJobStaleAfter = 10 * time.Minute

// JobStore is gitbridge.JobStore on bridge_jobs. Jobs carry the repo by
// name; the table keeps repo_id, so every statement joins repos.
//
// Who owns a running job is the leases row gitbridge.JobLeaseName(id)
// (6.8): ClaimJob writes it, RenewJob and UpdateProgress extend it, and
// UpdateProgress and FinishJob only write when the caller still holds it.
// A running job without a lease row (claimed before leases were used) is
// treated as before: its owner is gone once updated_at is staleAfter old.
//
// Lease times come from the callers' clocks (the now arguments), like
// updated_at always has, so tests can drive them. Instances must keep their
// clocks within about two thirds of staleAfter of each other: a Runner
// renews every third of it, and a faster clock elsewhere sees the lease end
// that much early.
type JobStore struct {
	pool  *pgxpool.Pool
	stale time.Duration
}

var _ gitbridge.JobStore = (*JobStore)(nil)

// NewJobStore returns the store. staleAfter 0 means DefaultJobStaleAfter.
func NewJobStore(pool *pgxpool.Pool, staleAfter time.Duration) *JobStore {
	if staleAfter <= 0 {
		staleAfter = DefaultJobStaleAfter
	}
	return &JobStore{pool: pool, stale: staleAfter}
}

var (
	_ gitbridge.IdemJobStore = (*JobStore)(nil)
	_ gitbridge.LeaseTTLer   = (*JobStore)(nil)
	_ gitbridge.JobYielder   = (*JobStore)(nil)
)

// LeaseTTL: see gitbridge.LeaseTTLer.
func (s *JobStore) LeaseTTL() time.Duration { return s.stale }

// CreateJob inserts a queued job; NOT_FOUND when the repo does not exist,
// ALREADY_EXISTS for a duplicate id.
func (s *JobStore) CreateJob(ctx context.Context, j gitbridge.Job) error {
	return createJob(ctx, s.pool, j)
}

// CreateJobIdem: see gitbridge.IdemJobStore. The job row and the reply to
// the request that queued it commit together (D21), so a retry with the
// same Idempotency-Key finds the reply and never queues a second job.
func (s *JobStore) CreateJobIdem(ctx context.Context, j gitbridge.Job, idem *core.Idempotency, result any) error {
	status, body, ok, err := idemReply(idem, result)
	if err != nil {
		return err
	}
	if !ok {
		return s.CreateJob(ctx, j)
	}
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := createJob(ctx, tx, j); err != nil {
			return err
		}
		return FinishIdempotency(ctx, tx, idem.ScopeHash, status, body)
	})
}

func createJob(ctx context.Context, q Querier, j gitbridge.Job) error {
	tag, err := q.Exec(ctx, `
		INSERT INTO bridge_jobs (job_id, kind, repo_id, state, params, progress, result, error_code, error,
			created_by, key_id, created_at, started_at, finished_at, updated_at)
		SELECT $1, $2, r.repo_id, $3, $4::jsonb, $5::jsonb, $6::jsonb, $7, $8, $9, $10, $11, $12, $13, $14
		FROM repos r WHERE r.name = $15
		ON CONFLICT (job_id) DO NOTHING`,
		j.ID, int16(j.Kind), int16(j.State), jsonText(j.Params), jsonOrNull(j.Progress), jsonOrNull(j.Result),
		nullString(string(j.ErrorCode)), nullString(j.Error), j.CreatedBy, j.KeyID, j.CreatedAt.UTC(),
		j.StartedAt, j.FinishedAt, j.UpdatedAt.UTC(), j.Repo)
	if err != nil {
		return fmt.Errorf("store: create job: %w", err)
	}
	if tag.RowsAffected() == 1 {
		return nil
	}
	var exists bool
	if err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM bridge_jobs WHERE job_id = $1)`, j.ID).Scan(&exists); err != nil {
		return fmt.Errorf("store: create job: %w", err)
	}
	if exists {
		return &core.Error{Code: apierr.AlreadyExists, Message: "job " + j.ID + " exists"}
	}
	return &core.Error{Code: apierr.NotFound, Message: "repo " + j.Repo + " not found"}
}

const jobCols = `j.job_id, j.kind, r.name, j.state, j.params::text, j.progress::text, j.result::text, j.error_code, j.error,
	j.created_by, j.key_id, j.created_at, j.started_at, j.finished_at, j.updated_at`

// GetJob: see gitbridge.JobStore.
func (s *JobStore) GetJob(ctx context.Context, id string) (gitbridge.Job, error) {
	j, err := scanJob(s.pool.QueryRow(ctx, `SELECT `+jobCols+` FROM bridge_jobs j JOIN repos r USING (repo_id) WHERE j.job_id = $1`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return j, &core.Error{Code: apierr.NotFound, Message: "job not found"}
	}
	if err != nil {
		return j, fmt.Errorf("store: get job: %w", err)
	}
	return j, nil
}

// ClaimJob: see gitbridge.JobStore. It takes the oldest queued job, or a
// running one whose lease ran out (its process died or stalled; the runner
// resumes from progress), of a repo with no other live running job, and
// gives holder the job's lease. An advisory lock serialises claims across
// instances.
func (s *JobStore) ClaimJob(ctx context.Context, now time.Time, holder string) (gitbridge.Job, bool, error) {
	var out gitbridge.Job
	found := false
	now = now.UTC()
	staleBefore := now.Add(-s.stale)
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, claimLock); err != nil {
			return err
		}
		var id string
		// A running job is live while its lease is unexpired; without a
		// lease row (pre-lease claim), while updated_at is recent.
		err := tx.QueryRow(ctx, `
			SELECT c.job_id FROM bridge_jobs c
			LEFT JOIN leases l ON l.name = 'bridge:' || c.job_id
			WHERE (c.state = 1 OR (c.state = 2 AND (l.until <= $2 OR (l.name IS NULL AND c.updated_at < $1))))
			  AND NOT EXISTS (SELECT 1 FROM bridge_jobs o
			                  LEFT JOIN leases ol ON ol.name = 'bridge:' || o.job_id
			                  WHERE o.repo_id = c.repo_id AND o.job_id <> c.job_id AND o.state = 2
			                    AND (ol.until > $2 OR (ol.name IS NULL AND o.updated_at >= $1)))
			ORDER BY c.created_at, c.job_id
			LIMIT 1`, staleBefore, now).Scan(&id)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		// Lease row before job row, the same order as renew and FinishJob,
		// so a takeover racing the old holder cannot deadlock.
		if _, err := tx.Exec(ctx, `
			INSERT INTO leases AS l (name, holder, until) VALUES ($1, $2, $3)
			ON CONFLICT (name) DO UPDATE SET holder = EXCLUDED.holder, until = EXCLUDED.until, version = l.version + 1`,
			gitbridge.JobLeaseName(id), holder, now.Add(s.stale)); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE bridge_jobs SET state = 2, started_at = coalesce(started_at, $2), updated_at = $2
			WHERE job_id = $1`, id, now); err != nil {
			return err
		}
		out, err = scanJob(tx.QueryRow(ctx, `SELECT `+jobCols+` FROM bridge_jobs j JOIN repos r USING (repo_id) WHERE j.job_id = $1`, id))
		found = err == nil
		return err
	})
	if err != nil {
		return gitbridge.Job{}, false, fmt.Errorf("store: claim job: %w", err)
	}
	return out, found, nil
}

// YieldJob: see gitbridge.JobYielder. The lease row stays, ending now, so
// ClaimJob sees a running job whose lease ran out and resumes it.
func (s *JobStore) YieldJob(ctx context.Context, id, holder string, now time.Time) error {
	tag, err := s.pool.Exec(ctx, `UPDATE leases SET until = $3, version = version + 1 WHERE name = $1 AND holder = $2`,
		gitbridge.JobLeaseName(id), holder, now.UTC())
	if err != nil {
		return fmt.Errorf("store: yield job: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return gitbridge.ErrLeaseLost
	}
	return nil
}

// RenewJob: see gitbridge.JobStore.
func (s *JobStore) RenewJob(ctx context.Context, id, holder string, now time.Time) error {
	if err := s.renew(ctx, s.pool, id, holder, now.UTC()); err != nil {
		return fmt.Errorf("store: renew job: %w", err)
	}
	return nil
}

// renew extends holder's lease on job id; ErrLeaseLost when someone else
// holds it (or nobody does), NOT_FOUND for an unknown job.
func (s *JobStore) renew(ctx context.Context, q Querier, id, holder string, now time.Time) error {
	tag, err := q.Exec(ctx, `UPDATE leases SET until = $3, version = version + 1 WHERE name = $1 AND holder = $2`,
		gitbridge.JobLeaseName(id), holder, now.Add(s.stale))
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 1 {
		return nil
	}
	return s.notHeld(ctx, q, id)
}

// notHeld is the error for a lease operation that matched no row.
func (s *JobStore) notHeld(ctx context.Context, q Querier, id string) error {
	var exists bool
	if err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM bridge_jobs WHERE job_id = $1)`, id).Scan(&exists); err != nil {
		return err
	}
	if !exists {
		return &core.Error{Code: apierr.NotFound, Message: "job not found"}
	}
	return gitbridge.ErrLeaseLost
}

// UpdateProgress: see gitbridge.JobStore. Renewing the lease and writing
// progress commit together, so a holder that lost the job writes nothing.
func (s *JobStore) UpdateProgress(ctx context.Context, id, holder string, progress json.RawMessage, now time.Time) error {
	now = now.UTC()
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := s.renew(ctx, tx, id, holder, now); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE bridge_jobs SET progress = $2::jsonb, updated_at = $3 WHERE job_id = $1`,
			id, jsonOrNull(progress), now)
		return err
	})
	if err != nil {
		return fmt.Errorf("store: job progress: %w", err)
	}
	return nil
}

// FinishJob: see gitbridge.JobStore. Dropping the lease and writing the
// outcome commit together; a holder that lost the job writes nothing.
func (s *JobStore) FinishJob(ctx context.Context, id, holder string, state gitbridge.JobState, result json.RawMessage, code apierr.Code, msg string, now time.Time) error {
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `DELETE FROM leases WHERE name = $1 AND holder = $2`, gitbridge.JobLeaseName(id), holder)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return s.notHeld(ctx, tx, id)
		}
		_, err = tx.Exec(ctx, `UPDATE bridge_jobs SET state = $2, result = $3::jsonb, error_code = $4, error = $5,
			finished_at = $6, updated_at = $6 WHERE job_id = $1`,
			id, int16(state), jsonOrNull(result), nullString(string(code)), nullString(msg), now.UTC())
		return err
	})
	if err != nil {
		return fmt.Errorf("store: finish job: %w", err)
	}
	return nil
}

func scanJob(r pgx.Row) (gitbridge.Job, error) {
	var (
		j                        gitbridge.Job
		kind, state              int16
		params                   string
		progress, result, code   *string
		msg                      *string
		started, finished, mtime *time.Time
	)
	if err := r.Scan(&j.ID, &kind, &j.Repo, &state, &params, &progress, &result, &code, &msg,
		&j.CreatedBy, &j.KeyID, &j.CreatedAt, &started, &finished, &mtime); err != nil {
		return j, err
	}
	j.Kind, j.State = gitbridge.JobKind(kind), gitbridge.JobState(state)
	j.Params = json.RawMessage(params)
	if progress != nil {
		j.Progress = json.RawMessage(*progress)
	}
	if result != nil {
		j.Result = json.RawMessage(*result)
	}
	if code != nil {
		j.ErrorCode = apierr.Code(*code)
	}
	if msg != nil {
		j.Error = *msg
	}
	j.StartedAt, j.FinishedAt = started, finished
	if mtime != nil {
		j.UpdatedAt = *mtime
	}
	return j, nil
}

// jsonOrNull is a JSON value for a nullable jsonb column; empty or the JSON
// null means SQL NULL.
func jsonOrNull(m json.RawMessage) *string {
	if len(m) == 0 || string(m) == "null" {
		return nil
	}
	s := string(m)
	return &s
}
