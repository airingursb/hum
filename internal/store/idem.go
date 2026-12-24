package store

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/airingursb/hum/internal/api"
	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

// PGOption configures the PostgreSQL stores.
type PGOption func(*pgOptions)

type pgOptions struct {
	now    func() time.Time
	policy core.PolicyReader // WithPolicy; read by KeyAccess only
	log    *slog.Logger      // WithLogger; read by KeyAccess only
}

// WithClock makes a store compare leases and ages against now instead of
// the database clock (tests). Production leaves it unset so every humd
// instance uses PostgreSQL's now().
func WithClock(now func() time.Time) PGOption {
	return func(o *pgOptions) { o.now = now }
}

func newPGOptions(opts []PGOption) pgOptions {
	var o pgOptions
	for _, f := range opts {
		f(&o)
	}
	return o
}

// at is the $n argument for "coalesce($n::timestamptz, now())": nil means
// the database clock.
func (o pgOptions) at() *time.Time {
	if o.now == nil {
		return nil
	}
	t := o.now().UTC().Truncate(time.Microsecond)
	return &t
}

// IdemStore is api.IdemStore on the idempotency_keys table (6.7, 7.7). The
// response body is stored as raw bytes (migration 0002), so a replay is
// byte-identical.
type IdemStore struct {
	pool *pgxpool.Pool
	o    pgOptions
}

var _ api.IdemStore = (*IdemStore)(nil)

// NewIdemStore returns the store.
func NewIdemStore(pool *pgxpool.Pool, opts ...PGOption) *IdemStore {
	return &IdemStore{pool: pool, o: newPGOptions(opts)}
}

const idemCols = `scope_hash, principal, method, route, idem_key, request_sha256, state,
	locked_until, status_code, response, created_at`

// Reserve: see api.IdemStore. Each step is one statement; PostgreSQL
// re-checks an UPDATE's WHERE after taking the row lock, so of two
// concurrent takeovers only one matches.
func (s *IdemStore) Reserve(ctx context.Context, rec api.IdemRecord, lease time.Duration) (api.IdemRecord, bool, error) {
	leaseUS := lease.Microseconds()
	ttlUS := core.IdempotencyTTL.Microseconds()
	for attempt := 0; attempt < 5; attempt++ {
		at := s.o.at()

		// 1. New row.
		got, err := scanIdem(s.pool.QueryRow(ctx, `
			INSERT INTO idempotency_keys (scope_hash, principal, method, route, idem_key, request_sha256,
				state, locked_until, created_at)
			VALUES ($1, $2, $3, $4, $5, $6, 1,
				coalesce($7::timestamptz, now()) + $8::bigint * interval '1 microsecond',
				coalesce($7::timestamptz, now()))
			ON CONFLICT (scope_hash) DO NOTHING
			RETURNING `+idemCols,
			rec.ScopeHash, rec.Principal, rec.Method, rec.Route, rec.Key, rec.RequestSHA256, at, leaseUS))
		if err == nil {
			return got, true, nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return api.IdemRecord{}, false, fmt.Errorf("store: idem reserve: %w", err)
		}

		// 2. A row older than the retention counts as absent: replace it.
		got, err = scanIdem(s.pool.QueryRow(ctx, `
			UPDATE idempotency_keys SET
				principal = $2, method = $3, route = $4, idem_key = $5, request_sha256 = $6,
				state = 1,
				locked_until = coalesce($7::timestamptz, now()) + $8::bigint * interval '1 microsecond',
				status_code = NULL, response = NULL,
				created_at = coalesce($7::timestamptz, now())
			WHERE scope_hash = $1
			  AND created_at < coalesce($7::timestamptz, now()) - $9::bigint * interval '1 microsecond'
			RETURNING `+idemCols,
			rec.ScopeHash, rec.Principal, rec.Method, rec.Route, rec.Key, rec.RequestSHA256, at, leaseUS, ttlUS))
		if err == nil {
			return got, true, nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return api.IdemRecord{}, false, fmt.Errorf("store: idem reserve: %w", err)
		}

		// 3. Same request, previous holder's lease expired: take it over.
		got, err = scanIdem(s.pool.QueryRow(ctx, `
			UPDATE idempotency_keys SET
				locked_until = coalesce($3::timestamptz, now()) + $4::bigint * interval '1 microsecond'
			WHERE scope_hash = $1 AND state = 1 AND request_sha256 = $2
			  AND locked_until < coalesce($3::timestamptz, now())
			RETURNING `+idemCols,
			rec.ScopeHash, rec.RequestSHA256, at, leaseUS))
		if err == nil {
			return got, true, nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return api.IdemRecord{}, false, fmt.Errorf("store: idem reserve: %w", err)
		}

		// 4. Someone else's row: return it unchanged.
		got, err = scanIdem(s.pool.QueryRow(ctx,
			`SELECT `+idemCols+` FROM idempotency_keys WHERE scope_hash = $1`, rec.ScopeHash))
		if err == nil {
			return got, false, nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return api.IdemRecord{}, false, fmt.Errorf("store: idem reserve: %w", err)
		}
		// Released between our statements: start over.
	}
	return api.IdemRecord{}, false, errors.New("store: idem reserve: row kept changing")
}

