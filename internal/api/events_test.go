package api

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

const hookID = "wh_01JFR3ZB8W1V2Q6X7Y8Z9A0B1C"

func TestListEvents(t *testing.T) {
	h, ff := newFeatureHarness(t)
	var got EventQuery
	ff.listEvents = func(c core.Caller, q EventQuery) (EventPage, error) {
		got = q
		if q.After >= 10 {
			return EventPage{NextAfter: 12}, nil // rows the key can't read were skipped
		}
		return EventPage{Events: []Event{{ID: 7, Type: core.EventChangesetMerged, Schema: 1, At: t0,
			Actor: json.RawMessage(`{"principal":"user:alice"}`), Data: json.RawMessage(`{"ref":"main","seq":3}`)}}}, nil
	}
	r := h.do("GET", "/api/v1/events?after=3&types=changeset.merged,draft.conflict&prefix=/hum/&wait=30&limit=10", secretReadOnly, "", nil)
	m := r.json(t)
	e := m["events"].([]any)[0].(map[string]any)
	if r.status != 200 || got.After != 3 || len(got.Types) != 2 || got.Types[1] != core.EventDraftConflict || got.Prefix != "/hum/" ||
		got.Wait != 30*time.Second || got.Limit != 10 || m["next_after"] != float64(7) || e["type"] != "changeset.merged" ||
		e["schema"] != float64(1) || e["actor"].(map[string]any)["principal"] != "user:alice" || e["data"].(map[string]any)["seq"] != float64(3) {
		t.Fatalf("events: %d %s", r.status, r.body)
	}
	r = h.do("GET", "/api/v1/events?after=10", secretReadOnly, "", nil)
	if m := r.json(t); r.status != 200 || len(m["events"].([]any)) != 0 || m["next_after"] != float64(12) || got.Wait != 0 || got.Types != nil {
		t.Fatalf("events skip: %d %s", r.status, r.body)
	}
	r = h.do("GET", "/api/v1/events?after=20", secretReadOnly, "", nil)
	if m := r.json(t); m["next_after"] != float64(20) {
		t.Fatalf("next_after went back: %s", r.body)
	}
	calls := h.core.count("ListEvents")
	for _, q := range []string{"?after=-1", "?types=retention.pruned", "?types=nope", "?prefix=hum", "?wait=61", "?wait=-1", "?limit=0"} {
		h.do("GET", "/api/v1/events"+q, secretReadOnly, "", nil).errObj(t, 400, apierr.InvalidArgument)
	}
	h.do("GET", "/api/v1/events", secretNoRead, "", nil).errObj(t, 403, apierr.OpForbidden)
	if h.core.count("ListEvents") != calls {
		t.Fatal("bad requests reached the event reader")
	}
}

func testHook() Webhook {
	return Webhook{HookID: hookID, URL: "https://ci.example.com/hum", Types: []core.EventType{core.EventChangesetMerged},
		Prefixes: []string{"/hum/"}, KeyID: "k_01JFR3ZB8W1V2Q6X7Y8Z9A0B1C", Owner: "user:alice", State: WebhookRetrying,
		Cursor: 41, Attempts: 2, NextAttemptAt: t0.Add(time.Minute), LastStatus: 502, LastError: "bad gateway", CreatedAt: t0}
}

