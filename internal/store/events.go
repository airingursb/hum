package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/airingursb/hum/internal/core"
	"github.com/airingursb/hum/internal/events"
)

// EventsChannel is the LISTEN/NOTIFY channel for new outbox rows (6.7, 8.4).
// The payload is the event_id in decimal.
const EventsChannel = "hum_events"

// outboxLock is the transaction-level advisory lock AppendOutbox takes
// before allocating an event_id (the ASCII of "humoutbx").
const outboxLock int64 = 0x68756d6f75746278

// EventStore is events.Store on the outbox, webhooks and leases tables, plus
// the writes the webhook API and core make on them.
type EventStore struct {
	pool *pgxpool.Pool
	o    pgOptions
}

var _ events.Store = (*EventStore)(nil)

// NewEventStore returns the store.
func NewEventStore(pool *pgxpool.Pool, opts ...PGOption) *EventStore {
	return &EventStore{pool: pool, o: newPGOptions(opts)}
}

// AppendOutbox inserts one event inside the business transaction tx and
// queues pg_notify('hum_events', event_id), which PostgreSQL sends on commit
// (6.7). It fills EventID (and CreatedAt, Schema when zero) and returns the
// row.
//
// Ordering: event_id comes from an identity column, so two transactions
// could take ids 10 and 11 and commit 11 first; a reader would then move a
// webhook cursor past 10 before 10 is visible and never deliver it. To keep
// "every id below a visible id is final", AppendOutbox first takes a
// transaction-level advisory lock, so event-writing transactions take ids
// and commit one at a time from that point on. Call it as late as possible
// in the transaction; if the transaction also locks audit_chain_head, take
// that lock first in every transaction so the two locks are always taken in
// the same order.
func AppendOutbox(ctx context.Context, tx pgx.Tx, ev events.OutboxEvent) (events.OutboxEvent, error) {
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, outboxLock); err != nil {
		return ev, fmt.Errorf("store: outbox lock: %w", err)
	}
	if ev.Schema == 0 {
		ev.Schema = 1
	}
	if ev.Prefixes == nil {
		ev.Prefixes = []string{}
	}
	var created *time.Time
	if !ev.CreatedAt.IsZero() {
		c := ev.CreatedAt.UTC()
		created = &c
	}
	err := tx.QueryRow(ctx, `
		INSERT INTO outbox (type, schema, ref_id, seq, draft_id, prefixes, paths, actor, payload, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8::jsonb, $9::jsonb, coalesce($10::timestamptz, now()))
		RETURNING event_id, created_at`,
		string(ev.Type), ev.Schema, ev.RefID, ev.Seq, nullString(ev.DraftID), ev.Prefixes, ev.Paths,
		jsonText(ev.Actor), jsonText(ev.Payload), created,
	).Scan(&ev.EventID, &ev.CreatedAt)
	if err != nil {
		return ev, fmt.Errorf("store: outbox insert: %w", err)
	}
	if _, err := tx.Exec(ctx, `SELECT pg_notify($1, $2)`, EventsChannel, strconv.FormatInt(ev.EventID, 10)); err != nil {
		return ev, fmt.Errorf("store: outbox notify: %w", err)
	}
	return ev, nil
}

// Append runs AppendOutbox in a transaction of its own (tests, tools).
func (s *EventStore) Append(ctx context.Context, ev events.OutboxEvent) (events.OutboxEvent, error) {
	var out events.OutboxEvent
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		var err error
		out, err = AppendOutbox(ctx, tx, ev)
		return err
	})
	return out, err
}

const outboxCols = `event_id, type, schema, ref_id, seq, draft_id, prefixes, paths, actor::text, payload::text, created_at`

