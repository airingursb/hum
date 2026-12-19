package soak

// The retention variant of the kill -9 soak (#119 R9): TestSoakKillNine's
// merging and killing, with the retention prune job running at the same
// time in its own process, which is killed too.
//
// Writers rewrite a few files each, so the files get long histories: under
// /soak/r<w>/kv/ (keep_versions: 2) and /soak/r<w>/forever/ (keep_days:
// 36500). The job runs as a child process (this test binary re-run as
// TestSoakRetentionChild) that loops EnqueueRetention, PruneBatch and
// ReclaimBlobs of pgcore back to back on humd's database and object
// directory, with MinAge and Grace of 1 ns, so nearly every replaced kv
// version is pruned and its content reclaimed while merges go on. humd runs
// with HUM_RETENTION off: the child holds the retention-prune lease under a
// fixed holder, so a restarted child takes it straight back (a killed humd's
// random holder would block it for the lease TTL). Every kill takes humd
// down and, every other time, the child as well, each restarted right
// after; a kill of the child lands anywhere in its transactions.
//
// After the killing, one more round of the job runs to the end in the test
// process, then:
//
//   - main's versions are contiguous and no draft merged twice, every
//     changeset came from a draft some worker merged (as TestSoakKillNine)
//   - no acknowledged merge is lost: its change is in the change log at the
//     version it was acknowledged at, with its content; the version is
//     either still an interval with that content or inside a pruned range
//   - each file's latest acknowledged version reads back at main, and every
//     version under forever/ reads back at its version
//   - a merge left unknown is either merged (then as above) or left nothing
//     on main
//   - the retention invariants of verify --full hold on every line
//     (tools/genrepo/retinv): pruned ranges and intervals do not overlap,
//     no range holds a latest version or a delete, change counts match, no
//     interval names reclaimed content
//   - nothing under forever/ was pruned; kv files kept at least their last
//     2 versions
//   - the job did work: some ranges pruned and some content reclaimed
//   - every lost call is explained by a humd kill; audit chain verifies
//
// HUM_SOAK_DURATION and HUM_SOAK_KEEP work as for TestSoakKillNine, and so
// does the cleanup by hand (the child is in the same work directory and runs
// `soak.test -test.run=TestSoakRetentionChild`: pkill -9 -f
// TestSoakRetentionChild). HUM_SOAK_DURATION is the least time the killing
// goes on: it goes on until enough kills, one aimed at a merge in flight,
// and enough kv merges for the job to have work (retMinKills, capped at
// retMaxFactor times the duration). The seed is fixed unless HUM_SOAK_SEED
// is a number or random.
//
// HUM_SOAK_REVERT=1 also makes every fourth kv write put back the content
// of an earlier version, whose object the job may have reclaimed already:
// the write must store it again (6.13 step 4, D42 Q11). TODO(R4): off by
// default while that is not implemented (R4, Airing's; genrepo retention's
// R.revive check reports the gap as SKIPPED); turn it on by default once it
// is.

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	mrand "math/rand/v2"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/client"
	"github.com/airingursb/hum/internal/core"
	"github.com/airingursb/hum/internal/core/pgcore"
	"github.com/airingursb/hum/internal/store"
	"github.com/airingursb/hum/tools/genrepo/retinv"
)

const (
	retWorkers      = 4
	retKVFiles      = 2 // per worker, under keep_versions: retKeep
	retForeverFiles = 1 // per worker, under keep_days: 36500
	retKeep         = 2
	retHolder       = "soak-retention" // fixed, so a restarted child takes the lease back at once
	retLeaseTTL     = 30 * time.Second
	retPruneLimit   = 3  // paths per PruneBatch: many small transactions to kill
	retReclaimLimit = 20 // blobs per ReclaimBlobs
	retChildEnv     = "HUM_SOAK_RETENTION_CHILD"
	retDefaultSeed  = 20261219 // HUM_SOAK_SEED unset
	// The killing goes on past HUM_SOAK_DURATION until at least retMinKills
	// kills (the first also kills the job), one of them aimed at a merge in
	// flight, and some kv file has retKeep acknowledged merges on top of
	// its setup version (so the final round prunes and reclaims), or until
	// retMaxFactor times the duration, at least retMinCap, has passed.
	retMinKills  = 2
	retMaxFactor = 6
	retMinCap    = 3 * time.Minute
)

