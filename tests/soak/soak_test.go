// Package soak is the small fault soak of design 17.1 ⑧ (issue #99): keep
// merging while humd is killed with SIGKILL and restarted again and again,
// then check that nothing a client was told had merged is lost and that
// main's versions are contiguous.
//
// It builds cmd/humd, runs it as a child process on a fresh database of the
// server in HUM_TEST_PG_DSN (skipped without it, and with -short) with a temp
// directory as the object store, and drives it over HTTP with
// internal/client.
//
// Every kill lands while at least one merge request is in flight (the main
// loop waits, up to killAim, for one), and the test fails unless enough of
// them were hit: a merge whose attempt was lost and then acknowledged on a
// retry ("late") or left unknown. Every lost call (broken connection, 5xx)
// must have been in flight at a kill or sent within a few seconds after one;
// anything else is a failure.
//
// Duration: CI runs `go test ./...` with the default of 20s of killing (the
// whole test then takes about 40-60s). For a long soak set the duration and
// raise go test's own timeout to match, e.g.
//
//	HUM_SOAK_DURATION=30m go test -count=1 -timeout 45m -v -run TestSoakKillNine ./tests/soak/
//
//	HUM_SOAK_DURATION  how long to keep killing, default 20s
//	HUM_SOAK_SEED      seed of the kill intervals, default random (printed)
//	HUM_SOAK_KEEP=1    keep the work directory (humd logs) even on success
//
// On failure the work directory with humd.log is kept and its path printed.
//
// Leftovers. humd runs in its own process group, and the test kills that
// whole group (humd and its git children) when it ends, fails or is
// interrupted by t.Fatal. If the test binary itself dies (go test -timeout
// panic, kill -9 of go test, Ctrl-C at a bad moment) no cleanup runs; clean
// up by hand:
//
//	pkill -9 -f '/hum-soak-[^/]*/humd serve'            # humd and, via its group, git
//	psql "$HUM_TEST_PG_DSN" -Atc "SELECT datname FROM pg_database WHERE datname LIKE 'hum\_soak\_%'"
//	psql "$HUM_TEST_PG_DSN" -c 'DROP DATABASE hum_soak_<id> WITH (FORCE)'   # each one listed
//	rm -rf "${TMPDIR:-/tmp}"/hum-soak-*
package soak

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	mrand "math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/client"
)

const (
	workers  = 4
	repo     = "soak"
	callWait = 10 * time.Second // HTTP timeout of one call
	// heldWait is the HTTP timeout of retrying a lost open or write. humd
	// answers at once unless the key is still held by the killed request;
	// then it waits for the lease to run out (up to core.IdempotencyLease,
	// 10 s), and the worker starts over instead of waiting along: four
	// stuck workers would leave the next kills nothing to hit.
	heldWait = time.Second

	defaultDuration = 20 * time.Second // what CI runs; HUM_SOAK_DURATION for more
	// graceAfter is how long after the killing stops the workers keep
	// retrying a merge whose outcome they do not know yet (lost, REF_MOVED,
	// IDEM_IN_PROGRESS). Past it the merge is recorded as unknown and left
	// to the final check. The lease of a killed request is
	// core.IdempotencyLease (10 s), so merges caught by the last kills
	// mostly resolve inside it; any that stay unknown are fine, the final
	// check reads their drafts.
	graceAfter = 15 * time.Second
	// killAim bounds how long the main loop waits for a merge in flight
	// before it kills anyway (and counts a miss).
	killAim = 5 * time.Second
	// lostSlack is added to the slowest restart (kill to /readyz 200) to
	// get the window after a kill in which calls sent then may be lost
	// because of it (see lostCall).
	lostSlack = 3 * time.Second
)

// ---------- humd as a child process ----------

type humd struct {
	bin     string
	env     []string
	url     string
	logFile *os.File

	mu   sync.Mutex
	cmd  *exec.Cmd
	done chan struct{}
}

func (h *humd) command(args ...string) *exec.Cmd {
	cmd := exec.Command(h.bin, args...)
	cmd.Env = h.env
	return cmd
}

