package gitbridge

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/airingursb/hum/internal/core"
)

func needGit(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git binary not installed")
	}
}

// gitEnv is a fixed, host-independent environment for test repos.
func gitEnv(date string) []string {
	if date == "" {
		date = "1700000000 +0000"
	}
	return []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + os.TempDir(),
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=" + os.DevNull,
		"GIT_AUTHOR_NAME=Ada Example",
		"GIT_AUTHOR_EMAIL=ada@example.com",
		"GIT_COMMITTER_NAME=Ada Example",
		"GIT_COMMITTER_EMAIL=ada@example.com",
		"GIT_AUTHOR_DATE=" + date,
		"GIT_COMMITTER_DATE=" + date,
		"LC_ALL=C",
	}
}

// gitIn runs git in dir and returns trimmed stdout.
func gitIn(t *testing.T, dir string, stdin []byte, date string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = gitEnv(date)
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, errb.String())
	}
	return strings.TrimSpace(out.String())
}

// runGitEnv runs git with an explicit environment (later entries win).
func runGitEnv(t *testing.T, dir string, env []string, stdin []byte, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = env
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, errb.String())
	}
	return strings.TrimSpace(out.String())
}

type testRepo struct {
	t    *testing.T
	dir  string
	tick int64
}

func newTestRepo(t *testing.T) *testRepo {
	t.Helper()
	needGit(t)
	dir := t.TempDir()
	gitIn(t, dir, nil, "", "init", "-q", "-b", "main")
	return &testRepo{t: t, dir: dir, tick: 1700000000}
}

func (r *testRepo) date() string {
	r.tick += 60
	return strconv.FormatInt(r.tick, 10) + " +0800"
}

func (r *testRepo) git(args ...string) string { return gitIn(r.t, r.dir, nil, "", args...) }

func (r *testRepo) write(path, content string) {
	p := filepath.Join(r.dir, path)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		r.t.Fatal(err)
	}
	os.Remove(p)
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		r.t.Fatal(err)
	}
}

func (r *testRepo) commit(msg string) string {
	d := r.date()
	gitIn(r.t, r.dir, nil, d, "add", "-A")
	gitIn(r.t, r.dir, nil, d, "commit", "-q", "--allow-empty", "-m", msg)
	return gitIn(r.t, r.dir, nil, d, "rev-parse", "HEAD")
}

func mustSHA(t *testing.T, s string) core.SHA1 {
	t.Helper()
	id, err := ParseSHA(s)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func ptr(s string) *string { return &s }
