package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

// MaxIdempotencyKeyLen is the longest Idempotency-Key accepted (9.6).
const MaxIdempotencyKeyLen = 200

// IdemState mirrors idempotency_keys.state.
type IdemState int16

const (
	IdemInProgress IdemState = 1 // placeholder reserved by the HTTP layer
	IdemDone       IdemState = 2 // final result stored
)

// IdemRecord is one idempotency_keys row (migrations/0001_init.sql, 6.7, 7.7).
type IdemRecord struct {
	ScopeHash     []byte // sha256(principal \n method \n route template \n key), D21
	Principal     string
	Method        string
	Route         string // route template, e.g. /api/v1/drafts/{draft_id}/merge
	Key           string
	RequestSHA256 []byte
	State         IdemState
	LockedUntil   time.Time // lease of an in-progress placeholder
	StatusCode    int       // State == IdemDone
	Response      []byte    // State == IdemDone; JSON body as the handler sent it
	CreatedAt     time.Time
}

// IdemStore keeps idempotency records. The Postgres implementation belongs to
// internal/store; MemIdemStore below is for tests and single-process dev.
//
// Lease token: Reserve returns the stored record; its LockedUntil identifies
// this holder's lease. Complete and Release act only while the row is still
// in progress with that same LockedUntil, so a request whose lease was taken
// over cannot overwrite or delete the new holder's row. (Postgres stores
// timestamptz with microsecond precision; the store must return the value as
// stored so the comparison holds.)
type IdemStore interface {
	// Reserve inserts rec as an in-progress placeholder with
	// locked_until = now + lease (INSERT ... ON CONFLICT DO NOTHING).
	//   - inserted: reserved = true, got is the new row;
	//   - a row exists, is in progress, has the same RequestSHA256 and its
	//     lease has expired (the previous process died): it is taken over
	//     with a new lease (UPDATE ... WHERE locked_until < now()), reserved =
	//     true;
	//   - otherwise reserved = false and got is the existing row unchanged.
	// Rows older than core.IdempotencyTTL count as absent.
	Reserve(ctx context.Context, rec IdemRecord, lease time.Duration) (got IdemRecord, reserved bool, err error)

	// Complete stores the final (status, body) of a reserved row and marks it
	// done. In production core writes the final result inside its business
	// transaction through core.Idempotency (D21), and so do the PG stores
	// behind Jobs and Webhooks for the rows they insert; the HTTP layer calls
	// Complete afterwards, which is a no-op when core already did so. It
	// covers final outcomes that never reached core's transaction (for
	// example a PATH_FORBIDDEN raised in core's precheck) and fakes in tests.
	Complete(ctx context.Context, scopeHash []byte, lockedUntil time.Time, status int, body []byte) error

	// Release deletes an in-progress placeholder whose outcome is not final
	// (REF_MOVED, IDEM_IN_PROGRESS, RATE_LIMITED, 5xx), so a retry with the
	// same key runs again (7.7 step 4).
	Release(ctx context.Context, scopeHash []byte, lockedUntil time.Time) error

	// Renew extends a placeholder this holder still owns (in progress, same
	// lockedUntil) to now + lease and returns the new lockedUntil, which is
	// the lease token from then on. ok = false when the row is done, gone
	// or someone else's. The HTTP layer renews while a write runs, so the
	// lease can be short: a request whose process died is taken over soon,
	// one that is merely slow is not.
	Renew(ctx context.Context, scopeHash []byte, lockedUntil time.Time, lease time.Duration) (renewed time.Time, ok bool, err error)
}

// ScopeHash computes idempotency_keys.scope_hash (D21, 7.7): principal,
// method, route template and key joined by "\n".
func ScopeHash(principal, method, route, key string) []byte {
	h := sha256.Sum256([]byte(principal + "\n" + method + "\n" + route + "\n" + key))
	return h[:]
}

// RequestHash is idempotency_keys.request_sha256: sha256 over the concrete
// URL path, the sorted query and the canonical JSON body. The scope hash
// holds only the route template, so the path (draft id, key id) and query
// (DELETE /keys/{id}?reason=) must be part of the request hash; otherwise the
// same key reused on another draft would replay the first draft's result
// instead of answering IDEM_KEY_REUSED.
func RequestHash(escapedPath string, query url.Values, body []byte) []byte {
	h := sha256.New()
	h.Write([]byte(escapedPath))
	h.Write([]byte{'\n'})
	h.Write([]byte(canonicalQuery(query)))
	h.Write([]byte{'\n'})
	h.Write(canonicalJSON(body))
	return h.Sum(nil)
}