// Complete stores the final result of a row this holder still owns.
func (s *IdemStore) Complete(ctx context.Context, scopeHash []byte, lockedUntil time.Time, status int, body []byte) error {
	_, err := s.pool.Exec(ctx, `
		UPDATE idempotency_keys SET state = 2, locked_until = NULL, status_code = $3, response = $4
		WHERE scope_hash = $1 AND state = 1 AND locked_until = $2`,
		scopeHash, lockedUntil, int16(status), body)
	if err != nil {
		return fmt.Errorf("store: idem complete: %w", err)
	}
	return nil
}

// Release deletes a placeholder this holder still owns.
func (s *IdemStore) Release(ctx context.Context, scopeHash []byte, lockedUntil time.Time) error {
	_, err := s.pool.Exec(ctx,
		`DELETE FROM idempotency_keys WHERE scope_hash = $1 AND state = 1 AND locked_until = $2`,
		scopeHash, lockedUntil)
	if err != nil {
		return fmt.Errorf("store: idem release: %w", err)
	}
	return nil
}

// Renew moves the lease of a placeholder this holder still owns.
func (s *IdemStore) Renew(ctx context.Context, scopeHash []byte, lockedUntil time.Time, lease time.Duration) (time.Time, bool, error) {
	var until time.Time
	err := s.pool.QueryRow(ctx, `
		UPDATE idempotency_keys SET locked_until = coalesce($3::timestamptz, now()) + $4::bigint * interval '1 microsecond'
		WHERE scope_hash = $1 AND state = 1 AND locked_until = $2
		RETURNING locked_until`,
		scopeHash, lockedUntil, s.o.at(), lease.Microseconds()).Scan(&until)
	if errors.Is(err, pgx.ErrNoRows) {
		return time.Time{}, false, nil
	}
	if err != nil {
		return time.Time{}, false, fmt.Errorf("store: idem renew: %w", err)
	}
	return until, true, nil
}

// FinishIdempotency is what core calls inside its business transaction
// (D21): it stores the final (status, body) of the placeholder the HTTP layer
// reserved. idem.Encode's bytes go in unchanged. The HTTP layer's Complete
// afterwards is then a no-op.
//
// Like core's own write, the update must hit the one in-progress row: zero
// rows means another request with the same key finished first (it took
// over this one's lease), so this transaction must not commit its change a
// second time. It then fails with IDEM_IN_PROGRESS and the client's retry
// gets the stored result.
func FinishIdempotency(ctx context.Context, q Querier, scopeHash []byte, status int, body []byte) error {
	tag, err := q.Exec(ctx, `
		UPDATE idempotency_keys SET state = 2, locked_until = NULL, status_code = $2, response = $3
		WHERE scope_hash = $1 AND state = 1`,
		scopeHash, int16(status), body)
	if err != nil {
		return fmt.Errorf("store: idem finish: %w", err)
	}
	if tag.RowsAffected() != 1 {
		return &core.Error{Code: apierr.IdemInProgress, Message: "another request with this idempotency key already finished; retry to get its result"}
	}
	return nil
}

// idemReply renders the reply a successful write stores under its
// Idempotency-Key: idem.Encode(result, nil), the same bytes the HTTP layer
// sends (D21, D37). ok = false when there is no placeholder to fill (nil
// idem, as for callers other than internal/api) or the status is not 2xx.
// Stores that are not core call it before their transaction and then
// FinishIdempotency inside it.
func idemReply(idem *core.Idempotency, result any) (status int, body []byte, ok bool, err error) {
	if idem == nil || idem.Encode == nil || len(idem.ScopeHash) == 0 {
		return 0, nil, false, nil
	}
	status, body, err = idem.Encode(result, nil)
	if err != nil {
		return 0, nil, false, fmt.Errorf("store: encode idempotent reply: %w", err)
	}
	return status, body, status >= 200 && status < 300, nil
}

// PurgeIdempotency deletes records older than core.IdempotencyTTL (D1), for
// the daily clean-up job (lease "gc:idempotency"). It returns how many rows
// went.
func (s *IdemStore) PurgeIdempotency(ctx context.Context) (int64, error) {
	tag, err := s.pool.Exec(ctx, `
		DELETE FROM idempotency_keys
		WHERE created_at < coalesce($1::timestamptz, now()) - $2::bigint * interval '1 microsecond'`,
		s.o.at(), core.IdempotencyTTL.Microseconds())
	if err != nil {
		return 0, fmt.Errorf("store: idem purge: %w", err)
	}
	return tag.RowsAffected(), nil
}

func scanIdem(row pgx.Row) (api.IdemRecord, error) {
	var (
		r      api.IdemRecord
		state  int16
		locked *time.Time
		status *int16
	)
	err := row.Scan(&r.ScopeHash, &r.Principal, &r.Method, &r.Route, &r.Key, &r.RequestSHA256,
		&state, &locked, &status, &r.Response, &r.CreatedAt)
	if err != nil {
		return api.IdemRecord{}, err
	}
	r.State = api.IdemState(state)
	if locked != nil {
		r.LockedUntil = *locked
	}
	if status != nil {
		r.StatusCode = int(*status)
	}
	return r, nil
}
