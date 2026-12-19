package api

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

// syncBuf is a goroutine-safe log sink.
type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func newLoggedHarness(t *testing.T) (*harness, *syncBuf) {
	h := newHarness(t)
	buf := &syncBuf{}
	log := slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	h.srv = New(Config{Core: h.core, Idem: h.idem, Version: "0.1.0-test", Now: h.srv.now, Logger: log})
	return h, buf
}

func TestServerErrorsAreLogged(t *testing.T) {
	h, buf := newLoggedHarness(t)
	h.core.readFiles = func(core.Caller, core.ReadFilesRequest) (core.ReadFilesResult, error) {
		return core.ReadFilesResult{}, &core.Error{Code: apierr.Internal, Message: "internal error", Cause: errors.New("pg: relation path_versions is locked")}
	}
	r := h.do("GET", "/api/v1/files?path=/hum/a.go", secretAdmin, "", nil, "X-Request-Id", "req-read-1")
	e := r.errObj(t, 500, apierr.Internal)
	if strings.Contains(string(r.body), "path_versions") {
		t.Fatalf("cause leaked to the client: %s", r.body)
	}
	out := buf.String()
	if !strings.Contains(out, "level=ERROR") || !strings.Contains(out, "request_id=req-read-1") ||
		!strings.Contains(out, "relation path_versions is locked") || e["request_id"] != "req-read-1" {
		t.Fatalf("read 5xx not logged with request id and cause:\n%s", out)
	}

	// A non-core error from a write is INTERNAL; its text is logged.
	h.core.openDraft = func(core.Caller, core.OpenDraftRequest) (core.OpenDraftResult, error) {
		return core.OpenDraftResult{}, errors.New("tx: serialization failure")
	}
	r = h.do("POST", "/api/v1/drafts", secretAdmin, "lg1", map[string]any{"title": "t", "paths": []string{"/hum/"}}, "X-Request-Id", "req-write-1")
	r.errObj(t, 500, apierr.Internal)
	if out := buf.String(); !strings.Contains(out, "request_id=req-write-1") || !strings.Contains(out, "serialization failure") {
		t.Fatalf("write 5xx not logged:\n%s", out)
	}

	// 4xx are not logged at error level.
	before := strings.Count(buf.String(), "level=ERROR")
	h.do("GET", "/api/v1/files", secretAdmin, "", nil).errObj(t, 400, apierr.InvalidArgument)
	if strings.Count(buf.String(), "level=ERROR") != before {
		t.Fatalf("4xx logged as error:\n%s", buf.String())
	}
}

func TestReadyzLogsCause(t *testing.T) {
	h, buf := newLoggedHarness(t)
	h.srv = New(Config{Core: h.core, MemoryIdem: true, Logger: slog.New(slog.NewTextHandler(buf, nil)),
		PingDB: func(context.Context) error { return errors.New("dial tcp: connection refused") }})
	h.do("GET", "/readyz", "", "", nil).errObj(t, 503, apierr.Unavailable)
	if !strings.Contains(buf.String(), "connection refused") {
		t.Fatalf("readyz cause not logged:\n%s", buf.String())
	}
}
