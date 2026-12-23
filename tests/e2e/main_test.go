// Package e2e runs the v0.1 acceptance list (design 19.7 rows 1-17,
// docs/acceptance.md) against a running hum: one test per row, driven
// through the hum CLI, `hum mcp` and the HTTP API the way a user would.
//
// Where the server is:
//
//   - HUM_E2E_URL + HUM_E2E_ADMIN_KEY: an external humd (real deployment).
//     Rows that need the database itself (17) also want HUM_E2E_PG_DSN.
//   - otherwise HUM_TEST_PG_DSN: an in-process humd from internal/testserver
//     on a fresh database of that server.
//   - neither: every row is skipped.
//
// Each row ends as pass, fail (with the reason) or skip (with exactly what is
// missing). A row whose behaviour works but whose user-facing entry point
// (route, CLI command) is not built yet is a skip that starts "partial:",
// so a pass always means the row is done as 19.7 describes it.
//
// HUM_E2E_STRICT=1 makes a skipped row fail the run, so CI can't go green
// on rows that never ran; HUM_E2E_ALLOW_SKIP lists row numbers that may
// still skip (comma-separated, e.g. "1": in-process there is no docker
// compose, and compose smoke covers row 1).
//
// HUM_E2E_SERVER_LOG=1 sends the in-process server's log to stderr.
//
// tests/e2e/run.sh starts a throwaway PostgreSQL, runs this package and
// prints the table; HUM_E2E_REPORT names the file the table is written to.
package e2e

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/airingursb/hum/internal/testserver"
)

// env is the server under test, shared by all rows.
type env struct {
	url      string
	adminKey string
	srv      *testserver.Server // nil against an external humd
	pgDSN    string             // database of the server, for row 17; "" if unknown
	humBin   string
	tmp      string
	root     string // module root
	skipAll  string // reason every row is skipped, "" when the server is up
	mode     string
	gaps     []string // setup gaps seen by several rows, for the report footer
	gapsMu   sync.Mutex
}

var E *env

func TestMain(m *testing.M) {
	E = &env{}
	code := func() int {
		cleanup := E.setup()
		defer cleanup()
		code := m.Run()
		runSuiteCleanups()
		return code
	}()
	writeReport()
	if code == 0 && strictSkips(results, os.Getenv("HUM_E2E_STRICT"), os.Getenv("HUM_E2E_ALLOW_SKIP"), os.Stderr) {
		code = 1
	}
	os.Exit(code)
}

// strictSkips reports, when strict is "1", whether a row skipped that allow
// doesn't list, and prints those rows. A skip is otherwise a pass for go
// test, so CI would stay green on a row that never ran.
func strictSkips(results map[int]*result, strict, allow string, w io.Writer) bool {
	if strict != "1" {
		return false
	}
	ok := map[string]bool{}
	for _, n := range strings.Split(allow, ",") {
		ok[strings.TrimSpace(n)] = true
	}
	var bad []string
	for n, res := range results {
		if res.status == "skip" && !ok[strconv.Itoa(n)] {
			bad = append(bad, fmt.Sprintf("row %d: %s", n, res.reason))
		}
	}
	if len(results) == 0 {
		bad = append(bad, "no row ran")
	}
	sort.Strings(bad)
	for _, b := range bad {
		fmt.Fprintf(w, "HUM_E2E_STRICT: %s\n", b)
	}
	return len(bad) > 0
}

