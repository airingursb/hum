package store

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/airingursb/hum/internal/api"
	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
	"github.com/airingursb/hum/internal/events"
)

// SecretBox seals webhook signing secrets for webhooks.secret_enc and opens
// them again for delivery. humd passes its AES-GCM box keyed from
// HUM_MASTER_KEY; tests may pass PlainSecrets.
type SecretBox interface {
	Seal(plain []byte) ([]byte, error)
	Open(enc []byte) ([]byte, error)
}

// PlainSecrets stores secrets unencrypted. Tests and local experiments only:
// anyone who can read the database can then sign webhook deliveries.
type PlainSecrets struct{}

// Seal returns a copy of plain.
func (PlainSecrets) Seal(plain []byte) ([]byte, error) { return bytes.Clone(plain), nil }

// Open returns a copy of enc.
func (PlainSecrets) Open(enc []byte) ([]byte, error) { return bytes.Clone(enc), nil }

// EventsAPIConfig configures NewEventsAPI.
type EventsAPIConfig struct {
	// Store is the outbox and webhooks tables. Required.
	Store *EventStore
	// Secrets seals new webhook secrets. Required.
	Secrets SecretBox
	// IDs makes hook ids ("wh_" + ULID); nil means NewULIDs(nil, nil).
	IDs core.IDs
	// Rand draws webhook secrets; nil means crypto/rand.
	Rand io.Reader
	// AllowHTTP accepts http:// webhook URLs (local tests). Default: https
	// only (15.4).
	AllowHTTP bool
	// Poll is how often a waiting GET /events re-reads the outbox when no
	// Notify arrives; 0 means one second.
	Poll time.Duration
	// Now stamps created_at of new webhooks; nil means time.Now.
	Now func() time.Time
}

// EventsAPI serves GET /events and the webhook routes (api.Events,
// api.Webhooks) from PostgreSQL. It is also a core.Notifier: Notify wakes
// waiting GET /events?wait= requests, so humd fans store.Listener out to it
// and to the dispatcher (store.Notifiers).
type EventsAPI struct {
	cfg EventsAPIConfig

	mu   sync.Mutex
	wake chan struct{}
}

var (
	_ api.Events    = (*EventsAPI)(nil)
	_ api.Webhooks  = (*EventsAPI)(nil)
	_ core.Notifier = (*EventsAPI)(nil)
)

