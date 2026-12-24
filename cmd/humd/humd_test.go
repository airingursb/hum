package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/client"
	"github.com/airingursb/hum/internal/core"
)

// freshDB creates a throwaway database on HUM_TEST_PG_DSN and returns its DSN.
func freshDB(t *testing.T) string {
	t.Helper()
	dsn := os.Getenv("HUM_TEST_PG_DSN")
	if dsn == "" {
		t.Skip("HUM_TEST_PG_DSN not set")
	}
	ctx := context.Background()
	admin, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	var b [6]byte
	_, _ = rand.Read(b[:])
	name := "humd_test_" + hex.EncodeToString(b[:])
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+name); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = admin.Exec(context.Background(), "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)")
		_ = admin.Close(context.Background())
	})
	return withDatabase(t, dsn, name)
}

// withDatabase points dsn (URL or keyword/value form) at database name.
func withDatabase(t *testing.T, dsn, name string) string {
	t.Helper()
	var out string
	if strings.Contains(dsn, "://") {
		u, err := url.Parse(dsn)
		if err != nil {
			t.Fatal(err)
		}
		u.Path = "/" + name
		out = u.String()
	} else {
		out = dsn + " dbname=" + name // a later keyword wins
	}
	cfg, err := pgx.ParseConfig(out)
	if err != nil || cfg.Database != name {
		t.Fatalf("could not point %q at %s", dsn, name)
	}
	return out
}

func freePort(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().String()
}

// TestServeEndToEnd boots humd on a fresh database and drives acceptance
// rows 5, 6, 7 and 7.14 through the real HTTP API with the typed client.
func TestServeEndToEnd(t *testing.T) {
	dsn := freshDB(t)
	addr := freePort(t)
	master := make([]byte, 32)
	_, _ = rand.Read(master)
	envm := map[string]string{
		"HUM_PG_DSN": dsn, "HUM_FS_DIR": t.TempDir(), "HUM_LISTEN": addr,
		"HUM_PUBLIC_URL": "http://" + addr, "HUM_MASTER_KEY": base64.StdEncoding.EncodeToString(master),
		"HUM_LOG_LEVEL": "warn",
	}

	var out, errb bytes.Buffer
	if code := run([]string{"bootstrap", "--principal", "user:t", "--author-name", "T", "--author-email", "t@example.com"}, env(envm), &out, &errb); code != 0 {
		t.Fatalf("bootstrap exit %d: %s", code, errb.String())
	}
	// Output: "created admin key ...", blank line, the indented key, ...
	lines := strings.Split(out.String(), "\n")
	key := ""
	if len(lines) > 2 && strings.HasPrefix(lines[2], "  ") {
		key = strings.TrimSpace(lines[2])
	}
	if key == "" {
		t.Fatalf("no key in bootstrap output")
	}
	envm["HUM_KEY"] = key
	out.Reset()
	if code := run([]string{"repo", "create", "demo"}, env(envm), &out, &errb); code != 0 || !strings.Contains(out.String(), "/demo/") {
		t.Fatalf("repo create exit %d: %s %s", code, out.String(), errb.String())
	}
	// --export-max-level (D43 Q10): an unknown level is a usage error
	// before core; a configured one reaches core, which refuses it until
	// it stores repos.export_max_level, rather than make the repo without.
	out.Reset()
	errb.Reset()
	if code := run([]string{"repo", "create", "lv", "--export-max-level", "vault"}, env(envm), &out, &errb); code != 2 ||
		!strings.Contains(errb.String(), "public (0), internal (1), restricted (2)") {
		t.Fatalf("repo create unknown level exit %d: %s %s", code, out.String(), errb.String())
	}
	errb.Reset()
	if code := run([]string{"repo", "create", "lv", "--export-max-level", "internal"}, env(envm), &out, &errb); code != 1 ||
		!strings.Contains(errb.String(), "export_max_level") || out.Len() != 0 {
		t.Fatalf("repo create with level exit %d: %s %s", code, out.String(), errb.String())
	}
	errb.Reset()

	cfg, err := LoadConfig(env(envm))
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- serve(ctx, cfg, slog.New(slog.NewTextHandler(io.Discard, nil))) }()
	waitReady(t, "http://"+addr)

	c := client.New("http://"+addr, key)
	write := func(draft string, rev int, path, content string) int {
		t.Helper()
		b64 := base64.StdEncoding.EncodeToString([]byte(content))
		ch := client.Change{Path: path, Op: "add", ContentB64: &b64}
		if f, err := c.ReadFile(ctx, client.ReadFileRequest{Path: path}); err == nil && f.Exists {
			blob := f.Blob
			ch.Op, ch.BaseBlob = "modify", &blob
		}
		r, err := c.WriteChanges(ctx, draft, client.ChangesRequest{ExpectedRev: rev, Changes: []client.Change{ch}}, "")
		if err != nil {
			t.Fatalf("write %s: %v", path, err)
		}
		return r.Rev
	}
	open := func(paths ...string) string {
		t.Helper()
		d, err := c.OpenDraft(ctx, client.OpenDraftRequest{Title: "t", Paths: paths}, "")
		if err != nil {
			t.Fatal(err)
		}
		return d.DraftID
	}
	merge := func(draft string, rev int) (*client.MergeResponse, error) {
		return c.Merge(ctx, draft, rev, "")
	}
	read := func(path string) string {
		t.Helper()
		f, err := c.ReadFile(ctx, client.ReadFileRequest{Path: path})
		if err != nil || f.Content == nil {
			t.Fatalf("read %s: %v", path, err)
		}
		return *f.Content
	}

	// 5: write and merge moves main by one.
	d := open("/demo/")
	m, err := merge(d, write(d, 0, "/demo/a.txt", "1\n2\n3\n4\n5\n"))
	if err != nil || m.Seq != 1 {
		t.Fatalf("first merge: %+v %v", m, err)
	}
	// 6: different lines of one file from two drafts both land.
	a, b := open("/demo/a.txt"), open("/demo/a.txt")
	ra, rb := write(a, 0, "/demo/a.txt", "ONE\n2\n3\n4\n5\n"), write(b, 0, "/demo/a.txt", "1\n2\n3\n4\nFIVE\n")
	if _, err := merge(a, ra); err != nil {
		t.Fatal(err)
	}
	if m, err := merge(b, rb); err != nil || m.Seq != 3 {
		t.Fatalf("second clean merge: %+v %v", m, err)
	}
	if got := read("/demo/a.txt"); got != "ONE\n2\n3\n4\nFIVE\n" {
		t.Fatalf("merged content %q", got)
	}
	// 7: the same line from two drafts: the second gets MERGE_CONFLICT.
	x, y := open("/demo/a.txt"), open("/demo/a.txt")
	rx, ry := write(x, 0, "/demo/a.txt", "ONE\nx\n3\n4\nFIVE\n"), write(y, 0, "/demo/a.txt", "ONE\ny\n3\n4\nFIVE\n")
	if _, err := merge(x, rx); err != nil {
		t.Fatal(err)
	}
	_, err = merge(y, ry)
	if e, ok := client.AsError(err); !ok || e.Code != apierr.MergeConflict {
		t.Fatalf("want MERGE_CONFLICT, got %v", err)
	}
	// 7.14: writing what main already has does not make a version.
	u := open("/demo/a.txt")
	m, err = merge(u, write(u, 0, "/demo/a.txt", read("/demo/a.txt")))
	if err != nil || !m.Unchanged || m.Seq != 4 {
		t.Fatalf("unchanged merge: %+v %v", m, err)
	}

	stop()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("serve returned %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("serve did not stop")
	}
}