// OutboxAfter: see events.Store.
func (s *EventStore) OutboxAfter(ctx context.Context, after int64, limit int) ([]events.OutboxEvent, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT `+outboxCols+` FROM outbox WHERE event_id > $1 ORDER BY event_id LIMIT $2`, after, limit)
	if err != nil {
		return nil, fmt.Errorf("store: outbox read: %w", err)
	}
	out, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (events.OutboxEvent, error) {
		var (
			ev             events.OutboxEvent
			typ            string
			draft          *string
			actor, payload string
		)
		if err := r.Scan(&ev.EventID, &typ, &ev.Schema, &ev.RefID, &ev.Seq, &draft, &ev.Prefixes, &ev.Paths,
			&actor, &payload, &ev.CreatedAt); err != nil {
			return ev, err
		}
		ev.Type = core.EventType(typ)
		if draft != nil {
			ev.DraftID = *draft
		}
		ev.Actor = json.RawMessage(actor)
		ev.Payload = json.RawMessage(payload)
		return ev, nil
	})
	if err != nil {
		return nil, fmt.Errorf("store: outbox read: %w", err)
	}
	return out, nil
}

// MaxEventID is the newest committed event_id (0 when empty); a new webhook's
// cursor starts there (no backfill, 15.4).
func (s *EventStore) MaxEventID(ctx context.Context) (int64, error) {
	var id int64
	if err := s.pool.QueryRow(ctx, `SELECT coalesce(max(event_id), 0) FROM outbox`).Scan(&id); err != nil {
		return 0, fmt.Errorf("store: outbox max: %w", err)
	}
	return id, nil
}

const hookCols = `hook_id, key_id, url, types, prefixes, secret_enc, owner, state, cursor, attempts,
	next_attempt_at, last_status, last_error, created_at`

// Webhooks: see events.Store.
func (s *EventStore) Webhooks(ctx context.Context) ([]events.Webhook, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+hookCols+` FROM webhooks ORDER BY hook_id`)
	if err != nil {
		return nil, fmt.Errorf("store: webhooks: %w", err)
	}
	out, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (events.Webhook, error) { return scanHook(r) })
	if err != nil {
		return nil, fmt.Errorf("store: webhooks: %w", err)
	}
	return out, nil
}

// Webhook reads one row; ok false when there is none.
func (s *EventStore) Webhook(ctx context.Context, hookID string) (events.Webhook, bool, error) {
	h, err := scanHook(s.pool.QueryRow(ctx, `SELECT `+hookCols+` FROM webhooks WHERE hook_id = $1`, hookID))
	if errors.Is(err, pgx.ErrNoRows) {
		return events.Webhook{}, false, nil
	}
	if err != nil {
		return events.Webhook{}, false, fmt.Errorf("store: webhook: %w", err)
	}
	return h, true, nil
}

// PutWebhook inserts or replaces a webhook row (State 0 = active, zero
// CreatedAt = now). The webhook API sets Cursor from MaxEventID on create.
func (s *EventStore) PutWebhook(ctx context.Context, h events.Webhook) error {
	return putWebhook(ctx, s.pool, h)
}

func putWebhook(ctx context.Context, q Querier, h events.Webhook) error {
	if h.State == 0 {
		h.State = events.HookActive
	}
	types := make([]string, len(h.Types))
	for i, t := range h.Types {
		types[i] = string(t)
	}
	prefixes := h.Prefixes
	if prefixes == nil {
		prefixes = []string{}
	}
	var created *time.Time
	if !h.CreatedAt.IsZero() {
		c := h.CreatedAt.UTC()
		created = &c
	}
	_, err := q.Exec(ctx, `
		INSERT INTO webhooks (hook_id, key_id, url, types, prefixes, secret_enc, owner, state, cursor, attempts,
			next_attempt_at, last_status, last_error, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, coalesce($14::timestamptz, now()))
		ON CONFLICT (hook_id) DO UPDATE SET
			key_id = EXCLUDED.key_id, url = EXCLUDED.url, types = EXCLUDED.types, prefixes = EXCLUDED.prefixes,
			secret_enc = EXCLUDED.secret_enc, owner = EXCLUDED.owner, state = EXCLUDED.state,
			cursor = EXCLUDED.cursor, attempts = EXCLUDED.attempts, next_attempt_at = EXCLUDED.next_attempt_at,
			last_status = EXCLUDED.last_status, last_error = EXCLUDED.last_error, created_at = EXCLUDED.created_at`,
		h.HookID, h.KeyID, h.URL, types, prefixes, h.SecretEnc, h.Owner, int16(h.State), h.Cursor, h.Attempts,
		nullTime(h.NextAttemptAt), nullInt(h.LastStatus), nullString(h.LastError), created)
	if err != nil {
		return fmt.Errorf("store: put webhook: %w", err)
	}
	return nil
}

// DeleteWebhook removes a webhook row; a missing one is not an error.
func (s *EventStore) DeleteWebhook(ctx context.Context, hookID string) error {
	if _, err := s.pool.Exec(ctx, `DELETE FROM webhooks WHERE hook_id = $1`, hookID); err != nil {
		return fmt.Errorf("store: delete webhook: %w", err)
	}
	return nil
}

// SaveDelivery: see events.Store.
func (s *EventStore) SaveDelivery(ctx context.Context, hookID string, expectCursor int64, d events.Delivery) error {
	tag, err := s.pool.Exec(ctx, `
		UPDATE webhooks SET state = $3, cursor = $4, attempts = $5, next_attempt_at = $6,
			last_status = $7, last_error = $8
		WHERE hook_id = $1 AND cursor = $2`,
		hookID, expectCursor, int16(d.State), d.Cursor, d.Attempts, nullTime(d.NextAttemptAt),
		nullInt(d.LastStatus), nullString(d.LastError))
	if err != nil {
		return fmt.Errorf("store: save delivery: %w", err)
	}
	if tag.RowsAffected() == 1 {
		return nil
	}
	var exists bool
	if err := s.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM webhooks WHERE hook_id = $1)`, hookID).Scan(&exists); err != nil {
		return fmt.Errorf("store: save delivery: %w", err)
	}
	if !exists {
		return events.ErrHookNotFound
	}
	return events.ErrCursorMoved
}

