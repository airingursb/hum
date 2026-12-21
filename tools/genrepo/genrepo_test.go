package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// TestAgainstRealHumd builds cmd/humd, starts it on a fresh database and
// runs flat and soak at tiny sizes against it.
func TestAgainstRealHumd(t *testing.T) {
	h := startHumd(t)
	ctx := context.Background()

	t.Run("flat", func(t *testing.T) {
		out := filepath.Join(t.TempDir(), "flat.json")
		// Tiny sizes are all noise, so the threshold only has to keep the
		// mechanics honest here; real runs use the default 1.5. The full
		// listing takes a few milliseconds here, so a floor no tiny run can
		// reach makes 19.list.full skip every time rather than only when
		// the machine happens to be fast; --allow-skip lets the rest pass.
		code, stdout, stderr := h.genrepo(ctx, "flat", "--small", "10", "--large", "40", "--files-per-dir", "2",
			"--batch", "15", "--batches-per-draft", "2", "--samples", "10", "--warmup", "2", "--full-page-limit", "7",
			"--full-list-runs", "3", "--full-list-min-ms", "600000", "--threshold", "50", "--allow-skip", "--out", out)
		if code != 0 {
			t.Fatalf("flat exit %d\n%s\n%s", code, stdout, stderr)
		}
		rep := readReport(t, out)
		if !rep.Pass || len(rep.Skipped) != 1 || rep.Skipped[0] != "19.list.full" || !strings.Contains(stdout, "not a full acceptance run") {
			t.Fatalf("report must pass with only 19.list.full skipped: pass %v, skipped %v\n%s", rep.Pass, rep.Skipped, stdout)
		}
		for _, c := range rep.Checks {
			switch {
			case c.ID == "19.list.full":
				if c.Status != Skipped || !strings.Contains(c.Detail, "below --full-list-min-ms 600000.00") {
					t.Fatalf("19.list.full must skip with the reason: %+v", c)
				}
			case c.Status != Pass:
				t.Errorf("%s %s: %s %s %v", c.ID, c.Name, c.Status, c.Detail, c.Evidence)
			}
		}
		var d flatData
		remarshal(t, rep.Data, &d)
		if d.Small.Subdirs != 10 || d.Large.Subdirs != 40 || d.Small.Write.Count != 10 || d.Large.ListFirstPage.Count != 10 ||
			d.Large.FullListCount != 40 || d.Small.SeedMerges != 1 || d.Large.SeedMerges != 2 ||
			d.Small.FullListPages != 2 || d.Large.FullListPages != 6 || d.Small.FullListPerEntryMS <= 0 || d.Large.FullListPerEntryMS <= 0 {
			t.Fatalf("unexpected numbers: %+v", d)
		}
		if !strings.Contains(stdout, "acceptance row 19") || !strings.Contains(stdout, "| 40 |") ||
			!strings.Contains(stdout, "ms/entry") || !strings.Contains(stdout, "19.list.full") {
			t.Fatalf("summary: %s", stdout)
		}
		t.Logf("full listing: %d subdirs %.6f ms/entry; %d subdirs %.6f ms/entry; ratio %.6f",
			d.Small.Subdirs, d.Small.FullListPerEntryMS, d.Large.Subdirs, d.Large.FullListPerEntryMS, d.FullListRatio)
	})

	t.Run("soak", func(t *testing.T) {
		out := filepath.Join(t.TempDir(), "soak.json")
		// The initial header alone reaches this limit, so even the first
		// append exercises rotation. A 4s run under load need not fill 1500
		// bytes per slot; keep the rotation assertion independent of rate.
		appendMaxBytes := strconv.Itoa(len(appendHeader(0, 0)))
		code, stdout, stderr := h.genrepo(ctx, "soak", "--duration", "4s", "--pg-dsn", h.dsn,
			"--json-writers", "2", "--json-files", "4", "--json-rate", "10",
			"--appenders", "3", "--append-files", "2", "--append-rate", "8", "--append-max-bytes", appendMaxBytes,
			"--doc-writers", "1", "--doc-files", "2", "--doc-rate", "2",
			"--conflict-writers", "1", "--conflict-files", "2", "--conflict-rate", "2",
			"--unchanged-writers", "1", "--unchanged-rate", "4", "--replay-sample", "20", "--allow-skip", "--out", out)
		if code != 0 {
			t.Fatalf("soak exit %d\n%s\n%s", code, stdout, stderr)
		}
		rep := readReport(t, out)
		if len(rep.Skipped) != 1 || rep.Skipped[0] != "20.duration" || !strings.Contains(stdout, "not a full acceptance run") {
			t.Fatalf("a 4s run must skip only 20.duration and say so: %v\n%s", rep.Skipped, stdout)
		}
		for _, c := range rep.Checks {
			if c.Status != Pass && c.ID != "20.duration" {
				t.Errorf("%s %s: %s %s %v", c.ID, c.Name, c.Status, c.Detail, c.Evidence)
			}
		}
		var d soakData
		remarshal(t, rep.Data, &d)
		w := d.Writers
		if w["append"] == nil || w["append"].Merged == 0 || w["unchanged"] == nil || w["unchanged"].Unchanged == 0 ||
			w["conflict-b"] == nil || w["conflict-b"].Conflicts == 0 || w["json"] == nil || w["doc"] == nil {
			t.Fatalf("a writer kind did not run: %+v", w)
		}
		if w["append-rotate"] == nil || len(d.AppendFiles) <= 2 {
			t.Fatalf("append files never rotated: %v", d.AppendFiles)
		}
		logData, err := os.ReadFile(rep.OutcomeLog)
		if err != nil || bytes.Count(logData, []byte("\n")) != d.Ops {
			t.Fatalf("outcome log %s: %v, %d lines for %d ops", rep.OutcomeLog, err, bytes.Count(logData, []byte("\n")), d.Ops)
		}
	})

	t.Run("append rotation threshold", func(t *testing.T) {
		// Drive two writes explicitly: the first reads a file below the
		// limit, the next reads it above the limit and must rotate. This
		// covers the boundary without depending on wall time or throughput.
		o := soakOpts{commonOpts: commonOpts{server: h.base, keyFile: h.keyFile, repo: "demo", dir: "rotation", httpTimeout: time.Minute},
			appenders: 1, appendFiles: 1, appendMaxBytes: len(appendHeader(0, 0)) + 1, keepVersions: 20}
		k, err := dial(&o.commonOpts, func(string) string { return "" }, newRunID())
		if err != nil {
			t.Fatal(err)
		}
		s := &soakRun{o: o, k: k, log: &outcomeLog{w: &bytes.Buffer{}}}
		if err := s.setup(ctx); err != nil {
			t.Fatal(err)
		}
		s.appendWrite(ctx, "append0", 0)
		if len(s.appendPaths) != 1 {
			t.Fatalf("rotated below the limit: %v", s.appendPaths)
		}
		s.appendWrite(ctx, "append0", 1)
		if len(s.appendPaths) != 2 {
			t.Fatalf("did not rotate above the limit: %v", s.appendPaths)
		}
		outs := s.log.all()
		if c := checkKeys(outs); c.Status != Pass {
			t.Fatalf("write outcomes: %s", status(c))
		}
		content := map[string]string{}
		for _, p := range s.appendPaths {
			f, _, err := k.read(ctx, p, "")
			if err != nil {
				t.Fatal(err)
			}
			content[p], err = fileText(f)
			if err != nil {
				t.Fatal(err)
			}
		}
		if c := checkAppendLines(outs, content); c.Status != Pass {
			t.Fatalf("lines after rotation: %s", status(c))
		}
	})

	t.Run("soak without pg reports skipped, not passed", func(t *testing.T) {
		out := filepath.Join(t.TempDir(), "soak.json")
		code, stdout, stderr := h.genrepo(ctx, "soak", "--duration", "1s", "--json-writers", "1", "--json-files", "1",
			"--appenders", "0", "--doc-writers", "0", "--conflict-writers", "0", "--unchanged-writers", "0", "--out", out,
			"--force-merge-yaml")
		if code != 1 {
			t.Fatalf("soak with skipped checks exit %d, want 1\n%s\n%s", code, stdout, stderr)
		}
		rep := readReport(t, out)
		if rep.Pass || !strings.Contains(stdout, "20.a.server") {
			t.Fatalf("skipped checks must fail the report and be named in the summary:\n%s", stdout)
		}
		got := map[string]string{}
		for _, c := range rep.Checks {
			got[c.ID] = c.Status
		}
		// The HTTP API does not serve /audit:verify yet; if it starts to,
		// the check runs over HTTP and passes instead.
		if s := got["20.e"]; s != Skipped && s != Pass {
			t.Fatalf("audit check %s", s)
		}
		for _, id := range []string{"20.a.server", "20.f.server", "20.setup"} {
			if got[id] != Skipped {
				t.Fatalf("%s = %s without --pg-dsn, want SKIPPED", id, got[id])
			}
		}
		if got["20.d"] != Skipped || got["20.f.client"] != Skipped {
			t.Fatalf("checks for writers that did not run must be skipped: %v", got)
		}
	})
}

