package pgcore

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

// Tests need a PostgreSQL 16 server: HUM_TEST_PG_DSN is a DSN for a role that
// may create databases. Each test gets a fresh database with every
// migrations/*.sql applied in file-name order, and drops it afterwards.
// Without the variable the tests are skipped.

// migrationUp joins the goose Up section of each migration, oldest first, so
// the tests run on the schema humd migrates to rather than on 0001 alone.
func migrationUp(t *testing.T) string {
	t.Helper()
	_, file, _, _ := runtime.Caller(0)
	dir := filepath.Join(filepath.Dir(file), "..", "..", "..", "migrations")
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".sql") {
			names = append(names, e.Name())
		}
	}
	if len(names) == 0 {
		t.Fatalf("no migrations in %s", dir)
	}
	sort.Strings(names)
	var up strings.Builder
	for _, name := range names {
		b, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		s := string(b)
		i := strings.Index(s, "-- +goose Up")
		j := strings.Index(s, "-- +goose Down")
		if i < 0 || j < i {
			t.Fatalf("%s: goose Up/Down markers not found", name)
		}
		fmt.Fprintf(&up, "-- %s\n%s\n", name, s[i:j])
	}
	return up.String()
}

type env struct {
	t     *testing.T
	ctx   context.Context
	pool  *pgxpool.Pool
	svc   *Service
	obj   *memStore
	note  *countNotifier
	admin core.Caller
	clock *testClock
	// faults makes one query fail when armed; see failQuery.
	faults *queryFaults
}

func newEnv(t *testing.T) *env {
	t.Helper()
	dsn := os.Getenv("HUM_TEST_PG_DSN")
	if dsn == "" {
		t.Skip("HUM_TEST_PG_DSN not set")
	}
	ctx := context.Background()
	adminConn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	var rb [6]byte
	_, _ = rand.Read(rb[:])
	db := "hum_test_" + hex.EncodeToString(rb[:])
	if _, err := adminConn.Exec(ctx, "CREATE DATABASE "+db); err != nil {
		t.Fatalf("create db: %v", err)
	}
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.Database = db
	cfg.MaxConns = 30
	faults := &queryFaults{}
	cfg.ConnConfig.Tracer = faults
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		pool.Close()
		_, _ = adminConn.Exec(context.Background(), "DROP DATABASE IF EXISTS "+db+" WITH (FORCE)")
		_ = adminConn.Close(context.Background())
	})
	if _, err := pool.Exec(ctx, migrationUp(t)); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	e := &env{t: t, ctx: ctx, pool: pool, obj: newMemStore(), note: &countNotifier{}, clock: &testClock{}, faults: faults}
	e.svc, err = New(Config{Pool: pool, Objects: e.obj, Merger: &testMerger{}, Notifier: e.note})
	if err != nil {
		t.Fatal(err)
	}
	issued, err := e.svc.Bootstrap(ctx, core.BootstrapRequest{Principal: "user:root", AuthorName: "Root", AuthorEmail: "root@example.com", Name: "root"})
	if err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	e.admin, err = e.svc.Authenticate(ctx, issued.Secret)
	if err != nil {
		t.Fatalf("authenticate root: %v", err)
	}
	return e
}

// key issues a child of the admin key and authenticates it.
func (e *env) key(req core.IssueKeyRequest) (core.Caller, core.IssuedKey) {
	e.t.Helper()
	return e.keyFrom(e.admin, req)
}

func (e *env) keyFrom(parent core.Caller, req core.IssueKeyRequest) (core.Caller, core.IssuedKey) {
	e.t.Helper()
	if req.Kind == 0 {
		req.Kind = core.KeyService
	}
	if req.Name == "" {
		req.Name = "test"
	}
	k, err := e.svc.IssueKey(e.ctx, parent, req)
	if err != nil {
		e.t.Fatalf("issue key: %v", err)
	}
	c, err := e.svc.Authenticate(e.ctx, k.Secret)
	if err != nil {
		e.t.Fatalf("authenticate: %v", err)
	}
	return c, k
}