// AcquireLease: see events.Store. One upsert: insert a free name, renew our
// own lease, or take over one whose until has passed. version counts
// changes of hands and renewals.
func (s *EventStore) AcquireLease(ctx context.Context, name, holder string, ttl time.Duration) (bool, error) {
	return acquireLease(ctx, s.pool, s.o, name, holder, ttl)
}

// ReleaseLease: see events.Store.
func (s *EventStore) ReleaseLease(ctx context.Context, name, holder string) error {
	return releaseLease(ctx, s.pool, name, holder)
}

func acquireLease(ctx context.Context, q Querier, o pgOptions, name, holder string, ttl time.Duration) (bool, error) {
	var one int
	err := q.QueryRow(ctx, `
		INSERT INTO leases AS l (name, holder, until)
		VALUES ($1, $2, coalesce($3::timestamptz, now()) + $4::bigint * interval '1 microsecond')
		ON CONFLICT (name) DO UPDATE SET holder = EXCLUDED.holder, until = EXCLUDED.until, version = l.version + 1
		WHERE l.holder = EXCLUDED.holder OR l.until <= coalesce($3::timestamptz, now())
		RETURNING 1`,
		name, holder, o.at(), ttl.Microseconds()).Scan(&one)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("store: acquire lease %s: %w", name, err)
	}
	return true, nil
}

func releaseLease(ctx context.Context, q Querier, name, holder string) error {
	if _, err := q.Exec(ctx, `DELETE FROM leases WHERE name = $1 AND holder = $2`, name, holder); err != nil {
		return fmt.Errorf("store: release lease %s: %w", name, err)
	}
	return nil
}

// Leases gives other background jobs (gc:idempotency, bridge:<job_id>,
// retention-prune) the same lease rows the webhook dispatcher uses.
type Leases struct {
	pool *pgxpool.Pool
	o    pgOptions
}

// NewLeases returns the lease helper.
func NewLeases(pool *pgxpool.Pool, opts ...PGOption) *Leases {
	return &Leases{pool: pool, o: newPGOptions(opts)}
}

// Acquire takes or renews name for holder until now+ttl; false while another
// holder's lease is unexpired.
func (l *Leases) Acquire(ctx context.Context, name, holder string, ttl time.Duration) (bool, error) {
	return acquireLease(ctx, l.pool, l.o, name, holder, ttl)
}

// Release drops the lease if holder still owns it.
func (l *Leases) Release(ctx context.Context, name, holder string) error {
	return releaseLease(ctx, l.pool, name, holder)
}

func scanHook(r pgx.Row) (events.Webhook, error) {
	var (
		h         events.Webhook
		types     []string
		state     int16
		next      *time.Time
		status    *int32
		lastError *string
	)
	if err := r.Scan(&h.HookID, &h.KeyID, &h.URL, &types, &h.Prefixes, &h.SecretEnc, &h.Owner, &state, &h.Cursor,
		&h.Attempts, &next, &status, &lastError, &h.CreatedAt); err != nil {
		return h, err
	}
	for _, t := range types {
		h.Types = append(h.Types, core.EventType(t))
	}
	h.State = events.HookState(state)
	if next != nil {
		h.NextAttemptAt = *next
	}
	if status != nil {
		h.LastStatus = int(*status)
	}
	if lastError != nil {
		h.LastError = *lastError
	}
	return h, nil
}

func nullString(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func nullTime(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	u := t.UTC()
	return &u
}

func nullInt(n int) *int32 {
	if n == 0 {
		return nil
	}
	v := int32(n)
	return &v
}

// jsonText is a JSON value for a jsonb column; empty means {}.
func jsonText(m json.RawMessage) string {
	if len(m) == 0 {
		return "{}"
	}
	return string(m)
}
