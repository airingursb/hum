// Package soak is the small fault soak of design 17.1 ⑧ (issue #99): keep
// merging while humd is killed with SIGKILL and restarted again and again,
// then check that nothing a client was told had merged is lost and that
// main's versions are contiguous.
//
// It builds cmd/humd, runs it as a child process on a fresh database of the
// server in HUM_TEST_PG_DSN (skipped without it) with a temp directory as the
// object store, and drives it over HTTP with internal/client.
//
//	HUM_SOAK_DURATION  how long to keep killing, default 60s (15s with -short)
//	HUM_SOAK_SEED      seed of the kill intervals, default random (printed)
//	HUM_SOAK_KEEP=1    keep the work directory (humd logs) even on success
//
// On failure the work directory with humd.log is kept and its path printed.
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

// kill sends SIGKILL and waits for the process to be gone.
func (h *humd) kill() {
	h.mu.Lock()
	cmd, done := h.cmd, h.done
	h.mu.Unlock()
	if cmd == nil {
		return
	}
	_ = cmd.Process.Signal(syscall.SIGKILL)
	<-done
}

// stop ends humd politely at the end of the test.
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
		_ = cmd.Process.Signal(syscall.SIGKILL)
		<-done
	}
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

type ledger struct {
	mu        sync.Mutex
	merged    []merged
	unknown   []unknown
	rejected  []string // a merge answered with an error no kill explains
	abandoned int      // attempts given up before merge was sent
}

func (l *ledger) addMerged(m merged) { l.mu.Lock(); l.merged = append(l.merged, m); l.mu.Unlock() }
func (l *ledger) addUnknown(u unknown) {
	l.mu.Lock()
	l.unknown = append(l.unknown, u)
	l.mu.Unlock()
}
func (l *ledger) reject(s string) { l.mu.Lock(); l.rejected = append(l.rejected, s); l.mu.Unlock() }
func (l *ledger) giveUp()         { l.mu.Lock(); l.abandoned++; l.mu.Unlock() }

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

// worker opens a draft, adds one file only it writes, merges, and repeats
// until stop is set. Every call is retried with its own Idempotency-Key.
func worker(id int, c *client.Client, stop *atomic.Bool, grace time.Time, runID string, l *ledger) {
	call := func() (context.Context, context.CancelFunc) {
		return context.WithTimeout(context.Background(), callWait)
	}
	// retry runs f with backoff while its outcome is lost; it gives up
	// after the grace deadline (the soak is over and humd stays up).
	retry := func(f func(ctx context.Context) error) error {
		for n := 1; ; n++ {
			ctx, cancel := call()
			err := f(ctx)
			cancel()
			if err == nil || !lost(err) || time.Now().After(grace) {
				return err
			}
			backoff(n)
		}
	}
	n := 0
	// giveUp drops an attempt before its merge was sent. Only a kill
	// explains that: a lost call, or the busy key of a killed one.
	giveUp := func(what string, err error) {
		if !lost(err) && code(err) != apierr.IdemInProgress {
			l.reject(fmt.Sprintf("w%d #%d: %s: %v", id, n, what, err))
		}
		l.giveUp()
	}
	for n = 1; !stop.Load(); n++ {
		path := fmt.Sprintf("/%s/w%d/%05d.txt", repo, id, n)
		content := fmt.Sprintf("worker %d merge %d run %s\n", id, n, runID)

		var d *client.DraftOpened
		openKey := client.NewULID()
		err := retry(func(ctx context.Context) (err error) {
			d, err = c.OpenDraft(ctx, client.OpenDraftRequest{Title: fmt.Sprintf("w%d #%d", id, n),
				Paths: []string{fmt.Sprintf("/%s/w%d/", repo, id)}}, openKey)
			return err
		})
		if err != nil {
			// IDEM_IN_PROGRESS after a kill: the lease of the dead
			// request runs 60 s. Start over with a fresh draft.
			giveUp("open draft", err)
			continue
		}
		var w *client.RevisionResult
		writeKey := client.NewULID()
		err = retry(func(ctx context.Context) (err error) {
			w, err = c.WriteChanges(ctx, d.DraftID, client.ChangesRequest{ExpectedRev: d.Rev,
				Changes: []client.Change{{Path: path, Op: "add", ContentB64: client.InlineContent([]byte(content))}}}, writeKey)
			return err
		})
		if err != nil {
			giveUp("write "+d.DraftID, err)
			continue
		}

		mergeKey := client.NewULID()
		wasLost := false
		for a := 1; ; a++ {
			ctx, cancel := call()
			m, err := c.Merge(ctx, d.DraftID, w.Rev, mergeKey)
			cancel()
			if err == nil {
				if !m.Merged || m.Seq <= 0 {
					l.reject(fmt.Sprintf("w%d #%d draft %s: merge 200 but merged=%v seq=%d: %s", id, n, d.DraftID, m.Merged, m.Seq, m.Raw))
				} else {
					l.addMerged(merged{worker: id, n: n, draftID: d.DraftID, path: path, content: content, seq: m.Seq, late: wasLost})
				}
				break
			}
			switch {
			case lost(err) && !time.Now().After(grace):
				wasLost = true
				backoff(a)
				continue
			case lost(err):
				l.addUnknown(unknown{id, n, d.DraftID, path, content, "still unreachable at the end: " + err.Error()})
			case wasLost:
				// The first attempt may have merged before humd died;
				// its lease keeps the same key busy for 60 s
				// (IDEM_IN_PROGRESS), so leave it to the final check.
				l.addUnknown(unknown{id, n, d.DraftID, path, content, string(code(err))})
			case code(err) == apierr.RefMoved:
				backoff(a) // "merge again with the same idempotency key"
				continue
			default:
				l.reject(fmt.Sprintf("w%d #%d draft %s: merge: %v", id, n, d.DraftID, err))
			}
			break
		}
	}
}