// ---------- the job, in the child and for the final round ----------

type retTotals struct {
	rounds, pruned, ranges, reclaimed, kept int
}

// retRound runs the job once to the end at time.Now(): enqueue until no
// changeset is left, prune repo until drained, reclaim until a call finds
// nothing due. Each call is one transaction.
func retRound(ctx context.Context, jobs core.RetentionJobs, leases *store.Leases, repo string, t *retTotals) error {
	ok, err := leases.Acquire(ctx, pgcore.RetentionLeaseName, retHolder, retLeaseTTL)
	if err != nil {
		return err
	}
	if !ok {
		return errors.New("lease retention-prune held by another holder")
	}
	run := func() core.RetentionRun {
		return core.RetentionRun{Holder: retHolder, Now: time.Now(), LeaseTTL: retLeaseTTL}
	}
	for i := 0; ; i++ {
		if i == 1000 {
			return errors.New("EnqueueRetention not done after 1000 calls")
		}
		rep, err := jobs.EnqueueRetention(ctx, run(), 0)
		if err != nil {
			return fmt.Errorf("EnqueueRetention: %w", err)
		}
		if rep.Changesets == 0 && rep.SweptPaths == 0 {
			break
		}
	}
	for i := 0; ; i++ {
		if i == 10000 {
			return errors.New("PruneBatch not drained after 10000 calls")
		}
		rep, err := jobs.PruneBatch(ctx, run(), repo, retPruneLimit)
		if err != nil {
			return fmt.Errorf("PruneBatch: %w", err)
		}
		t.pruned += rep.Rows
		t.ranges += rep.Ranges
		if rep.Held {
			return errors.New("repo on hold")
		}
		if rep.Drained {
			break
		}
	}
	for i := 0; ; i++ {
		if i == 10000 {
			return errors.New("ReclaimBlobs busy after 10000 calls")
		}
		rep, err := jobs.ReclaimBlobs(ctx, run(), retReclaimLimit)
		if err != nil {
			return fmt.Errorf("ReclaimBlobs: %w", err)
		}
		t.reclaimed += rep.Deleted
		t.kept += rep.Kept
		if rep.SkippedHeld {
			return errors.New("reclaim skipped: a repo is on hold")
		}
		if rep.Deleted+rep.Kept+rep.Failed == 0 {
			break
		}
	}
	t.rounds++
	return nil
}

// retJobs builds the job service on dsn and the object directory.
func retJobs(ctx context.Context, dsn, objects string) (*pgcore.Service, *store.Leases, *pgxpool.Pool, error) {
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		return nil, nil, nil, err
	}
	fs, err := store.NewFSStore(objects)
	if err != nil {
		pool.Close()
		return nil, nil, nil, err
	}
	svc, err := pgcore.New(pgcore.Config{Pool: pool, Objects: fs, Retention: &pgcore.RetentionConfig{
		Enabled: true, MinAge: time.Nanosecond, Grace: time.Nanosecond,
	}})
	if err != nil {
		pool.Close()
		return nil, nil, nil, err
	}
	return svc, store.NewLeases(pool), pool, nil
}

// TestSoakRetentionChild is the retention job process of
// TestSoakKillNineRetention, not a test of its own: it runs only with
// HUM_SOAK_RETENTION_CHILD=1 and loops until killed, its parent goes away,
// or 2 hours pass. One line per round or error on stdout.
func TestSoakRetentionChild(t *testing.T) {
	if os.Getenv(retChildEnv) != "1" {
		t.Skip("the retention job process of TestSoakKillNineRetention")
	}
	ctx := context.Background()
	svc, leases, _, err := retJobs(ctx, os.Getenv("HUM_SOAK_RETENTION_DSN"), os.Getenv("HUM_SOAK_RETENTION_OBJECTS"))
	if err != nil {
		fmt.Println("child: start:", err)
		os.Exit(3)
	}
	repo := os.Getenv("HUM_SOAK_RETENTION_REPO")
	parent := os.Getppid()
	var tot retTotals
	for end := time.Now().Add(2 * time.Hour); time.Now().Before(end) && os.Getppid() == parent; {
		if err := retRound(ctx, svc, leases, repo, &tot); err != nil {
			fmt.Printf("child: round error: %v\n", err)
		} else {
			fmt.Printf("child: round %d done: %d rows pruned in %d ranges, %d reclaimed, %d kept so far\n",
				tot.rounds, tot.pruned, tot.ranges, tot.reclaimed, tot.kept)
		}
		time.Sleep(20 * time.Millisecond)
	}
	os.Exit(0)
}