func TestCreateWebhook(t *testing.T) {
	h, ff := newFeatureHarness(t)
	var got CreateWebhookRequest
	ff.createHook = func(c core.Caller, r CreateWebhookRequest) (CreatedWebhook, error) {
		got = r
		if r.URL == "https://taken.example.com/" {
			return CreatedWebhook{}, &core.Error{Code: apierr.InvalidArgument, Message: "url is not allowed"}
		}
		return CreatedWebhook{Webhook: testHook(), Secret: "whsec_test"}, nil
	}
	body := map[string]any{"url": "https://ci.example.com/hum", "types": []string{"changeset.merged"}, "prefixes": []string{"/hum/"}}
	// The replay of a create is TestCreateWebhookReplayNeverStoresSecret (D40).
	r := h.do("POST", "/api/v1/webhooks", secretAdmin, "hook-1", body)
	m := r.json(t)
	w := m["webhook"].(map[string]any)
	if m["secret"] != "whsec_test" || w["hook_id"] != hookID || w["state"] != "retrying" || w["cursor"] != float64(41) ||
		w["last_status"] != float64(502) || w["next_attempt_at"] != "2026-12-19T10:01:00Z" || got.URL != "https://ci.example.com/hum" ||
		len(got.Types) != 1 || got.Prefixes[0] != "/hum/" {
		t.Fatalf("create: %s", r.body)
	}
	h.do("POST", "/api/v1/webhooks", secretAdmin, "hook-2", map[string]any{"url": "https://taken.example.com/"}).errObj(t, 400, apierr.InvalidArgument)
	if got.Types == nil || len(got.Types) != 0 || got.Prefixes != nil {
		t.Fatalf("empty filters: %+v", got)
	}
	calls := h.core.count("CreateWebhook")
	for i, b := range []any{
		map[string]any{},
		map[string]any{"url": "ftp://ci.example.com/"},
		map[string]any{"url": "http://ci.example.com/"}, // https only by default
		map[string]any{"url": "/relative"},
		map[string]any{"url": "https://u:p@ci.example.com/"},
		map[string]any{"url": "https://ci.example.com/", "types": []string{"retention.pruned"}},
		map[string]any{"url": "https://ci.example.com/", "prefixes": []string{"hum/"}},
		"{",
	} {
		h.do("POST", "/api/v1/webhooks", secretAdmin, "bad-"+string(rune('a'+i)), b).errObj(t, 400, apierr.InvalidArgument)
	}
	h.do("POST", "/api/v1/webhooks", secretAdmin, "", body).errObj(t, 400, apierr.IdemKeyRequired)
	h.do("POST", "/api/v1/webhooks", secretWriter, "hook-3", body).errObj(t, 403, apierr.OpForbidden)
	h.do("POST", "/api/v1/webhooks", secretAdmin, "hook-1", map[string]any{"url": "https://other.example.com/"}).errObj(t, 422, apierr.IdemKeyReused)
	if h.core.count("CreateWebhook") != calls {
		t.Fatal("bad requests reached the webhook store")
	}
}

func TestListWebhooks(t *testing.T) {
	h, ff := newFeatureHarness(t)
	ff.listHooks = func(c core.Caller) ([]Webhook, error) {
		hk := testHook()
		hk.State, hk.Attempts, hk.NextAttemptAt, hk.LastStatus, hk.LastError, hk.Types, hk.Prefixes = WebhookActive, 0, time.Time{}, 0, "", nil, nil
		return []Webhook{testHook(), hk}, nil
	}
	r := h.do("GET", "/api/v1/webhooks", secretAdmin, "", nil)
	m := r.json(t)
	hs := m["webhooks"].([]any)
	b := hs[1].(map[string]any)
	if r.status != 200 || len(hs) != 2 || b["state"] != "active" || b["last_status"] != nil || b["next_attempt_at"] != nil ||
		b["last_error"] != nil || len(b["types"].([]any)) != 0 || len(b["prefixes"].([]any)) != 0 {
		t.Fatalf("list: %d %s", r.status, r.body)
	}
	if _, ok := hs[0].(map[string]any)["secret"]; ok {
		t.Fatal("list shows a secret")
	}
	h.do("GET", "/api/v1/webhooks", secretWriter, "", nil).errObj(t, 403, apierr.OpForbidden)
	if h.core.count("ListWebhooks") != 1 {
		t.Fatal("forbidden request reached the webhook store")
	}
}