// NewEventsAPI returns the adapter.
func NewEventsAPI(cfg EventsAPIConfig) (*EventsAPI, error) {
	if cfg.Store == nil {
		return nil, errors.New("store: EventsAPIConfig.Store is required")
	}
	if cfg.Secrets == nil {
		return nil, errors.New("store: EventsAPIConfig.Secrets is required")
	}
	if cfg.IDs == nil {
		cfg.IDs = NewULIDs(nil, nil)
	}
	if cfg.Rand == nil {
		cfg.Rand = rand.Reader
	}
	if cfg.Poll <= 0 {
		cfg.Poll = time.Second
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &EventsAPI{cfg: cfg, wake: make(chan struct{})}, nil
}

// Notify wakes every waiting ListEvents.
func (a *EventsAPI) Notify(int64) {
	a.mu.Lock()
	close(a.wake)
	a.wake = make(chan struct{})
	a.mu.Unlock()
}

func (a *EventsAPI) wakeCh() <-chan struct{} {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.wake
}

// maxScanFactor bounds how many outbox rows one ListEvents call reads per
// requested event when most rows are filtered out (other types, prefixes
// or paths the key can't read); NextAfter then moves past them.
const maxScanFactor = 10

// ListEvents: see api.Events. Rows are filtered by q.Types and q.Prefix
// (events.Matches, the same rule as webhook prefixes) and by the caller's
// paths (visibleTo).
func (a *EventsAPI) ListEvents(ctx context.Context, c core.Caller, q api.EventQuery) (api.EventPage, error) {
	limit := q.Limit
	if limit <= 0 {
		limit = core.DefaultPageLimit
	}
	filter := events.Webhook{Types: q.Types}
	if q.Prefix != "" {
		filter.Prefixes = []string{q.Prefix}
	}
	deadline := time.Now().Add(q.Wait)
	cursor := q.After
	for {
		wake := a.wakeCh()
		page, last, err := a.scan(ctx, c, cursor, limit, filter)
		if err != nil {
			return api.EventPage{}, err
		}
		cursor = max(cursor, last)
		left := time.Until(deadline)
		if len(page) > 0 || q.Wait <= 0 || left <= 0 {
			return api.EventPage{Events: page, NextAfter: cursor}, nil
		}
		t := time.NewTimer(min(left, a.cfg.Poll))
		select {
		case <-wake:
		case <-t.C:
		case <-ctx.Done():
			t.Stop()
			return api.EventPage{}, ctx.Err()
		}
		t.Stop()
	}
}

// scan reads outbox rows after cursor until it has limit visible events,
// reaches the end, or has read maxScanFactor*limit rows. last is the id of
// the last row it looked at (0 when none).
func (a *EventsAPI) scan(ctx context.Context, c core.Caller, cursor int64, limit int, filter events.Webhook) ([]api.Event, int64, error) {
	var out []api.Event
	var last int64
	budget := maxScanFactor * limit
	for budget > 0 {
		rows, err := a.cfg.Store.OutboxAfter(ctx, cursor, min(limit, budget))
		if err != nil {
			return nil, 0, err
		}
		for _, ev := range rows {
			last, cursor = ev.EventID, ev.EventID
			if !events.Matches(filter, ev) {
				continue
			}
			vis, ok := visibleTo(c.Paths, ev)
			if !ok {
				continue
			}
			out = append(out, api.Event{ID: vis.EventID, Type: vis.Type, Schema: vis.Schema, At: vis.CreatedAt,
				Actor: vis.Actor, Data: vis.Payload})
			if len(out) == limit {
				return out, last, nil
			}
		}
		if len(rows) < min(limit, budget) {
			break
		}
		budget -= len(rows)
	}
	return out, last, nil
}

// webhookSecretBytes is the entropy of a webhook signing secret.
const webhookSecretBytes = 32

// CreateWebhook: see api.Webhooks. The hook belongs to the caller's key and
// starts after the newest committed event (no backfill, 15.4). The secret
// is base64url (no padding) of 32 random bytes; its ASCII bytes are the HMAC
// key, so receivers use the string exactly as returned. The reply goes into
// r.Idem's placeholder in the insert's transaction (D21): a crash before the
// HTTP layer settles the key cannot make a retry register a second hook.
func (a *EventsAPI) CreateWebhook(ctx context.Context, c core.Caller, r api.CreateWebhookRequest) (api.CreatedWebhook, error) {
	if err := needAdmin(c, "webhooks"); err != nil {
		return api.CreatedWebhook{}, err
	}
	u, err := url.Parse(r.URL)
	if err != nil || u.Host == "" || u.User != nil || !(u.Scheme == "https" || (u.Scheme == "http" && a.cfg.AllowHTTP)) {
		msg := "url must be an absolute https URL without credentials"
		if a.cfg.AllowHTTP {
			msg = "url must be an absolute http or https URL without credentials"
		}
		return api.CreatedWebhook{}, &core.Error{Code: apierr.InvalidArgument, Message: msg}
	}
	raw := make([]byte, webhookSecretBytes)
	if _, err := io.ReadFull(a.cfg.Rand, raw); err != nil {
		return api.CreatedWebhook{}, fmt.Errorf("store: webhook secret: %w", err)
	}
	secret := base64.RawURLEncoding.EncodeToString(raw)
	enc, err := a.cfg.Secrets.Seal([]byte(secret))
	if err != nil {
		return api.CreatedWebhook{}, fmt.Errorf("store: seal webhook secret: %w", err)
	}
	cur, err := a.cfg.Store.MaxEventID(ctx)
	if err != nil {
		return api.CreatedWebhook{}, err
	}
	h := events.Webhook{HookID: a.cfg.IDs.New("wh"), KeyID: c.KeyID, URL: r.URL, Types: r.Types,
		Prefixes: r.Prefixes, SecretEnc: enc, Owner: c.Principal, State: events.HookActive, Cursor: cur,
		CreatedAt: a.cfg.Now().UTC().Truncate(time.Microsecond)}
	out := api.CreatedWebhook{Webhook: toAPIWebhook(h), Secret: secret}
	status, body, ok, err := idemReply(r.Idem, out)
	if err != nil {
		return api.CreatedWebhook{}, err
	}
	if !ok {
		if err := a.cfg.Store.PutWebhook(ctx, h); err != nil {
			return api.CreatedWebhook{}, err
		}
		return out, nil
	}
	err = pgx.BeginFunc(ctx, a.cfg.Store.pool, func(tx pgx.Tx) error {
		if err := putWebhook(ctx, tx, h); err != nil {
			return err
		}
		return FinishIdempotency(ctx, tx, r.Idem.ScopeHash, status, body)
	})
	if err != nil {
		return api.CreatedWebhook{}, err
	}
	return out, nil
}

// ListWebhooks: see api.Webhooks. Webhooks are an admin feature, so an
// admin key sees every hook, not only its own.
func (a *EventsAPI) ListWebhooks(ctx context.Context, c core.Caller) ([]api.Webhook, error) {
	if err := needAdmin(c, "webhooks"); err != nil {
		return nil, err
	}
	hooks, err := a.cfg.Store.Webhooks(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]api.Webhook, 0, len(hooks))
	for _, h := range hooks {
		out = append(out, toAPIWebhook(h))
	}
	return out, nil
}

