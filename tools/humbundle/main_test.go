package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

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

func TestLikePrefix(t *testing.T) {
	for in, want := range map[string]string{
		"/cli/":    "/cli/%",
		"/a_b/":    `/a\_b/%`,
		"/100%/":   `/100\%/%`,
		`/back\x/`: `/back\\x/%`,
	} {
		if got := likePrefix(in); got != want {
			t.Errorf("likePrefix(%q) = %q, want %q", in, got, want)
		}
	}
}

// raiseToLevel2 stores the current content of path at level 2 as well: a
// second blobs row (sha256, 2) and the object copied to its level 2 key,
// which the router puts in level 2's backend.
func raiseToLevel2(t *testing.T, ctx context.Context, pool *pgxpool.Pool, objects *store.LevelRouter, path string) {
	t.Helper()
	raiseTo(t, ctx, pool, objects, path, 2)
}

// raiseTo stores the current level 1 content of path at level as well.
func raiseTo(t *testing.T, ctx context.Context, pool *pgxpool.Pool, objects *store.LevelRouter, path string, level core.Level) {
	t.Helper()
	var sum []byte
	var compression int16
	err := pool.QueryRow(ctx, `SELECT b.sha256, b.compression FROM paths p
		JOIN path_versions pv ON pv.path_id = p.path_id AND pv.to_seq IS NULL
		JOIN blobs b ON b.sha256 = pv.blob AND b.level = 1
		WHERE p.path = $1 AND NOT p.is_dir`, path).Scan(&sum, &compression)
	if err != nil {
		t.Fatalf("blob of %s: %v", path, err)
	}
	var h core.Hash
	copy(h[:], sum)
	if err := objects.Copy(ctx, store.BlobKey(1, h, compression == 1), store.BlobKey(int16(level), h, compression == 1)); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO blobs (sha256, level, size, stored_size, compression, git_sha1, is_text, line_count, scan_state, created_at)
		SELECT sha256, $2, size, stored_size, compression, git_sha1, is_text, line_count, scan_state, created_at
		FROM blobs WHERE sha256 = $1 AND level = 1`, sum, int16(level)); err != nil {
		t.Fatal(err)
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
	e := newRunEnv(t)
	ctx := context.Background()
	db, svc, admin, objects, objDir, l2Dir, env := e.db, e.svc, e.admin, e.objects, e.objDir, e.l2Dir, e.env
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
	var out, errb bytes.Buffer
	if code := run(ctx, []string{"-repo", "cli"}, envOf(env), &out, &errb); code != 0 {
		t.Fatalf("exit %d\nstdout %s\nstderr %s", code, out.String(), errb.String())
	}
	var l line
	if err := json.Unmarshal(out.Bytes(), &l); err != nil {
		t.Fatalf("%v: %s", err, out.String())
	}
	// The UTC date of the default key, allowing for midnight between run and here.
	// Only level 1 content: the bundle is a level 1 object, in the main
	// directory, and the level 2 directory stays empty.
	keyOn := func(level, repo string, t time.Time) string {
		return "backup/bundles/l" + level + "/" + repo + "/" + t.UTC().Format("2006-01-02") + ".bundle"
	}
	isKey := func(k, level, repo string) bool {
		return k == keyOn(level, repo, time.Now()) || k == keyOn(level, repo, time.Now().Add(-time.Minute))
	}
	if l.Error != "" || l.Commits != 1 || l.Head == "" || l.Level != 1 || !isKey(l.Key, "1", "cli") {
		t.Fatalf("result %+v", l)
	}
	if _, err := os.Stat(filepath.Join(objDir, filepath.FromSlash(l.Key))); err != nil {
		t.Fatalf("level 1 bundle not in the main directory: %v", err)
	}
	if ents, err := os.ReadDir(l2Dir); err != nil || len(ents) != 0 {
		t.Fatalf("level 2 directory after a level 1 bundle: %v, %v", ents, err)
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

	// a.txt's content now also sits at level 2 (as after its directory was
	// raised to restricted and the backfill copied it): the repo's highest
	// level is 2, so its bundle goes to level 2's directory and not to the
	// main one. Repo "other" (prefix /other/, only level 1 content) stays at
	// level 1.
	if _, err := svc.CreateRepo(ctx, admin, core.CreateRepoRequest{Name: "other"}); err != nil {
		t.Fatal(err)
	}
	d2, err := svc.OpenDraft(ctx, admin, core.OpenDraftRequest{Title: "feat: other", Paths: []string{"/other/"}})
	if err != nil {
		t.Fatal(err)
	}
	w2, err := svc.WriteChanges(ctx, admin, core.WriteChangesRequest{DraftID: d2.Draft.ID, Changes: []core.Change{
		{Path: "/other/o.txt", Op: core.OpAdd, Content: []byte("o\n")},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Merge(ctx, admin, core.MergeRequest{DraftID: d2.Draft.ID, Rev: w2.Rev}); err != nil {
		t.Fatal(err)
	}
	raiseToLevel2(t, ctx, db.Pool, objects, "/cli/a.txt")

	out.Reset()
	if code := run(ctx, []string{"-repo", "cli,other"}, envOf(env), &out, &errb); code != 0 {
		t.Fatalf("exit %d\nstdout %s\nstderr %s", code, out.String(), errb.String())
	}
	dec := json.NewDecoder(&out)
	var l2, lo line
	if err := dec.Decode(&l2); err != nil {
		t.Fatal(err)
	}
	if err := dec.Decode(&lo); err != nil {
		t.Fatal(err)
	}
	if l2.Error != "" || l2.Level != 2 || !isKey(l2.Key, "2", "cli") || l2.Head != l.Head {
		t.Fatalf("level 2 result %+v (level 1 head %s)", l2, l.Head)
	}
	if lo.Error != "" || lo.Level != 1 || !isKey(lo.Key, "1", "other") {
		t.Fatalf("other repo result %+v", lo)
	}
	if _, err := os.Stat(filepath.Join(l2Dir, filepath.FromSlash(l2.Key))); err != nil {
		t.Fatalf("level 2 bundle not in the level 2 directory: %v", err)
	}
	if _, err := os.Stat(filepath.Join(objDir, filepath.FromSlash(l2.Key))); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("level 2 bundle in the main directory: %v", err)
	}
	if _, err := os.Stat(filepath.Join(objDir, "backup", "bundles", "l2")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("main directory has backup/bundles/l2: %v", err)
	}
	// Read back the way a restore drill does.
	day, _ := time.Parse("2006-01-02", strings.TrimSuffix(filepath.Base(l2.Key), ".bundle"))
	rc2, key, err := gitbridge.OpenRepoBundle(ctx, objects, 2, "cli", day)
	if err != nil || key != l2.Key {
		t.Fatalf("OpenRepoBundle: %s, %v", key, err)
	}
	n, err := io.Copy(io.Discard, rc2)
	rc2.Close()
	if err != nil || n != l2.Size {
		t.Fatalf("read back %d bytes (%v), result says %d", n, err, l2.Size)
	}

	// A repo that does not exist is a failed line and exit 1, not a crash.
	out.Reset()
	if code := run(ctx, []string{"-repo", "nope"}, envOf(env), &out, &errb); code != 1 || !strings.Contains(out.String(), `"error"`) {
		t.Fatalf("missing repo: exit %d, %s", code, out.String())
	}
}

// runEnv is a PostgreSQL schema with a bootstrapped admin and object storage
// as HUM_LEVELS_FILE gives it: levels 0 and 1 in the main directory, levels
// 2 and 3 each in their own; env is run()'s environment for it.
type runEnv struct {
	db                   *pgtest.DB
	svc                  *pgcore.Service
	admin                core.Caller
	objects              *store.LevelRouter
	objDir, l2Dir, l3Dir string
	env                  map[string]string
}

func newRunEnv(t *testing.T) *runEnv {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git binary not installed")
	}
	e := &runEnv{db: pgtest.New(t), objDir: t.TempDir(), l2Dir: t.TempDir(), l3Dir: t.TempDir()}
	ctx := context.Background()
	levelsFile := filepath.Join(t.TempDir(), "levels.yaml")
	if err := os.WriteFile(levelsFile, []byte("default: internal\nkey_default: internal\nlevels:\n"+
		"  - {id: 0, name: public}\n  - {id: 1, name: internal}\n"+
		"  - {id: 2, name: restricted, storage: {dir: "+e.l2Dir+"}}\n"+
		"  - {id: 3, name: secret, storage: {dir: "+e.l3Dir+"}}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	lv, err := store.LoadLevels(levelsFile)
	if err != nil {
		t.Fatal(err)
	}
	if e.objects, err = store.OpenLevelRouter(lv, store.MainBackend{FSDir: e.objDir}); err != nil {
		t.Fatal(err)
	}
	if e.svc, err = pgcore.New(pgcore.Config{Pool: e.db.Pool, Objects: e.objects, Merger: merge.Merger{}}); err != nil {
		t.Fatal(err)
	}
	issued, err := e.svc.Bootstrap(ctx, core.BootstrapRequest{Principal: "user:root", AuthorName: "Root", AuthorEmail: "root@example.com", Name: "root"})
	if err != nil {
		t.Fatal(err)
	}
	if e.admin, err = e.svc.Authenticate(ctx, issued.Secret); err != nil {
		t.Fatal(err)
	}
	sep := "?"
	if strings.Contains(e.db.DSN, "?") {
		sep = "&"
	}
	e.env = map[string]string{
		"HUM_PG_DSN":      e.db.DSN + sep + "search_path=" + e.db.Schema,
		"HUM_FS_DIR":      e.objDir,
		"HUM_LEVELS_FILE": levelsFile,
		"HUM_KEY":         issued.Secret,
		"HUM_GIT_WORKDIR": t.TempDir(),

		"HUM_GIT_COMMITTER_NAME":  "hum bot",
		"HUM_GIT_COMMITTER_EMAIL": "bot@example.com",
	}
	return e
}

// addFiles creates repo and merges one draft adding the files (path: content).
func (e *runEnv) addFiles(t *testing.T, repo string, files map[string]string) {
	t.Helper()
	ctx := context.Background()
	if _, err := e.svc.CreateRepo(ctx, e.admin, core.CreateRepoRequest{Name: repo}); err != nil {
		t.Fatal(err)
	}
	var cs []core.Change
	for p, c := range files {
		cs = append(cs, core.Change{Path: p, Op: core.OpAdd, Content: []byte(c)})
	}
	d, err := e.svc.OpenDraft(ctx, e.admin, core.OpenDraftRequest{Title: "feat: add files", Paths: []string{"/" + repo + "/"}})
	if err != nil {
		t.Fatal(err)
	}
	w, err := e.svc.WriteChanges(ctx, e.admin, core.WriteChangesRequest{DraftID: d.Draft.ID, Changes: cs})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.Merge(ctx, e.admin, core.MergeRequest{DraftID: d.Draft.ID, Rev: w.Rev}); err != nil {
		t.Fatal(err)
	}
}

// hasBundle says whether dir holds any bundle object of repo, at any level.
func hasBundle(t *testing.T, dir, repo string) bool {
	t.Helper()
	found := false
	err := filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() && strings.Contains(filepath.ToSlash(p), "/backup/bundles/") &&
			strings.Contains(filepath.ToSlash(p), "/"+repo+"/") {
			found = true
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return found
}

// The race of #148: the level is decided before the history is read, and
// content of a higher level can come in before the upload. A hook between
// the build and the upload raises the repo's content to level 2: the bundle
// is not uploaded at level 1; humbundle builds it again and puts it at level
// 2. If the level rises again during the second build (to 3), nothing is
// uploaded and the repo's line has the error; the next run puts it at 3.
func TestRunRechecksLevelBeforeUpload(t *testing.T) {
	e := newRunEnv(t)
	ctx := context.Background()
	e.addFiles(t, "race", map[string]string{"/race/a.txt": "a\n"})
	e.addFiles(t, "race2", map[string]string{"/race2/b.txt": "b\n"})

	calls := 0
	hook := func(repo string) {
		calls++
		if repo == "race" && calls == 1 {
			raiseTo(t, ctx, e.db.Pool, e.objects, "/race/a.txt", 2)
		}
	}
	var out, errb bytes.Buffer
	if code := runWith(ctx, []string{"-repo", "race"}, envOf(e.env), &out, &errb, hook); code != 0 {
		t.Fatalf("exit %d\nstdout %s\nstderr %s", code, out.String(), errb.String())
	}
	var l line
	if err := json.Unmarshal(out.Bytes(), &l); err != nil {
		t.Fatalf("%v: %s", err, out.String())
	}
	if l.Error != "" || l.Level != 2 || !strings.HasPrefix(l.Key, "backup/bundles/l2/race/") || calls != 2 {
		t.Fatalf("result %+v after %d rechecks", l, calls)
	}
	if !hasBundle(t, e.l2Dir, "race") {
		t.Fatal("no bundle in level 2's directory")
	}
	if hasBundle(t, e.objDir, "race") {
		t.Fatal("a bundle of the raised repo is in the main (level 1) directory")
	}

	// Raised twice: to 2 during the first build, to 3 during the second.
	calls = 0
	hook = func(repo string) {
		calls++
		switch calls {
		case 1:
			raiseTo(t, ctx, e.db.Pool, e.objects, "/race2/b.txt", 2)
		case 2:
			raiseTo(t, ctx, e.db.Pool, e.objects, "/race2/b.txt", 3)
		}
	}
	out.Reset()
	if code := runWith(ctx, []string{"-repo", "race2"}, envOf(e.env), &out, &errb, hook); code != 1 {
		t.Fatalf("raised twice: exit %d, %s", code, out.String())
	}
	l = line{}
	if err := json.Unmarshal(out.Bytes(), &l); err != nil {
		t.Fatalf("%v: %s", err, out.String())
	}
	if !strings.Contains(l.Error, "level rose") || !strings.Contains(l.Error, "run again") || calls != 2 {
		t.Fatalf("raised twice: %+v after %d rechecks", l, calls)
	}
	for _, d := range []string{e.objDir, e.l2Dir, e.l3Dir} {
		if hasBundle(t, d, "race2") {
			t.Fatalf("raised twice: a bundle was uploaded to %s", d)
		}
	}
	out.Reset()
	if code := run(ctx, []string{"-repo", "race2"}, envOf(e.env), &out, &errb); code != 0 {
		t.Fatalf("rerun: exit %d, %s", code, out.String())
	}
	l = line{}
	if err := json.Unmarshal(out.Bytes(), &l); err != nil || l.Level != 3 || !hasBundle(t, e.l3Dir, "race2") {
		t.Fatalf("rerun: %+v, %v", l, err)
	}
	if hasBundle(t, e.objDir, "race2") || hasBundle(t, e.l2Dir, "race2") {
		t.Fatal("rerun: a bundle below level 3")
	}
}

// With -key, a level that rises during the build is not retried: the key
// names the old level. The line's error gives both levels and the new
// directory, not gitbridge's "must be under" of a rebuild; nothing is
// uploaded. A key under the new level then works.
func TestRunKeyLevelRaised(t *testing.T) {
	e := newRunEnv(t)
	ctx := context.Background()
	e.addFiles(t, "kl", map[string]string{"/kl/a.txt": "a\n"})

	calls := 0
	hook := func(repo string) {
		calls++
		if calls == 1 {
			raiseTo(t, ctx, e.db.Pool, e.objects, "/kl/a.txt", 2)
		}
	}
	var out, errb bytes.Buffer
	code := runWith(ctx, []string{"-repo", "kl", "-key", "backup/bundles/l1/kl/x.bundle"}, envOf(e.env), &out, &errb, hook)
	if code != 1 {
		t.Fatalf("exit %d\nstdout %s\nstderr %s", code, out.String(), errb.String())
	}
	var l line
	if err := json.Unmarshal(out.Bytes(), &l); err != nil {
		t.Fatalf("%v: %s", err, out.String())
	}
	for _, want := range []string{"from 1 to 2", "backup/bundles/l2/kl/", "-key", "backup/bundles/l1/kl/x.bundle"} {
		if !strings.Contains(l.Error, want) {
			t.Errorf("error %q lacks %q", l.Error, want)
		}
	}
	if strings.Contains(l.Error, "must be under backup/bundles/l1/") || calls != 1 {
		t.Fatalf("rebuilt with the old key: %q after %d rechecks", l.Error, calls)
	}
	for _, d := range []string{e.objDir, e.l2Dir, e.l3Dir} {
		if hasBundle(t, d, "kl") {
			t.Fatalf("a bundle was uploaded to %s", d)
		}
	}

	out.Reset()
	if code := run(ctx, []string{"-repo", "kl", "-key", "backup/bundles/l2/kl/x.bundle"}, envOf(e.env), &out, &errb); code != 0 {
		t.Fatalf("key at the new level: exit %d, %s", code, out.String())
	}
	if !hasBundle(t, e.l2Dir, "kl") {
		t.Fatal("no bundle in level 2's directory")
	}
}

// -key must be under the repo's own directory: another repo's segment is
// refused even at the right level.
func TestRunKeyNamesRepo(t *testing.T) {
	e := newRunEnv(t)
	ctx := context.Background()
	e.addFiles(t, "kr", map[string]string{"/kr/a.txt": "a\n"})
	e.addFiles(t, "other", map[string]string{"/other/a.txt": "a\n"})
	var out, errb bytes.Buffer
	if code := run(ctx, []string{"-repo", "kr", "-key", "backup/bundles/l1/other/x.bundle"}, envOf(e.env), &out, &errb); code != 1 ||
		!strings.Contains(out.String(), "backup/bundles/l1/kr/") {
		t.Fatalf("other repo's key: exit %d, %s", code, out.String())
	}
	if hasBundle(t, e.objDir, "other") {
		t.Fatal("bundle of kr put among other's bundles")
	}
	out.Reset()
	if code := run(ctx, []string{"-repo", "kr", "-key", "backup/bundles/l1/kr/x.bundle"}, envOf(e.env), &out, &errb); code != 0 {
		t.Fatalf("own key: exit %d, %s", code, out.String())
	}
}

// repoLevel: the highest level over every line's interval rows under the
// prefix (a legacy line counts too), the default without any row, and
// path_versions is read through its primary key, not scanned.
func TestRepoLevelQuery(t *testing.T) {
	e := newRunEnv(t)
	ctx := context.Background()
	e.addFiles(t, "q", map[string]string{"/q/a.txt": "a\n"})
	e.addFiles(t, "q_x", map[string]string{"/q_x/a.txt": "a\n"})
	pool := e.db.Pool
	level := func(prefix string) core.Level {
		t.Helper()
		l, err := repoLevel(ctx, pool, prefix, 7)
		if err != nil {
			t.Fatal(err)
		}
		return l
	}
	if l := level("/q/"); l != 1 {
		t.Fatalf("/q/ level %d", l)
	}
	if l := level("/none/"); l != 7 {
		t.Fatalf("no rows: level %d, want the default", l)
	}
	// An interval row on another line (as a legacy line has) pointing at a
	// level 2 blob counts: copy a.txt's main row to a new line.
	raiseTo(t, ctx, pool, e.objects, "/q_x/a.txt", 2)
	if _, err := pool.Exec(ctx, `INSERT INTO refs (ref_id, name, kind, head_hash) VALUES (42, 'legacy/q', 1, '\x00')`); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO path_versions (ref_id, path_id, from_seq, to_seq, parent_id, name_fold, blob, mode, size)
		SELECT 42, pv.path_id, pv.from_seq, pv.to_seq, pv.parent_id, pv.name_fold, x.blob, pv.mode, pv.size
		FROM path_versions pv JOIN paths p ON p.path_id = pv.path_id,
		  (SELECT pv2.blob FROM path_versions pv2 JOIN paths p2 ON p2.path_id = pv2.path_id WHERE p2.path = '/q_x/a.txt') x
		WHERE p.path = '/q/a.txt' AND pv.ref_id = 1`); err != nil {
		t.Fatal(err)
	}
	if l := level("/q/"); l != 2 {
		t.Fatalf("/q/ with a level 2 row on another line: level %d", l)
	}

	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // read only
	if _, err := tx.Exec(ctx, `SET LOCAL enable_seqscan = off`); err != nil {
		t.Fatal(err)
	}
	rows, err := tx.Query(ctx, "EXPLAIN "+repoLevelSQL, likePrefix("/q/"))
	if err != nil {
		t.Fatal(err)
	}
	var plan []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		plan = append(plan, s)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	// The probe of path_versions_pkey must have ref_id, its first column, in
	// its condition: with path_id alone the whole index is read.
	p := strings.Join(plan, "\n")
	probe := false
	for i, s := range plan {
		if strings.Contains(s, "using path_versions_pkey") && i+1 < len(plan) &&
			strings.Contains(plan[i+1], "Index Cond:") && strings.Contains(plan[i+1], "ref_id") && strings.Contains(plan[i+1], "path_id") {
			probe = true
		}
	}
	if !probe || strings.Contains(p, "Seq Scan on path_versions") {
		t.Fatalf("path_versions not probed by (ref_id, path_id) on its primary key:\n%s", p)
	}
}