func (e *env) setup() func() {
	_, file, _, _ := runtime.Caller(0)
	e.root = filepath.Clean(filepath.Join(filepath.Dir(file), "..", ".."))
	var err error
	if e.tmp, err = os.MkdirTemp("", "hum-e2e-"); err != nil {
		e.skipAll = "cannot make a temp dir: " + err.Error()
		return func() {}
	}
	done := func() { _ = os.RemoveAll(e.tmp) }

	if os.Getenv("HUM_E2E_URL") == "" && os.Getenv("HUM_TEST_PG_DSN") == "" {
		e.skipAll = "no server: set HUM_TEST_PG_DSN (in-process) or HUM_E2E_URL + HUM_E2E_ADMIN_KEY; tests/e2e/run.sh does the first"
		return done
	}
	if bin := os.Getenv("HUM_BIN"); bin != "" {
		e.humBin = bin
	} else {
		e.humBin = filepath.Join(e.tmp, "hum")
		cmd := exec.Command("go", "build", "-o", e.humBin, "./cmd/hum")
		cmd.Dir = e.root
		if out, err := cmd.CombinedOutput(); err != nil {
			e.skipAll = "go build ./cmd/hum failed: " + strings.TrimSpace(string(out))
			return done
		}
	}

	if os.Getenv("HUM_E2E_URL") != "" {
		e.mode = "external " + os.Getenv("HUM_E2E_URL")
		e.url = strings.TrimRight(os.Getenv("HUM_E2E_URL"), "/")
		e.adminKey = os.Getenv("HUM_E2E_ADMIN_KEY")
		e.pgDSN = os.Getenv("HUM_E2E_PG_DSN")
		if e.adminKey == "" {
			e.skipAll = "HUM_E2E_URL is set but HUM_E2E_ADMIN_KEY is not"
		}
		return done
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	opt := testserver.Options{DSN: os.Getenv("HUM_TEST_PG_DSN")}
	if os.Getenv("HUM_E2E_SERVER_LOG") != "" {
		opt.Logger = slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))
	}
	srv, err := testserver.Start(ctx, opt)
	if err != nil {
		e.skipAll = "in-process server did not start: " + err.Error()
		return done
	}
	e.srv, e.url, e.adminKey = srv, srv.URL, srv.AdminKey
	e.mode = "in-process (internal/testserver), database " + srv.Database
	return func() { srv.Close(); done() }
}

var (
	suiteMu       sync.Mutex
	suiteCleanups []func()
)

// atSuiteEnd registers f to run after every row, before the server stops:
// for data several rows share, which no single row's Cleanup may remove.
// Functions run last-registered first; they must not use an R.
func atSuiteEnd(f func()) {
	suiteMu.Lock()
	defer suiteMu.Unlock()
	suiteCleanups = append(suiteCleanups, f)
}

func runSuiteCleanups() {
	suiteMu.Lock()
	fs := suiteCleanups
	suiteCleanups = nil
	suiteMu.Unlock()
	for i := len(fs) - 1; i >= 0; i-- {
		fs[i]()
	}
}

func (e *env) setupGap(s string) {
	e.gapsMu.Lock()
	defer e.gapsMu.Unlock()
	for _, g := range e.gaps {
		if g == s {
			return
		}
	}
	e.gaps = append(e.gaps, s)
}

// ---------- rows and the report ----------

type result struct {
	n      int
	title  string
	status string // pass | fail | skip
	reason string
	notes  []string
}

var (
	resMu   sync.Mutex
	results = map[int]*result{}
)

// R is one acceptance row inside its test. Use its Fatalf and Skipf (not
// t's) so the reason reaches the report; never call them from another
// goroutine.
type R struct {
	*testing.T
	n        int
	title    string
	reason   string
	verified []string
	gaps     []string
	notes    []string
}

func row(t *testing.T, n int, title string) *R {
	r := &R{T: t, n: n, title: title}
	t.Cleanup(r.record)
	if E.skipAll != "" {
		r.Skipf("%s", E.skipAll)
	}
	return r
}

func (r *R) Fatalf(format string, args ...any) {
	r.Helper()
	r.reason = fmt.Sprintf(format, args...)
	r.T.Fatalf("row %d: %s", r.n, r.reason)
}

func (r *R) Skipf(format string, args ...any) {
	r.Helper()
	r.reason = fmt.Sprintf(format, args...)
	r.T.Skipf("row %d: %s", r.n, r.reason)
}

// ok records a check that passed.
func (r *R) ok(format string, args ...any) {
	s := fmt.Sprintf(format, args...)
	r.verified = append(r.verified, s)
	r.Logf("ok: %s", s)
}

