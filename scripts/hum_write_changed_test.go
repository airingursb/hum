// Tests for hum-write-changed.sh: a real hum binary against the in-memory
// fake server, on a temporary git clone with an upstream.
package scripts_test

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/client/clienttest"
)

var mainFiles = map[string]string{
	"/hum/.gitignore":    "*.log\n",
	"/hum/mod.txt":       "old\n",
	"/hum/del.txt":       "bye\n",
	"/hum/old name.txt":  "renamed\n",
	"/hum/run.sh":        "echo run\n",
	"/hum/keep.txt":      "same\n",
	"/hum/dir/x.go":      "package dir\n",
	"/hum/-dash.txt":     "dash\n",
	"/hum/dir/unmod.txt": "u\n",
}

type fixture struct {
	t     *testing.T
	srv   *clienttest.Server
	hum   string
	clone string
	env   []string
}

func need(t *testing.T, bins ...string) {
	t.Helper()
	for _, b := range bins {
		if _, err := exec.LookPath(b); err != nil {
			t.Skipf("%s not on PATH", b)
		}
	}
}

// humBin is cmd/hum, built once by TestMain; "" when go is missing.
var humBin string

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "hum-bin-")
	if err != nil {
		panic(err)
	}
	if _, err := exec.LookPath("go"); err == nil {
		bin := filepath.Join(dir, "hum")
		out, err := exec.Command("go", "build", "-o", bin, "github.com/airingursb/hum/cmd/hum").CombinedOutput()
		if err != nil {
			os.Stderr.Write(out)
			panic(err)
		}
		humBin = bin
	}
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	need(t, "bash", "git")
	if humBin == "" {
		t.Skip("go not on PATH to build cmd/hum")
	}
	f := &fixture{t: t, srv: clienttest.New(mainFiles), hum: humBin}
	t.Cleanup(f.srv.Close)
	root := t.TempDir()
	home := filepath.Join(root, "home")
	if err := os.Mkdir(home, 0o755); err != nil {
		t.Fatal(err)
	}
	f.env = []string{
		"PATH=" + os.Getenv("PATH"), "HOME=" + home,
		"HUM_SERVER=" + f.srv.URL, "HUM_KEY=" + clienttest.Key, "HUM_BIN=" + f.hum, "HUM_PREFIX=/hum/",
		"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + filepath.Join(home, "gitconfig"),
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com",
	}

	seed := filepath.Join(root, "seed")
	f.git(root, "init", "-q", "-b", "main", seed)
	for p, c := range mainFiles {
		f.writeFile(filepath.Join(seed, strings.TrimPrefix(p, "/hum/")), c, 0o644)
	}
	if err := os.Chmod(filepath.Join(seed, "run.sh"), 0o755); err != nil {
		t.Fatal(err)
	}
	f.git(seed, "add", "-A")
	f.git(seed, "commit", "-q", "-m", "seed")
	f.git(root, "clone", "-q", "--bare", seed, filepath.Join(root, "up.git"))
	f.clone = filepath.Join(root, "clone")
	f.git(root, "clone", "-q", filepath.Join(root, "up.git"), f.clone)
	f.srv.MapGit(f.head(), f.srv.Seq())
	return f
}

