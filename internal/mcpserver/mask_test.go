package mcpserver

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/airingursb/hum/internal/client"
	"github.com/airingursb/hum/internal/client/clienttest"
)

// Concealed paths (13.4 遮蔽, #118 I-7). hum mcp does not know path levels:
// it hands the agent humd's error object byte for byte, so what humd left
// out (a concealed path answered as "does not exist", a 403 without the
// level) stays out; the tool never adds a path, level or details of its own
// to a humd error.

// concealedHumd answers like humd for a key below the level of /hum/secret/:
// reads are 404 without details, writes 403 without need_level/path_level.
func concealedHumd(t *testing.T) (*HTTP, map[string]string) {
	t.Helper()
	bodies := map[string]string{
		"GET /api/v1/files":   `{"error":{"code":"NOT_FOUND","message":"not found","next":["hum ls /hum/"],"details":{},"request_id":"req_1","retryable":false}}`,
		"GET /api/v1/history": `{"error":{"code":"NOT_FOUND","message":"not found","next":[],"details":{},"request_id":"req_2","retryable":false}}`,
		"POST /api/v1/drafts/d1/changes": `{"error":{"code":"PATH_FORBIDDEN","message":"key may not write this path","next":[],` +
			`"details":{"path":"/hum/secret/plan.md","need":"write","key_id":"key_1","key_paths":["/hum/"],"key_ops":["read","write"]},"request_id":"req_3","retryable":false}}`,
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == "GET" && r.URL.Path == "/api/v1/drafts/d1" {
			_, _ = w.Write([]byte(`{"draft_id":"d1","rev":1,"state":"open","title":"t","paths":["/hum/"]}`))
			return
		}
		body, ok := bodies[r.Method+" "+r.URL.Path]
		if !ok {
			w.WriteHeader(500)
			_, _ = w.Write([]byte(`{"error":{"code":"INTERNAL","message":"unexpected","next":[],"details":{},"retryable":false}}`))
			return
		}
		if strings.Contains(body, "PATH_FORBIDDEN") {
			w.WriteHeader(403)
		} else {
			w.WriteHeader(404)
		}
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	c := client.New(srv.URL, clienttest.Key)
	c.Sleep = func(context.Context, time.Duration) error { return nil }
	c.MaxRetries = -1
	objs := map[string]string{}
	for k, v := range bodies {
		// the "error" member exactly as sent
		objs[k] = strings.TrimSuffix(strings.TrimPrefix(v, `{"error":`), `}`)
	}
	return NewHTTP(c), objs
}

func TestConcealedReadErrorIsHumdsObject(t *testing.T) {
	b, objs := concealedHumd(t)
	cs := connect(t, b)
	for _, c := range []struct {
		tool  string
		args  map[string]any
		route string
	}{
		{"hum_read", map[string]any{"path": "/hum/secret/plan.md"}, "GET /api/v1/files"},
		{"hum_log", map[string]any{"path": "/hum/secret/plan.md"}, "GET /api/v1/history"},
	} {
		res := callRaw(t, cs, c.tool, c.args)
		if !res.IsError {
			t.Fatalf("%s: not an error: %s", c.tool, text(res))
		}
		if want := `{"error":` + objs[c.route] + `}`; text(res) != want {
			t.Errorf("%s: text = %s\nwant humd's object byte for byte: %s", c.tool, text(res), want)
		}
		// Nothing the agent did not already have: the path it asked for is
		// not put back into message, next or details.
		if strings.Contains(text(res), "/hum/secret") || strings.Contains(text(res), "level") {
			t.Errorf("%s: tool added a concealed path or level: %s", c.tool, text(res))
		}
		checkErrorResult(t, c.tool, res, "NOT_FOUND")
	}
}

func TestConcealedWriteErrorKeepsHumdsDetails(t *testing.T) {
	b, objs := concealedHumd(t)
	cs := connect(t, b)
	e, raw := toolErr(t, cs, "hum_write", map[string]any{"draft": "d1", "path": "/hum/secret/plan.md", "content": "x"})
	if raw != objs["POST /api/v1/drafts/d1/changes"] {
		t.Errorf("error object changed:\n got %s\nwant %s", raw, objs["POST /api/v1/drafts/d1/changes"])
	}
	if e.Code != "PATH_FORBIDDEN" {
		t.Errorf("code = %s", e.Code)
	}
	for _, k := range []string{"need_level", "path_level"} {
		if _, ok := e.Details[k]; ok {
			t.Errorf("details gained %s: %v", k, e.Details)
		}
	}
}
