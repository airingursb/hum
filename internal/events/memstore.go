package events

import (
	"context"
	"slices"
	"sync"
	"time"
)

// MemStore is an in-memory Store for tests and single-process experiments.
// It is safe for concurrent use.
//
// Like the PG store it honours the OutboxAfter ordering contract: Begin
// hands out an event_id the way an identity column does, before the event
// is committed, and OutboxAfter stops below the lowest id that is still
// open, so a reader never moves past an id that can still appear.
type MemStore struct {
	mu     sync.Mutex
	now    func() time.Time
	outbox []OutboxEvent // committed, sorted by EventID
	nextID int64
	open   map[int64]bool // ids handed out by Begin, not yet committed or rolled back
	hooks  map[string]*Webhook
	leases map[string]memLease
}

type memLease struct {
	holder string
	until  time.Time
}

// NewMemStore returns an empty store. now is used for lease expiry; nil means
// time.Now.
func NewMemStore(now func() time.Time) *MemStore {
	if now == nil {
		now = time.Now
	}
	return &MemStore{now: now, open: map[int64]bool{}, hooks: map[string]*Webhook{}, leases: map[string]memLease{}}
}

// Append adds an event as core would, assigning the next event_id, and
// returns it. It is Begin followed by Commit.
func (m *MemStore) Append(ev OutboxEvent) OutboxEvent {
	return m.Begin().Commit(ev)
}

// MemTx is an outbox write in flight: its event_id is taken but the event is
// not visible yet, like a PG transaction that inserted into outbox and has
// not committed.
type MemTx struct {
	m    *MemStore
	id   int64
	done bool
}

// Begin takes the next event_id for an event that is not committed yet.
// Until Commit or Rollback, OutboxAfter returns nothing at or above it.
func (m *MemStore) Begin() *MemTx {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.nextID++
	m.open[m.nextID] = true
	return &MemTx{m: m, id: m.nextID}
}

// ID is the event_id the write took.
func (tx *MemTx) ID() int64 { return tx.id }

// Commit makes ev visible under the write's event_id and returns it.
func (tx *MemTx) Commit(ev OutboxEvent) OutboxEvent {
	m := tx.m
	m.mu.Lock()
	defer m.mu.Unlock()
	if tx.done {
		panic("events: MemTx used after Commit or Rollback")
	}
	tx.done = true
	delete(m.open, tx.id)
	ev.EventID = tx.id
	if ev.Schema == 0 {
		ev.Schema = 1
	}
	if ev.CreatedAt.IsZero() {
		ev.CreatedAt = m.now()
	}
	i, _ := slices.BinarySearchFunc(m.outbox, ev.EventID, cmpEventID)
	m.outbox = slices.Insert(m.outbox, i, cloneEvent(ev))
	return ev
}

// Rollback drops the write; its event_id stays a gap, as in PG.
func (tx *MemTx) Rollback() {
	m := tx.m
	m.mu.Lock()
	defer m.mu.Unlock()
	if tx.done {
		return
	}
	tx.done = true
	delete(m.open, tx.id)
}

// visibleLimit is the first event_id OutboxAfter must not return: the lowest
// open id, or past the newest when none is open. m.mu must be held.
func (m *MemStore) visibleLimit() int64 {
	limit := m.nextID + 1
	for id := range m.open {
		limit = min(limit, id)
	}
	return limit
}

// MaxEventID is the newest visible event_id, which a new webhook's cursor
// starts at.
func (m *MemStore) MaxEventID() int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	limit := m.visibleLimit()
	i, _ := slices.BinarySearchFunc(m.outbox, limit, cmpEventID)
	if i == 0 {
		return 0
	}
	return m.outbox[i-1].EventID
}

func cmpEventID(e OutboxEvent, id int64) int {
	switch {
	case e.EventID < id:
		return -1
	case e.EventID > id:
		return 1
	}
	return 0
}

// PutWebhook inserts or replaces a webhook row.
func (m *MemStore) PutWebhook(h Webhook) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if h.State == 0 {
		h.State = HookActive
	}
	m.hooks[h.HookID] = cloneHook(h)
}

// DeleteWebhook removes a webhook row.
func (m *MemStore) DeleteWebhook(hookID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.hooks, hookID)
}

// Webhook returns a copy of one row.
func (m *MemStore) Webhook(hookID string) (Webhook, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	h, ok := m.hooks[hookID]
	if !ok {
		return Webhook{}, false
	}
	return *cloneHook(*h), true
}

func (m *MemStore) OutboxAfter(ctx context.Context, after int64, limit int) ([]OutboxEvent, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	stop := m.visibleLimit()
	i, _ := slices.BinarySearchFunc(m.outbox, after+1, cmpEventID)
	var out []OutboxEvent
	for ; i < len(m.outbox) && m.outbox[i].EventID < stop && len(out) < limit; i++ {
		out = append(out, cloneEvent(m.outbox[i]))
	}
	return out, nil
}

func (m *MemStore) Webhooks(ctx context.Context) ([]Webhook, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]Webhook, 0, len(m.hooks))
	for _, h := range m.hooks {
		out = append(out, *cloneHook(*h))
	}
	slices.SortFunc(out, func(a, b Webhook) int {
		switch {
		case a.HookID < b.HookID:
			return -1
		case a.HookID > b.HookID:
			return 1
		}
		return 0
	})
	return out, nil
}

func (m *MemStore) SaveDelivery(ctx context.Context, hookID string, expectCursor int64, d Delivery) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	h, ok := m.hooks[hookID]
	if !ok {
		return ErrHookNotFound
	}
	if h.Cursor != expectCursor {
		return ErrCursorMoved
	}
	h.State = d.State
	h.Cursor = d.Cursor
	h.Attempts = d.Attempts
	h.NextAttemptAt = d.NextAttemptAt
	h.LastStatus = d.LastStatus
	h.LastError = d.LastError
	return nil
}

func (m *MemStore) AcquireLease(ctx context.Context, name, holder string, ttl time.Duration) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	if l, ok := m.leases[name]; ok && l.holder != holder && now.Before(l.until) {
		return false, nil
	}
	m.leases[name] = memLease{holder: holder, until: now.Add(ttl)}
	return true, nil
}

func (m *MemStore) ReleaseLease(ctx context.Context, name, holder string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if l, ok := m.leases[name]; ok && l.holder == holder {
		delete(m.leases, name)
	}
	return nil
}

func cloneEvent(e OutboxEvent) OutboxEvent {
	e.Prefixes = slices.Clone(e.Prefixes)
	e.Paths = slices.Clone(e.Paths)
	e.Actor = slices.Clone(e.Actor)
	e.Payload = slices.Clone(e.Payload)
	return e
}

func cloneHook(h Webhook) *Webhook {
	h.Types = slices.Clone(h.Types)
	h.Prefixes = slices.Clone(h.Prefixes)
	h.SecretEnc = slices.Clone(h.SecretEnc)
	return &h
}

var _ Store = (*MemStore)(nil)