func (f *fixture) git(dir string, args ...string) string {
	f.t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir, cmd.Env = dir, f.env
	out, err := cmd.CombinedOutput()
	if err != nil {
		f.t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func (f *fixture) head() string { return f.git(f.clone, "rev-parse", "HEAD") }

func (f *fixture) writeFile(path, content string, mode os.FileMode) {
	f.t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		f.t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		f.t.Fatal(err)
	}
}

// humJSON runs the hum binary and decodes its JSON output.
func (f *fixture) humJSON(args ...string) map[string]any {
	f.t.Helper()
	cmd := exec.Command(f.hum, args...)
	cmd.Env = f.env
	out, err := cmd.Output()
	if err != nil {
		f.t.Fatalf("hum %v: %v\n%s", args, err, out)
	}
	var m map[string]any
	if err := json.Unmarshal(out, &m); err != nil {
		f.t.Fatalf("hum %v: %v\n%s", args, err, out)
	}
	return m
}

func (f *fixture) newDraft() string {
	f.t.Helper()
	return f.humJSON("draft", "new", "test", "--paths", "/hum/")["draft_id"].(string)
}

// script runs hum-write-changed.sh from a subdirectory of the clone.
func (f *fixture) script(extraEnv []string, args ...string) (int, string, string) {
	f.t.Helper()
	abs, err := filepath.Abs("hum-write-changed.sh")
	if err != nil {
		f.t.Fatal(err)
	}
	cmd := exec.Command("bash", append([]string{abs}, args...)...)
	cmd.Dir = filepath.Join(f.clone, "dir")
	cmd.Env = append(append([]string{}, f.env...), extraEnv...)
	var stdout, stderr strings.Builder
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err = cmd.Run()
	var ee *exec.ExitError
	switch {
	case err == nil:
		return 0, stdout.String(), stderr.String()
	case errors.As(err, &ee):
		return ee.ExitCode(), stdout.String(), stderr.String()
	}
	f.t.Fatal(err)
	return 0, "", ""
}

// change is one entry of a POST /drafts/{id}/changes body.
type change struct {
	Path string `json:"path"`
	Op   string `json:"op"`
	Mode string `json:"mode"`
}

func (f *fixture) changes() []change {
	var out []change
	for _, r := range f.srv.Requests() {
		if r.Method != "POST" || !strings.HasSuffix(r.Path, "/changes") {
			continue
		}
		var body struct {
			Changes []change `json:"changes"`
		}
		if err := json.Unmarshal([]byte(r.Body), &body); err != nil {
			f.t.Fatalf("changes body %q: %v", r.Body, err)
		}
		out = append(out, body.Changes...)
	}
	return out
}

// edit makes every kind of change in the clone.
func (f *fixture) edit() {
	c := f.clone
	f.writeFile(filepath.Join(c, "mod.txt"), "new\n", 0o644)
	if err := os.Remove(filepath.Join(c, "del.txt")); err != nil {
		f.t.Fatal(err)
	}
	f.git(c, "mv", "old name.txt", "new name.txt")
	f.writeFile(filepath.Join(c, "dir", "new file ü.txt"), "added\n", 0o644)
	f.writeFile(filepath.Join(c, "tool.sh"), "echo tool\n", 0o755)
	if err := os.Chmod(filepath.Join(c, "run.sh"), 0o644); err != nil {
		f.t.Fatal(err)
	}
	f.writeFile(filepath.Join(c, "-dash.txt"), "dash2\n", 0o644)
	f.writeFile(filepath.Join(c, "build.log"), "ignored\n", 0o644)
	f.git(c, "add", "mod.txt") // staged and unstaged count alike
}

func TestWriteChanged(t *testing.T) {
	need(t, "jq")
	f := newFixture(t)
	id := f.newDraft()
	f.edit()

	code, stdout, stderr := f.script([]string{"HUM_DRAFT=" + id})
	if code != 0 {
		t.Fatalf("exit %d\nstdout: %s\nstderr: %s", code, stdout, stderr)
	}
	if !strings.Contains(stdout, "wrote 6 and removed 2 under /hum/") || !strings.Contains(stdout, "draft base main@") {
		t.Errorf("summary: %s", stdout)
	}

	modes := map[string]string{}
	ops := map[string]string{}
	for _, c := range f.changes() {
		ops[c.Path], modes[c.Path] = c.Op, c.Mode
	}
	want := map[string][2]string{
		"/hum/mod.txt":            {"modify", "file"},
		"/hum/del.txt":            {"delete", ""},
		"/hum/old name.txt":       {"delete", ""},
		"/hum/new name.txt":       {"add", "file"},
		"/hum/dir/new file ü.txt": {"add", "file"},
		"/hum/tool.sh":            {"add", "exec"},
		"/hum/run.sh":             {"modify", "file"},
		"/hum/-dash.txt":          {"modify", "file"},
	}
	if len(ops) != len(want) {
		t.Errorf("changed paths %v, want %d", ops, len(want))
	}
	for p, w := range want {
		if ops[p] != w[0] || modes[p] != w[1] {
			t.Errorf("%s: op %q mode %q, want %q %q", p, ops[p], modes[p], w[0], w[1])
		}
	}

	f.humJSON("submit", id)
	for p, c := range map[string]string{"/hum/mod.txt": "new\n", "/hum/new name.txt": "renamed\n",
		"/hum/dir/new file ü.txt": "added\n", "/hum/tool.sh": "echo tool\n", "/hum/keep.txt": "same\n",
		"/hum/-dash.txt": "dash2\n"} {
		if got, ok := f.srv.MainFile(p); !ok || got != c {
			t.Errorf("main %s = %q (%v), want %q", p, got, ok, c)
		}
	}
	for _, p := range []string{"/hum/del.txt", "/hum/old name.txt", "/hum/build.log"} {
		if _, ok := f.srv.MainFile(p); ok {
			t.Errorf("main still has %s", p)
		}
	}
}

func TestWriteChangedDryRun(t *testing.T) {
	f := newFixture(t)
	f.edit()
	code, stdout, stderr := f.script(nil, "--dry-run")
	if code != 0 {
		t.Fatalf("exit %d\nstdout: %s\nstderr: %s", code, stdout, stderr)
	}
	for _, s := range []string{"rm -- /hum/del.txt", `--mode exec -- /hum/tool.sh`, `/hum/new\ name.txt`,
		"dry run: would write 6 and remove 2"} {
		if !strings.Contains(stdout, s) {
			t.Errorf("dry run output lacks %q:\n%s", s, stdout)
		}
	}
	if c := f.changes(); len(c) != 0 {
		t.Errorf("dry run wrote %v", c)
	}
}

func TestWriteChangedNothing(t *testing.T) {
	f := newFixture(t)
	id := f.newDraft()
	code, stdout, stderr := f.script([]string{"HUM_DRAFT=" + id})
	if code != 0 || !strings.Contains(stdout, "nothing changed") {
		t.Fatalf("exit %d\nstdout: %s\nstderr: %s", code, stdout, stderr)
	}
}

func TestWriteChangedRefuses(t *testing.T) {
	cases := []struct {
		name   string
		jq     bool
		setup  func(f *fixture) []string // returns extra env
		code   int
		stderr string
	}{
		{"local commit", false, func(f *fixture) []string {
			f.writeFile(filepath.Join(f.clone, "mod.txt"), "committed\n", 0o644)
			f.git(f.clone, "commit", "-q", "-am", "local")
			return nil
		}, 4, "commit(s) that origin/main does not have"},
		{"base commit differs", false, func(f *fixture) []string {
			first := f.head()
			f.writeFile(filepath.Join(f.clone, "mod.txt"), "upstream\n", 0o644)
			f.git(f.clone, "commit", "-q", "-am", "upstream moved")
			f.git(f.clone, "push", "-q", "origin", "main")
			return []string{"HUM_BASE_COMMIT=" + first[:10]}
		}, 4, "the draft was opened at"},
		{"no upstream", false, func(f *fixture) []string {
			f.git(f.clone, "branch", "-q", "--unset-upstream")
			return nil
		}, 4, "no upstream and no HUM_BASE_COMMIT"},
		{"draft base differs", true, func(f *fixture) []string {
			f.srv.MapGit(f.head(), 99)
			return nil
		}, 4, "open the draft with --base main@99"},
		{"symlink", false, func(f *fixture) []string {
			if err := os.Symlink("mod.txt", filepath.Join(f.clone, "link")); err != nil {
				f.t.Fatal(err)
			}
			return nil
		}, 2, "is a symlink"},
		{"too large", false, func(f *fixture) []string {
			f.writeFile(filepath.Join(f.clone, "big.bin"), strings.Repeat("x", 1<<20+1), 0o644)
			return nil
		}, 2, "sends at most 1048576 inline"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.jq {
				need(t, "jq")
			}
			f := newFixture(t)
			id := f.newDraft()
			f.edit()
			env := append(tc.setup(f), "HUM_DRAFT="+id)
			code, stdout, stderr := f.script(env)
			if code != tc.code || !strings.Contains(stderr, tc.stderr) {
				t.Fatalf("exit %d, want %d with %q\nstdout: %s\nstderr: %s", code, tc.code, tc.stderr, stdout, stderr)
			}
			if c := f.changes(); len(c) != 0 {
				t.Errorf("refused run still wrote %v", c)
			}
		})
	}
}

