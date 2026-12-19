package api

import (
	"bytes"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

// secretCreate is one create whose reply carries a secret shown once (D40).
type secretCreate struct {
	call     string // fake method name
	target   string
	field    string // "key" or "webhook"
	idName   string // id field in the created object
	detail   string // details key of SECRET_NOT_REPLAYABLE
	next     string // first next command
	result   any    // a result core could return, for Encode
	secret   string // the secret in result
	resultID string
}

// checkSecretCreate sends the create, checks the secret is in the reply
// once and nowhere in the idempotency record, and that a replay answers
// 409 SECRET_NOT_REPLAYABLE with the created id without running core again.
func checkSecretCreate(t *testing.T, h *harness, sc secretCreate, auth, idemKey string, body any) {
	t.Helper()
	before := h.core.count(sc.call)
	r1 := h.do("POST", sc.target, auth, idemKey, body)
	m := r1.json(t)
	secret, _ := m["secret"].(string)
	obj, _ := m[sc.field].(map[string]any)
	if r1.status != 201 || secret == "" || obj == nil || r1.header.Get("Idempotent-Replayed") != "" {
		t.Fatalf("%s: %d %v %s", sc.call, r1.status, r1.header, r1.body)
	}
	id := obj[sc.idName].(string)

	// The stored record: 201 and the created object, no secret.
	idem := h.core.lastIdem(sc.call)
	if idem == nil || idem.Encode == nil {
		t.Fatalf("%s: no idempotency", sc.call)
	}
	rec, ok := h.idem.Get(idem.ScopeHash)
	if !ok || rec.State != IdemDone || rec.StatusCode != 201 {
		t.Fatalf("%s: stored %+v", sc.call, rec)
	}
	if bytes.Contains(rec.Response, []byte(secret)) || bytes.Contains(rec.Response, []byte(`"secret"`)) {
		t.Fatalf("%s: stored reply holds the secret: %s", sc.call, rec.Response)
	}
	var stored map[string]any
	if err := json.Unmarshal(rec.Response, &stored); err != nil || len(stored) != 1 || !reflect.DeepEqual(stored[sc.field], m[sc.field]) {
		t.Fatalf("%s: stored %s, sent %s (%v)", sc.call, rec.Response, r1.body, err)
	}

	// What core stores in its own transaction is the same redacted reply.
	status, b, err := idem.Encode(sc.result, nil)
	if err != nil || status != 201 || bytes.Contains(b, []byte(sc.secret)) || bytes.Contains(b, []byte(`"secret"`)) ||
		!bytes.Contains(b, []byte(sc.resultID)) {
		t.Fatalf("%s: Encode = %d %s %v", sc.call, status, b, err)
	}
	// Errors are stored as sent.
	status, b, err = idem.Encode(nil, &core.Error{Code: apierr.OpForbidden, Message: "no"})
	if err != nil || status != 403 || !bytes.Contains(b, []byte(`"code":"OP_FORBIDDEN"`)) {
		t.Fatalf("%s: Encode(err) = %d %s %v", sc.call, status, b, err)
	}

	// Replays: 409 with the id, twice, and core is not called again.
	for i := 0; i < 2; i++ {
		r := h.do("POST", sc.target, auth, idemKey, body)
		if r.header.Get("Idempotent-Replayed") != "true" || bytes.Contains(r.body, []byte(secret)) {
			t.Fatalf("%s replay %d: %v %s", sc.call, i, r.header, r.body)
		}
		e := r.errObj(t, 409, apierr.SecretNotReplayable)
		if !reflect.DeepEqual(e["details"], map[string]any{sc.detail: id}) || e["retryable"] != false {
			t.Fatalf("%s replay details: %s", sc.call, r.body)
		}
		if next := e["next"].([]any); len(next) == 0 || next[0] != sc.next+id {
			t.Fatalf("%s replay next: %s", sc.call, r.body)
		}
	}
	if n := h.core.count(sc.call) - before; n != 1 {
		t.Fatalf("%s ran %d times", sc.call, n)
	}
	// The stored row is unchanged by the replays.
	if again, _ := h.idem.Get(idem.ScopeHash); !bytes.Equal(again.Response, rec.Response) || again.StatusCode != 201 {
		t.Fatalf("%s: row changed: %+v", sc.call, again)
	}
}

func TestIssueKeyReplayNeverStoresSecret(t *testing.T) {
	h := newHarness(t)
	issue := map[string]any{"kind": "session", "paths": []string{"/hum/docs/"}, "ops": []string{"read"}, "expires_in": 3600, "agent_session": "s_1"}
	sec := "hum_" + strings.Repeat("Y", 42) + "B"
	checkSecretCreate(t, h, secretCreate{
		call: "IssueKey", target: "/api/v1/keys", field: "key", idName: "key_id", detail: "key_id", next: "hum key revoke ",
		result:   core.IssuedKey{Secret: sec, Info: core.KeyInfo{KeyID: "k_01JFR3ZB8W1V2Q6X7Y8Z9A0B7Q", Kind: core.KeySession, CreatedAt: t0}},
		secret:   sec,
		resultID: "k_01JFR3ZB8W1V2Q6X7Y8Z9A0B7Q",
	}, secretAdmin, "issue-1", issue)
	// Same key, other body: still IDEM_KEY_REUSED.
	issue["ops"] = []string{"read", "write"}
	h.do("POST", "/api/v1/keys", secretAdmin, "issue-1", issue).errObj(t, 422, apierr.IdemKeyReused)
	if n := h.core.count("IssueKey"); n != 1 {
		t.Fatalf("IssueKey ran %d times", n)
	}
}

func TestCreateWebhookReplayNeverStoresSecret(t *testing.T) {
	h, ff := newFeatureHarness(t)
	ff.createHook = func(core.Caller, CreateWebhookRequest) (CreatedWebhook, error) {
		return CreatedWebhook{Webhook: testHook(), Secret: "whsec_replay_test"}, nil
	}
	body := map[string]any{"url": "https://ci.example.com/hum"}
	other := testHook()
	other.HookID = "wh_01JFR3ZB8W1V2Q6X7Y8Z9A0B7Q"
	checkSecretCreate(t, h, secretCreate{
		call: "CreateWebhook", target: "/api/v1/webhooks", field: "webhook", idName: "hook_id", detail: "webhook_id", next: "hum webhook rm ",
		result:   CreatedWebhook{Webhook: other, Secret: "whsec_encode_test"},
		secret:   "whsec_encode_test",
		resultID: other.HookID,
	}, secretAdmin, "hook-r", body)
	h.do("POST", "/api/v1/webhooks", secretAdmin, "hook-r", map[string]any{"url": "https://other.example.com/"}).errObj(t, 422, apierr.IdemKeyReused)
}

// A stored 2xx reply that is not the expected shape answers 500 rather than
// guessing; it never answers the stored body as a success.
func TestSecretReplayBadStoredBody(t *testing.T) {
	for _, sr := range []*secretReply{keySecretReply, webhookSecretReply} {
		for _, b := range [][]byte{nil, []byte("{"), []byte(`{"key":{}}`), []byte(`{"webhook":{"hook_id":""}}`)} {
			if ce := toCoreError(sr.replay(b)); ce.Code != apierr.Internal {
				t.Fatalf("replay(%s) = %v", b, ce)
			}
		}
	}
}

// A replay of a create that failed is the stored error, byte for byte.
func TestSecretCreateErrorReplaysAsStored(t *testing.T) {
	h, ff := newFeatureHarness(t)
	ff.createHook = func(core.Caller, CreateWebhookRequest) (CreatedWebhook, error) {
		return CreatedWebhook{}, &core.Error{Code: apierr.InvalidArgument, Message: "url is not allowed"}
	}
	body := map[string]any{"url": "https://taken.example.com/"}
	r1 := h.do("POST", "/api/v1/webhooks", secretAdmin, "hook-e", body)
	r1.errObj(t, 400, apierr.InvalidArgument)
	r2 := h.do("POST", "/api/v1/webhooks", secretAdmin, "hook-e", body)
	if r2.status != 400 || r2.header.Get("Idempotent-Replayed") != "true" || !bytes.Equal(r1.body, r2.body) {
		t.Fatalf("replay: %d %v\n%s\n%s", r2.status, r2.header, r1.body, r2.body)
	}
}