// retChild runs and kills the job process.
type retChild struct {
	bin, dsn, objects string
	log               *os.File
	mu                sync.Mutex
	cmd               *exec.Cmd
	done              chan struct{}
}

func (c *retChild) start() error {
	cmd := exec.Command(c.bin, "-test.run=^TestSoakRetentionChild$", "-test.count=1")
	cmd.Env = append(os.Environ(), retChildEnv+"=1", "HUM_SOAK_RETENTION_DSN="+c.dsn,
		"HUM_SOAK_RETENTION_OBJECTS="+c.objects, "HUM_SOAK_RETENTION_REPO="+repo)
	cmd.Stdout, cmd.Stderr = c.log, c.log
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	c.mu.Lock()
	c.cmd, c.done = cmd, done
	c.mu.Unlock()
	return nil
}

func (c *retChild) kill() {
	c.mu.Lock()
	cmd, done := c.cmd, c.done
	c.mu.Unlock()
	if cmd == nil {
		return
	}
	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	<-done
}

// ---------- writers ----------

type retFile struct {
	path    string
	forever bool
	// written lists the contents this writer tried to write, in order; the
	// file's merged versions are a subsequence of it. Only its worker
	// touches it.
	written []string
	busy    bool // a merge of it is still being retried in the background
}

// recorded reports whether the ledger has the outcome of worker id's write n.
func (l *ledger) recorded(id, n int) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, m := range l.merged {
		if m.worker == id && m.n == n {
			return true
		}
	}
	for _, u := range l.unknown {
		if u.worker == id && u.n == n {
			return true
		}
	}
	return false
}