func TestWriteChangedStopsOnError(t *testing.T) {
	f := newFixture(t)
	id := f.newDraft()
	f.edit()
	f.srv.Fail("POST /drafts/"+id+"/changes", clienttest.Failure{Status: 403, Code: apierr.OpForbidden})
	code, stdout, stderr := f.script([]string{"HUM_DRAFT=" + id, "HUM_BASE_COMMIT=" + f.head()}, "--no-draft-check")
	if code != apierr.ExitAuth || !strings.Contains(stderr, "OP_FORBIDDEN") || !strings.Contains(stderr, "0 of 8 change(s) written") {
		t.Fatalf("exit %d\nstdout: %s\nstderr: %s", code, stdout, stderr)
	}
}

func TestWriteChangedRefusesOutsideScope(t *testing.T) {
	need(t, "jq")
	f := newFixture(t)
	id := f.humJSON("draft", "new", "test", "--paths", "/hum/dir/,/hum/mod.txt")["draft_id"].(string)
	f.edit()
	code, stdout, stderr := f.script([]string{"HUM_DRAFT=" + id})
	if code != 2 || !strings.Contains(stderr, "outside draft "+id+"'s paths") ||
		!strings.Contains(stderr, "hum draft scope "+id+" --add /hum/") || !strings.Contains(stderr, "nothing written") {
		t.Fatalf("exit %d\nstdout: %s\nstderr: %s", code, stdout, stderr)
	}
	if c := f.changes(); len(c) != 0 {
		t.Errorf("refused run still wrote %v", c)
	}

	// Inside the scope (a directory prefix and an exact file): written.
	f.git(f.clone, "reset", "-q", "--hard")
	f.git(f.clone, "clean", "-qfd")
	f.writeFile(filepath.Join(f.clone, "mod.txt"), "new\n", 0o644)
	f.writeFile(filepath.Join(f.clone, "dir", "x.go"), "package dir // changed\n", 0o644)
	code, stdout, stderr = f.script([]string{"HUM_DRAFT=" + id})
	if code != 0 || !strings.Contains(stdout, "wrote 2 and removed 0") {
		t.Fatalf("in scope: exit %d\nstdout: %s\nstderr: %s", code, stdout, stderr)
	}
}

