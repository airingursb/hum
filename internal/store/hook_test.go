package store_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

// newHookReceiver answers each webhook POST with respond(body).
func newHookReceiver(t *testing.T, respond func(body []byte) int) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		w.WriteHeader(respond(b))
	}))
	t.Cleanup(srv.Close)
	return srv
}
