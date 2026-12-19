package events

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/airingursb/hum/internal/core"
)

// OutboxEvent is one row of the outbox table (migrations/0001_init.sql, 6.7,
// 15.4). Core writes it in the business transaction; delivery only reads it.
type OutboxEvent struct {
	EventID   int64 // global cursor
	Type      core.EventType
	Schema    int16
	RefID     *int16
	Seq       *int64
	DraftID   string   // "" when NULL
	Prefixes  []string // directories touched, for prefix subscriptions
	Paths     []string // all paths touched; nil when NULL
	Actor     json.RawMessage
	Payload   json.RawMessage // the event "data" object
	CreatedAt time.Time
}

// HookState mirrors webhooks.state.
type HookState int16

const (
	HookActive   HookState = 1
	HookRetrying HookState = 2
	HookPaused   HookState = 3
)

func (s HookState) String() string {
	switch s {
	case HookActive:
		return "active"
	case HookRetrying:
		return "retrying"
	case HookPaused:
		return "paused"
	}
	return "unknown"
}

// Webhook is one row of the webhooks table: the subscription plus its delivery
// progress (D19).
type Webhook struct {
	HookID        string
	KeyID         string
	URL           string
	Types         []core.EventType // empty = all
	Prefixes      []string         // empty = everything the key can read
	SecretEnc     []byte           // encrypted with HUM_MASTER_KEY; see Config.OpenSecret
	Owner         string
	State         HookState
	Cursor        int64 // last event_id acknowledged with 2xx (or skipped by filter)
	Attempts      int   // attempts on the event after Cursor
	NextAttemptAt time.Time
	LastStatus    int // HTTP status of the last attempt; 0 when none or no response
	LastError     string
	CreatedAt     time.Time
}

// Delivery is the part of a webhook row the dispatcher writes after each
// attempt or skip.
type Delivery struct {
	State         HookState
	Cursor        int64
	Attempts      int
	NextAttemptAt time.Time // zero = NULL
	LastStatus    int       // 0 = NULL
	LastError     string    // "" = NULL
}

// Store errors.
var (
	// ErrHookNotFound: the webhook was deleted while it was being delivered.
	ErrHookNotFound = errors.New("events: webhook not found")
	// ErrCursorMoved: the row's cursor is not the one the caller read, so
	// another worker delivered in the meantime (lease lost or expired).
	ErrCursorMoved = errors.New("events: webhook cursor moved")
)

// Store is what delivery needs from the database. internal/store implements
// it on PG; MemStore is an in-memory version for tests.
type Store interface {
	// OutboxAfter returns up to limit events with event_id > after, oldest
	// first.
	//
	// Ordering contract: it never returns an event while an event with a
	// lower event_id can still become visible. Readers (the dispatcher, GET
	// /events) move their cursor to the last id they saw and never look below
	// it again, so a lower id that commits later would be lost. event_id is
	// an identity column and ids are handed out in a different order than
	// transactions commit (6.7), so an implementation has to prevent that:
	// the PG store writes every outbox row under one transaction-level
	// advisory lock taken just before the id is allocated and held to commit
	// (internal/store.AppendOutbox, pgcore flushOutbox), so ids become visible
	// in order; a store that cannot serialise writers must cut its result off
	// below the lowest id still in flight (e.g. at pg_snapshot_xmin). Ids of
	// transactions that rolled back are gaps that never fill; skipping them
	// is fine.
	OutboxAfter(ctx context.Context, after int64, limit int) ([]OutboxEvent, error)

	// Webhooks lists every webhook, paused ones included.
	Webhooks(ctx context.Context) ([]Webhook, error)

	// SaveDelivery writes d to the webhook row if its cursor is still
	// expectCursor (ErrCursorMoved otherwise, ErrHookNotFound if gone).
	SaveDelivery(ctx context.Context, hookID string, expectCursor int64, d Delivery) error

	// AcquireLease takes or renews the lease name (leases table, e.g.
	// "webhook:<hook_id>") for holder until now+ttl. It returns false while
	// another holder's lease is unexpired.
	AcquireLease(ctx context.Context, name, holder string, ttl time.Duration) (bool, error)

	// ReleaseLease drops the lease if holder still owns it.
	ReleaseLease(ctx context.Context, name, holder string) error
}

// LeaseName is the leases row that serialises delivery to one webhook (6.7).
func LeaseName(hookID string) string { return "webhook:" + hookID }
