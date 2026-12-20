package testserver_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/airingursb/hum/internal/api"
	"github.com/airingursb/hum/internal/core"
	"github.com/airingursb/hum/internal/testserver"
)

// dropComplete forgets the HTTP layer's own settle step while armed, as if
// humd died right after the write's transaction committed and before it
// stored the reply (D21). Release still runs.
type dropComplete struct {
	api.IdemStore
	armed atomic.Bool
}

func (d *dropComplete) Complete(ctx context.Context, scope []byte, lease time.Time, status int, body []byte) error {
	if d.armed.Load() {
		return nil
	}
	return d.IdemStore.Complete(ctx, scope, lease, status, body)
}

// A retry with the same Idempotency-Key after that crash replays the first
// reply byte for byte, and the write happened once: for POST /webhooks,
// /imports and /exports (stored by internal/store) as for POST /repos
// (stored by core), and for POST /commit (core, in the merge's
// transaction). POST /keys (core) and POST /webhooks (store) carry a
// secret: their record holds the reply without it, so the retry answers
// 409 SECRET_NOT_REPLAYABLE with the id the first request created (D40).
func TestReplayAfterCrashBeforeReply(t *testing.T) {
	dsn := os.Getenv("HUM_TEST_PG_DSN")
	if dsn == "" {
		t.Skip("HUM_TEST_PG_DSN not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	drop := &dropComplete{}
	srv, err := testserver.Start(ctx, testserver.Options{DSN: dsn, JobPoll: time.Hour,
		WrapIdem: func(s api.IdemStore) api.IdemStore { drop.IdemStore = s; return drop }})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	if _, err := srv.Core.CreateRepo(ctx, srv.Admin, core.CreateRepoRequest{Name: "kb"}); err != nil {
		t.Fatal(err)
	}
	src := t.TempDir()
	remote := filepath.Join(t.TempDir(), "out.git")

	post := func(path, key string, body any) (int, []byte, string) {
		t.Helper()
		b, _ := json.Marshal(body)
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/api/v1"+path, bytes.NewReader(b))
		req.Header.Set("Authorization", "Bearer "+srv.AdminKey)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Idempotency-Key", key)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		out, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, out, resp.Header.Get("Idempotent-Replayed")
	}
	count := func(table string) int {
		t.Helper()
		var n int
		if err := srv.Pool.QueryRow(ctx, "SELECT count(*) FROM "+table).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	for _, c := range []struct {
		path, table string
		status      int
		body        any
		obj, id     string // a create with a secret: reply object and id field
		detail      string // its SECRET_NOT_REPLAYABLE details key
	}{
		{path: "/repos", table: "repos", status: http.StatusCreated, body: map[string]any{"name": "docs"}},
		{path: "/webhooks", table: "webhooks", status: http.StatusCreated, body: map[string]any{"url": "http://127.0.0.1:1/hook"},
			obj: "webhook", id: "hook_id", detail: "webhook_id"},
		{path: "/keys", table: "access_keys", status: http.StatusCreated,
			body: map[string]any{"kind": "person", "paths": []string{"/kb/"}, "ops": []string{"read"}},
			obj:  "key", id: "key_id", detail: "key_id"},
		{path: "/imports", table: "bridge_jobs", status: http.StatusAccepted, body: map[string]any{"repo": "kb", "remote_url": src}},
		{path: "/exports", table: "bridge_jobs", status: http.StatusAccepted, body: map[string]any{"repo": "kb", "remote": remote}},
		// POST /commit (D45): core stores the reply in the merge's transaction
		{path: "/commit", table: "changesets", status: http.StatusOK,
			body: map[string]any{"message": "kb: crash window", "changes": []map[string]any{{"path": "/kb/crash.md", "op": "add", "content_b64": "eAo="}}}},
	} {
		before := count(c.table)
		key := "crash" + c.path
		drop.armed.Store(true)
		st1, b1, _ := post(c.path, key, c.body)
		drop.armed.Store(false)
		if st1 != c.status {
			t.Fatalf("POST %s: %d %s", c.path, st1, b1)
		}
		st2, b2, replayed := post(c.path, key, c.body)
		if c.obj != "" {
			checkSecretReplay(t, ctx, srv, c.path, key, c.obj, c.id, c.detail, b1, st2, b2, replayed)
		} else if st2 != st1 || !bytes.Equal(b2, b1) || replayed != "true" {
			t.Fatalf("POST %s retried after the crash: %d %s (replayed %q), want the first reply %d %s", c.path, st2, b2, replayed, st1, b1)
		}
		if n := count(c.table); n != before+1 {
			t.Fatalf("POST %s twice with one key: %s has %d new rows, want 1", c.path, c.table, n-before)
		}
	}
}

// checkSecretReplay checks the retry of a create with a secret (D40): 409
// SECRET_NOT_REPLAYABLE naming what the first request created, and a stored
// record that holds neither the secret nor a "secret" field.
func checkSecretReplay(t *testing.T, ctx context.Context, srv *testserver.Server, path, key, obj, id, detail string, first []byte, st int, b []byte, replayed string) {
	t.Helper()
	var r1 map[string]any
	if err := json.Unmarshal(first, &r1); err != nil {
		t.Fatalf("POST %s: %v %s", path, err, first)
	}
	secret, _ := r1["secret"].(string)
	created, _ := r1[obj].(map[string]any)
	if secret == "" || created == nil {
		t.Fatalf("POST %s: first reply %s", path, first)
	}
	var r2 struct {
		Error struct {
			Code    string         `json:"code"`
			Details map[string]any `json:"details"`
		} `json:"error"`
	}
	if err := json.Unmarshal(b, &r2); err != nil || st != http.StatusConflict || replayed != "true" ||
		r2.Error.Code != "SECRET_NOT_REPLAYABLE" || r2.Error.Details[detail] != created[id] || bytes.Contains(b, []byte(secret)) {
		t.Fatalf("POST %s retried after the crash: %d %s (replayed %q)", path, st, b, replayed)
	}
	var stored []byte
	if err := srv.Pool.QueryRow(ctx, `SELECT response FROM idempotency_keys WHERE idem_key = $1 AND route = $2`,
		key, "/api/v1"+path).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if len(stored) == 0 || bytes.Contains(stored, []byte(secret)) || bytes.Contains(stored, []byte(`"secret"`)) {
		t.Fatalf("POST %s: stored reply %s", path, stored)
	}
}
