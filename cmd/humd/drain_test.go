package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"
)

// TestServeDrains: on stop, /readyz turns 503 at once while the API still
// answers for HUM_DRAIN_DELAY, a waiting GET /events returns at once, and
// serve returns soon after the delay.
func TestServeDrains(t *testing.T) {
	dsn := freshDB(t)
	addr := freePort(t)
	master := make([]byte, 32)
	_, _ = rand.Read(master)
	envm := map[string]string{
		"HUM_PG_DSN": dsn, "HUM_FS_DIR": t.TempDir(), "HUM_LISTEN": addr,
		"HUM_PUBLIC_URL": "http://" + addr, "HUM_MASTER_KEY": base64.StdEncoding.EncodeToString(master),
		"HUM_LOG_LEVEL": "warn", "HUM_DRAIN_DELAY": "1500ms",
	}
	var out, errb bytes.Buffer
	if code := run([]string{"bootstrap", "--principal", "user:t", "--author-name", "T", "--author-email", "t@example.com"}, env(envm), &out, &errb); code != 0 {
		t.Fatalf("bootstrap exit %d: %s", code, errb.String())
	}
	key := strings.TrimSpace(strings.Split(out.String(), "\n")[2])
	cfg, err := LoadConfig(env(envm))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.DrainDelay != 1500*time.Millisecond {
		t.Fatalf("drain delay %s", cfg.DrainDelay)
	}
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- serve(ctx, cfg, slog.New(slog.NewTextHandler(io.Discard, nil))) }()
	base := "http://" + addr
	waitReady(t, base)

	get := func(path string) (int, error) {
		req, _ := http.NewRequest("GET", base+path, nil)
		req.Header.Set("Authorization", "Bearer "+key)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return 0, err
		}
		defer resp.Body.Close()
		_, _ = io.Copy(io.Discard, resp.Body)
		return resp.StatusCode, nil
	}
	polled := make(chan time.Time, 1)
	go func() {
		if st, err := get("/api/v1/events?wait=60"); err != nil || st != 200 {
			t.Errorf("events wait: %d %v", st, err)
		}
		polled <- time.Now()
	}()
	time.Sleep(300 * time.Millisecond) // the wait is in progress
	stopped := time.Now()
	stop()

	deadline := time.Now().Add(time.Second)
	for {
		st, err := get("/readyz")
		if err == nil && st == 503 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("readyz did not turn 503: %d %v", st, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if st, err := get("/api/v1/refs"); err != nil || st != 200 {
		t.Fatalf("API during the drain delay: %d %v", st, err)
	}
	select {
	case at := <-polled:
		if at.Sub(stopped) > time.Second {
			t.Fatalf("events wait took %s after stop", at.Sub(stopped))
		}
	case <-time.After(5 * time.Second):
		t.Fatal("events wait not released")
	}
	select {
	case err := <-done:
		took := time.Since(stopped)
		if err != nil || took < cfg.DrainDelay || took > cfg.DrainDelay+3*time.Second {
			t.Fatalf("serve returned %v after %s", err, took)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("serve did not stop")
	}
	if _, err := get("/healthz"); err == nil {
		t.Fatal("still listening after serve returned")
	}
}