func TestDeleteWebhook(t *testing.T) {
	h, ff := newFeatureHarness(t)
	ff.deleteHook = func(c core.Caller, id string) error {
		if id != hookID {
			return &core.Error{Code: apierr.NotFound, Message: "no webhook " + id}
		}
		return nil
	}
	r := writeTwice(t, h, "DeleteWebhook", "DELETE", "/api/v1/webhooks/"+hookID, secretAdmin, "del-1", nil, 204)
	if len(r.body) != 0 || r.header.Get("Content-Type") != "" {
		t.Fatalf("204 with a body: %v %q", r.header, r.body)
	}
	h.do("DELETE", "/api/v1/webhooks/wh_01JFR3ZB8W1V2Q6X7Y8Z9A0B9Z", secretAdmin, "del-2", nil).errObj(t, 404, apierr.NotFound)
	calls := h.core.count("DeleteWebhook")
	h.do("DELETE", "/api/v1/webhooks/hook1", secretAdmin, "del-3", nil).errObj(t, 404, apierr.NotFound)
	h.do("DELETE", "/api/v1/webhooks/"+hookID, secretAdmin, "", nil).errObj(t, 400, apierr.IdemKeyRequired)
	h.do("DELETE", "/api/v1/webhooks/"+hookID, secretWriter, "del-4", nil).errObj(t, 403, apierr.OpForbidden)
	if h.core.count("DeleteWebhook") != calls {
		t.Fatal("bad requests reached the webhook store")
	}
}

// TestFeaturesOff: a server built without events, webhooks or jobs says so
// with 503 UNAVAILABLE after auth and ops, and consumes no Idempotency-Key.
func TestFeaturesOff(t *testing.T) {
	h := newHarness(t)
	for _, c := range []struct {
		method, target, secret string
		body                   any
	}{
		{"GET", "/api/v1/events", secretReadOnly, nil},
		{"POST", "/api/v1/webhooks", secretAdmin, map[string]any{"url": "https://ci.example.com/"}},
		{"GET", "/api/v1/webhooks", secretAdmin, nil},
		{"DELETE", "/api/v1/webhooks/" + hookID, secretAdmin, nil},
		{"POST", "/api/v1/imports", secretAdmin, map[string]any{"repo": "hum", "remote_url": "https://git.example.com/hum.git"}},
		{"POST", "/api/v1/exports", secretAdmin, map[string]any{"repo": "hum"}},
		{"GET", "/api/v1/imports/" + jobID, secretAdmin, nil},
		{"GET", "/api/v1/exports/" + jobID, secretAdmin, nil},
	} {
		r := h.do(c.method, c.target, c.secret, "off-1", c.body)
		e := r.errObj(t, 503, apierr.Unavailable)
		if e["retryable"] != true || r.header.Get("Retry-After") == "" {
			t.Fatalf("%s %s: %v %s", c.method, c.target, r.header, r.body)
		}
		h.do(c.method, c.target, secretNoRead, "off-1", c.body).errObj(t, 403, apierr.OpForbidden)
	}
	for _, rt := range [][2]string{{"POST", "/api/v1/webhooks"}, {"DELETE", "/api/v1/webhooks/{hook_id}"}, {"POST", "/api/v1/imports"}, {"POST", "/api/v1/exports"}} {
		if _, ok := h.idem.Get(ScopeHash("user:alice", rt[0], rt[1], "off-1")); ok {
			t.Fatalf("%s %s consumed the Idempotency-Key", rt[0], rt[1])
		}
	}
}

func TestCreateWebhookAllowHTTP(t *testing.T) {
	h, ff := newFeatureHarness(t)
	h.srv = New(Config{Core: h.core, Idem: h.idem, Now: h.srv.now, Logger: quiet,
		Events: ff, Webhooks: ff, Jobs: ff, WebhookAllowHTTP: true})
	ff.createHook = func(_ core.Caller, r CreateWebhookRequest) (CreatedWebhook, error) {
		return CreatedWebhook{Webhook: Webhook{HookID: hookID, URL: r.URL}, Secret: "s"}, nil
	}
	for i, u := range []string{"http://localhost:9000/hook", "https://ci.example.com/"} {
		if r := h.do("POST", "/api/v1/webhooks", secretAdmin, "http-ok-"+string(rune('a'+i)), map[string]any{"url": u}); r.status != 201 {
			t.Fatalf("POST /webhooks %s = %d %s, want 201", u, r.status, r.body)
		}
	}
	h.do("POST", "/api/v1/webhooks", secretAdmin, "http-3", map[string]any{"url": "ftp://ci.example.com/"}).errObj(t, 400, apierr.InvalidArgument)
}