func wantCode(t *testing.T, err error, code apierr.Code) *core.Error {
	t.Helper()
	var ce *core.Error
	if !errors.As(err, &ce) {
		t.Fatalf("want %s, got %v", code, err)
	}
	if ce.Code != code {
		t.Fatalf("want %s, got %s (%s)", code, ce.Code, ce.Message)
	}
	return ce
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// memStore is an in-memory core.ObjectStore.
type memStore struct {
	mu sync.Mutex
	m  map[string][]byte
}

func newMemStore() *memStore { return &memStore{m: map[string][]byte{}} }

func (s *memStore) Put(ctx context.Context, key string, size int64, body io.Reader) error {
	b, err := io.ReadAll(body)
	if err != nil {
		return err
	}
	if int64(len(b)) != size {
		return fmt.Errorf("size %d != %d", len(b), size)
	}
	s.mu.Lock()
	s.m[key] = b
	s.mu.Unlock()
	return nil
}

func (s *memStore) Get(ctx context.Context, key string) (io.ReadCloser, error) {
	s.mu.Lock()
	b, ok := s.m[key]
	s.mu.Unlock()
	if !ok {
		return nil, fmt.Errorf("no object %s", key)
	}
	return io.NopCloser(bytes.NewReader(b)), nil
}

func (s *memStore) GetRange(ctx context.Context, key string, off, n int64) (io.ReadCloser, error) {
	rc, err := s.Get(ctx, key)
	if err != nil {
		return nil, err
	}
	b, _ := io.ReadAll(rc)
	if off > int64(len(b)) {
		off = int64(len(b))
	}
	end := off + n
	if end > int64(len(b)) {
		end = int64(len(b))
	}
	return io.NopCloser(bytes.NewReader(b[off:end])), nil
}

func (s *memStore) Copy(ctx context.Context, src, dst string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.m[src]
	if !ok {
		return fmt.Errorf("no object %s", src)
	}
	s.m[dst] = b
	return nil
}

func (s *memStore) Delete(ctx context.Context, key string) error {
	s.mu.Lock()
	delete(s.m, key)
	s.mu.Unlock()
	return nil
}

func (s *memStore) Exists(ctx context.Context, key string) (bool, error) {
	s.mu.Lock()
	_, ok := s.m[key]
	s.mu.Unlock()
	return ok, nil
}

func (s *memStore) SignGet(ctx context.Context, key string, ttl time.Duration) (string, error) {
	return "https://objects.test/" + key, nil
}

// testMerger is a trivial line merger: if one side equals base the other
// wins; if both sides only appended to base, base+target-tail+draft-tail;
// otherwise a conflict with one hunk.
type testMerger struct{}

func (testMerger) Merge3(st core.Strategy, base, target, draft []byte) ([]byte, bool, []core.Hunk, error) {
	switch {
	case bytes.Equal(base, target):
		return draft, true, nil, nil
	case bytes.Equal(base, draft), bytes.Equal(target, draft):
		return target, true, nil, nil
	}
	if st != core.StrategyNone && bytes.HasPrefix(target, base) && bytes.HasPrefix(draft, base) {
		x := target[len(base):]
		out := append(append([]byte{}, target...), draft[len(base):]...)
		if len(x) > 0 && x[len(x)-1] != '\n' {
			out = append(append(append([]byte{}, target...), '\n'), draft[len(base):]...)
		}
		return out, true, nil, nil
	}
	return nil, false, []core.Hunk{{BaseLines: core.LineRange{From: 1, To: 1}, TargetLines: core.LineRange{From: 1, To: 1},
		DraftLines: core.LineRange{From: 1, To: 1}, Base: string(base), Target: string(target), Draft: string(draft)}}, nil
}

type countNotifier struct {
	mu  sync.Mutex
	ids []int64
}

func (n *countNotifier) Notify(id int64) {
	n.mu.Lock()
	n.ids = append(n.ids, id)
	n.mu.Unlock()
}

type testClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.t.IsZero() {
		return time.Now()
	}
	return c.t
}
