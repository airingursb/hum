package store_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/airingursb/hum/internal/api"
	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
	"github.com/airingursb/hum/internal/events"
	"github.com/airingursb/hum/internal/store"
	"github.com/airingursb/hum/internal/store/pgtest"
)

// xorBox is a SecretBox that is not the identity, so the test can tell
// sealed bytes from the plaintext.
type xorBox struct{}

func (xorBox) Seal(p []byte) ([]byte, error) { return xor(p), nil }
func (xorBox) Open(e []byte) ([]byte, error) { return xor(e), nil }

func xor(b []byte) []byte {
	out := make([]byte, len(b))
	for i, c := range b {
		out[i] = c ^ 0x5a
	}
	return out
}

var adminCaller = core.Caller{KeyID: "k_admin", Principal: "user:admin", Paths: []string{"/"},
	Ops: []core.Op{core.OpRead, core.OpAdmin}, MaxLevel: 1}

func newEventsAPI(t *testing.T, allowHTTP bool) (*store.EventsAPI, *store.EventStore, *pgtest.DB) {
	t.Helper()
	db := pgtest.New(t)
	es := store.NewEventStore(db.Pool)
	a, err := store.NewEventsAPI(store.EventsAPIConfig{Store: es, Secrets: xorBox{}, AllowHTTP: allowHTTP, Poll: 50 * time.Millisecond,
		Policy: store.TestNoPolicy})
	if err != nil {
		t.Fatal(err)
	}
	return a, es, db
}

func appendEv(t *testing.T, es *store.EventStore, typ core.EventType, payload string, paths ...string) int64 {
	t.Helper()
	var prefixes []string
	for _, p := range paths {
		prefixes = append(prefixes, p[:strings.Index(p[1:], "/")+2])
	}
	ev, err := es.Append(context.Background(), events.OutboxEvent{Type: typ, Paths: paths, Prefixes: prefixes,
		Actor: json.RawMessage(`{"principal":"user:a"}`), Payload: json.RawMessage(payload)})
	if err != nil {
		t.Fatal(err)
	}
	return ev.EventID
}

func TestEventsAPIWebhookCRUD(t *testing.T) {
	ctx := context.Background()
	a, es, _ := newEventsAPI(t, false)
	if _, err := a.CreateWebhook(ctx, adminCaller, api.CreateWebhookRequest{URL: "http://example.com/h"}); !isCode(err, apierr.InvalidArgument) {
		t.Fatalf("http URL without AllowHTTP: %v", err)
	}
	notAdmin := adminCaller
	notAdmin.Ops = []core.Op{core.OpRead}
	if _, err := a.CreateWebhook(ctx, notAdmin, api.CreateWebhookRequest{URL: "https://example.com/h"}); !isCode(err, apierr.OpForbidden) {
		t.Fatalf("without admin: %v", err)
	}
	last := appendEv(t, es, core.EventChangesetMerged, `{}`, "/r/a.txt")

	created, err := a.CreateWebhook(ctx, adminCaller, api.CreateWebhookRequest{URL: "https://example.com/h",
		Types: []core.EventType{core.EventChangesetMerged}, Prefixes: []string{"/r/"}})
	if err != nil {
		t.Fatal(err)
	}
	h := created.Webhook
	if !strings.HasPrefix(h.HookID, "wh_") || len(h.HookID) != 29 || h.Cursor != last || h.State != api.WebhookActive ||
		h.KeyID != "k_admin" || h.Owner != "user:admin" || len(created.Secret) != 43 {
		t.Fatalf("created %+v secret %q", h, created.Secret)
	}
	row, ok, err := es.Webhook(ctx, h.HookID)
	if err != nil || !ok {
		t.Fatalf("row: %v %v", ok, err)
	}
	if string(row.SecretEnc) == created.Secret || string(xor(row.SecretEnc)) != created.Secret {
		t.Fatalf("secret_enc is not the sealed secret")
	}
	list, err := a.ListWebhooks(ctx, adminCaller)
	if err != nil || len(list) != 1 || list[0].HookID != h.HookID || !list[0].CreatedAt.Equal(h.CreatedAt) ||
		len(list[0].Types) != 1 || list[0].Prefixes[0] != "/r/" {
		t.Fatalf("list %+v %v (created %v)", list, err, h.CreatedAt)
	}
	if err := a.DeleteWebhook(ctx, adminCaller, h.HookID, nil); err != nil {
		t.Fatal(err)
	}
	if err := a.DeleteWebhook(ctx, adminCaller, h.HookID, nil); !isCode(err, apierr.NotFound) {
		t.Fatalf("second delete: %v", err)
	}
}

