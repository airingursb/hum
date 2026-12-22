package e2e

// v0.2 rows: the retention prune job (6.13, D42, proposal #119 4.1, R9).
//
// The job runs only inside cmd/humd (the retention loop is humd's, R6), and
// internal/testserver does not run it, so these rows start their own humd
// process from this checkout on a fresh database of HUM_TEST_PG_DSN. The
// loop does a round when humd starts and then one per core.RetentionTick
// (one minute, not configurable), so the rows restart humd to get a round
// at once instead of waiting for the tick.

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/airingursb/hum/internal/apierr"
)

// ---------- a humd process of its own ----------

var (
	humdOnce sync.Once
	humdBin  string
	humdErr  string
)

// buildHumd compiles ./cmd/humd once per run (HUM_HUMD_BIN uses a ready one).
func buildHumd(r *R) string {
	r.Helper()
	humdOnce.Do(func() {
		if b := os.Getenv("HUM_HUMD_BIN"); b != "" {
			humdBin = b
			return
		}
		humdBin = filepath.Join(E.tmp, "humd")
		cmd := exec.Command("go", "build", "-o", humdBin, "./cmd/humd")
		cmd.Dir = E.root
		if out, err := cmd.CombinedOutput(); err != nil {
			humdErr = "go build ./cmd/humd failed: " + strings.TrimSpace(string(out))
		}
	})
	if humdErr != "" {
		r.Fatalf("%s", humdErr)
	}
	return humdBin
}

// humdProc is one humd process on its own database.
type humdProc struct {
	bin      string
	adminDSN string // HUM_TEST_PG_DSN
	dsn      string // the row's database
	db       string
	addr     string
	url      string
	logPath  string
	env      []string
	adminKey string
	cmd      *exec.Cmd
	done     chan error
	logFile  *os.File
}

// startHumd makes a database, migrates it, bootstraps the admin key and
// starts `humd serve` with extra (HUM_RETENTION*, ...) on top of a minimal
// environment. Everything is undone when the row ends.
func startHumd(r *R, n int, extra map[string]string) *humdProc {
	r.Helper()
	adminDSN := os.Getenv("HUM_TEST_PG_DSN")
	if adminDSN == "" {
		r.Skipf("needs HUM_TEST_PG_DSN: the row starts its own humd (cmd/humd) with HUM_RETENTION set, which an external server (HUM_E2E_URL) cannot be reconfigured to do")
	}
	h := &humdProc{bin: buildHumd(r), adminDSN: adminDSN}
	var rb [4]byte
	_, _ = rand.Read(rb[:])
	h.db = fmt.Sprintf("hum_e2e_r%02d_%s", n, hex.EncodeToString(rb[:]))
	if err := pgExec(adminDSN, "CREATE DATABASE "+h.db); err != nil {
		r.Fatalf("create database %s: %v", h.db, err)
	}
	r.Cleanup(func() { _ = pgExec(adminDSN, "DROP DATABASE IF EXISTS "+h.db+" WITH (FORCE)") })
	var err error
	if h.dsn, err = withDB(adminDSN, h.db); err != nil {
		r.Fatalf("%v", err)
	}
	h.addr = freeAddr(r)
	h.url = "http://" + h.addr
	dir, err := os.MkdirTemp(E.tmp, fmt.Sprintf("humd-r%02d-", n))
	if err != nil {
		r.Fatalf("temp dir: %v", err)
	}
	h.logPath = filepath.Join(dir, "humd.log")
	// Only the variables this row sets: a HUM_RETENTION in the environment
	// of the person running the tests must not leak into the "off" row.
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "HUM_") {
			h.env = append(h.env, kv)
		}
	}
	h.env = append(h.env, "HUM_PG_DSN="+h.dsn, "HUM_LISTEN="+h.addr, "HUM_PUBLIC_URL="+h.url,
		"HUM_FS_DIR="+filepath.Join(dir, "objects"), "HUM_LOG_LEVEL=info")
	for k, v := range extra {
		h.env = append(h.env, k+"="+v)
	}

	h.run(r, "migrate")
	out := h.run(r, "bootstrap", "--principal", "user:e2e-ret", "--author-name", "E2E Retention", "--author-email", "e2e-ret@example.com")
	for _, f := range strings.Fields(out) {
		if strings.HasPrefix(f, "hum_") {
			h.adminKey = f
		}
	}
	if h.adminKey == "" {
		r.Fatalf("humd bootstrap printed no key: %s", out)
	}
	h.start(r)
	r.Cleanup(h.stop)
	return h
}