// DeleteWebhook: see api.Webhooks. The 204 reply goes into idem's
// placeholder in the delete's transaction (D21), so a retry after a crash
// replays 204 instead of answering NOT_FOUND.
func (a *EventsAPI) DeleteWebhook(ctx context.Context, c core.Caller, hookID string, idem *core.Idempotency) error {
	if err := needAdmin(c, "webhooks"); err != nil {
		return err
	}
	status, body, ok, err := idemReply(idem, nil)
	if err != nil {
		return err
	}
	return pgx.BeginFunc(ctx, a.cfg.Store.pool, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `DELETE FROM webhooks WHERE hook_id = $1`, hookID)
		if err != nil {
			return fmt.Errorf("store: delete webhook: %w", err)
		}
		if tag.RowsAffected() == 0 {
			return &core.Error{Code: apierr.NotFound, Message: "no webhook " + hookID}
		}
		if !ok {
			return nil
		}
		return FinishIdempotency(ctx, tx, idem.ScopeHash, status, body)
	})
}

func toAPIWebhook(h events.Webhook) api.Webhook {
	return api.Webhook{HookID: h.HookID, URL: h.URL, Types: h.Types, Prefixes: h.Prefixes, KeyID: h.KeyID,
		Owner: h.Owner, State: api.WebhookState(h.State), Cursor: h.Cursor, Attempts: h.Attempts,
		NextAttemptAt: h.NextAttemptAt, LastStatus: h.LastStatus, LastError: h.LastError, CreatedAt: h.CreatedAt}
}

// needAdmin repeats the route's x-hum-ops check, so the adapter is safe to
// call from elsewhere too.
func needAdmin(c core.Caller, what string) error {
	if slices.Contains(c.Ops, core.OpAdmin) {
		return nil
	}
	return &core.Error{Code: apierr.OpForbidden, Message: what + " need the admin op",
		Details: &core.PathForbiddenDetails{Need: core.OpAdmin, KeyID: c.KeyID, KeyPaths: c.Paths, KeyOps: c.Ops}}
}

// KeyAccess is events.Access on access_keys: at delivery time it applies the
// hook key's current paths (15.4 step 3) and pauses the hook when the key is
// gone, revoked or expired.
type KeyAccess struct {
	pool Querier
	o    pgOptions
}

var _ events.Access = (*KeyAccess)(nil)

// NewKeyAccess returns the access check.
func NewKeyAccess(pool Querier, opts ...PGOption) *KeyAccess {
	return &KeyAccess{pool: pool, o: newPGOptions(opts)}
}