// retWorker rewrites its files one at a time: open a draft on the file,
// read it at the draft, modify it, merge (mergeLoop, as TestSoakKillNine's
// workers). A file whose merge went on in the background is left alone
// until its outcome is recorded, so the next write does not conflict with
// it.
func retWorker(id int, c *client.Client, s *shared, runID string, files []*retFile, revert bool) {
	l := &s.l
	send := func(what string, f func(ctx context.Context) error) error {
		start := time.Now()
		ctx, cancel := context.WithTimeout(context.Background(), callWait)
		err := f(ctx)
		cancel()
		if err != nil && lost(err) {
			l.addLost(fmt.Sprintf("r%d %s", id, what), start, err)
		}
		return err
	}
	retry := func(what string, f func(ctx context.Context) error) (wasLost bool, err error) {
		for a := 1; ; a++ {
			if err = send(what, f); err == nil || !lost(err) {
				return wasLost, err
			}
			wasLost = true
			if s.pastGrace() {
				return wasLost, err
			}
			backoff(a)
		}
	}
	pending := map[*retFile]int{} // file -> write n still in the background
	n := 0
	for i := 0; !s.stop.Load(); i++ {
		f := files[i%len(files)]
		if pn, ok := pending[f]; ok {
			if !l.recorded(id, pn) {
				time.Sleep(5 * time.Millisecond)
				continue
			}
			delete(pending, f)
		}
		n++
		var d *client.DraftOpened
		openKey := client.NewULID()
		wasLost, err := retry(fmt.Sprintf("#%d open draft", n), func(ctx context.Context) (err error) {
			d, err = c.OpenDraft(ctx, client.OpenDraftRequest{Title: fmt.Sprintf("r%d #%d", id, n), Paths: []string{f.path}}, openKey)
			return err
		})
		if err != nil {
			if !lost(err) && (!wasLost || code(err) != apierr.IdemInProgress) {
				l.reject(fmt.Sprintf("r%d #%d: open draft: %v", id, n, err))
			}
			l.giveUp()
			continue
		}
		var cur *client.FileResponse
		no := false
		_, err = retry(fmt.Sprintf("#%d read %s", n, f.path), func(ctx context.Context) (err error) {
			cur, err = c.ReadFile(ctx, client.ReadFileRequest{Path: f.path, Ref: "draft/" + d.DraftID, Hints: &no})
			return err
		})
		if err != nil || !cur.Exists || cur.Content == nil {
			if err == nil || !lost(err) {
				l.reject(fmt.Sprintf("r%d #%d: read %s at draft %s: %v", id, n, f.path, d.DraftID, err))
			}
			l.giveUp()
			continue
		}
		content := fmt.Sprintf("%s r%d #%d run %s\n", f.path, id, n, runID)
		if revert && !f.forever && n%4 == 0 && len(f.written) > 3 {
			// Put back an older version's content, not the current one.
			if old := f.written[len(f.written)-3]; old != *cur.Content {
				content = old
			}
		}
		var w *client.RevisionResult
		writeKey := client.NewULID()
		wasLost, err = retry(fmt.Sprintf("#%d write %s", n, d.DraftID), func(ctx context.Context) (err error) {
			w, err = c.WriteChanges(ctx, d.DraftID, client.ChangesRequest{ExpectedRev: d.Rev, Changes: []client.Change{{
				Path: f.path, Op: "modify", BaseBlob: &cur.Blob, ContentB64: client.InlineContent([]byte(content))}}}, writeKey)
			return err
		})
		if err != nil {
			if !lost(err) && (!wasLost || code(err) != apierr.IdemInProgress) {
				l.reject(fmt.Sprintf("r%d #%d: write %s: %v", id, n, d.DraftID, err))
			}
			l.giveUp()
			continue
		}
		f.written = append(f.written, content)
		s.mergeLoop(1, false, false, id, n, c, send, client.NewULID(), d.DraftID, w.Rev, f.path, content)
		if !l.recorded(id, n) {
			pending[f] = n
		}
	}
}

// ---------- the test ----------

