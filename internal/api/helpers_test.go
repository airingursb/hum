package api

import (
	"bytes"
	"testing"
)

// writeTwice sends the same write twice with one Idempotency-Key and checks
// that core ran once, the second answer is a byte-identical replay and the
// stored row equals the response. It returns the first response.
func writeTwice(t *testing.T, h *harness, call, method, target, secret, key string, body any, wantStatus int) resp {
	t.Helper()
	before := h.core.count(call)
	r1 := h.do(method, target, secret, key, body)
	if r1.status != wantStatus || r1.header.Get("Idempotent-Replayed") != "" {
		t.Fatalf("%s %s: %d %v %s", method, target, r1.status, r1.header, r1.body)
	}
	checkStored(t, h, call, r1)
	r2 := h.do(method, target, secret, key, body)
	if r2.status != wantStatus || r2.header.Get("Idempotent-Replayed") != "true" || !bytes.Equal(r1.body, r2.body) {
		t.Fatalf("%s %s replay: %d %v\n%s\n%s", method, target, r2.status, r2.header, r1.body, r2.body)
	}
	if n := h.core.count(call) - before; n != 1 {
		t.Fatalf("%s ran %d times", call, n)
	}
	return r1
}

// noCall asserts core was not reached for call.
func noCall(t *testing.T, h *harness, call string) {
	t.Helper()
	if n := h.core.count(call); n != 0 {
		t.Fatalf("%s was called %d times", call, n)
	}
}