// gap records a piece the row needs per 19.7 that is not built; the row
// ends as a partial skip.
func (r *R) gap(format string, args ...any) {
	s := fmt.Sprintf(format, args...)
	r.gaps = append(r.gaps, s)
	r.Logf("gap: %s", s)
}

// note records something worth knowing that does not decide the row.
func (r *R) note(format string, args ...any) {
	s := fmt.Sprintf(format, args...)
	r.notes = append(r.notes, s)
	r.Logf("note: %s", s)
}

// levelsRequired says whether r is one of the level rows (23-29) and
// HUM_E2E_LEVELS=required is set: the level work (K-A..K-5, I-6) is merged,
// so whatever those rows still record as a gap is a failure. Any other
// non-empty value fails the row, so a typo does not quietly keep the gaps.
func levelsRequired(r *R) bool {
	r.Helper()
	if r.n < 23 || r.n > 29 {
		return false
	}
	on, err := levelsMode(os.Getenv("HUM_E2E_LEVELS"))
	if err != nil {
		r.Fatalf("%v", err)
	}
	return on
}

// levelsMode parses HUM_E2E_LEVELS: "" is off, "required" is on, anything
// else is an error.
func levelsMode(v string) (bool, error) {
	switch v {
	case "":
		return false, nil
	case "required":
		return true, nil
	}
	return false, fmt.Errorf("HUM_E2E_LEVELS=%q: the only value is \"required\"", v)
}

// finish ends a row that got to the end: pass, or a partial skip when a
// piece is missing.
func (r *R) finish() {
	r.Helper()
	if len(r.gaps) > 0 && levelsRequired(r) {
		r.Fatalf("HUM_E2E_LEVELS=required, so a gap of the level rows (23-29) fails: %s; verified: %s",
			strings.Join(r.gaps, "; "), strings.Join(r.verified, "; "))
	}
	if len(r.gaps) > 0 {
		r.Skipf("partial: %s; missing: %s", strings.Join(r.verified, "; "), strings.Join(r.gaps, "; "))
	}
}

func (r *R) record() {
	res := &result{n: r.n, title: r.title, notes: r.notes}
	switch {
	case r.Failed():
		res.status = "fail"
		res.reason = r.reason
		if res.reason == "" {
			res.reason = "failed; see the test log"
		}
	case r.Skipped():
		res.status = "skip"
		res.reason = r.reason
	default:
		res.status = "pass"
		res.reason = strings.Join(r.verified, "; ")
	}
	resMu.Lock()
	results[r.n] = res
	resMu.Unlock()
}

var marks = map[string]string{"pass": "✓", "fail": "✗", "skip": "skip"}

func writeReport() {
	var b strings.Builder
	fmt.Fprintf(&b, "hum e2e acceptance (design 19.7 rows 1-17; v0.2 rows 21-22)\nserver: %s\n\n", orNone(E.mode))
	ns := make([]int, 0, len(results))
	for n := range results {
		ns = append(ns, n)
	}
	sort.Ints(ns)
	counts := map[string]int{}
	for _, n := range ns {
		res := results[n]
		counts[res.status]++
		fmt.Fprintf(&b, "%2d  %-4s  %s\n", res.n, marks[res.status], res.title)
		if res.reason != "" {
			fmt.Fprintf(&b, "          %s\n", res.reason)
		}
		for _, nt := range res.notes {
			fmt.Fprintf(&b, "          note: %s\n", nt)
		}
	}
	fmt.Fprintf(&b, "\n%d pass, %d fail, %d skip\n", counts["pass"], counts["fail"], counts["skip"])
	if len(E.gaps) > 0 {
		fmt.Fprintf(&b, "\nworked around in setup (in-process only):\n")
		for _, g := range E.gaps {
			fmt.Fprintf(&b, "  - %s\n", g)
		}
	}
	var w io.Writer = os.Stdout
	if p := os.Getenv("HUM_E2E_REPORT"); p != "" {
		f, err := os.Create(p)
		if err == nil {
			defer f.Close()
			w = f
		}
	}
	_, _ = io.WriteString(w, b.String())
}

func orNone(s string) string {
	if s == "" {
		return "none"
	}
	return s
}