func TestEventsAPIListFiltersByKeyPaths(t *testing.T) {
	ctx := context.Background()
	a, es, _ := newEventsAPI(t, true)
	e1 := appendEv(t, es, core.EventChangesetMerged, `{"files":[{"path":"/a/x"}]}`, "/a/x")
	appendEv(t, es, core.EventChangesetMerged, `{"files":[{"path":"/b/y"}]}`, "/b/y")
	e3 := appendEv(t, es, core.EventChangesetMerged, `{"seq":7,"files":[{"path":"/a/z"},{"path":"/b/w"}],"prefixes":["/a/","/b/"]}`, "/a/z", "/b/w")
	e4 := appendEv(t, es, core.EventDraftCreated, `{"paths":["/a/"]}`, "/a/")
	e5 := appendEv(t, es, core.EventDraftStateChanged, `{"draft_id":"d_1"}`)

	aKey := core.Caller{KeyID: "k_a", Paths: []string{"/a/"}, Ops: []core.Op{core.OpRead}, MaxLevel: 1}
	page, err := a.ListEvents(ctx, aKey, api.EventQuery{Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	var ids []int64
	for _, e := range page.Events {
		ids = append(ids, e.ID)
	}
	if len(ids) != 3 || ids[0] != e1 || ids[1] != e3 || ids[2] != e4 || page.NextAfter != e5 {
		t.Fatalf("a-key sees %v next %d; want [%d %d %d] next %d", ids, page.NextAfter, e1, e3, e4, e5)
	}
	var data struct {
		Seq      json.Number `json:"seq"`
		Files    []struct{ Path string }
		Prefixes []string
	}
	if err := json.Unmarshal(page.Events[1].Data, &data); err != nil {
		t.Fatal(err)
	}
	if data.Seq != "7" || len(data.Files) != 1 || data.Files[0].Path != "/a/z" || len(data.Prefixes) != 1 || data.Prefixes[0] != "/a/" {
		t.Fatalf("redacted data %s", page.Events[1].Data)
	}

	page, err = a.ListEvents(ctx, adminCaller, api.EventQuery{After: e1, Types: []core.EventType{core.EventChangesetMerged}, Prefix: "/b/", Limit: 1})
	if err != nil || len(page.Events) != 1 || page.Events[0].ID != e1+1 || page.NextAfter != e1+1 {
		t.Fatalf("admin /b/ limit 1: %+v %v", page, err)
	}
	if !strings.Contains(string(page.Events[0].Data), "/b/y") {
		t.Fatalf("admin data changed: %s", page.Events[0].Data)
	}
	all, err := a.ListEvents(ctx, adminCaller, api.EventQuery{Limit: 100})
	if err != nil || len(all.Events) != 5 {
		t.Fatalf("admin sees %d events: %v", len(all.Events), err)
	}
}

func TestEventsAPIWaitWakesOnNotify(t *testing.T) {
	ctx := context.Background()
	_, es, _ := newEventsAPI(t, true)
	// Poll an hour: only Notify can end the second wait early.
	a2, err := store.NewEventsAPI(store.EventsAPIConfig{Store: es, Secrets: xorBox{}, Poll: time.Hour, Policy: store.TestNoPolicy})
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	page, err := a2.ListEvents(ctx, adminCaller, api.EventQuery{Wait: 100 * time.Millisecond, Limit: 10})
	if err != nil || len(page.Events) != 0 || time.Since(start) < 100*time.Millisecond {
		t.Fatalf("empty wait: %+v %v after %v", page, err, time.Since(start))
	}
	done := make(chan api.EventPage, 1)
	go func() {
		p, err := a2.ListEvents(ctx, adminCaller, api.EventQuery{Wait: 30 * time.Second, Limit: 10})
		if err != nil {
			t.Error(err)
		}
		done <- p
	}()
	time.Sleep(100 * time.Millisecond)
	id := appendEv(t, es, core.EventChangesetMerged, `{}`, "/a/x")
	a2.Notify(id)
	select {
	case p := <-done:
		if len(p.Events) != 1 || p.Events[0].ID != id {
			t.Fatalf("woken page %+v", p)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Notify did not wake the waiting ListEvents")
	}
}

func TestKeyAccess(t *testing.T) {
	ctx := context.Background()
	db := pgtest.New(t)
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	insertKey := func(id string, paths []string, expires *time.Time, revoked bool) {
		t.Helper()
		var rev *time.Time
		if revoked {
			rev = &now
		}
		if _, err := db.Pool.Exec(ctx, `INSERT INTO access_keys (key_id, secret_sha256, principal, author_name, author_email,
			kind, paths, ops, issued_by, expires_at, revoked_at, created_at)
			VALUES ($1::text, sha256(convert_to($1::text, 'UTF8')), 'user:x', 'X', 'x@example.com', 1, $2, '{read,admin}', 'user:x', $3, $4, $5)`,
			id, paths, expires, rev, now); err != nil {
			t.Fatal(err)
		}
	}
	past := now.Add(-time.Hour)
	insertKey("k_ok", []string{"/a/"}, nil, false)
	insertKey("k_revoked", []string{"/"}, nil, true)
	insertKey("k_expired", []string{"/"}, &past, false)
	acc := store.NewKeyAccess(db.Pool, store.WithClock(func() time.Time { return now }), store.WithPolicy(store.TestNoPolicy))
	ev := events.OutboxEvent{EventID: 1, Type: core.EventChangesetMerged, Paths: []string{"/a/x", "/b/y"},
		Payload: json.RawMessage(`{"files":[{"path":"/a/x"},{"path":"/b/y"}]}`)}
	out, ok, err := acc.Visible(ctx, events.Webhook{KeyID: "k_ok"}, ev)
	if err != nil || !ok || len(out.Paths) != 1 || strings.Contains(string(out.Payload), "/b/y") {
		t.Fatalf("k_ok: %+v %v %v", out, ok, err)
	}
	if _, ok, err := acc.Visible(ctx, events.Webhook{KeyID: "k_ok"}, events.OutboxEvent{Paths: []string{"/b/y"}}); err != nil || ok {
		t.Fatalf("k_ok on /b/ only: %v %v", ok, err)
	}
	for _, id := range []string{"k_revoked", "k_expired", "k_missing"} {
		if _, _, err := acc.Visible(ctx, events.Webhook{KeyID: id}, ev); !errors.Is(err, events.ErrKeyInactive) {
			t.Fatalf("%s: %v, want ErrKeyInactive", id, err)
		}
	}
}

func isCode(err error, code apierr.Code) bool {
	var ce *core.Error
	return errors.As(err, &ce) && ce.Code == code
}

// A crash after CreateWebhook commits but before the HTTP layer stores the
// 201 reply: the retry with the same Idempotency-Key replays the first hook
// (same hook_id and secret) and webhooks has one row (D21).
func TestEventsAPICreateWebhookCrashWindow(t *testing.T) {
	ctx := context.Background()
	a, es, db := newEventsAPI(t, false)
	idems := store.NewIdemStore(db.Pool)

	cw, idem := newCrashWindow(t, idems, "wh-1", 201)
	created, err := a.CreateWebhook(ctx, adminCaller, api.CreateWebhookRequest{URL: "https://example.com/h", Idem: idem})
	if err != nil {
		t.Fatal(err)
	}
	got := cw.replay()
	var stored api.CreatedWebhook
	if err := json.Unmarshal(got.Response, &stored); err != nil {
		t.Fatal(err)
	}
	if got.StatusCode != 201 || stored.Webhook.HookID != created.Webhook.HookID || stored.Secret != created.Secret {
		t.Fatalf("stored reply %d %s, created %s", got.StatusCode, got.Response, created.Webhook.HookID)
	}
	cw.complete(201, []byte(`{}`))
	if again := cw.replay(); string(again.Response) != string(got.Response) {
		t.Fatalf("Complete after the store's write changed the reply to %s", again.Response)
	}
	if hooks, err := es.Webhooks(ctx); err != nil || len(hooks) != 1 {
		t.Fatalf("webhooks = %d (%v), want 1", len(hooks), err)
	}

	// A rejected request stores nothing; the HTTP layer settles the key.
	cw2, idem2 := newCrashWindow(t, idems, "wh-2", 201)
	if _, err := a.CreateWebhook(ctx, adminCaller, api.CreateWebhookRequest{URL: "http://example.com/h", Idem: idem2}); !isCode(err, apierr.InvalidArgument) {
		t.Fatalf("http URL: %v", err)
	}
	cw2.pending()
}

// The same window on DELETE /webhooks/{hook_id}: the retry replays 204
// instead of answering NOT_FOUND for the hook the first request removed.
func TestEventsAPIDeleteWebhookCrashWindow(t *testing.T) {
	ctx := context.Background()
	a, es, db := newEventsAPI(t, false)
	idems := store.NewIdemStore(db.Pool)
	created, err := a.CreateWebhook(ctx, adminCaller, api.CreateWebhookRequest{URL: "https://example.com/h"})
	if err != nil {
		t.Fatal(err)
	}

	cw, idem := newCrashWindow(t, idems, "del-1", 204)
	if err := a.DeleteWebhook(ctx, adminCaller, created.Webhook.HookID, idem); err != nil {
		t.Fatal(err)
	}
	if got := cw.replay(); got.StatusCode != 204 || got.Response != nil {
		t.Fatalf("stored reply %d %q, want 204 with no body", got.StatusCode, got.Response)
	}
	if hooks, err := es.Webhooks(ctx); err != nil || len(hooks) != 0 {
		t.Fatalf("webhooks = %d (%v), want 0", len(hooks), err)
	}

	cw2, idem2 := newCrashWindow(t, idems, "del-2", 204)
	if err := a.DeleteWebhook(ctx, adminCaller, created.Webhook.HookID, idem2); !isCode(err, apierr.NotFound) {
		t.Fatalf("second delete: %v", err)
	}
	cw2.pending()
}

// The placeholder is gone by the time the write commits: the write rolls
// back with IDEM_IN_PROGRESS instead of landing without its stored reply,
// which a retry with the same key would then run a second time (#60).
func TestEventsAPIWebhookIdemLost(t *testing.T) {
	ctx := context.Background()
	a, es, db := newEventsAPI(t, false)
	idems := store.NewIdemStore(db.Pool)

	cw, idem := newCrashWindow(t, idems, "wh-lost", 201)
	cw.lose()
	if _, err := a.CreateWebhook(ctx, adminCaller, api.CreateWebhookRequest{URL: "https://example.com/h", Idem: idem}); !isCode(err, apierr.IdemInProgress) {
		t.Fatalf("create with a lost placeholder: %v, want IDEM_IN_PROGRESS", err)
	}
	if hooks, err := es.Webhooks(ctx); err != nil || len(hooks) != 0 {
		t.Fatalf("webhooks = %d (%v), want 0", len(hooks), err)
	}

	created, err := a.CreateWebhook(ctx, adminCaller, api.CreateWebhookRequest{URL: "https://example.com/h"})
	if err != nil {
		t.Fatal(err)
	}
	cw2, idem2 := newCrashWindow(t, idems, "del-lost", 204)
	cw2.lose()
	if err := a.DeleteWebhook(ctx, adminCaller, created.Webhook.HookID, idem2); !isCode(err, apierr.IdemInProgress) {
		t.Fatalf("delete with a lost placeholder: %v, want IDEM_IN_PROGRESS", err)
	}
	if hooks, err := es.Webhooks(ctx); err != nil || len(hooks) != 1 {
		t.Fatalf("webhooks = %d (%v), want 1", len(hooks), err)
	}
}