// start runs `humd serve` and waits until /readyz answers 200.
func (h *humd) start() error {
	h.mu.Lock()
	cmd := h.command("serve")
	cmd.Stdout, cmd.Stderr = h.logFile, h.logFile
	// Its own process group, so kill reaches the git children too and a
	// Ctrl-C to go test does not reach humd behind the test's back.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		h.mu.Unlock()
		return err
	}
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	h.cmd, h.done = cmd, done
	h.mu.Unlock()

	cl := &http.Client{Timeout: time.Second}
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case <-done:
			return fmt.Errorf("humd exited during start: %v", cmd.ProcessState)
		default:
		}
		if res, err := cl.Get(h.url + "/readyz"); err == nil {
			res.Body.Close()
			if res.StatusCode == http.StatusOK {
				return nil
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	return errors.New("humd not ready after 60s")
}

// kill sends SIGKILL to humd's process group and waits for humd to be gone.
func (h *humd) kill() {
	h.mu.Lock()
	cmd, done := h.cmd, h.done
	h.mu.Unlock()
	if cmd == nil {
		return
	}
	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	<-done
}

// stop ends humd politely at the end of the test, then kills whatever is
// left of its process group.
func (h *humd) stop() {
	h.mu.Lock()
	cmd, done := h.cmd, h.done
	h.mu.Unlock()
	if cmd == nil {
		return
	}
	_ = cmd.Process.Signal(syscall.SIGTERM)
	select {
	case <-done:
	case <-time.After(30 * time.Second):
	}
	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	<-done
}

// ---------- what the workers saw ----------

type merged struct {
	worker  int
	n       int
	draftID string
	path    string
	content string
	seq     int64
	late    bool // the reply came on a retry after a lost attempt
}

type unknown struct {
	worker  int
	n       int
	draftID string
	path    string
	content string
	why     string
}

// lostCall is one call whose outcome was lost (no reply, broken connection
// or 5xx). Each must be explained by a kill: the kill came while the call
// was in flight (start <= kill <= end), or the call was sent within the
// restart window after a kill (kill <= start <= kill+window).
//
// The window is judged on the start, not the end: a call sent while humd is
// down or still recovering may hang until its callWait timeout (10 s) before
// it fails, and on a slow or loaded machine its end then falls well past
// the window although the kill explains it. Judging on the start keeps the
// window tight (slowest restart + lostSlack) without padding it by callWait.
type lostCall struct {
	start, end time.Time
	what       string
}

// explainedBy reports whether the kill at k explains lc (see lostCall).
func (lc lostCall) explainedBy(k time.Time, window time.Duration) bool {
	inFlight := !lc.start.After(k) && !lc.end.Before(k)
	sentAfter := !lc.start.Before(k) && lc.start.Sub(k) <= window
	return inFlight || sentAfter
}

type ledger struct {
	mu        sync.Mutex
	merged    []merged
	unknown   []unknown
	lost      []lostCall
	rejected  []string // a call answered with an error no kill explains
	abandoned int      // attempts given up before merge was sent
}

func (l *ledger) addMerged(m merged) { l.mu.Lock(); l.merged = append(l.merged, m); l.mu.Unlock() }
func (l *ledger) addUnknown(u unknown) {
	l.mu.Lock()
	l.unknown = append(l.unknown, u)
	l.mu.Unlock()
}
func (l *ledger) addLost(what string, start time.Time, err error) {
	end := time.Now()
	l.mu.Lock()
	l.lost = append(l.lost, lostCall{start, end, what + ": " + err.Error()})
	l.mu.Unlock()
}
func (l *ledger) reject(s string) { l.mu.Lock(); l.rejected = append(l.rejected, s); l.mu.Unlock() }
func (l *ledger) giveUp()         { l.mu.Lock(); l.abandoned++; l.mu.Unlock() }

// shared is what the main loop and the workers share.
type shared struct {
	stop     atomic.Bool  // no new attempts
	grace    atomic.Int64 // unix ns after which retries stop; 0 while killing
	inflight atomic.Int32 // merges sent and not answered yet, retries after a lost attempt not counted
	bg       sync.WaitGroup
	l        ledger
}

func (s *shared) pastGrace() bool {
	g := s.grace.Load()
	return g != 0 && time.Now().UnixNano() > g
}

// retryAfter waits as long as err's Retry-After (at least 1 s), but no
// longer than the grace deadline.
func (s *shared) retryAfter(err error) {
	d := time.Second
	if ce, ok := client.AsError(err); ok && ce.RetryAfter > d {
		d = ce.RetryAfter
	}
	for end := time.Now().Add(d); time.Now().Before(end) && !s.pastGrace(); {
		time.Sleep(100 * time.Millisecond)
	}
}

// lost reports whether err means the call's outcome is unknown: the server
// was not reached, the connection broke, or it answered 5xx.
func lost(err error) bool {
	ce, ok := client.AsError(err)
	if !ok {
		return true // not even an *Error: a transport failure of some kind
	}
	return ce.Local && ce.Status == 0 || ce.Status >= 500 || ce.Code == apierr.Unavailable
}

func code(err error) apierr.Code {
	if ce, ok := client.AsError(err); ok {
		return ce.Code
	}
	return ""
}

// backoff waits before retry n (1-based): 100 ms doubling to 1 s, jittered.
func backoff(n int) {
	d := 100 * time.Millisecond << min(n-1, 4)
	if d > time.Second {
		d = time.Second
	}
	time.Sleep(d/2 + mrand.N(d/2+1))
}

// calls returns the two ways a worker named who calls humd.
//
// send runs one call and records it when its outcome was lost. what names
// the attempt ("#n ..."); send may run on a background merge.
//
// retry runs f with backoff while its outcome is lost; it stops after the
// grace deadline, and when a retry got no answer within heldWait. wasLost
// tells whether some attempt was lost.
func (s *shared) calls(who string) (send func(string, func(context.Context) error) error,
	retry func(string, func(context.Context) error) (wasLost bool, err error)) {
	sendFor := func(wait time.Duration, what string, f func(context.Context) error) (timedOut bool, err error) {
		start := time.Now()
		ctx, cancel := context.WithTimeout(context.Background(), wait)
		defer cancel()
		err = f(ctx)
		if err != nil && lost(err) {
			s.l.addLost(who+" "+what, start, err)
			timedOut = ctx.Err() != nil
		}
		return timedOut, err
	}
	send = func(what string, f func(context.Context) error) error {
		_, err := sendFor(callWait, what, f)
		return err
	}
	retry = func(what string, f func(context.Context) error) (wasLost bool, err error) {
		wait := callWait
		for a := 1; ; a++ {
			timedOut, err := sendFor(wait, what, f)
			if err == nil || !lost(err) {
				return wasLost, err
			}
			if s.pastGrace() || wasLost && timedOut {
				return true, err
			}
			wasLost, wait = true, heldWait
			backoff(a)
		}
	}
	return send, retry
}

// worker opens a draft, adds one file only it writes, merges, and repeats
// until s.stop is set. Every call is retried with its own Idempotency-Key.
func worker(id int, c *client.Client, s *shared, runID string) {
	l := &s.l
	n := 0
	send, retry := s.calls(fmt.Sprintf("w%d", id))
	// giveUp drops an attempt before its merge was sent. Only a kill
	// explains that: a call lost until the grace deadline, or the key of an
	// attempt lost to a kill, still held (heldWait, IDEM_IN_PROGRESS).
	giveUp := func(what string, err error, wasLost bool) {
		if !lost(err) && (!wasLost || code(err) != apierr.IdemInProgress) {
			l.reject(fmt.Sprintf("w%d #%d: %s: code %q (after a lost attempt: %v): %v", id, n, what, code(err), wasLost, err))
		}
		l.giveUp()
	}
	for n = 1; !s.stop.Load(); n++ {
		path := fmt.Sprintf("/%s/w%d/%05d.txt", repo, id, n)
		content := fmt.Sprintf("worker %d merge %d run %s\n", id, n, runID)

		var d *client.DraftOpened
		openKey := client.NewULID()
		wasLost, err := retry(fmt.Sprintf("#%d open draft", n), func(ctx context.Context) (err error) {
			d, err = c.OpenDraft(ctx, client.OpenDraftRequest{Title: fmt.Sprintf("w%d #%d", id, n),
				Paths: []string{fmt.Sprintf("/%s/w%d/", repo, id)}}, openKey)
			return err
		})
		if err != nil {
			// The dead request's lease holds the key. Start over with a
			// fresh draft.
			giveUp("open draft", err, wasLost)
			continue
		}
		var w *client.RevisionResult
		writeKey := client.NewULID()
		wasLost, err = retry(fmt.Sprintf("#%d write %s", n, d.DraftID), func(ctx context.Context) (err error) {
			w, err = c.WriteChanges(ctx, d.DraftID, client.ChangesRequest{ExpectedRev: d.Rev,
				Changes: []client.Change{{Path: path, Op: "add", ContentB64: client.InlineContent([]byte(content))}}}, writeKey)
			return err
		})
		if err != nil {
			giveUp("write "+d.DraftID, err, wasLost)
			continue
		}
		mergeOnce(id, n, c, s, send, d.DraftID, w.Rev, path, content)
	}
}

// mergeOnce merges a draft with one Idempotency-Key, retrying until it
// knows the outcome or the grace deadline passes, and records what it saw.
func mergeOnce(id, n int, c *client.Client, s *shared, send func(string, func(context.Context) error) error,
	draftID string, rev int, path, content string) {
	mergeKey := client.NewULID()
	s.mergeLoop(1, false, id, n, c, send, mergeKey, draftID, rev, path, content)
}

// mergeLoop is mergeOnce from attempt a on. The worker runs it in the
// foreground until an attempt is lost; the retries go to a background
// goroutine, because humd holds them while the killed request's lease runs
// (up to core.IdempotencyLease). So the worker goes on merging and the next
// kill still finds fresh merges in flight. inflight counts only those: a
// held retry is no merge under way, and a kill aimed at one hits nothing new.
func (s *shared) mergeLoop(a int, wasLost bool, id, n int, c *client.Client,
	send func(string, func(context.Context) error) error,
	mergeKey, draftID string, rev int, path, content string) {
	l := &s.l
	unknownBecause := func(why string) {
		l.addUnknown(unknown{id, n, draftID, path, content, why})
	}
	for ; ; a++ {
		var m *client.MergeResponse
		err := send(fmt.Sprintf("#%d merge %s", n, draftID), func(ctx context.Context) (err error) {
			if !wasLost {
				s.inflight.Add(1)
				defer s.inflight.Add(-1)
			}
			m, err = c.Merge(ctx, draftID, rev, mergeKey)
			return err
		})
		if err == nil {
			if !m.Merged || m.Seq <= 0 {
				l.reject(fmt.Sprintf("w%d #%d draft %s: merge 200 but merged=%v seq=%d: %s", id, n, draftID, m.Merged, m.Seq, m.Raw))
			} else {
				l.addMerged(merged{worker: id, n: n, draftID: draftID, path: path, content: content, seq: m.Seq, late: wasLost})
			}
			return
		}
		switch cd := code(err); {
		case lost(err):
			if !s.pastGrace() {
				if !wasLost {
					s.bg.Add(1)
					go func() {
						defer s.bg.Done()
						backoff(a)
						s.mergeLoop(a+1, true, id, n, c, send, mergeKey, draftID, rev, path, content)
					}()
					return
				}
				backoff(a)
				continue
			}
			unknownBecause("still lost at the grace deadline: " + err.Error())
		case cd == apierr.IdemInProgress && wasLost:
			// The lost attempt may still be running, or humd died under
			// it and its lease keeps the key busy. Wait as told.
			if !s.pastGrace() {
				s.retryAfter(err)
				continue
			}
			unknownBecause("IDEM_IN_PROGRESS at the grace deadline")
		case cd == apierr.RefMoved:
			// "merge again with the same idempotency key", until grace.
			if !s.pastGrace() {
				backoff(a)
				continue
			}
			if wasLost {
				unknownBecause("REF_MOVED at the grace deadline after a lost attempt")
			} else {
				l.reject(fmt.Sprintf("w%d #%d draft %s: merge still REF_MOVED at the grace deadline: %v", id, n, draftID, err))
			}
		default:
			l.reject(fmt.Sprintf("w%d #%d draft %s: merge: code %q (after a lost attempt: %v): %v", id, n, draftID, cd, wasLost, err))
		}
		return
	}
}

// ---------- the test ----------

func TestSoakKillNine(t *testing.T) {
	dsn := os.Getenv("HUM_TEST_PG_DSN")
	if dsn == "" {
		t.Skip("HUM_TEST_PG_DSN not set")
	}
	if testing.Short() {
		t.Skip("soak test skipped with -short")
	}
	dur := defaultDuration
	if v := os.Getenv("HUM_SOAK_DURATION"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d <= 0 {
			t.Fatalf("HUM_SOAK_DURATION=%q: want a duration like 60s", v)
		}
		dur = d
	}
	seed := uint64(time.Now().UnixNano())
	if v := os.Getenv("HUM_SOAK_SEED"); v != "" {
		s, err := strconv.ParseUint(v, 10, 64)
		if err != nil {
			t.Fatalf("HUM_SOAK_SEED=%q: want a whole number", v)
		}
		seed = s
	}
	rng := mrand.New(mrand.NewPCG(seed, seed^0x9e3779b97f4a7c15))
	var rb [3]byte
	_, _ = rand.Read(rb[:])
	runID := hex.EncodeToString(rb[:])

	work, err := os.MkdirTemp("", "hum-soak-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if t.Failed() || os.Getenv("HUM_SOAK_KEEP") == "1" {
			t.Logf("kept %s (humd.log); rerun the kill pattern with HUM_SOAK_SEED=%d", work, seed)
			return
		}
		_ = os.RemoveAll(work)
	})
	t.Logf("seed %d, duration %s, work dir %s", seed, dur, work)

	// 1. Build humd, make a database, pick a port.
	_, file, _, _ := runtime.Caller(0)
	root := filepath.Clean(filepath.Join(filepath.Dir(file), "..", ".."))
	bin := filepath.Join(work, "humd")
	build := exec.Command("go", "build", "-o", bin, "./cmd/humd")
	build.Dir = root
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build ./cmd/humd: %v\n%s", err, out)
	}

	db := "hum_soak_" + runID
	setupCtx, cancelSetup := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancelSetup()
	if err := adminExec(setupCtx, dsn, "CREATE DATABASE "+db); err != nil {
		t.Fatalf("create database: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_ = adminExec(ctx, dsn, "DROP DATABASE IF EXISTS "+db+" WITH (FORCE)")
	})
	dbDSN, err := withDatabase(dsn, db)
	if err != nil {
		t.Fatal(err)
	}
	port, err := freePort()
	if err != nil {
		t.Fatal(err)
	}
	objects := filepath.Join(work, "objects")
	if err := os.MkdirAll(objects, 0o755); err != nil {
		t.Fatal(err)
	}
	logFile, err := os.Create(filepath.Join(work, "humd.log"))
	if err != nil {
		t.Fatal(err)
	}
	defer logFile.Close()
	var mk [32]byte
	_, _ = rand.Read(mk[:])
	base := "http://127.0.0.1:" + strconv.Itoa(port)
	h := &humd{bin: bin, url: base, logFile: logFile, env: append(os.Environ(),
		"HUM_PG_DSN="+dbDSN,
		"HUM_LISTEN=127.0.0.1:"+strconv.Itoa(port),
		"HUM_PUBLIC_URL="+base,
		"HUM_FS_DIR="+objects,
		"HUM_MASTER_KEY="+hex.EncodeToString(mk[:]),
		"HUM_GIT_WORKDIR="+filepath.Join(work, "git"),
		"HUM_LOG_LEVEL=info",
	)}

	// 2. Migrate, bootstrap the admin key, start humd, make the repo.
	if out, err := h.command("migrate").CombinedOutput(); err != nil {
		t.Fatalf("humd migrate: %v\n%s", err, out)
	}
	out, err := h.command("bootstrap", "--principal", "user:soak", "--author-name", "Soak",
		"--author-email", "soak@example.com").Output()
	if err != nil {
		t.Fatalf("humd bootstrap: %v\n%s", err, out)
	}
	adminKey := ""
	for _, f := range strings.Fields(string(out)) {
		if strings.HasPrefix(f, "hum_") {
			adminKey = f
		}
	}
	if adminKey == "" {
		t.Fatalf("humd bootstrap printed no key:\n%s", out)
	}
	h.env = append(h.env, "HUM_MIGRATE=off") // migrated once above; restarts start faster
	t.Cleanup(h.stop)                        // before the database drop, which Cleanup runs after it
	if err := h.start(); err != nil {
		t.Fatalf("start humd: %v (log %s)", err, logFile.Name())
	}

	admin := client.New(base, adminKey)
	admin.HTTP = &http.Client{Timeout: 30 * time.Second}
	if _, err := admin.CreateRepo(setupCtx, client.CreateRepoRequest{Name: repo}, ""); err != nil {
		t.Fatalf("create repo: %v", err)
	}

	// 3. Workers merge while the main loop kills humd.
	s := &shared{}
	l := &s.l
	var wg sync.WaitGroup
	start := time.Now()
	for i := 0; i < workers; i++ {
		c := client.New(base, adminKey)
		c.HTTP = &http.Client{Timeout: callWait}
		c.MaxRetries = -1 // the worker retries itself, so it sees every lost attempt
		wg.Add(1)
		go func() { defer wg.Done(); worker(i, c, s, runID) }()
	}
	var (
		killAt      []time.Time // when each SIGKILL was sent
		aimed       int         // kills sent while a merge was in flight
		slowRestart time.Duration
		restartErr  error
	)
	for time.Since(start) < dur {
		wait := time.Second + time.Duration(rng.Int64N(int64(2*time.Second)))
		if left := dur - time.Since(start); wait > left {
			wait = left
		}
		time.Sleep(wait)
		if time.Since(start) >= dur {
			break
		}
		// Aim: wait for a merge in flight, then a few ms more so the kill
		// lands anywhere from the request's arrival to its commit; if the
		// merge answered meanwhile, wait for the next one.
		hit := false
		for aim := time.Now().Add(killAim); time.Now().Before(aim); {
			if s.inflight.Load() == 0 {
				time.Sleep(200 * time.Microsecond)
				continue
			}
			time.Sleep(time.Duration(rng.Int64N(int64(20 * time.Millisecond))))
			if s.inflight.Load() > 0 {
				hit = true
				break
			}
		}
		if hit {
			aimed++
		}
		killAt = append(killAt, time.Now())
		h.kill()
		fmt.Fprintf(logFile, "\n=== soak: kill -9 #%d at %s, merge in flight: %v ===\n\n",
			len(killAt), killAt[len(killAt)-1].Sub(start).Round(time.Millisecond), hit)
		if restartErr = h.start(); restartErr != nil {
			break
		}
		slowRestart = max(slowRestart, time.Since(killAt[len(killAt)-1]))
	}
	kills := len(killAt)
	s.grace.Store(time.Now().Add(graceAfter).UnixNano())
	s.stop.Store(true)
	if restartErr != nil {
		t.Errorf("restart after kill %d: %v", kills, restartErr)
		// The workers give up at the grace deadline without a server.
	}
	wg.Wait()
	s.bg.Wait() // background merges waiting out a lease; only workers add to it
	elapsed := time.Since(start)
	if restartErr != nil {
		t.FailNow()
	}

	// 4. Check, with humd up.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	sort.Slice(l.merged, func(i, j int) bool { return l.merged[i].seq < l.merged[j].seq })
	for _, s := range l.rejected {
		t.Errorf("merge answered with an error no kill explains: %s", s)
	}

	refs, err := admin.Refs(ctx)
	if err != nil {
		t.Fatalf("GET /refs: %v", err)
	}
	var head int64 = -1
	for _, r := range refs.Refs {
		if r.Name == "main" {
			head = r.HeadSeq
		}
	}
	if head < 0 {
		t.Fatalf("GET /refs has no main: %s", refs.Raw)
	}

	// Versions 1..head are all there, in order, and no draft merged twice.
	seqOfDraft := map[string]int64{}
	for seq := int64(1); seq <= head; seq++ {
		cs, err := admin.Changeset(ctx, seq, "main")
		if err != nil {
			t.Errorf("main@%d: %v (versions are not contiguous)", seq, err)
			continue
		}
		if cs.Seq != seq {
			t.Errorf("GET /changesets/%d answered seq %d", seq, cs.Seq)
		}
		if cs.DraftID == nil {
			continue
		}
		if prev, dup := seqOfDraft[*cs.DraftID]; dup {
			t.Errorf("draft %s merged twice: main@%d and main@%d", *cs.DraftID, prev, seq)
		}
		seqOfDraft[*cs.DraftID] = seq
	}
	if _, err := admin.Changeset(ctx, head+1, "main"); code(err) != apierr.NotFound {
		t.Errorf("main@%d past head %d: want NOT_FOUND, got %v", head+1, head, err)
	}

	read := func(path, ref string) (string, bool, error) {
		no := false
		f, err := admin.ReadFile(ctx, client.ReadFileRequest{Path: path, Ref: ref, Hints: &no})
		if code(err) == apierr.NotFound {
			return "", false, nil
		}
		if err != nil {
			return "", false, err
		}
		if !f.Exists {
			return "", false, nil
		}
		if f.Content == nil {
			return "", true, fmt.Errorf("no inline content: %s", f.Raw)
		}
		return *f.Content, true, nil
	}
	// inMain checks one merge the client knows (or found) happened at seq.
	inMain := func(what, draftID, path, content string, seq int64) {
		if got, ok := seqOfDraft[draftID]; !ok || got != seq {
			t.Errorf("%s: draft %s merged at main@%d, but changesets put it at main@%d (found %v)", what, draftID, seq, got, ok)
		}
		for _, ref := range []string{fmt.Sprintf("main@%d", seq), "main"} {
			got, ok, err := read(path, ref)
			switch {
			case err != nil:
				t.Errorf("%s: read %s at %s: %v", what, path, ref, err)
			case !ok:
				t.Errorf("%s: LOST: %s missing at %s (merged at main@%d)", what, path, ref, seq)
			case got != content:
				t.Errorf("%s: %s at %s = %q, want %q", what, path, ref, got, content)
			}
		}
	}

	ours := map[string]bool{}
	late := 0
	for _, m := range l.merged {
		ours[m.draftID] = true
		if m.late {
			late++
		}
		inMain(fmt.Sprintf("merge w%d #%d", m.worker, m.n), m.draftID, m.path, m.content, m.seq)
	}
	unknownMerged, unknownOpen := 0, 0
	for _, u := range l.unknown {
		ours[u.draftID] = true
		what := fmt.Sprintf("unknown merge w%d #%d (%s)", u.worker, u.n, u.why)
		d, err := admin.GetDraft(ctx, u.draftID)
		if err != nil {
			t.Errorf("%s: GET /drafts/%s: %v", what, u.draftID, err)
			continue
		}
		switch d.State {
		case "merged":
			unknownMerged++
			if d.MergedSeq == nil {
				t.Errorf("%s: draft %s merged without merged_seq: %s", what, u.draftID, d.Raw)
				continue
			}
			inMain(what, u.draftID, u.path, u.content, *d.MergedSeq)
		case "open", "conflicted":
			unknownOpen++
			if seq, ok := seqOfDraft[u.draftID]; ok {
				t.Errorf("%s: HALF: draft %s is %s but main@%d came from it", what, u.draftID, d.State, seq)
			}
			if _, ok, err := read(u.path, "main"); err != nil || ok {
				t.Errorf("%s: HALF: draft %s is %s but %s is on main (err %v)", what, u.draftID, d.State, u.path, err)
			}
		default:
			t.Errorf("%s: draft %s is %s; want merged, open or conflicted", what, u.draftID, d.State)
		}
	}
	// Nothing merged that no worker asked to merge.
	for id, seq := range seqOfDraft {
		if !ours[id] {
			t.Errorf("main@%d came from draft %s, which no worker merged", seq, id)
		}
	}

	rep, err := admin.VerifyAudit(ctx, client.VerifyRequest{})
	if err != nil {
		t.Errorf("POST /audit:verify: %v", err)
	} else if !rep.OK {
		t.Errorf("POST /audit:verify failed: %s", rep.Raw)
	}

	// The kills hit merges: each merge in flight at a kill ends up late or
	// unknown. Aiming makes most kills hit; a third is a loose floor.
	hits := late + len(l.unknown)
	t.Logf("soak: %s, %d kill -9 (%d aimed at a merge in flight), %d merges hit by a kill (%d acknowledged late, %d unknown: %d merged, %d not), %d merges acknowledged, %d attempts given up before merge, %d lost calls, slowest restart %s, head main@%d",
		elapsed.Round(time.Millisecond), kills, aimed, hits, late, len(l.unknown), unknownMerged, unknownOpen,
		len(l.merged), l.abandoned, len(l.lost), slowRestart.Round(time.Millisecond), head)
	if kills == 0 {
		t.Errorf("humd was never killed; HUM_SOAK_DURATION %s is too short", dur)
	}
	// The aiming itself worked at least once: some kill found a merge in
	// flight. Without it a run that hit merges by luck would hide a broken
	// inflight counter.
	if kills > 0 && aimed < 1 {
		t.Errorf("no kill of %d was aimed at a merge in flight (inflight never seen within killAim %s)", kills, killAim)
	}
	if hits < 1 || hits < kills/3 {
		t.Errorf("only %d merges were hit by %d kills (%d aimed); want at least 1 and at least kills/3 = %d",
			hits, kills, aimed, kills/3)
	}
	// One kill can leave at most one merge per worker unknown.
	if len(l.unknown) > kills*workers {
		t.Errorf("%d merges unknown, more than kills*workers = %d*%d", len(l.unknown), kills, workers)
	}
	for _, u := range l.unknown {
		t.Logf("unknown: w%d #%d draft %s: %s", u.worker, u.n, u.draftID, u.why)
	}
	// Every lost call was in flight at some kill or sent within window
	// after one (see lostCall); anything else is a 5xx or a broken
	// connection no kill explains.
	window := slowRestart + lostSlack
	unexplained := 0
	for _, lc := range l.lost {
		explained := false
		for _, k := range killAt {
			if lc.explainedBy(k, window) {
				explained = true
				break
			}
		}
		if !explained {
			if unexplained++; unexplained <= 20 {
				t.Errorf("lost call sent at %s, failed at %s, neither in flight at a kill nor sent within %s after one: %s",
					lc.start.Sub(start).Round(time.Millisecond), lc.end.Sub(start).Round(time.Millisecond), window, lc.what)
			}
		}
	}
	if unexplained > 20 {
		t.Errorf("... and %d more lost calls no kill explains", unexplained-20)
	}
	if len(l.merged) == 0 {
		t.Errorf("no merge was acknowledged in %s", dur)
	}
	if t.Failed() {
		t.Logf("humd log tail:\n%s", tail(logFile.Name(), 40))
	}
}

