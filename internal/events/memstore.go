package events

import (
	"context"
	"slices"
	"sync"
	"time"
)

// MemStore is an in-memory Store for tests and single-process experiments.
// It is safe for concurrent use.
type MemStore struct {
	mu     sync.Mutex
	now    func() time.Time
	outbox []OutboxEvent
	nextID int64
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
	return &MemStore{now: now, hooks: map[string]*Webhook{}, leases: map[string]memLease{}}
}

// Append adds an event as core would, assigning the next event_id, and
// returns it.
func (m *MemStore) Append(ev OutboxEvent) OutboxEvent {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.nextID++
	ev.EventID = m.nextID
	if ev.Schema == 0 {
		ev.Schema = 1
	}
	if ev.CreatedAt.IsZero() {
		ev.CreatedAt = m.now()
	}
	m.outbox = append(m.outbox, cloneEvent(ev))
	return ev
}

// MaxEventID is the newest event_id, which a new webhook's cursor starts at.
func (m *MemStore) MaxEventID() int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.nextID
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
	i, _ := slices.BinarySearchFunc(m.outbox, after+1, func(e OutboxEvent, id int64) int {
		switch {
		case e.EventID < id:
			return -1
		case e.EventID > id:
			return 1
		}
		return 0
	})
	var out []OutboxEvent
	for ; i < len(m.outbox) && len(out) < limit; i++ {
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