// ---------- the test ----------

func TestSoakKillNine(t *testing.T) {
	dsn := os.Getenv("HUM_TEST_PG_DSN")
	if dsn == "" {
		t.Skip("HUM_TEST_PG_DSN not set")
	}
	dur := 60 * time.Second
	if testing.Short() {
		dur = 15 * time.Second
	}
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
	if err := h.start(); err != nil {
		t.Fatalf("start humd: %v (log %s)", err, logFile.Name())
	}
	defer h.stop()

	admin := client.New(base, adminKey)
	admin.HTTP = &http.Client{Timeout: 30 * time.Second}
	if _, err := admin.CreateRepo(setupCtx, client.CreateRepoRequest{Name: repo}, ""); err != nil {
		t.Fatalf("create repo: %v", err)
	}

	// 3. Workers merge while the main loop kills humd.
	l := &ledger{}
	var stop atomic.Bool
	var wg sync.WaitGroup
	start := time.Now()
	grace := start.Add(dur + 90*time.Second)
	for i := 0; i < workers; i++ {
		c := client.New(base, adminKey)
		c.HTTP = &http.Client{Timeout: callWait}
		c.MaxRetries = -1 // the worker retries itself, so it sees every lost attempt
		wg.Add(1)
		go func() { defer wg.Done(); worker(i, c, &stop, grace, runID, l) }()
	}
	kills := 0
	var restartErr error
	for time.Since(start) < dur {
		wait := time.Second + time.Duration(rng.Int64N(int64(2*time.Second)))
		if left := dur - time.Since(start); wait > left {
			wait = left
		}
		time.Sleep(wait)
		if time.Since(start) >= dur {
			break
		}
		h.kill()
		kills++
		fmt.Fprintf(logFile, "\n=== soak: kill -9 #%d at %s ===\n\n", kills, time.Since(start).Round(time.Millisecond))
		if restartErr = h.start(); restartErr != nil {
			break
		}
	}
	stop.Store(true)
	if restartErr != nil {
		t.Errorf("restart after kill %d: %v", kills, restartErr)
		// The workers give up at the grace deadline without a server.
	}
	wg.Wait()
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

	t.Logf("soak: %s, %d kill -9, %d merges acknowledged (%d after a lost attempt), %d unknown (%d merged, %d not), %d attempts given up before merge, head main@%d",
		elapsed.Round(time.Millisecond), kills, len(l.merged), late, len(l.unknown), unknownMerged, unknownOpen, l.abandoned, head)
	if kills == 0 {
		t.Errorf("humd was never killed; HUM_SOAK_DURATION %s is too short", dur)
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