// ---------- helpers ----------

func adminExec(ctx context.Context, dsn, sql string) error {
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		return err
	}
	defer conn.Close(context.WithoutCancel(ctx))
	_, err = conn.Exec(ctx, sql)
	return err
}

// withDatabase returns dsn pointing at database db (URL or key=value form).
func withDatabase(dsn, db string) (string, error) {
	if strings.HasPrefix(dsn, "postgres://") || strings.HasPrefix(dsn, "postgresql://") {
		u, err := url.Parse(dsn)
		if err != nil {
			return "", fmt.Errorf("parse dsn: %w", err)
		}
		u.Path = "/" + db
		return u.String(), nil
	}
	return dsn + " dbname=" + db, nil
}

// freePort asks the kernel for a free port on 127.0.0.1 and closes it again.
// The port is free only at that moment: between the close and humd's bind,
// and again in every gap between a kill and the restart, another process can
// take it. humd then fails to listen, start reports "humd exited during
// start" and the test fails with that restart error; rerun it. The window is
// small (ephemeral ports are handed out round-robin), so the test accepts it
// rather than passing a listening socket into humd.
func freePort() (int, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port, nil
}

func tail(path string, n int) string {
	f, err := os.Open(path)
	if err != nil {
		return err.Error()
	}
	defer f.Close()
	var lines []string
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		lines = append(lines, sc.Text())
		if len(lines) > n {
			lines = lines[1:]
		}
	}
	return strings.Join(lines, "\n")
}