// Visible: see events.Access. The key is read on every event, so a
// revocation stops delivery at the next event.
func (k *KeyAccess) Visible(ctx context.Context, h events.Webhook, ev events.OutboxEvent) (events.OutboxEvent, bool, error) {
	var paths []string
	var inactive bool
	err := k.pool.QueryRow(ctx, `
		SELECT paths, revoked_at IS NOT NULL OR (expires_at IS NOT NULL AND expires_at <= coalesce($2::timestamptz, now()))
		FROM access_keys WHERE key_id = $1`, h.KeyID, k.o.at()).Scan(&paths, &inactive)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && inactive) {
		return ev, false, events.ErrKeyInactive
	}
	if err != nil {
		return ev, false, fmt.Errorf("store: webhook key: %w", err)
	}
	out, ok := visibleTo(paths, ev)
	return out, ok, nil
}

// visibleTo applies a key's paths to an event (9.x GET /events: only events
// on paths the key can read; 15.3: paths it can't read are left out).
//
//   - A key covering "/" sees every event unchanged.
//   - The event's touched paths are outbox.paths, or outbox.prefixes when
//     paths is empty. An event that touches nothing (a draft expiring) is
//     seen only by keys covering "/".
//   - None of the touched paths readable: the event is not shown at all.
//   - Some readable: paths and prefixes are cut to the readable ones, and
//     in the data object every array element that is an absolute path, or
//     an object whose "path" is one, is dropped when the key can't read it.
func visibleTo(keyPaths []string, ev events.OutboxEvent) (events.OutboxEvent, bool) {
	if slices.Contains(keyPaths, "/") {
		return ev, true
	}
	touched := ev.Paths
	if len(touched) == 0 {
		touched = ev.Prefixes
	}
	if len(touched) == 0 {
		return ev, false
	}
	n := 0
	for _, p := range touched {
		if pathVisible(keyPaths, p) {
			n++
		}
	}
	switch n {
	case 0:
		return ev, false
	case len(touched):
		return ev, true
	}
	ev.Paths = filterPaths(keyPaths, ev.Paths)
	ev.Prefixes = filterPaths(keyPaths, ev.Prefixes)
	if len(ev.Payload) > 0 {
		dec := json.NewDecoder(bytes.NewReader(ev.Payload))
		dec.UseNumber()
		var v any
		if dec.Decode(&v) == nil {
			if b, err := json.Marshal(redact(v, keyPaths)); err == nil {
				ev.Payload = b
			}
		}
	}
	return ev, true
}

// pathVisible reports whether a key with keyPaths can read p, or, for a
// directory p ("/a/"), something below it.
func pathVisible(keyPaths []string, p string) bool {
	for _, k := range keyPaths {
		switch {
		case strings.HasSuffix(k, "/") && strings.HasPrefix(p, k):
			return true
		case k == p:
			return true
		case strings.HasSuffix(p, "/") && strings.HasPrefix(k, p):
			return true
		}
	}
	return false
}

func filterPaths(keyPaths, in []string) []string {
	if in == nil {
		return nil
	}
	out := make([]string, 0, len(in))
	for _, p := range in {
		if pathVisible(keyPaths, p) {
			out = append(out, p)
		}
	}
	return out
}

func redact(v any, keyPaths []string) any {
	switch x := v.(type) {
	case map[string]any:
		for k, e := range x {
			x[k] = redact(e, keyPaths)
		}
		return x
	case []any:
		out := make([]any, 0, len(x))
		for _, e := range x {
			if p, ok := elemPath(e); ok && !pathVisible(keyPaths, p) {
				continue
			}
			out = append(out, redact(e, keyPaths))
		}
		return out
	}
	return v
}

// elemPath is the absolute path an array element stands for, if any.
func elemPath(e any) (string, bool) {
	switch x := e.(type) {
	case string:
		return x, strings.HasPrefix(x, "/")
	case map[string]any:
		if p, ok := x["path"].(string); ok && strings.HasPrefix(p, "/") {
			return p, true
		}
	}
	return "", false
}