func TestSoakKillNineRetention(t *testing.T) {
	dsn := os.Getenv("HUM_TEST_PG_DSN")
	if dsn == "" {
		t.Skip("HUM_TEST_PG_DSN not set")
	}
	if testing.Short() {
		t.Skip("soak test skipped with -short")
	}
	if os.Getenv(retChildEnv) == "1" {
		t.Skip("in the child")
	}
	dur := defaultDuration
	if v := os.Getenv("HUM_SOAK_DURATION"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d <= 0 {
			t.Fatalf("HUM_SOAK_DURATION=%q: want a duration like 60s", v)
		}
		dur = d
	}
	// A fixed seed by default, so CI runs the same kill pattern every time;
	// HUM_SOAK_SEED=random for a new one, or a number to rerun one.
	seed := uint64(retDefaultSeed)
	switch v := os.Getenv("HUM_SOAK_SEED"); v {
	case "":
	case "random":
		seed = uint64(time.Now().UnixNano())
	default:
		s, err := strconv.ParseUint(v, 10, 64)
		if err != nil {
			t.Fatalf("HUM_SOAK_SEED=%q: want a whole number or random", v)
		}
		seed = s
	}
	revert := os.Getenv("HUM_SOAK_REVERT") == "1"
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
			t.Logf("kept %s (humd.log, retention.log); rerun the kill pattern with HUM_SOAK_SEED=%d", work, seed)
			return
		}
		_ = os.RemoveAll(work)
	})
	t.Logf("seed %d, duration %s, revert writes %v, work dir %s", seed, dur, revert, work)

	// 1. Build humd, make a database, pick a port (as TestSoakKillNine).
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
	childLog, err := os.Create(filepath.Join(work, "retention.log"))
	if err != nil {
		t.Fatal(err)
	}
	defer childLog.Close()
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
		"HUM_RETENTION=off", // the child runs the job; see the top of this file
	)}

	// 2. Migrate, bootstrap, start humd, make the repo, write the rules
	// and the files.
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
	h.env = append(h.env, "HUM_MIGRATE=off")
	t.Cleanup(h.stop)
	if err := h.start(); err != nil {
		t.Fatalf("start humd: %v (log %s)", err, logFile.Name())
	}
	admin := client.New(base, adminKey)
	admin.HTTP = &http.Client{Timeout: 30 * time.Second}
	if _, err := admin.CreateRepo(setupCtx, client.CreateRepoRequest{Name: repo}, ""); err != nil {
		t.Fatalf("create repo: %v", err)
	}
	files := make([][]*retFile, retWorkers)
	var changes []client.Change
	for w := range files {
		for i := 0; i < retKVFiles+retForeverFiles; i++ {
			f := &retFile{path: fmt.Sprintf("/%s/r%d/kv/f%d.txt", repo, w, i)}
			if i >= retKVFiles {
				f.path, f.forever = fmt.Sprintf("/%s/r%d/forever/f%d.txt", repo, w, i), true
			}
			f.written = []string{fmt.Sprintf("%s setup run %s\n", f.path, runID)}
			files[w] = append(files[w], f)
			changes = append(changes, client.Change{Path: f.path, Op: "add", ContentB64: client.InlineContent([]byte(f.written[0]))})
		}
	}
	yaml := fmt.Sprintf("retention:\n  - paths: [\"r*/kv/**\"]\n    keep_versions: %d\n    export: skip\n"+
		"  - paths: [\"r*/forever/**\"]\n    keep_days: 36500\n", retKeep)
	setupDrafts := map[string]bool{}
	for _, step := range []struct {
		what    string
		changes []client.Change
	}{
		{"rules", []client.Change{{Path: "/" + repo + "/.hum/merge.yaml", Op: "add", ContentB64: client.InlineContent([]byte(yaml))}}},
		{"files", changes},
	} {
		d, err := admin.OpenDraft(setupCtx, client.OpenDraftRequest{Title: "setup " + step.what, Paths: []string{"/" + repo + "/"}}, "")
		if err != nil {
			t.Fatalf("setup %s: open: %v", step.what, err)
		}
		w, err := admin.WriteChanges(setupCtx, d.DraftID, client.ChangesRequest{ExpectedRev: d.Rev, Changes: step.changes}, "")
		if err != nil {
			t.Fatalf("setup %s: write: %v", step.what, err)
		}
		if m, err := admin.Merge(setupCtx, d.DraftID, w.Rev, ""); err != nil || !m.Merged {
			t.Fatalf("setup %s: merge: %v %+v", step.what, err, m)
		}
		setupDrafts[d.DraftID] = true
	}

	// The job process. The test binary is this one.
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	child := &retChild{bin: self, dsn: dbDSN, objects: objects, log: childLog}
	if err := child.start(); err != nil {
		t.Fatalf("start the retention child: %v", err)
	}
	t.Cleanup(child.kill)

	// 3. Workers rewrite their files while the main loop kills humd and
	// the job.
	s := &shared{}
	l := &s.l
	var wg sync.WaitGroup
	start := time.Now()
	for i := 0; i < retWorkers; i++ {
		c := client.New(base, adminKey)
		c.HTTP = &http.Client{Timeout: callWait}
		c.MaxRetries = -1
		wg.Add(1)
		go func() { defer wg.Done(); retWorker(i, c, s, runID, files[i], revert) }()
	}
	var (
		killAt      []time.Time
		aimed       int
		childKills  int
		slowRestart time.Duration
		restartErr  error
	)
	limit := max(retMaxFactor*dur, retMinCap)
	kvMerged := func() int { // most acknowledged merges of one kv file
		l.mu.Lock()
		defer l.mu.Unlock()
		per := map[string]int{}
		most := 0
		for _, m := range l.merged {
			if strings.Contains(m.path, "/kv/") {
				per[m.path]++
				most = max(most, per[m.path])
			}
		}
		return most
	}
	done := func() bool {
		el := time.Since(start)
		if el >= limit {
			return true
		}
		return el >= dur && len(killAt) >= retMinKills && childKills >= 1 && aimed >= 1 && kvMerged() >= retKeep
	}
	for !done() {
		wait := time.Second + time.Duration(rng.Int64N(int64(2*time.Second)))
		if left := dur - time.Since(start); left > 0 && wait > left {
			wait = left
		}
		time.Sleep(wait)
		if done() {
			break
		}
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
		killChild := len(killAt)%2 == 0
		killAt = append(killAt, time.Now())
		h.kill()
		if killChild {
			child.kill()
			childKills++
		}
		fmt.Fprintf(logFile, "\n=== soak: kill -9 #%d at %s, merge in flight: %v, retention child too: %v ===\n\n",
			len(killAt), killAt[len(killAt)-1].Sub(start).Round(time.Millisecond), hit, killChild)
		fmt.Fprintf(childLog, "=== soak: kill -9 #%d (child killed: %v) ===\n", len(killAt), killChild)
		if killChild {
			if restartErr = child.start(); restartErr != nil {
				break
			}
		}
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
	}
	wg.Wait()
	s.bg.Wait()
	child.kill()
	elapsed := time.Since(start)
	if restartErr != nil {
		t.FailNow()
	}

	// 4. One last round of the job, to the end, with nothing else running.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	svc, leases, pool, err := retJobs(ctx, dbDSN, objects)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	var last retTotals
	if err := retRound(ctx, svc, leases, repo, &last); err != nil {
		t.Errorf("final retention round: %v", err)
	}
	_ = leases.Release(ctx, pgcore.RetentionLeaseName, retHolder)

	// 5. Check.
	for _, r := range l.rejected {
		t.Errorf("answered with an error no kill explains: %s", r)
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
	seqOfDraft := map[string]int64{}
	for seq := int64(1); seq <= head; seq++ {
		cs, err := admin.Changeset(ctx, seq, "main")
		if err != nil {
			t.Errorf("main@%d: %v (versions are not contiguous)", seq, err)
			continue
		}
		if cs.DraftID == nil {
			continue
		}
		if prev, dup := seqOfDraft[*cs.DraftID]; dup {
			t.Errorf("draft %s merged twice: main@%d and main@%d", *cs.DraftID, prev, seq)
		}
		seqOfDraft[*cs.DraftID] = seq
	}

	// Change log and intervals of every file, from PostgreSQL.
	type change struct {
		seq  int64
		blob []byte
	}
	logOf := map[string]map[int64][]byte{} // path -> seq -> new blob
	rows, err := pool.Query(ctx, `SELECT p.path, cf.seq, coalesce(cf.new_blob, ''::bytea) FROM changeset_files cf
		JOIN refs r ON r.ref_id = cf.ref_id JOIN paths p ON p.path_id = cf.path_id
		WHERE r.name = 'main' AND p.path LIKE $1`, "/"+repo+"/r%")
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var p string
		var c change
		if err := rows.Scan(&p, &c.seq, &c.blob); err != nil {
			t.Fatal(err)
		}
		if logOf[p] == nil {
			logOf[p] = map[int64][]byte{}
		}
		logOf[p][c.seq] = c.blob
	}
	rows.Close()
	type interval struct {
		from, to int64
		blob     []byte
	}
	pvOf := map[string][]interval{}
	rows, err = pool.Query(ctx, `SELECT p.path, pv.from_seq, coalesce(pv.to_seq, 0), pv.blob FROM path_versions pv
		JOIN refs r ON r.ref_id = pv.ref_id JOIN paths p ON p.path_id = pv.path_id
		WHERE r.name = 'main' AND p.path LIKE $1 ORDER BY 1, 2`, "/"+repo+"/r%")
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var p string
		var iv interval
		if err := rows.Scan(&p, &iv.from, &iv.to, &iv.blob); err != nil {
			t.Fatal(err)
		}
		pvOf[p] = append(pvOf[p], iv)
	}
	rows.Close()
	prOf := map[string][][2]int64{}
	rows, err = pool.Query(ctx, `SELECT p.path, pr.from_seq, pr.to_seq FROM pruned_ranges pr
		JOIN refs r ON r.ref_id = pr.ref_id JOIN paths p ON p.path_id = pr.path_id
		WHERE r.name = 'main' AND p.path LIKE $1 ORDER BY 1, 2`, "/"+repo+"/r%")
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var p string
		var x [2]int64
		if err := rows.Scan(&p, &x[0], &x[1]); err != nil {
			t.Fatal(err)
		}
		prOf[p] = append(prOf[p], x)
	}
	rows.Close()
	sum := func(s string) []byte { h := sha256.Sum256([]byte(s)); return h[:] }
	no := false
	read := func(path, ref string) (string, bool, error) {
		f, err := admin.ReadFile(ctx, client.ReadFileRequest{Path: path, Ref: ref, Hints: &no})
		if code(err) == apierr.NotFound {
			return "", false, nil
		}
		if err != nil {
			return "", false, err
		}
		if !f.Exists || f.Content == nil {
			return "", f.Exists, nil
		}
		return *f.Content, true, nil
	}

	// Every acknowledged merge (and every unknown one that did merge).
	type ack struct {
		what, draftID, path, content string
		seq                          int64
	}
	var acks []ack
	ours := map[string]bool{}
	for id := range setupDrafts {
		ours[id] = true
	}
	late := 0
	for _, m := range l.merged {
		ours[m.draftID] = true
		if m.late {
			late++
		}
		acks = append(acks, ack{fmt.Sprintf("merge r%d #%d", m.worker, m.n), m.draftID, m.path, m.content, m.seq})
	}
	unknownMerged, unknownOpen := 0, 0
	for _, u := range l.unknown {
		ours[u.draftID] = true
		what := fmt.Sprintf("unknown merge r%d #%d (%s)", u.worker, u.n, u.why)
		d, err := admin.GetDraft(ctx, u.draftID)
		if err != nil {
			t.Errorf("%s: GET /drafts/%s: %v", what, u.draftID, err)
			continue
		}
		switch d.State {
		case "merged":
			unknownMerged++
			if d.MergedSeq == nil {
				t.Errorf("%s: merged without merged_seq: %s", what, d.Raw)
				continue
			}
			acks = append(acks, ack{what, u.draftID, u.path, u.content, *d.MergedSeq})
		case "open", "conflicted":
			unknownOpen++
			if seq, ok := seqOfDraft[u.draftID]; ok {
				t.Errorf("%s: HALF: draft %s is %s but main@%d came from it", what, u.draftID, d.State, seq)
			}
			for seq, blob := range logOf[u.path] {
				// With revert writes the content may also be an earlier version's.
				if !revert && string(blob) == string(sum(u.content)) {
					t.Errorf("%s: HALF: draft %s is %s but its content of %s is on main at main@%d", what, u.draftID, d.State, u.path, seq)
				}
			}
		default:
			t.Errorf("%s: draft %s is %s; want merged, open or conflicted", what, u.draftID, d.State)
		}
	}
	for id, seq := range seqOfDraft {
		if !ours[id] {
			t.Errorf("main@%d came from draft %s, which no worker merged", seq, id)
		}
	}
	latest := map[string]ack{}
	for _, a := range acks {
		if got, ok := seqOfDraft[a.draftID]; !ok || got != a.seq {
			t.Errorf("%s: draft %s merged at main@%d, but changesets put it at main@%d (found %v)", a.what, a.draftID, a.seq, got, ok)
		}
		blob, ok := logOf[a.path][a.seq]
		if !ok || string(blob) != string(sum(a.content)) {
			t.Errorf("%s: LOST: change log of %s has no change at main@%d with its content (found %v)", a.what, a.path, a.seq, ok)
			continue
		}
		inInterval, inRange := false, false
		for _, iv := range pvOf[a.path] {
			if iv.from == a.seq {
				inInterval = string(iv.blob) == string(sum(a.content))
			}
		}
		for _, x := range prOf[a.path] {
			if x[0] <= a.seq && a.seq < x[1] {
				inRange = true
			}
		}
		if !inInterval && !inRange {
			t.Errorf("%s: LOST: %s@%d is neither an interval with its content nor inside a pruned range", a.what, a.path, a.seq)
		}
		if l, ok := latest[a.path]; !ok || a.seq > l.seq {
			latest[a.path] = a
		}
	}
	forever := 0
	for _, fs := range files {
		for _, f := range fs {
			if f.forever {
				if len(prOf[f.path]) > 0 {
					t.Errorf("%s (keep_days 36500): pruned ranges %v", f.path, prOf[f.path])
				}
			} else if n := len(logOf[f.path]); len(pvOf[f.path]) < min(n, retKeep) {
				t.Errorf("%s (keep_versions %d): %d intervals left of %d versions", f.path, retKeep, len(pvOf[f.path]), n)
			}
			a, ok := latest[f.path]
			if !ok {
				continue // never merged after setup
			}
			if got, ok, err := read(f.path, "main"); err != nil || !ok || got != a.content {
				t.Errorf("%s: latest acknowledged version main@%d (%s) does not read back at main: %q %v %v", f.path, a.seq, a.what, got, ok, err)
			}
		}
	}
	for _, a := range acks {
		if !strings.Contains(a.path, "/forever/") {
			continue
		}
		forever++
		if got, ok, err := read(a.path, fmt.Sprintf("main@%d", a.seq)); err != nil || !ok || got != a.content {
			t.Errorf("%s: %s at main@%d (keep_days 36500) does not read back: %q %v %v", a.what, a.path, a.seq, got, ok, err)
		}
	}

	bad, err := retinv.Check(ctx, pool, 20)
	if err != nil {
		t.Errorf("retention invariants: %v", err)
	}
	for _, b := range bad {
		t.Errorf("retention invariant: %s", b)
	}
	var ranges, reclaimed int
	if err := pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM pruned_ranges), (SELECT count(*) FROM blobs WHERE reclaimed_at IS NOT NULL)`).Scan(&ranges, &reclaimed); err != nil {
		t.Fatal(err)
	}
	if ranges == 0 || reclaimed == 0 {
		t.Errorf("the job did no work: %d pruned ranges, %d blobs reclaimed (see retention.log)", ranges, reclaimed)
	}
	rounds := countLines(childLog.Name(), "round ")
	if rep, err := admin.VerifyAudit(ctx, client.VerifyRequest{}); err != nil {
		t.Errorf("POST /audit:verify: %v", err)
	} else if !rep.OK {
		t.Errorf("POST /audit:verify failed: %s", rep.Raw)
	}

	hits := late + len(l.unknown)
	t.Logf("retention soak: %s, %d kill -9 of humd (%d aimed), %d of them also of the job, %d child rounds logged; %d merges acknowledged, %d hit by a kill (%d late, %d unknown: %d merged, %d not), %d given up, %d lost calls, slowest restart %s, head main@%d; %d pruned ranges, %d blobs reclaimed (final round: %d rows pruned, %d reclaimed); %d forever versions read",
		elapsed.Round(time.Millisecond), kills, aimed, childKills, rounds, len(l.merged), hits, late, len(l.unknown), unknownMerged, unknownOpen,
		l.abandoned, len(l.lost), slowRestart.Round(time.Millisecond), head, ranges, reclaimed, last.pruned, last.reclaimed, forever)
	// The loop above runs until these hold, so they fail only when the cap
	// was hit: the machine is too slow for the soak, or humd stalls.
	if kills < retMinKills || childKills == 0 {
		t.Errorf("humd killed %d times, the job %d times in %s (cap %s); want at least %d and 1",
			kills, childKills, elapsed.Round(time.Millisecond), limit, retMinKills)
	}
	if kills > 0 && aimed < 1 {
		t.Errorf("no kill of %d was aimed at a merge in flight in %s (cap %s)", kills, elapsed.Round(time.Millisecond), limit)
	}
	if len(l.unknown) > kills*retWorkers {
		t.Errorf("%d merges unknown, more than kills*workers = %d*%d", len(l.unknown), kills, retWorkers)
	}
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
				t.Errorf("lost call sent at %s, failed at %s, not explained by a kill (window %s): %s",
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
		t.Logf("retention log tail:\n%s", tail(childLog.Name(), 20))
	}
}

// countLines counts lines of path containing s.
func countLines(path, s string) int {
	f, err := os.Open(path)
	if err != nil {
		return 0
	}
	defer f.Close()
	n := 0
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if strings.Contains(sc.Text(), s) {
			n++
		}
	}
	return n
}