// run runs a one-shot humd command and returns its stdout.
func (h *humdProc) run(r *R, args ...string) string {
	r.Helper()
	ctx, cancel := ctxT()
	defer cancel()
	cmd := exec.CommandContext(ctx, h.bin, args...)
	cmd.Env = h.env
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		r.Fatalf("humd %s: %v: %s", args[0], err, strings.TrimSpace(errb.String()))
	}
	return out.String()
}

// start runs `humd serve` and waits for /readyz.
func (h *humdProc) start(r *R) {
	r.Helper()
	f, err := os.OpenFile(h.logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		r.Fatalf("open humd log: %v", err)
	}
	h.logFile = f
	h.cmd = exec.Command(h.bin, "serve")
	h.cmd.Env = h.env
	h.cmd.Stdout, h.cmd.Stderr = f, f
	if err := h.cmd.Start(); err != nil {
		r.Fatalf("start humd: %v", err)
	}
	h.done = make(chan error, 1)
	go func(c *exec.Cmd, d chan error) { d <- c.Wait() }(h.cmd, h.done)
	cl := &http.Client{Timeout: 2 * time.Second}
	deadline := time.Now().Add(30 * time.Second)
	for {
		select {
		case err := <-h.done:
			h.cmd = nil
			r.Fatalf("humd exited at start (%v); log %s: %s", err, h.logPath, h.logTail())
		default:
		}
		if res, err := cl.Get(h.url + "/readyz"); err == nil {
			res.Body.Close()
			if res.StatusCode == http.StatusOK {
				return
			}
		}
		if time.Now().After(deadline) {
			r.Fatalf("humd not ready after 30s; log %s: %s", h.logPath, h.logTail())
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// stop sends SIGTERM (the loop releases its lease on the way out) and waits.
func (h *humdProc) stop() {
	if h.cmd == nil {
		return
	}
	_ = h.cmd.Process.Signal(syscall.SIGTERM)
	select {
	case <-h.done:
	case <-time.After(30 * time.Second):
		_ = h.cmd.Process.Kill()
		<-h.done
	}
	h.cmd = nil
	if h.logFile != nil {
		_ = h.logFile.Close()
		h.logFile = nil
	}
}

// restart stops and starts humd with extra added to its environment (nil
// keeps it as it was); with HUM_RETENTION=on the new process does a
// retention round right away.
func (h *humdProc) restart(r *R, extra map[string]string) {
	r.Helper()
	h.stop()
	for k, v := range extra {
		h.env = append(h.env, k+"="+v)
	}
	h.start(r)
}

// logTail is the last lines of the humd log, for failure messages.
func (h *humdProc) logTail() string {
	b, _ := os.ReadFile(h.logPath)
	ls := strings.Split(strings.TrimSpace(string(b)), "\n")
	if len(ls) > 8 {
		ls = ls[len(ls)-8:]
	}
	return strings.Join(ls, " | ")
}

// logHas reports whether a log line contains s.
func (h *humdProc) logHas(s string) bool {
	f, err := os.Open(h.logPath)
	if err != nil {
		return false
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	for sc.Scan() {
		if strings.Contains(sc.Text(), s) {
			return true
		}
	}
	return false
}

// api is an env pointing at this humd, so the usual helpers (createRepo,
// writerKey, do, hum) work against it.
func (h *humdProc) api() *env {
	return &env{url: h.url, adminKey: h.adminKey, humBin: E.humBin, tmp: E.tmp, root: E.root,
		mode: "humd process " + h.url}
}

// count runs a count query on the row's database.
func (h *humdProc) count(r *R, sql string, args ...any) int64 {
	r.Helper()
	ctx, cancel := ctxT()
	defer cancel()
	conn, err := pgx.Connect(ctx, h.dsn)
	if err != nil {
		r.Fatalf("connect %s: %v", h.db, err)
	}
	defer conn.Close(context.Background())
	var n int64
	if err := conn.QueryRow(ctx, sql, args...).Scan(&n); err != nil {
		r.Fatalf("%s: %v", sql, err)
	}
	return n
}

func pgExec(dsn, sql string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		return err
	}
	defer conn.Close(context.Background())
	_, err = conn.Exec(ctx, sql)
	return err
}

// withDB points dsn (URL or key=value form) at database db.
func withDB(dsn, db string) (string, error) {
	if strings.HasPrefix(dsn, "postgres://") || strings.HasPrefix(dsn, "postgresql://") {
		u, err := url.Parse(dsn)
		if err != nil {
			return "", fmt.Errorf("parse HUM_TEST_PG_DSN: %w", err)
		}
		u.Path = "/" + db
		return u.String(), nil
	}
	return dsn + " dbname=" + db, nil
}

func freeAddr(r *R) string {
	r.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		r.Fatalf("free port: %v", err)
	}
	defer l.Close()
	return l.Addr().String()
}

// ---------- the shared setup of rows 21 and 22 ----------

// retRepo is the repo both rows build: a keep_versions: 1 rule on state/**,
// four versions of state/s.json and two of docs/a.md (no rule).
type retRepo struct {
	name      string
	state     string // /<repo>/state/s.json
	doc       string // /<repo>/docs/a.md
	stateSeqs []int64
	docSeqs   []int64
}

const retStateVersions = 4

func stateBody(i int) string { return fmt.Sprintf("{\"n\":%d}\n", i) }
func docBody(i int) string   { return fmt.Sprintf("doc version %d\n", i) }

func buildRetRepo(r *R, he *env, n int) retRepo {
	r.Helper()
	rr := retRepo{name: repoName(n)}
	rr.state = "/" + rr.name + "/state/s.json"
	rr.doc = "/" + rr.name + "/docs/a.md"
	he.createRepo(r, rr.name)
	admin := he.client(he.adminKey) // .hum/merge.yaml needs an admin key
	commit(r, admin, rr.name, "retention rule", map[string]string{
		"/" + rr.name + "/.hum/merge.yaml": "retention:\n  - paths: [\"state/**\"]\n    keep_versions: 1\n",
		rr.doc:                             docBody(1),
	})
	rr.docSeqs = append(rr.docSeqs, he.mainSeq(r))
	c := he.client(he.writerKey(r, rr.name))
	for i := 1; i <= retStateVersions; i++ {
		rr.stateSeqs = append(rr.stateSeqs, commit(r, c, rr.name, fmt.Sprintf("state %d", i), map[string]string{rr.state: stateBody(i)}))
	}
	rr.docSeqs = append(rr.docSeqs, commit(r, c, rr.name, "doc 2", map[string]string{rr.doc: docBody(2)}))
	return rr
}

type retentionInfo struct {
	Keep          string `json:"keep"`
	OldestKept    string `json:"oldest_kept"`
	PrunedRanges  *int   `json:"pruned_ranges"`
	PrunedChanges *int64 `json:"pruned_changes"`
}

func getRetention(r *R, he *env, path string) retentionInfo {
	r.Helper()
	x := he.do(r, http.MethodGet, "/api/v1/retention?path="+url.QueryEscape(path), he.adminKey, nil, "")
	if x.status != http.StatusOK {
		r.Fatalf("GET /retention %s: HTTP %d %s", path, x.status, x.body)
	}
	var ri retentionInfo
	decode(r, x.body, &ri)
	if ri.Keep != "limited" || ri.PrunedRanges == nil || ri.PrunedChanges == nil {
		r.Fatalf("GET /retention %s: want keep limited with pruned counts: %s", path, x.body)
	}
	return ri
}

// readAt reads path at main@seq through GET /files.
func readAt(r *R, he *env, path string, seq int64) resp {
	r.Helper()
	return he.do(r, http.MethodGet, fmt.Sprintf("/api/v1/files?path=%s&ref=main@%d&hints=false", url.QueryEscape(path), seq), he.adminKey, nil, "")
}

// fileContentOf is the inline content of a 200 GET /files, "" if absent.
func fileContentOf(r *R, x resp) (string, bool) {
	r.Helper()
	var f struct {
		Exists  *bool   `json:"exists"`
		Content *string `json:"content"`
	}
	decode(r, x.body, &f)
	if (f.Exists != nil && !*f.Exists) || f.Content == nil {
		return "", false
	}
	return *f.Content, true
}

// adminVerdict is what an answer of GET /admin/retention means for a row.
type adminVerdict int

const (
	adminServed  adminVerdict = iota // 200: check the body
	adminMissing                     // R7 not built yet: a gap
	adminBroken                      // any other answer: a failure
)

// judgeAdminStatus sorts an answer of GET /admin/retention. R7 (siyao) is
// not built while the route is absent (404 "no such endpoint") or while
// #135's placeholder answers 503 UNAVAILABLE; it is judged by the error
// code, not the message. Any other non-200 is a failure.
func judgeAdminStatus(status int, body []byte) adminVerdict {
	x := resp{status: status, body: body}
	switch {
	case status == http.StatusOK:
		return adminServed
	case x.routeMissing():
		return adminMissing
	case status == http.StatusServiceUnavailable && x.errCode() == string(apierr.Unavailable):
		return adminMissing
	default:
		return adminBroken
	}
}

// retentionStatusEntry checks the R7 entry points (GET /admin/retention,
// `hum retention status`); each one not built yet is a gap.
func retentionStatusEntry(r *R, he *env, repo string, wantEnabled bool) {
	r.Helper()
	x := he.do(r, http.MethodGet, "/api/v1/admin/retention?repo="+url.QueryEscape(repo), he.adminKey, nil, "")
	switch judgeAdminStatus(x.status, x.body) {
	case adminMissing:
		r.gap("GET /admin/retention is not served yet: HTTP %d %s (R7, siyao)", x.status, x.errCode())
	case adminBroken:
		r.Fatalf("GET /admin/retention: HTTP %d %s", x.status, x.body)
	default:
		var st struct {
			Enabled      bool  `json:"enabled"`
			PrunedRanges int64 `json:"pruned_ranges"`
		}
		decode(r, x.body, &st)
		if st.Enabled != wantEnabled {
			r.Fatalf("GET /admin/retention: enabled %t, want %t: %s", st.Enabled, wantEnabled, x.body)
		}
		r.ok("GET /admin/retention reports enabled=%t", wantEnabled)
		r.note("GET /admin/retention is served now: also assert its pruned_ranges here")
	}
	res := he.hum(r, he.adminKey, nil, "retention", "status", repo)
	switch {
	case commandMissing(res) || res.exit == apierr.ExitUsage:
		r.gap("hum retention status is not in the CLI (R7, siyao)")
	case res.exit != 0 || res.obj == nil:
		r.Fatalf("hum retention status %s: %s", repo, res)
	default:
		r.ok("hum retention status %s answers", repo)
	}
}

// ---------- rows ----------

// Row 21 (v0.2, #119 R9): with HUM_RETENTION=on and a keep_versions: 1
// rule, a round of the prune job drops every version of the limited file
// but the latest, records it in pruned_ranges and in GET /retention, and
// leaves files without a rule alone. A read of a dropped version answers
// 410 VERSION_PRUNED once R3 is in; before R3 it looks like the file is
// absent, which this row reports as a gap rather than a failure. The
// pruned_ranges/pruned_changes counts of GET /retention are R3's too:
// 0/0 after the round is a gap, any other mismatch a failure. GET
// /admin/retention and `hum retention status` are R7's; until they exist
// they are gaps too.
func TestRow21RetentionPrune(t *testing.T) {
	r := row(t, 21, "v0.2 retention: the prune job drops old versions")
	// Build the repo with retention off: with it on from the start, a tick
	// during the commits could prune before the "before" check below.
	h := startHumd(r, 21, nil)
	he := h.api()
	rr := buildRetRepo(r, he, 21)
	before := getRetention(r, he, rr.state)
	if *before.PrunedRanges != 0 || before.OldestKept != fmt.Sprintf("main@%d", rr.stateSeqs[0]) {
		r.Fatalf("GET /retention before the round: %+v, want nothing pruned and oldest_kept main@%d", before, rr.stateSeqs[0])
	}

	// Turn retention on: the new process runs a round at start-up; the
	// wait also covers a tick.
	h.restart(r, map[string]string{
		// Grace is humd's floor (1m): a smaller one is refused at start-up.
		// This row checks the prune step only, not the object deletion the
		// grace delays.
		"HUM_RETENTION": "on", "HUM_RETENTION_MIN_AGE": "1ms", "HUM_RETENTION_GRACE": "1m"})
	const want = retStateVersions - 1
	pruned := func() (rows, changes int64) {
		return h.count(r, `SELECT count(*) FROM pruned_ranges`),
			h.count(r, `SELECT coalesce(sum(change_count), 0) FROM pruned_ranges`)
	}
	// The two counts are separate statements, so the prune can commit
	// between them (rows 0, changes 3): wait until both show it.
	deadline := time.Now().Add(90 * time.Second)
	rows, changes := pruned()
	for (changes < want || rows < 1) && time.Now().Before(deadline) {
		time.Sleep(250 * time.Millisecond)
		rows, changes = pruned()
	}
	if changes != want || rows < 1 {
		r.Fatalf("after a retention round: pruned_ranges has %d rows dropping %d versions, want %d versions of %s; humd log: %s",
			rows, changes, want, rr.state, h.logTail())
	}
	r.ok("HUM_RETENTION=on (min age 1ms, grace 1m): one round after a restart wrote %d pruned_ranges row(s) dropping %d of %d versions of state/s.json", rows, changes, retStateVersions)
	if !h.logHas("retention: pruned") {
		r.note("humd log has no \"retention: pruned\" line (%s)", h.logPath)
	}

	latest := rr.stateSeqs[len(rr.stateSeqs)-1]
	if got := readMain(r, he.client(he.adminKey), rr.state, ""); got != stateBody(retStateVersions) {
		r.Fatalf("latest state/s.json on main is %q, want %q", got, stateBody(retStateVersions))
	}
	r.ok("the latest version of state/s.json is still readable on main")

	after := getRetention(r, he, rr.state)
	if after.OldestKept != fmt.Sprintf("main@%d", latest) {
		r.Fatalf("GET /retention oldest_kept %q after the round, want main@%d", after.OldestKept, latest)
	}
	r.ok("GET /retention oldest_kept moved from main@%d to main@%d", rr.stateSeqs[0], latest)
	// 9.2: the counts are 0 in v0.1 and real numbers once the job is on.
	// Filling them from pruned_ranges is R3's (#119 section 6, Airing):
	// until then Reader.Retention still answers 0/0, which is a gap. Any
	// other mismatch is a wrong number, not a missing piece: a defect,
	// reported at the end so the checks below still run.
	var defect string
	switch {
	case int64(*after.PrunedRanges) == rows && *after.PrunedChanges == changes && rows > int64(*before.PrunedRanges):
		r.ok("GET /retention pruned_ranges %d -> %d, pruned_changes %d", *before.PrunedRanges, *after.PrunedRanges, *after.PrunedChanges)
	case *after.PrunedRanges == 0 && *after.PrunedChanges == 0:
		// TODO(R3): once Reader.Retention reads pruned_ranges, this
		// branch goes away and 0/0 after a round is a failure.
		r.gap("GET /retention still reports pruned_ranges 0, pruned_changes 0 while the table has %d row(s) dropping %d versions (R3, Airing)", rows, changes)
	default:
		defect = fmt.Sprintf("GET /retention for %s reports pruned_ranges %d, pruned_changes %d after the round, but pruned_ranges has %d row(s) dropping %d versions (9.2: real numbers once the job is on)",
			rr.state, *after.PrunedRanges, *after.PrunedChanges, rows, changes)
		r.Logf("defect: %s", defect)
	}

	// Dropped versions: 410 after R3; before R3, absent.
	absent := 0
	for i, seq := range rr.stateSeqs[:want] {
		x := readAt(r, he, rr.state, seq)
		switch {
		case x.status == http.StatusGone && x.errCode() == string(apierr.VersionPruned):
		case x.status == http.StatusNotFound:
			absent++
		case x.status == http.StatusOK:
			if body, ok := fileContentOf(r, x); ok {
				r.Fatalf("state/s.json at main@%d (version %d) still reads %q after it was pruned", seq, i+1, body)
			}
			absent++
		default:
			r.Fatalf("read state/s.json at main@%d: HTTP %d %s", seq, x.status, x.body)
		}
	}
	if absent == 0 {
		r.ok("reads of the %d dropped versions answer 410 VERSION_PRUNED", want)
	} else {
		// TODO(R3): once reads of a pruned version answer 410, this
		// branch goes away and absent > 0 is a failure.
		r.gap("reads of the %d dropped versions look like an absent file, not 410 VERSION_PRUNED (R3, Airing)", absent)
	}

	// A path without a rule keeps every version.
	for i, seq := range rr.docSeqs {
		x := readAt(r, he, rr.doc, seq)
		if body, ok := fileContentOf(r, x); x.status != http.StatusOK || !ok || body != docBody(i+1) {
			r.Fatalf("docs/a.md (no rule) at main@%d: HTTP %d %s, want %q", seq, x.status, x.body, docBody(i+1))
		}
	}
	r.ok("docs/a.md (no rule) keeps both versions")

	retentionStatusEntry(r, he, rr.name, true)
	if defect != "" {
		missing := ""
		if len(r.gaps) > 0 {
			missing = "; missing: " + strings.Join(r.gaps, "; ")
		}
		r.Fatalf("%s. verified: %s%s", defect, strings.Join(r.verified, "; "), missing)
	}
	r.finish()
}

// Row 22 (v0.2, #119 R9): without HUM_RETENTION (default off, D42) the
// same repo keeps every version: no loop runs, nothing is enqueued or
// pruned and the retention-prune lease is never taken.
func TestRow22RetentionOffByDefault(t *testing.T) {
	r := row(t, 22, "v0.2 retention: off by default, nothing is pruned")
	h := startHumd(r, 22, nil)
	he := h.api()
	rr := buildRetRepo(r, he, 22)
	// Same moment as row 21: a fresh process, where the loop would run a
	// round at once. Give it the time row 21's round takes.
	h.restart(r, nil)
	time.Sleep(3 * time.Second)

	for _, q := range []struct{ what, sql string }{
		{"pruned_ranges rows", `SELECT count(*) FROM pruned_ranges`},
		{"retention_queue rows", `SELECT count(*) FROM retention_queue`},
		{"blobs marked for reclaim", `SELECT count(*) FROM blobs WHERE reclaim_after IS NOT NULL OR reclaimed_at IS NOT NULL`},
		{"retention-prune leases", `SELECT count(*) FROM leases WHERE name = 'retention-prune'`},
	} {
		if n := h.count(r, q.sql); n != 0 {
			r.Fatalf("HUM_RETENTION unset, but %d %s; humd log: %s", n, q.what, h.logTail())
		}
	}
	r.ok("HUM_RETENTION unset: after a restart no pruned_ranges, no queue, no blob marked for reclaim, no retention-prune lease")

	for i, seq := range rr.stateSeqs {
		x := readAt(r, he, rr.state, seq)
		if body, ok := fileContentOf(r, x); x.status != http.StatusOK || !ok || body != stateBody(i+1) {
			r.Fatalf("state/s.json at main@%d: HTTP %d %s, want %q", seq, x.status, x.body, stateBody(i+1))
		}
	}
	r.ok("all %d versions of state/s.json (rule keep_versions: 1) are still readable at their main@N", retStateVersions)

	ri := getRetention(r, he, rr.state)
	if ri.OldestKept != fmt.Sprintf("main@%d", rr.stateSeqs[0]) || *ri.PrunedRanges != 0 || *ri.PrunedChanges != 0 {
		r.Fatalf("GET /retention %s: %+v, want oldest_kept main@%d and nothing pruned", rr.state, ri, rr.stateSeqs[0])
	}
	r.ok("GET /retention: keep limited, oldest_kept still main@%d, pruned 0", rr.stateSeqs[0])
	if h.logHas("retention=true") {
		r.Fatalf("humd log says retention=true with HUM_RETENTION unset: %s", h.logTail())
	}

	x := he.do(r, http.MethodGet, "/api/v1/admin/retention?repo="+url.QueryEscape(rr.name), he.adminKey, nil, "")
	switch judgeAdminStatus(x.status, x.body) {
	case adminMissing:
		r.note("GET /admin/retention (enabled=false) not checked: not served yet, HTTP %d %s (R7, siyao)", x.status, x.errCode())
	case adminBroken:
		r.Fatalf("GET /admin/retention: HTTP %d %s", x.status, x.body)
	default:
		var st struct {
			Enabled bool `json:"enabled"`
		}
		decode(r, x.body, &st)
		if st.Enabled {
			r.Fatalf("GET /admin/retention says enabled with HUM_RETENTION unset: %s", x.body)
		}
		r.ok("GET /admin/retention reports enabled=false")
	}
	r.finish()
}

// TestJudgeAdminStatus covers the answers GET /admin/retention can give
// before and after R7: this branch has no #135 placeholder, so the 503 case
// cannot be reached end to end here.
func TestJudgeAdminStatus(t *testing.T) {
	errBody := func(code apierr.Code, msg string) []byte {
		return []byte(fmt.Sprintf(`{"error":{"code":%q,"message":%q}}`, code, msg))
	}
	for _, c := range []struct {
		name   string
		status int
		body   []byte
		want   adminVerdict
	}{
		{"route absent", http.StatusNotFound, errBody(apierr.NotFound, "no such endpoint"), adminMissing},
		{"#135 placeholder", http.StatusServiceUnavailable, errBody(apierr.Unavailable, "retention admin is not enabled on this server"), adminMissing},
		{"503 UNAVAILABLE, other message", http.StatusServiceUnavailable, errBody(apierr.Unavailable, "try later"), adminMissing},
		{"503 with another code", http.StatusServiceUnavailable, errBody(apierr.Internal, "retention admin is not enabled on this server"), adminBroken},
		{"503 without a body", http.StatusServiceUnavailable, nil, adminBroken},
		{"404 for a missing repo", http.StatusNotFound, errBody(apierr.NotFound, "no such repo"), adminBroken},
		{"500", http.StatusInternalServerError, errBody(apierr.Internal, "boom"), adminBroken},
		{"200", http.StatusOK, []byte(`{"enabled":true,"pruned_ranges":0}`), adminServed},
	} {
		if got := judgeAdminStatus(c.status, c.body); got != c.want {
			t.Errorf("%s: judgeAdminStatus(%d, %s) = %d, want %d", c.name, c.status, c.body, got, c.want)
		}
	}
}
