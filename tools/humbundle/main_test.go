package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/airingursb/hum/internal/core"
	"github.com/airingursb/hum/internal/core/pgcore"
	"github.com/airingursb/hum/internal/gitbridge"
	"github.com/airingursb/hum/internal/merge"
	"github.com/airingursb/hum/internal/store"
	"github.com/airingursb/hum/internal/store/pgtest"
)

func envOf(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func TestParseUsage(t *testing.T) {
	base := map[string]string{"HUM_PG_DSN": "postgres://x", "HUM_FS_DIR": "/tmp/o", "HUM_KEY": "k",
		"HUM_GIT_COMMITTER_NAME": "hum bot", "HUM_GIT_COMMITTER_EMAIL": "bot@example.com"}
	fromEnv := gitbridge.Identity{Name: "hum bot", Email: "bot@example.com"}
	env := func(over map[string]string) func(string) string {
		m := map[string]string{}
		for k, v := range base {
			m[k] = v
		}
		for k, v := range over {
			m[k] = v
		}
		return envOf(m)
	}
	// The committer has no default; flags win over the environment.
	for _, tc := range []struct {
		name string
		args []string
		env  map[string]string
		want gitbridge.Identity
	}{
		{"from env", nil, nil, fromEnv},
		{"from flags", []string{"-committer-name", "x", "-committer-email", "x@example.com"},
			map[string]string{"HUM_GIT_COMMITTER_NAME": "", "HUM_GIT_COMMITTER_EMAIL": ""}, gitbridge.Identity{Name: "x", Email: "x@example.com"}},
		{"flag over env", []string{"-committer-name", "x"}, nil, gitbridge.Identity{Name: "x", Email: "bot@example.com"}},
	} {
		o, err := parse(append([]string{"-repo", "a"}, tc.args...), env(tc.env), &bytes.Buffer{})
		if err != nil || o.committer != tc.want {
			t.Errorf("committer %s: %+v, %v; want %+v", tc.name, o.committer, err, tc.want)
		}
	}
	for _, tc := range []struct {
		name string
		args []string
		env  map[string]string
		want string // substring of the error; "" means ok
	}{
		{"ok", []string{"-repo", "a, b"}, nil, ""},
		{"repos from env", nil, map[string]string{"HUM_BUNDLE_REPOS": "a"}, ""},
		{"no committer name", []string{"-repo", "a"}, map[string]string{"HUM_GIT_COMMITTER_NAME": ""}, "HUM_GIT_COMMITTER_NAME"},
		{"no committer email", []string{"-repo", "a"}, map[string]string{"HUM_GIT_COMMITTER_EMAIL": ""}, "HUM_GIT_COMMITTER_EMAIL"},
		{"no committer", []string{"-repo", "a"}, map[string]string{"HUM_GIT_COMMITTER_NAME": "", "HUM_GIT_COMMITTER_EMAIL": ""}, "-committer-name"},
		{"blank committer flag", []string{"-repo", "a", "-committer-name", " "}, nil, "HUM_GIT_COMMITTER_NAME"},
		{"no repo", nil, nil, "-repo"},
		{"repo and all", []string{"-repo", "a", "-all"}, nil, "not both"},
		{"remote needs one repo", []string{"-repo", "a,b", "-remote", "/r"}, nil, "exactly one"},
		{"key needs one repo", []string{"-all", "-key", "k"}, nil, "exactly one"},
		{"no dsn", []string{"-repo", "a"}, map[string]string{"HUM_PG_DSN": ""}, "HUM_PG_DSN"},
		{"no storage", []string{"-repo", "a"}, map[string]string{"HUM_FS_DIR": ""}, "object storage"},
		{"both storages", []string{"-repo", "a"}, map[string]string{"HUM_S3_ENDPOINT": "http://s3", "HUM_S3_BUCKET": "b", "HUM_S3_ACCESS_KEY": "a", "HUM_S3_SECRET_KEY": "s"}, "not both"},
		{"s3 incomplete", []string{"-repo", "a"}, map[string]string{"HUM_FS_DIR": "", "HUM_S3_ENDPOINT": "http://s3"}, "HUM_S3_BUCKET"},
		{"no key", []string{"-repo", "a"}, map[string]string{"HUM_KEY": ""}, "HUM_KEY"},
		{"git user without host", []string{"-repo", "a"}, map[string]string{"HUM_GIT_USERNAME": "u", "HUM_GIT_PASSWORD": "p"}, "HUM_GIT_HOST"},
		{"stray argument", []string{"-repo", "a", "extra"}, nil, "unexpected"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o, err := parse(tc.args, env(tc.env), &bytes.Buffer{})
			if tc.want == "" {
				if err != nil {
					t.Fatal(err)
				}
				if len(o.repos) == 0 || o.committer != fromEnv {
					t.Fatalf("options %+v", o)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err %v, want %q", err, tc.want)
			}
		})
	}
	var out, errb bytes.Buffer
	if code := run(context.Background(), []string{"-h"}, envOf(base), &out, &errb); code != 0 {
		t.Fatalf("-h exit %d", code)
	}
	errb.Reset()
	if code := run(context.Background(), []string{"-repo", "a"}, env(map[string]string{"HUM_GIT_COMMITTER_EMAIL": ""}), &out, &errb); code != 2 ||
		!strings.Contains(errb.String(), "HUM_GIT_COMMITTER_EMAIL is required") {
		t.Fatalf("no committer email: exit %d, stderr %s", code, errb.String())
	}
	if code := run(context.Background(), nil, envOf(base), &out, &errb); code != 2 {
		t.Fatalf("no repo: exit %d", code)
	}
}

func TestCredentials(t *testing.T) {
	g := gitEnv{host: "git.example.com", username: "u", password: "p", sshCommand: "ssh -i k"}
	f := g.credentials()
	for remote, want := range map[string]gitbridge.Credentials{
		"https://git.example.com/a.git":      {Username: "u", Password: "p"},
		"https://other.example.com/a.git":    {},
		"https://git.example.com:8443/a.git": {},
		"git@git.example.com:a/b.git":        {SSHCommand: "ssh -i k"},
		"ssh://git@git.example.com/a.git":    {SSHCommand: "ssh -i k"},
		"/srv/git/a.git":                     {},
	} {
		c, ok, err := f(remote)
		if err != nil || c != want || ok != (want != gitbridge.Credentials{}) {
			t.Errorf("%s: %+v %v %v, want %+v", remote, c, ok, err, want)
		}
	}
	if (gitEnv{}).credentials() != nil {
		t.Error("credentials without any configured")
	}
}

// End to end on PostgreSQL: a repo made in hum, one file over the inline
// limit (read back through the loopback signed URL), bundled by run() into a
// local object directory, then cloned with git.
func TestRunBundlesRepo(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git binary not installed")
	}
	db := pgtest.New(t)
	ctx := context.Background()
	objDir := t.TempDir()
	objects, err := store.NewFSStore(objDir)
	if err != nil {
		t.Fatal(err)
	}
	svc, err := pgcore.New(pgcore.Config{Pool: db.Pool, Objects: objects, Merger: merge.Merger{}})
	if err != nil {
		t.Fatal(err)
	}
	issued, err := svc.Bootstrap(ctx, core.BootstrapRequest{Principal: "user:root", AuthorName: "Root", AuthorEmail: "root@example.com", Name: "root"})
	if err != nil {
		t.Fatal(err)
	}
	admin, err := svc.Authenticate(ctx, issued.Secret)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.CreateRepo(ctx, admin, core.CreateRepoRequest{Name: "cli"}); err != nil {
		t.Fatal(err)
	}
	big := bytes.Repeat([]byte("0123456789abcdef"), (core.InlineContentLimit/16)+1)
	bigSum := core.Hash(sha256.Sum256(big))
	d, err := svc.OpenDraft(ctx, admin, core.OpenDraftRequest{Title: "feat: add files", Paths: []string{"/cli/"}})
	if err != nil {
		t.Fatal(err)
	}
	// new_blob names content uploaded to this draft (design 7.3, D41).
	if _, err := svc.Upload(ctx, admin, d.Draft.ID, bigSum, int64(len(big)), bytes.NewReader(big)); err != nil {
		t.Fatal(err)
	}
	w, err := svc.WriteChanges(ctx, admin, core.WriteChangesRequest{DraftID: d.Draft.ID, Changes: []core.Change{
		{Path: "/cli/a.txt", Op: core.OpAdd, Content: []byte("a\n")},
		{Path: "/cli/big.bin", Op: core.OpAdd, NewBlob: &bigSum},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Merge(ctx, admin, core.MergeRequest{DraftID: d.Draft.ID, Rev: w.Rev}); err != nil {
		t.Fatal(err)
	}

	sep := "?"
	if strings.Contains(db.DSN, "?") {
		sep = "&"
	}
	env := map[string]string{
		"HUM_PG_DSN":      db.DSN + sep + "search_path=" + db.Schema,
		"HUM_FS_DIR":      objDir,
		"HUM_KEY":         issued.Secret,
		"HUM_GIT_WORKDIR": t.TempDir(),

		"HUM_GIT_COMMITTER_NAME":  "hum bot",
		"HUM_GIT_COMMITTER_EMAIL": "bot@example.com",
	}
	var out, errb bytes.Buffer
	if code := run(ctx, []string{"-repo", "cli"}, envOf(env), &out, &errb); code != 0 {
		t.Fatalf("exit %d\nstdout %s\nstderr %s", code, out.String(), errb.String())
	}
	var l line
	if err := json.Unmarshal(out.Bytes(), &l); err != nil {
		t.Fatalf("%v: %s", err, out.String())
	}
	// The UTC date of the default key, allowing for midnight between run and here.
	keyOn := func(t time.Time) string { return "backup/bundles/cli/" + t.UTC().Format("2006-01-02") + ".bundle" }
	if l.Error != "" || l.Commits != 1 || l.Head == "" || (l.Key != keyOn(time.Now()) && l.Key != keyOn(time.Now().Add(-time.Minute))) {
		t.Fatalf("result %+v", l)
	}
	if l.Committer != "hum bot <bot@example.com>" || !strings.Contains(errb.String(), "committer hum bot <bot@example.com>") {
		t.Fatalf("committer in output %q, stderr %s", l.Committer, errb.String())
	}
	rc, err := objects.Get(ctx, l.Key)
	if err != nil {
		t.Fatalf("get %s: %v", l.Key, err)
	}
	data := new(bytes.Buffer)
	if _, err := data.ReadFrom(rc); err != nil {
		t.Fatal(err)
	}
	rc.Close()
	if int64(data.Len()) != l.Size {
		t.Fatalf("bundle object %d bytes, result says %d", data.Len(), l.Size)
	}
	file := filepath.Join(t.TempDir(), "b.bundle")
	if err := os.WriteFile(file, data.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	clone := filepath.Join(t.TempDir(), "clone")
	git := func(dir string, args ...string) string {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + t.TempDir(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + os.DevNull}
		b, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, b)
		}
		return strings.TrimSpace(string(b))
	}
	git(filepath.Dir(clone), "clone", "-q", file, clone)
	if h := git(clone, "rev-parse", "HEAD"); h != l.Head {
		t.Fatalf("clone HEAD %s, result %s", h, l.Head)
	}
	if got, err := os.ReadFile(filepath.Join(clone, "big.bin")); err != nil || !bytes.Equal(got, big) {
		t.Fatalf("big.bin in the clone: %d bytes, %v", len(got), err)
	}
	if c := git(clone, "log", "-1", "--format=%cn <%ce>"); c != l.Committer {
		t.Fatalf("head committer %q, output says %q", c, l.Committer)
	}
	git(clone, "fsck", "--no-dangling")

	// A repo that does not exist is a failed line and exit 1, not a crash.
	out.Reset()
	if code := run(ctx, []string{"-repo", "nope"}, envOf(env), &out, &errb); code != 1 || !strings.Contains(out.String(), `"error"`) {
		t.Fatalf("missing repo: exit %d, %s", code, out.String())
	}
}