func waitReady(t *testing.T, base string) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		resp, err := http.Get(base + "/readyz")
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == 200 {
				return
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatal("humd not ready")
}

func TestLevelByIDOrName(t *testing.T) {
	lc := core.DefaultLevelConfig()
	for v, want := range map[string]core.Level{"0": 0, "public": 0, "1": 1, "restricted": 2} {
		if got, err := levelByIDOrName(lc, v); err != nil || got != want {
			t.Fatalf("%s: %d %v", v, got, err)
		}
	}
	for _, v := range []string{"3", "-1", "01", "Public", ""} {
		var ue usageError
		if _, err := levelByIDOrName(lc, v); !errors.As(err, &ue) {
			t.Fatalf("%q: %v", v, err)
		}
	}
}

func TestRepoCreateArgs(t *testing.T) {
	for _, args := range [][]string{
		{"repo", "create", "kb", "--export-max-level"},
		{"repo", "create", "kb", "--export-remote", "r", "--bogus", "x"},
		{"repo", "create", "kb", "extra"},
	} {
		var out, errb bytes.Buffer
		if code := run(args, env(map[string]string{"HUM_PG_DSN": "postgres://127.0.0.1:1/x", "HUM_FS_DIR": t.TempDir()}), &out, &errb); code != 2 ||
			!strings.Contains(errb.String(), "unexpected arguments") {
			t.Fatalf("%v: exit %d: %s", args, code, errb.String())
		}
	}
}
