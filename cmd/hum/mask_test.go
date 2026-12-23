package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/airingursb/hum/internal/apierr"
)

// Concealed paths (13.4 遮蔽, #118 I-7). The CLI does not know path levels:
// it prints humd's error object as sent, so a path humd left out of an error
// (a concealed path answered as "does not exist", a 403 without the level)
// is not filled in from the command line.
func TestConcealedErrorsPrintedAsSent(t *testing.T) {
	notFound := `{"code":"NOT_FOUND","message":"not found","next":["hum ls /hum/"],"details":{},"request_id":"req_1","retryable":false}`
	forbidden := `{"code":"PATH_FORBIDDEN","message":"key may not write this path","next":[],` +
		`"details":{"path":"/hum/secret/plan.md","need":"write","key_id":"key_1","key_paths":["/hum/"],"key_ops":["read","write"]},"request_id":"req_2","retryable":false}`
	url := cannedServerStatus(t, map[string]cannedReply{
		"GET /api/v1/files":              {404, `{"error":` + notFound + `}`},
		"GET /api/v1/history":            {404, `{"error":` + notFound + `}`},
		"GET /api/v1/drafts/d1":          {200, `{"draft_id":"d1","rev":1,"state":"open","title":"t","paths":["/hum/"]}`},
		"POST /api/v1/drafts/d1/changes": {403, `{"error":` + forbidden + `}`},
	})
	e := env{"HUM_SERVER": url}

	for _, args := range [][]string{
		{"cat", "/hum/secret/plan.md"},
		{"log", "/hum/secret/plan.md"},
	} {
		r := run(t, nil, e, "", args...)
		if want := `{"ok":false,"error":` + notFound + "}\n"; r.code != apierr.ExitNotFound || r.stdout != want {
			t.Errorf("%v: exit %d\n got %s\nwant %s", args, r.code, r.stdout, want)
		}
		if strings.Contains(r.stdout, "level") {
			t.Errorf("%v: CLI added a level: %s", args, r.stdout)
		}
		r = run(t, nil, e, "", append([]string{args[0], "-H"}, args[1:]...)...)
		if r.code != apierr.ExitNotFound || strings.Contains(r.stdout, "/hum/secret") {
			t.Errorf("%v -H: exit %d, the CLI put the path back: %s", args, r.code, r.stdout)
		}
	}

	r := run(t, nil, e, "x", "write", "/hum/secret/plan.md", "--draft", "d1", "--rev", "1", "--base-blob", "sha256:"+strings.Repeat("0", 64))
	if want := `{"ok":false,"error":` + forbidden + "}\n"; r.code != apierr.ExitAuth || r.stdout != want {
		t.Errorf("write: exit %d\n got %s\nwant %s", r.code, r.stdout, want)
	}
}

type cannedReply struct {
	status int
	body   string
}

// cannedServerStatus is cannedServer with a status per route.
func cannedServerStatus(t *testing.T, routes map[string]cannedReply) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, ok := routes[r.Method+" "+r.URL.Path]
		if !ok {
			c = cannedReply{500, `{"error":{"code":"INTERNAL","message":"unexpected","next":[],"details":{},"retryable":false}}`}
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(c.status)
		_, _ = w.Write([]byte(c.body))
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}