type humd struct {
	base, dsn, keyFile, home string
}

func (h *humd) genrepo(ctx context.Context, args ...string) (int, string, string) {
	full := append(append([]string{}, args...), "--server", h.base, "--key-file", h.keyFile, "--repo", "demo")
	var out, errb bytes.Buffer
	env := map[string]string{"HUM_CONFIG": filepath.Join(h.home, "none.yaml")}
	code := run(ctx, full, func(k string) string { return env[k] }, &out, &errb)
	return code, out.String(), errb.String()
}

func readReport(t *testing.T, path string) Report {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var r Report
	if err := json.Unmarshal(b, &r); err != nil {
		t.Fatal(err)
	}
	return r
}

func remarshal(t *testing.T, in, out any) {
	t.Helper()
	b, err := json.Marshal(in)
	if err == nil {
		err = json.Unmarshal(b, out)
	}
	if err != nil {
		t.Fatal(err)
	}
}

// startHumd builds humd, bootstraps a fresh database, creates repo "demo"
// and serves it until the test ends. The key goes to a 0600 file and is
// never printed.
func startHumd(t *testing.T) *humd {
	t.Helper()
	dsn := freshDB(t)
	dir := t.TempDir()
	bin := filepath.Join(dir, "humd")
	if out, err := exec.Command("go", "build", "-buildvcs=false", "-o", bin, "github.com/airingursb/hum/cmd/humd").CombinedOutput(); err != nil {
		t.Fatalf("build humd: %v\n%s", err, out)
	}
	addr := freePort(t)
	env := append(os.Environ(), "HUM_PG_DSN="+dsn, "HUM_FS_DIR="+filepath.Join(dir, "objects"), "HUM_LISTEN="+addr,
		"HUM_PUBLIC_URL=http://"+addr, "HUM_LOG_LEVEL=warn", "HUM_KEY=", "HUM_KEY_FILE=")
	cmd := exec.Command(bin, "bootstrap", "--principal", "user:genrepo", "--author-name", "Genrepo", "--author-email", "genrepo@example.com")
	cmd.Env = env
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	lines := strings.Split(string(out), "\n")
	if len(lines) < 3 || !strings.HasPrefix(lines[2], "  ") {
		t.Fatal("no key in bootstrap output")
	}
	keyFile := filepath.Join(dir, "admin.key")
	if err := os.WriteFile(keyFile, []byte(strings.TrimSpace(lines[2])+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	env = append(env, "HUM_KEY_FILE="+keyFile)
	cmd = exec.Command(bin, "repo", "create", "demo")
	cmd.Env = env
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("repo create: %v\n%s", err, out)
	}
	logf, err := os.Create(filepath.Join(dir, "humd.log"))
	if err != nil {
		t.Fatal(err)
	}
	srv := exec.Command(bin, "serve")
	srv.Env, srv.Stdout, srv.Stderr = env, logf, logf
	if err := srv.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = srv.Process.Signal(os.Interrupt)
		done := make(chan struct{})
		go func() { _ = srv.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(30 * time.Second):
			_ = srv.Process.Kill()
		}
		logf.Close()
		if t.Failed() {
			if b, err := os.ReadFile(logf.Name()); err == nil {
				t.Logf("humd log:\n%s", b)
			}
		}
	})
	base := "http://" + addr
	deadline := time.Now().Add(20 * time.Second)
	for {
		resp, err := http.Get(base + "/readyz")
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == 200 {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("humd not ready")
		}
		time.Sleep(100 * time.Millisecond)
	}
	return &humd{base: base, dsn: dsn, keyFile: keyFile, home: dir}
}

// freshDB creates a throwaway database on HUM_TEST_PG_DSN and returns its
// DSN; tables never go into the admin database itself.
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
	name := "genrepo_test_" + hex.EncodeToString(b[:])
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
