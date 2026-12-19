package security

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/airingursb/hum/internal/events"
)

type hookDelivery struct {
	header http.Header
	body   []byte
	err    error
	status int
}

// Keep the receiver passive: verification happens on the test goroutine,
// after the registration response supplies the secret. A buffered channel
// avoids racing on that secret or calling Fatal from an HTTP handler.
func hookReceiver(t *testing.T, failFirst bool) (*httptest.Server, <-chan hookDelivery) {
	t.Helper()
	ch := make(chan hookDelivery, 32)
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		status := http.StatusNoContent
		if failFirst && attempts.Add(1) == 1 {
			status = http.StatusInternalServerError
		}
		if r.Method != http.MethodPost && err == nil {
			err = fmt.Errorf("delivery method = %s, want POST", r.Method)
		}
		if r.Header.Get("Content-Type") != "application/json" && err == nil {
			err = fmt.Errorf("delivery Content-Type = %q", r.Header.Get("Content-Type"))
		}
		select {
		case ch <- hookDelivery{header: r.Header.Clone(), body: body, err: err, status: status}:
		default:
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(status)
	}))
	t.Cleanup(srv.Close)
	return srv, ch
}

func registerHook(t *testing.T, e *env, key, target string) (string, string) {
	t.Helper()
	// No subscription prefix: permission filtering must do the exclusion,
	// rather than a /kb/docs/ subscription masking a missing key check.
	r := e.do("POST", "/api/v1/webhooks", key, map[string]any{"url": target, "types": []string{"changeset.merged"}})
	if r.status != http.StatusCreated {
		t.Fatalf("register webhook: status=%d", r.status)
	}
	var created struct {
		Secret  string `json:"secret"`
		Webhook struct {
			ID    string `json:"hook_id"`
			State string `json:"state"`
		} `json:"webhook"`
	}
	if err := json.Unmarshal(r.body, &created); err != nil {
		t.Fatalf("decode webhook registration: %v", err)
	}
	if len(created.Secret) != 43 || created.Webhook.ID == "" || created.Webhook.State != "active" {
		t.Fatal("registration missing a D38 secret or active webhook")
	}
	return created.Webhook.ID, created.Secret
}

func awaitDelivery(t *testing.T, ch <-chan hookDelivery) hookDelivery {
	t.Helper()
	timer := time.NewTimer(10 * time.Second)
	defer timer.Stop()
	select {
	case d := <-ch:
		if d.err != nil {
			t.Fatal(d.err)
		}
		return d
	case <-timer.C:
		t.Fatal("timed out waiting for webhook delivery")
		return hookDelivery{}
	}
}

// Compute the receiver's MAC independently of events.Sign/Verify. D38 says
// the HMAC key is the returned secret's ASCII bytes, not decoded base64url.
func deliveryMACMatches(header string, body []byte, secret string) bool {
	var timestamp string
	var signatures [][]byte
	for _, field := range strings.Split(header, ",") {
		key, value, found := strings.Cut(strings.TrimSpace(field), "=")
		if !found {
			return false
		}
		switch key {
		case "t":
			if timestamp != "" {
				return false
			}
			timestamp = value
		case "v1":
			sig, err := hex.DecodeString(value)
			if err != nil || len(sig) != sha256.Size {
				return false
			}
			signatures = append(signatures, sig)
		}
	}
	if _, err := strconv.ParseInt(timestamp, 10, 64); err != nil {
		return false
	}
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(timestamp + "."))
	_, _ = mac.Write(body)
	want := mac.Sum(nil)
	for _, sig := range signatures {
		if hmac.Equal(sig, want) {
			return true
		}
	}
	return false
}

func assertHookDelivery(t *testing.T, d hookDelivery, secret string, seq int64) string {
	t.Helper()
	signature := d.header.Get(events.HeaderSignature)
	if signature == "" || !deliveryMACMatches(signature, d.body, secret) {
		t.Error("delivery has no valid D38 HMAC signature")
	}
	if len(d.body) == 0 {
		t.Fatal("empty delivery body")
	}
	tampered := bytes.Clone(d.body)
	tampered[len(tampered)/2] ^= 1
	if deliveryMACMatches(signature, tampered, secret) {
		t.Error("signature still verifies after changing one body byte")
	}
	var ev struct {
		ID   int64  `json:"id"`
		Type string `json:"type"`
		Data struct {
			Seq int64 `json:"seq"`
		} `json:"data"`
	}
	if err := json.Unmarshal(d.body, &ev); err != nil {
		t.Fatal(err)
	}
	id := d.header.Get(events.HeaderEventID)
	if ev.ID <= 0 || id != strconv.FormatInt(ev.ID, 10) || ev.Type != "changeset.merged" || d.header.Get(events.HeaderEventType) != ev.Type || ev.Data.Seq != seq {
		t.Errorf("delivery headers/envelope do not match main@%d: event=%+v, id=%q, type=%q", seq, ev, id, d.header.Get(events.HeaderEventType))
	}
	if attempt, err := strconv.Atoi(d.header.Get(events.HeaderAttempt)); err != nil || attempt <= 0 {
		t.Errorf("missing/invalid %s: %q", events.HeaderAttempt, d.header.Get(events.HeaderAttempt))
	}
	return id
}