func canonicalQuery(q url.Values) string {
	keys := make([]string, 0, len(q))
	for k := range q {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	for _, k := range keys {
		vs := append([]string(nil), q[k]...)
		sort.Strings(vs)
		for _, v := range vs {
			if b.Len() > 0 {
				b.WriteByte('&')
			}
			b.WriteString(url.QueryEscape(k))
			b.WriteByte('=')
			b.WriteString(url.QueryEscape(v))
		}
	}
	return b.String()
}

// canonicalJSON re-encodes a JSON body so whitespace and key order do not
// matter (encoding/json sorts map keys). Numbers keep their literal text.
// Bodies that are empty or not JSON are hashed as they are.
func canonicalJSON(body []byte) []byte {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return trimmed
	}
	out, err := json.Marshal(v)
	if err != nil {
		return trimmed
	}
	return out
}

// finalOutcome reports whether a response is stored as the idempotent result
// (core.Idempotency, 7.7 step 4): 2xx and deterministic 4xx. Not stored:
// REF_MOVED, IDEM_IN_PROGRESS, RATE_LIMITED and 5xx.
func finalOutcome(status int, err error) bool {
	if status >= 500 {
		return false
	}
	if err != nil {
		switch toCoreError(err).Code {
		case apierr.RefMoved, apierr.IdemInProgress, apierr.RateLimited:
			return false
		}
	}
	return status >= 200 && status < 500
}

// ---------- in-memory store ----------

// MemIdemStore is an IdemStore in process memory, for tests and local runs.
type MemIdemStore struct {
	mu   sync.Mutex
	rows map[string]IdemRecord
	now  func() time.Time
}

// NewMemIdemStore returns an empty store; now nil means time.Now.
func NewMemIdemStore(now func() time.Time) *MemIdemStore {
	if now == nil {
		now = time.Now
	}
	return &MemIdemStore{rows: map[string]IdemRecord{}, now: now}
}

func (m *MemIdemStore) Reserve(_ context.Context, rec IdemRecord, lease time.Duration) (IdemRecord, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	k := string(rec.ScopeHash)
	cur, ok := m.rows[k]
	if ok && now.Sub(cur.CreatedAt) > core.IdempotencyTTL {
		ok = false
	}
	if !ok {
		rec.State = IdemInProgress
		rec.LockedUntil = now.Add(lease)
		rec.StatusCode, rec.Response = 0, nil
		rec.CreatedAt = now
		m.rows[k] = rec
		return rec, true, nil
	}
	if cur.State == IdemInProgress && bytes.Equal(cur.RequestSHA256, rec.RequestSHA256) && now.After(cur.LockedUntil) {
		cur.LockedUntil = now.Add(lease)
		m.rows[k] = cur
		return cur, true, nil
	}
	return cur, false, nil
}

func (m *MemIdemStore) Complete(_ context.Context, scopeHash []byte, lockedUntil time.Time, status int, body []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	cur, ok := m.rows[string(scopeHash)]
	if !ok || cur.State != IdemInProgress || !cur.LockedUntil.Equal(lockedUntil) {
		return nil
	}
	cur.State = IdemDone
	cur.LockedUntil = time.Time{}
	cur.StatusCode = status
	cur.Response = append([]byte(nil), body...)
	m.rows[string(scopeHash)] = cur
	return nil
}

func (m *MemIdemStore) Release(_ context.Context, scopeHash []byte, lockedUntil time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	cur, ok := m.rows[string(scopeHash)]
	if ok && cur.State == IdemInProgress && cur.LockedUntil.Equal(lockedUntil) {
		delete(m.rows, string(scopeHash))
	}
	return nil
}

func (m *MemIdemStore) Renew(_ context.Context, scopeHash []byte, lockedUntil time.Time, lease time.Duration) (time.Time, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cur, ok := m.rows[string(scopeHash)]
	if !ok || cur.State != IdemInProgress || !cur.LockedUntil.Equal(lockedUntil) {
		return time.Time{}, false, nil
	}
	cur.LockedUntil = m.now().Add(lease)
	m.rows[string(scopeHash)] = cur
	return cur.LockedUntil, true, nil
}

// Get returns a row, for tests.
func (m *MemIdemStore) Get(scopeHash []byte) (IdemRecord, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.rows[string(scopeHash)]
	return r, ok
}