// The scope check runs on its own: in --dry-run and with --no-draft-check
// too, and a dry run that finds a path outside the scope writes nothing.
func TestWriteChangedScopeCheckAlwaysRuns(t *testing.T) {
	need(t, "jq")
	for _, args := range [][]string{{"--dry-run"}, {"--no-draft-check"}} {
		t.Run(args[0], func(t *testing.T) {
			f := newFixture(t)
			id := f.humJSON("draft", "new", "test", "--paths", "/hum/dir/,/hum/mod.txt")["draft_id"].(string)
			f.edit()
			code, stdout, stderr := f.script([]string{"HUM_DRAFT=" + id}, args...)
			if code != 2 || !strings.Contains(stderr, "outside draft "+id+"'s paths") || !strings.Contains(stderr, "nothing written") {
				t.Fatalf("exit %d\nstdout: %s\nstderr: %s", code, stdout, stderr)
			}
			if c := f.changes(); len(c) != 0 {
				t.Errorf("refused run still wrote %v", c)
			}
			if strings.Contains(stdout, "hum") && args[0] == "--dry-run" {
				t.Errorf("dry run printed commands although it refused: %s", stdout)
			}
		})
	}
}

// pathWithout returns a PATH on which the programs named are not found:
// PATH directories that hold none of them stay as they are, and each one
// that holds one is replaced by a directory of symlinks to its other
// programs.
func pathWithout(t *testing.T, names ...string) string {
	t.Helper()
	var dirs []string
	for _, d := range filepath.SplitList(os.Getenv("PATH")) {
		has := false
		for _, n := range names {
			if _, err := os.Stat(filepath.Join(d, n)); err == nil {
				has = true
			}
		}
		if !has {
			dirs = append(dirs, d)
			continue
		}
		ents, err := os.ReadDir(d)
		if err != nil {
			continue
		}
		shadow := t.TempDir()
		for _, e := range ents {
			if !slices.Contains(names, e.Name()) {
				_ = os.Symlink(filepath.Join(d, e.Name()), filepath.Join(shadow, e.Name()))
			}
		}
		dirs = append(dirs, shadow)
	}
	return strings.Join(dirs, string(os.PathListSeparator))
}

// Without jq both draft checks are skipped, and the warning says so.
func TestWriteChangedNoJQ(t *testing.T) {
	f := newFixture(t)
	id := f.humJSON("draft", "new", "test", "--paths", "/hum/dir/,/hum/mod.txt")["draft_id"].(string)
	f.edit()
	noJQ := "PATH=" + pathWithout(t, "jq")

	code, stdout, stderr := f.script([]string{"HUM_DRAFT=" + id, noJQ}, "--dry-run")
	if code != 0 || !strings.Contains(stderr, "jq not found; skipped checking changed paths against the draft's paths") {
		t.Fatalf("dry run: exit %d\nstdout: %s\nstderr: %s", code, stdout, stderr)
	}

	code, stdout, stderr = f.script([]string{"HUM_DRAFT=" + id, noJQ})
	if !strings.Contains(stderr, "jq not found; skipped both draft checks") ||
		!strings.Contains(stderr, "comparing the draft base") || !strings.Contains(stderr, "checking changed paths") {
		t.Fatalf("exit %d\nstdout: %s\nstderr: %s", code, stdout, stderr)
	}
	// With the scope check skipped, hum itself refuses the first path
	// outside the draft's paths.
	if code == 0 {
		t.Fatalf("writing outside the scope succeeded:\n%s", stdout)
	}
}