func TestWebhookSignaturesAndRetry(t *testing.T) {
	e := newEnv(t)
	receiver, deliveries := hookReceiver(t, true)
	_, secret := registerHook(t, e, e.srv.AdminKey, receiver.URL)
	seq1 := commitHTTP(t, e, e.srv.AdminKey, "/kb/docs/", "/kb/docs/hook-first.md", "first\n")
	first := awaitDelivery(t, deliveries)
	firstID := assertHookDelivery(t, first, secret, seq1)
	retry := awaitDelivery(t, deliveries)
	retryID := assertHookDelivery(t, retry, secret, seq1)
	if first.status != http.StatusInternalServerError || retry.status != http.StatusNoContent || !bytes.Equal(first.body, retry.body) {
		t.Errorf("expected first delivery to fail with 500 and retry the same event with 204; statuses=%d/%d, same body=%t", first.status, retry.status, bytes.Equal(first.body, retry.body))
	}
	if firstID != retryID {
		t.Errorf("retry changed %s: first=%q retry=%q", events.HeaderEventID, firstID, retryID)
	}
	if first.header.Get(events.HeaderAttempt) != "1" || retry.header.Get(events.HeaderAttempt) != "2" {
		t.Errorf("%s: first=%q retry=%q, want 1/2", events.HeaderAttempt,
			first.header.Get(events.HeaderAttempt), retry.header.Get(events.HeaderAttempt))
	}
	seq2 := commitHTTP(t, e, e.srv.AdminKey, "/kb/docs/", "/kb/docs/hook-second.md", "second\n")
	second := awaitDelivery(t, deliveries)
	secondID := assertHookDelivery(t, second, secret, seq2)
	if firstID == secondID || retryID == secondID {
		t.Errorf("two merges reused %s: first=%q retry=%q second=%q", events.HeaderEventID, firstID, retryID, secondID)
	}
	t.Logf("two merges main@%d/main@%d: %s=%s/%s; all three signatures valid, one-byte tampering rejected", seq1, seq2, events.HeaderEventID, firstID, secondID)
}

func TestWebhookScopeFiltersSecretOnlyMerge(t *testing.T) {
	e := newEnv(t)
	receiver, deliveries := hookReceiver(t, false)
	r := e.do("POST", "/api/v1/webhooks", e.docsKey, map[string]any{"url": receiver.URL, "types": []string{"changeset.merged"}})
	if r.status != http.StatusForbidden {
		t.Errorf("ordinary docs key registering an admin-only webhook: %d", r.status)
	}
	// Webhook registration requires admin in v0.1; adding that operation
	// does not widen this key's /kb/docs/ path scope.
	key := scopedKey(e, "docs-hook", "/kb/docs/", []string{"read", "admin"})
	id, secret := registerHook(t, e, key, receiver.URL)
	secretSeq := commitHTTP(t, e, e.srv.AdminKey, "/kb/secret/", "/kb/secret/hook-only.md", "hidden webhook change\n")
	// A subsequent visible merge is a barrier: receiving it proves that the
	// ordered dispatcher passed the secret-only event, without a sleep-based
	// "nothing arrived yet" assertion that could hide a stalled worker.
	docsSeq := commitHTTP(t, e, e.srv.AdminKey, "/kb/docs/", "/kb/docs/hook-visible.md", "visible webhook change\n")
	d := awaitDelivery(t, deliveries)
	assertHookDelivery(t, d, secret, docsSeq)
	if l := leaks(d.body, ""); len(l) != 0 || bytes.Contains(d.body, []byte("hook-only.md")) {
		t.Errorf("docs webhook exposed secret-only paths: markers=%q, body=%s", l, d.body)
	}
	if !bytes.Contains(d.body, []byte("/kb/docs/hook-visible.md")) {
		t.Error("docs webhook omitted its visible file")
	}
	// Confirm the hook cursor has actually acknowledged the visible event,
	// then inspect any queued unexpected delivery without racing on the 204.
	deadline := time.NewTimer(10 * time.Second)
	defer deadline.Stop()
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	for {
		r := e.do("GET", "/api/v1/webhooks", e.srv.AdminKey, nil)
		if !statusOK(ok, r.status) {
			t.Fatalf("list webhooks: %d", r.status)
		}
		hooks, _ := r.json(t)["webhooks"].([]any)
		acknowledged := false
		for _, raw := range hooks {
			h, _ := raw.(map[string]any)
			cursor, _ := h["cursor"].(float64)
			// The cursor may already have skipped later draft-state events
			// that do not match this hook's changeset.merged subscription.
			if h["hook_id"] == id && cursor >= float64(mustEventID(t, d)) && h["state"] == "active" {
				acknowledged = true
			}
		}
		if acknowledged {
			break
		}
		select {
		case <-deadline.C:
			t.Fatal("docs webhook did not acknowledge the visible event")
		case <-tick.C:
		}
	}
	select {
	case extra := <-deliveries:
		t.Errorf("unexpected extra scoped delivery: %s", extra.body)
	default:
	}
	t.Logf("docs-only webhook skipped secret-only main@%d and acknowledged docs main@%d", secretSeq, docsSeq)
}

func mustEventID(t *testing.T, d hookDelivery) int64 {
	t.Helper()
	id, err := strconv.ParseInt(d.header.Get(events.HeaderEventID), 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	return id
}
