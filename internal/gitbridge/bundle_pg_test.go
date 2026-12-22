package gitbridge_test

// Cold backup bundle (16.3) on the real core (pgcore on PostgreSQL): import
// an edge-case repo, merge a few changes in hum, bundle, fetch the bundle
// back from object storage, clone it with plain git and compare its head with
// what a normal export to another bare repo gives. The bundle must leave the
// export watermark (repos.last_exported_*) and git_map alone.
//
// Needs HUM_TEST_PG_DSN and a git binary; skipped without either. External
// test package because internal/store (and so pgtest) imports gitbridge.

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
	"github.com/airingursb/hum/internal/core/pgcore"
	gb "github.com/airingursb/hum/internal/gitbridge"
	"github.com/airingursb/hum/internal/merge"
	"github.com/airingursb/hum/internal/store"
	"github.com/airingursb/hum/internal/store/pgtest"
	"github.com/jackc/pgx/v5/pgxpool"
)

type bundleEnv struct {
	svc     *pgcore.Service
	pool    *pgxpool.Pool
	admin   core.Caller
	objects *store.LevelRouter
	dirs    levelDirs // main: levels 0 and 1; l2: level 2, under "restricted/"
	bridge  *gb.Bridge
}

func newBundleEnv(t *testing.T) *bundleEnv {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git binary not installed")
	}
	db := pgtest.New(t)
	dirs := newLevelDirs(t, "restricted")
	objects := dirs.router
	svc, err := pgcore.New(pgcore.Config{Pool: db.Pool, Objects: objects, Merger: merge.Merger{}})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	issued, err := svc.Bootstrap(ctx, core.BootstrapRequest{Principal: "user:root", AuthorName: "Root", AuthorEmail: "root@example.com", Name: "root"})
	if err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	admin, err := svc.Authenticate(ctx, issued.Secret)
	if err != nil {
		t.Fatal(err)
	}
	b := gb.New(svc, gb.Config{WorkDir: t.TempDir(), Committer: gb.Identity{Name: "hum", Email: "hum@noreply.example.com"}})
	return &bundleEnv{svc: svc, pool: db.Pool, admin: admin, objects: objects, dirs: dirs, bridge: b}
}

// git runs git in dir with a fixed, host-independent environment.
func bgit(t *testing.T, dir, date string, args ...string) string {
	t.Helper()
	out, err := bgitErr(dir, date, args...)
	if err != nil {
		t.Fatalf("git %s: %v", strings.Join(args, " "), err)
	}
	return out
}

func bgitErr(dir, date string, args ...string) (string, error) {
	if date == "" {
		date = "1700000000 +0000"
	}
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"), "HOME=" + os.TempDir(),
		"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + os.DevNull,
		"GIT_AUTHOR_NAME=Ada Example", "GIT_AUTHOR_EMAIL=ada@example.com",
		"GIT_COMMITTER_NAME=Ada Example", "GIT_COMMITTER_EMAIL=ada@example.com",
		"GIT_AUTHOR_DATE=" + date, "GIT_COMMITTER_DATE=" + date, "LC_ALL=C",
	}
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		return "", errors.New(err.Error() + ": " + errb.String())
	}
	return strings.TrimSpace(out.String()), nil
}

// edgeRepo is a source repo with the cases a bundle must carry over: a
// side-branch merge, an octopus merge, a second root, CRLF, binary, empty,
// deep and non-ASCII paths, an executable, a symlink and a case-only rename.
type edgeRepo struct {
	t    *testing.T
	dir  string
	tick int64
}

func (r *edgeRepo) date() string {
	r.tick += 60
	return strconv.FormatInt(r.tick, 10) + " +0800"
}

func (r *edgeRepo) git(args ...string) string { return bgit(r.t, r.dir, r.date(), args...) }

func (r *edgeRepo) write(path, content string, mode os.FileMode) {
	p := filepath.Join(r.dir, path)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		r.t.Fatal(err)
	}
	os.Remove(p)
	if err := os.WriteFile(p, []byte(content), mode); err != nil {
		r.t.Fatal(err)
	}
}

func (r *edgeRepo) commit(msg string) string {
	r.git("add", "-A")
	r.git("commit", "-q", "--allow-empty", "-m", msg)
	return r.git("rev-parse", "HEAD")
}

func buildEdgeRepo(t *testing.T) *edgeRepo {
	t.Helper()
	r := &edgeRepo{t: t, dir: t.TempDir(), tick: 1700000000}
	r.git("init", "-q", "-b", "main")
	r.write("README.md", "# edge\n", 0o644)
	r.write("src/main.go", "package main\n", 0o644)
	r.commit("init")

	r.git("checkout", "-q", "-b", "side")
	r.write("side.txt", "side 1\n", 0o644)
	r.commit("side 1")
	r.write("side.txt", "side 2\n", 0o644)
	r.commit("side 2")
	r.git("checkout", "-q", "main")
	r.write("src/main.go", "package main\n\nfunc main() {}\n", 0o644)
	r.commit("main moves on")
	r.git("merge", "-q", "--no-ff", "-m", "Merge side", "side")

	// a second root history merged in
	r.git("checkout", "-q", "--orphan", "other")
	r.git("rm", "-rq", "--cached", ".")
	for _, f := range []string{"README.md", "side.txt", "src/main.go"} {
		os.Remove(filepath.Join(r.dir, f))
	}
	r.write("other/root.txt", "another root\n", 0o644)
	r.commit("other root")
	r.git("checkout", "-q", "-f", "main")
	r.git("merge", "-q", "--no-ff", "--allow-unrelated-histories", "-m", "Merge other root", "other")

	base := r.git("rev-parse", "HEAD")
	for _, b := range []string{"o1", "o2", "o3"} {
		r.git("checkout", "-q", "-b", b, base)
		r.write("octo/"+b+".txt", b+"\n", 0o644)
		r.commit("octopus " + b)
	}
	r.git("checkout", "-q", "main")
	r.git("merge", "-q", "--no-ff", "-m", "Merge o1 o2 o3", "o1", "o2", "o3")

	r.write("crlf.txt", "one\r\ntwo\r\n", 0o644)
	r.write("empty.txt", "", 0o644)
	r.write("bin/blob.dat", "\x00\x01\x02\xff\xfe\x00tail", 0o644)
	r.write("a/b/c/d/e/f/g/h/i/j/k/deep.md", "deep\n", 0o644)
	r.write("文档/说明 文件.md", "中文\n", 0o644)
	r.write("tools/run.sh", "#!/bin/sh\necho hi\n", 0o755)
	if err := os.Symlink("README.md", filepath.Join(r.dir, "link")); err != nil {
		t.Fatal(err)
	}
	r.commit("content edge cases")
	r.git("mv", "README.md", "Readme.md")
	r.git("rm", "-q", "link")
	if err := os.Symlink("Readme.md", filepath.Join(r.dir, "link")); err != nil {
		t.Fatal(err)
	}
	r.commit("rename README.md to Readme.md")
	return r
}

// change is one file edit for mergeChanges: content nil deletes.
type change struct {
	path    string
	content *string
}

func str(s string) *string { return &s }

func lv(n core.Level) *core.Level { return &n }

// mergeChanges merges one draft with the changes into main.
func (e *bundleEnv) mergeChanges(t *testing.T, title string, changes ...change) {
	t.Helper()
	ctx := context.Background()
	var paths []string
	var cs []core.Change
	for _, c := range changes {
		paths = append(paths, c.path)
		r, err := e.svc.ReadFiles(ctx, e.admin, core.ReadFilesRequest{Version: "main", Files: []core.FileReadSpec{{Path: c.path}}})
		if err != nil {
			t.Fatal(err)
		}
		cur := r.Files[0]
		switch {
		case c.content == nil:
			b := cur.Blob
			cs = append(cs, core.Change{Path: c.path, Op: core.OpDelete, BaseBlob: &b})
		case cur.Exists:
			b := cur.Blob
			cs = append(cs, core.Change{Path: c.path, Op: core.OpModify, BaseBlob: &b, Content: []byte(*c.content)})
		default:
			cs = append(cs, core.Change{Path: c.path, Op: core.OpAdd, Content: []byte(*c.content)})
		}
	}
	d, err := e.svc.OpenDraft(ctx, e.admin, core.OpenDraftRequest{Title: title, Paths: paths})
	if err != nil {
		t.Fatal(err)
	}
	w, err := e.svc.WriteChanges(ctx, e.admin, core.WriteChangesRequest{DraftID: d.Draft.ID, Changes: cs})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.Merge(ctx, e.admin, core.MergeRequest{DraftID: d.Draft.ID, Rev: w.Rev}); err != nil {
		t.Fatalf("merge %q: %v", title, err)
	}
}

type watermark struct {
	seq int64
	sha string
}

func (e *bundleEnv) watermark(t *testing.T, name string) watermark {
	t.Helper()
	repos, err := e.svc.ListRepos(context.Background(), e.admin)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range repos {
		if r.Name == name {
			w := watermark{seq: r.LastExportedSeq}
			if r.LastExportedSHA != nil {
				w.sha = gb.Hex(*r.LastExportedSHA)
			}
			return w
		}
	}
	t.Fatalf("repo %s not found", name)
	return watermark{}
}

// bundleAndCheck bundles name, checks the watermark and git_map did not
// move, fetches the bundle from object storage, clones it and runs fsck.
// It returns the result and the clone.
func (e *bundleEnv) bundleAndCheck(t *testing.T, req gb.BundleRequest) (gb.BundleResult, string) {
	t.Helper()
	ctx := context.Background()
	before := e.watermark(t, req.Repo)
	res, err := e.bridge.Bundle(ctx, e.admin, e.objects, req)
	if err != nil {
		t.Fatalf("bundle: %v", err)
	}
	if after := e.watermark(t, req.Repo); after != before {
		t.Fatalf("bundle moved the export watermark: %+v -> %+v", before, after)
	}
	if res.Commits > 0 && res.Head != before.sha {
		// A head hum built and never exported must not be in git_map.
		if _, err := e.svc.ResolveGit(ctx, e.admin, req.Repo, res.Head); err == nil {
			t.Fatalf("bundle head %s is in git_map before any export", res.Head)
		} else if ce := (*core.Error)(nil); !errors.As(err, &ce) || ce.Code != apierr.NotFound {
			t.Fatalf("resolve bundle head: %v", err)
		}
	}

	rc, err := gb.OpenBundle(ctx, e.objects, res.Key)
	if err != nil {
		t.Fatalf("get %s: %v", res.Key, err)
	}
	data, err := io.ReadAll(rc)
	rc.Close()
	if err != nil {
		t.Fatal(err)
	}
	if int64(len(data)) != res.Size || res.Size == 0 {
		t.Fatalf("bundle object %d bytes, result says %d", len(data), res.Size)
	}
	tmp := t.TempDir()
	file := filepath.Join(tmp, "backup.bundle")
	if err := os.WriteFile(file, data, 0o644); err != nil {
		t.Fatal(err)
	}
	clone := filepath.Join(tmp, "clone")
	bgit(t, tmp, "", "clone", "-q", file, clone)
	if h := bgit(t, clone, "", "rev-parse", "HEAD"); h != res.Head {
		t.Fatalf("clone HEAD %s, bundle head %s", h, res.Head)
	}
	if b := bgit(t, clone, "", "rev-parse", "--abbrev-ref", "HEAD"); b != res.Branch {
		t.Fatalf("clone is on %s, want %s", b, res.Branch)
	}
	bgit(t, clone, "", "fsck", "--no-dangling", "--strict")
	return res, clone
}

func TestBundleImportedRepo(t *testing.T) {
	e := newBundleEnv(t)
	ctx := context.Background()
	src := buildEdgeRepo(t)
	srcHead := bgit(t, src.dir, "", "rev-parse", "main")
	srcTotal, _ := strconv.Atoi(bgit(t, src.dir, "", "rev-list", "--count", "main"))

	// The normal export goes to a bare clone of the source, the export remote.
	exportBare := filepath.Join(t.TempDir(), "export.git")
	bgit(t, filepath.Dir(exportBare), "", "clone", "-q", "--bare", src.dir, exportBare)

	const name = "edge"
	if _, err := e.svc.CreateRepo(ctx, e.admin, core.CreateRepoRequest{Name: name, ExportRemote: exportBare}); err != nil {
		t.Fatal(err)
	}
	imp, err := e.bridge.Import(ctx, e.admin, gb.ImportRequest{Repo: name, RemoteURL: src.dir})
	if err != nil {
		t.Fatalf("import: %v", err)
	}
	if imp.SourceHead != srcHead || imp.TreeMismatches != 0 {
		t.Fatalf("import %+v, source head %s", imp, srcHead)
	}

	// Two merges in hum, then a bundle that takes the old history from the
	// source repo itself.
	e.mergeChanges(t, "docs: add a note", change{"/edge/docs/note.md", str("written in hum\n")})
	e.mergeChanges(t, "chore: tidy edge files",
		change{"/edge/crlf.txt", str("one\r\ntwo\r\nthree\r\n")},
		change{"/edge/empty.txt", nil},
		change{"/edge/bin/new.dat", str("\x00hum\xff")})

	day := time.Date(2026, 12, 19, 23, 30, 0, 0, time.FixedZone("x", -5*3600)) // 2026-12-20 UTC
	res, clone := e.bundleAndCheck(t, gb.BundleRequest{Repo: name, Level: lv(1), Remote: src.dir, Now: day})
	if res.Key != "backup/bundles/l1/edge/2026-12-20.bundle" || res.Level != 1 || res.Commits != 2 || res.SourceHead != srcHead || res.Branch != "main" {
		t.Fatalf("bundle result %+v", res)
	}
	// The whole old history is there, with the hum commits on top of the
	// source head.
	if n, _ := strconv.Atoi(bgit(t, clone, "", "rev-list", "--count", "HEAD")); n != srcTotal+2 {
		t.Fatalf("clone has %d commits, want %d old + 2", n, srcTotal)
	}
	if p := bgit(t, clone, "", "rev-parse", "HEAD~2"); p != srcHead {
		t.Fatalf("HEAD~2 is %s, want the source head %s", p, srcHead)
	}
	for _, sha := range strings.Fields(bgit(t, src.dir, "", "rev-list", "main")) {
		bgit(t, clone, "", "cat-file", "-e", sha+"^{commit}")
	}
	if got := bgit(t, clone, "", "show", "HEAD:bin/new.dat"); got != "\x00hum\xff" {
		t.Fatalf("bin/new.dat in clone: %q", got)
	}
	if _, err := bgitErr(clone, "", "cat-file", "-e", "HEAD:empty.txt"); err == nil {
		t.Fatal("empty.txt still in the bundle head after hum deleted it")
	}

	// A normal export of the same history gives the same head.
	ex, err := e.bridge.Export(ctx, e.admin, gb.ExportRequest{Repo: name, Push: true})
	if err != nil {
		t.Fatalf("export: %v", err)
	}
	if ex.Head != res.Head || ex.CommitsWritten != 2 {
		t.Fatalf("export %+v, bundle head %s", ex, res.Head)
	}
	if h := bgit(t, exportBare, "", "rev-parse", "main"); h != res.Head {
		t.Fatalf("export remote at %s, bundle head %s", h, res.Head)
	}

	// After the export: one more merge, a bundle from the default remote
	// (the export remote); the imported head now comes from the legacy line,
	// and the rebuilt commits must reproduce the recorded export.
	e.mergeChanges(t, "feat: one more", change{"/edge/docs/more.md", str("more\n")})
	res2, clone2 := e.bundleAndCheck(t, gb.BundleRequest{Repo: name, Level: lv(1), Key: "backup/bundles/l1/edge/manual.bundle"})
	if res2.Key != "backup/bundles/l1/edge/manual.bundle" || res2.Commits != 3 || res2.SourceHead != srcHead || res2.Remote != exportBare {
		t.Fatalf("second bundle %+v", res2)
	}
	if p := bgit(t, clone2, "", "rev-parse", "HEAD^"); p != res.Head {
		t.Fatalf("second bundle HEAD^ %s, want the first bundle's head %s", p, res.Head)
	}
	ex2, err := e.bridge.Export(ctx, e.admin, gb.ExportRequest{Repo: name, Push: true})
	if err != nil {
		t.Fatalf("second export: %v", err)
	}
	if ex2.Head != res2.Head || ex2.CommitsWritten != 1 {
		t.Fatalf("second export %+v, bundle head %s", ex2, res2.Head)
	}
}

// A repo created in hum (never imported) bundles from core alone, no remote.
func TestBundleHumOnlyRepo(t *testing.T) {
	e := newBundleEnv(t)
	ctx := context.Background()
	const name = "fresh"
	if _, err := e.svc.CreateRepo(ctx, e.admin, core.CreateRepoRequest{Name: name}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.bridge.Bundle(ctx, e.admin, e.objects, gb.BundleRequest{Repo: name, Level: lv(1)}); !errors.Is(err, gb.ErrNothingToBundle) {
		t.Fatalf("bundle of an empty repo: %v, want ErrNothingToBundle", err)
	}
	e.mergeChanges(t, "feat: start", change{"/fresh/a.txt", str("a\n")}, change{"/fresh/dir/b.txt", str("b\n")})
	e.mergeChanges(t, "fix: change a", change{"/fresh/a.txt", str("a2\n")}, change{"/fresh/dir/b.txt", nil})
	res, clone := e.bundleAndCheck(t, gb.BundleRequest{Repo: name, Level: lv(1), Branch: "trunk"})
	if res.Commits != 2 || res.SourceHead != "" || res.Remote != "" || res.Branch != "trunk" {
		t.Fatalf("bundle %+v", res)
	}
	if n := bgit(t, clone, "", "rev-list", "--count", "HEAD"); n != "2" {
		t.Fatalf("clone has %s commits, want 2", n)
	}
	if w := e.watermark(t, name); w != (watermark{}) {
		t.Fatalf("watermark %+v after a bundle, want none", w)
	}

	bare := filepath.Join(t.TempDir(), "empty.git")
	bgit(t, filepath.Dir(bare), "", "init", "-q", "--bare", bare)
	ex, err := e.bridge.Export(ctx, e.admin, gb.ExportRequest{Repo: name, Push: true, Remote: bare})
	if err != nil {
		t.Fatalf("export: %v", err)
	}
	if ex.Head != res.Head {
		t.Fatalf("export head %s, bundle head %s", ex.Head, res.Head)
	}
}

// An imported repo with no remote to fetch the imported history from, or a
// remote that does not have it, is refused, not bundled without it; with only
// the import's remote_url recorded, that is where the history comes from.
func TestBundleRemoteWithoutHistory(t *testing.T) {
	e := newBundleEnv(t)
	ctx := context.Background()
	src := buildEdgeRepo(t)
	const name = "edge"
	if _, err := e.svc.CreateRepo(ctx, e.admin, core.CreateRepoRequest{Name: name}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.bridge.Import(ctx, e.admin, gb.ImportRequest{Repo: name, RemoteURL: src.dir}); err != nil {
		t.Fatalf("import: %v", err)
	}
	// Import records its source (repos.remote_url, #121), so with no Remote
	// the bundle fetches the imported history from there.
	res, err := e.bridge.Bundle(ctx, e.admin, e.objects, gb.BundleRequest{Repo: name, Level: lv(1)})
	if err != nil {
		t.Fatalf("bundle from the recorded import source: %v", err)
	}
	if res.Remote != gb.NormalizeRemote(src.dir) {
		t.Fatalf("bundle remote %q, want the import source %q", res.Remote, src.dir)
	}
	// A repo imported before the source was recorded has neither
	// remote_url nor export_remote: refused, not bundled without history.
	if _, err := e.pool.Exec(ctx, `UPDATE repos SET remote_url = NULL, export_remote = NULL WHERE name = $1`, name); err != nil {
		t.Fatal(err)
	}
	if _, err := e.bridge.Bundle(ctx, e.admin, e.objects, gb.BundleRequest{Repo: name, Level: lv(1)}); err == nil {
		t.Fatal("bundle of an imported repo with no remote succeeded")
	}
	empty := filepath.Join(t.TempDir(), "empty.git")
	bgit(t, filepath.Dir(empty), "", "init", "-q", "--bare", empty)
	_, err = e.bridge.Bundle(ctx, e.admin, e.objects, gb.BundleRequest{Repo: name, Level: lv(1), Remote: empty, Key: "backup/bundles/l1/edge/x.bundle"})
	if err == nil || !strings.Contains(err.Error(), "imported head") {
		t.Fatalf("bundle from a remote without the history: %v", err)
	}
	if ok, _ := e.objects.Exists(ctx, "backup/bundles/l1/edge/x.bundle"); ok {
		t.Fatal("a failed bundle was uploaded")
	}
}

// Bundle has no default committer: before the first export nothing would
// catch a wrong one, so a caller that does not give one gets an error, not a
// bundle whose commit ids differ from the export's.
func TestBundleNeedsCommitter(t *testing.T) {
	e := newBundleEnv(t)
	ctx := context.Background()
	const name = "who"
	if _, err := e.svc.CreateRepo(ctx, e.admin, core.CreateRepoRequest{Name: name}); err != nil {
		t.Fatal(err)
	}
	e.mergeChanges(t, "feat: start", change{"/who/a.txt", str("a\n")})
	for _, id := range []gb.Identity{{}, {Name: "hum"}, {Email: "hum@noreply.example.com"}} {
		b := gb.New(e.svc, gb.Config{WorkDir: t.TempDir(), Committer: id})
		_, err := b.Bundle(ctx, e.admin, e.objects, gb.BundleRequest{Repo: name, Level: lv(1), Key: "backup/bundles/l1/who/x.bundle"})
		if err == nil || !strings.Contains(err.Error(), "Committer") {
			t.Fatalf("committer %+v: err %v, want a Committer error", id, err)
		}
		if ok, _ := e.objects.Exists(ctx, "backup/bundles/l1/who/x.bundle"); ok {
			t.Fatalf("committer %+v: a bundle was uploaded", id)
		}
	}
	res, clone := e.bundleAndCheck(t, gb.BundleRequest{Repo: name, Level: lv(1)})
	if res.Committer != "hum <hum@noreply.example.com>" {
		t.Fatalf("result committer %q", res.Committer)
	}
	if got := bgit(t, clone, "", "log", "-1", "--format=%cn <%ce>"); got != res.Committer {
		t.Fatalf("head committer %q, result says %q", got, res.Committer)
	}
}

// gitWrapper writes a git that logs the refspec of every fetch to the
// returned log file and, with refuseByID, fails a fetch of anything but a
// refs/ pattern, like a server that does not serve commits by id.
func gitWrapper(t *testing.T, refuseByID bool) (bin, log string) {
	t.Helper()
	real, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git binary not installed")
	}
	dir := t.TempDir()
	bin, log = filepath.Join(dir, "git"), filepath.Join(dir, "fetch.log")
	refuse := ""
	if refuseByID {
		refuse = `case "$last" in "+refs/"*) ;; *) echo "fatal: refused by test" >&2; exit 128;; esac`
	}
	script := "#!/bin/sh\nfor a; do last=$a; done\n" +
		"case \" $* \" in *\" fetch \"*)\n  printf '%s\\n' \"$last\" >> '" + log + "'\n  " + refuse + "\n  ;;\nesac\n" +
		"exec '" + real + "' \"$@\"\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin, log
}

func fetchLog(t *testing.T, log string) []string {
	t.Helper()
	b, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	return strings.Fields(string(b))
}

// The imported history is fetched by the imported head's id, so branches of
// the remote the bundle does not need are not downloaded; a server that
// refuses that is asked for its branches instead.
func TestBundleFetchesImportedHeadByID(t *testing.T) {
	e := newBundleEnv(t)
	ctx := context.Background()
	src := buildEdgeRepo(t)
	srcHead := bgit(t, src.dir, "", "rev-parse", "main")
	remote := filepath.Join(t.TempDir(), "export.git")
	bgit(t, filepath.Dir(remote), "", "clone", "-q", "--bare", src.dir, remote)
	const name = "edge"
	if _, err := e.svc.CreateRepo(ctx, e.admin, core.CreateRepoRequest{Name: name, ExportRemote: remote}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.bridge.Import(ctx, e.admin, gb.ImportRequest{Repo: name, RemoteURL: src.dir}); err != nil {
		t.Fatalf("import: %v", err)
	}
	e.mergeChanges(t, "docs: add a note", change{"/edge/docs/note.md", str("written in hum\n")})

	committer := gb.Identity{Name: "hum", Email: "hum@noreply.example.com"}
	byIDRefspec := "+" + srcHead + ":refs/hum/src/imported-head"

	bin, log := gitWrapper(t, false)
	e.bridge = gb.New(e.svc, gb.Config{WorkDir: t.TempDir(), Committer: committer, Git: bin})
	res, _ := e.bundleAndCheck(t, gb.BundleRequest{Repo: name, Level: lv(1), Key: "backup/bundles/l1/edge/by-id.bundle"})
	if res.SourceHead != srcHead || res.Commits != 1 {
		t.Fatalf("bundle %+v", res)
	}
	if got := fetchLog(t, log); len(got) != 1 || got[0] != byIDRefspec {
		t.Fatalf("fetches %q, want only %q", got, byIDRefspec)
	}

	bin2, log2 := gitWrapper(t, true)
	e.bridge = gb.New(e.svc, gb.Config{WorkDir: t.TempDir(), Committer: committer, Git: bin2})
	res2, _ := e.bundleAndCheck(t, gb.BundleRequest{Repo: name, Level: lv(1), Key: "backup/bundles/l1/edge/by-branches.bundle"})
	if res2.Head != res.Head {
		t.Fatalf("fallback bundle head %s, by-id bundle head %s", res2.Head, res.Head)
	}
	if got := fetchLog(t, log2); len(got) != 2 || got[0] != byIDRefspec || got[1] != "+refs/heads/*:refs/hum/src/*" {
		t.Fatalf("fetches %q, want by id then by branches", got)
	}
}

// A bundle goes to the storage of the level it is given (#148): level 1 to
// the main directory, level 2 to level 2's own directory under its prefix,
// with nothing of it in the main directory. Both read back and clone to the
// same head.
func TestBundleStoredAtLevel(t *testing.T) {
	e := newBundleEnv(t)
	ctx := context.Background()
	const name = "lv"
	if _, err := e.svc.CreateRepo(ctx, e.admin, core.CreateRepoRequest{Name: name}); err != nil {
		t.Fatal(err)
	}
	e.mergeChanges(t, "feat: start", change{"/lv/a.txt", str("a\n")})
	day := time.Date(2026, 12, 20, 8, 0, 0, 0, time.UTC)
	k1, k2 := gb.BundleKey(1, name, day), gb.BundleKey(2, name, day)
	inMain := func(k string) bool {
		_, ok := fileAt(t, filepath.Join(e.dirs.main, filepath.FromSlash(k)))
		return ok
	}
	inL2 := func(k string) bool {
		_, ok := fileAt(t, filepath.Join(e.dirs.l2, "restricted", filepath.FromSlash(k)))
		return ok
	}

	res1, _ := e.bundleAndCheck(t, gb.BundleRequest{Repo: name, Level: lv(1), Now: day})
	if res1.Key != k1 || res1.Level != 1 || !inMain(k1) || inL2(k1) {
		t.Fatalf("level 1 bundle %+v: in main %v, in level 2 dir %v", res1, inMain(k1), inL2(k1))
	}
	res2, _ := e.bundleAndCheck(t, gb.BundleRequest{Repo: name, Level: lv(2), Now: day})
	if res2.Key != k2 || res2.Level != 2 || !inL2(k2) || inMain(k2) || res2.Head != res1.Head {
		t.Fatalf("level 2 bundle %+v: in level 2 dir %v, in main %v", res2, inL2(k2), inMain(k2))
	}
	// Nothing of the level 2 bundle anywhere in the main directory.
	err := filepath.WalkDir(e.dirs.main, func(p string, d os.DirEntry, err error) error {
		if err == nil && strings.Contains(filepath.ToSlash(p), "/backup/bundles/l2") {
			t.Errorf("level 2 bundle data in the main directory: %s", p)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	rc, key, err := gb.OpenRepoBundle(ctx, e.objects, 2, name, day)
	if err != nil || key != k2 {
		t.Fatalf("OpenRepoBundle level 2: %s, %v", key, err)
	}
	data, err := io.ReadAll(rc)
	rc.Close()
	if err != nil || int64(len(data)) != res2.Size {
		t.Fatalf("read back %d bytes (%v), result says %d", len(data), err, res2.Size)
	}
}

// The level is required, and a key given by the caller must carry it, so a
// bundle cannot be put under another level's key or outside the bundle
// keys. Nothing is uploaded on refusal.
func TestBundleLevelRequired(t *testing.T) {
	e := newBundleEnv(t)
	ctx := context.Background()
	const name = "need"
	if _, err := e.svc.CreateRepo(ctx, e.admin, core.CreateRepoRequest{Name: name}); err != nil {
		t.Fatal(err)
	}
	e.mergeChanges(t, "feat: start", change{"/need/a.txt", str("a\n")})
	day := time.Date(2026, 12, 20, 8, 0, 0, 0, time.UTC)
	if _, err := e.bridge.Bundle(ctx, e.admin, e.objects, gb.BundleRequest{Repo: name, Now: day}); err == nil || !strings.Contains(err.Error(), "Level is required") {
		t.Fatalf("no level: %v", err)
	}
	if _, err := e.bridge.Bundle(ctx, e.admin, e.objects, gb.BundleRequest{Repo: name, Level: lv(-1), Now: day}); err == nil {
		t.Fatal("negative level accepted")
	}
	for _, key := range []string{"backup/x.bundle", "backup/bundles/need/x.bundle", "backup/bundles/l1/need/x.bundle", "backup/bundles/l02/need/x.bundle"} {
		if _, err := e.bridge.Bundle(ctx, e.admin, e.objects, gb.BundleRequest{Repo: name, Level: lv(2), Key: key}); err == nil {
			t.Fatalf("level 2 bundle under %s accepted", key)
		}
	}
	for _, p := range []string{filepath.Join(e.dirs.main, "backup"), filepath.Join(e.dirs.l2, "restricted", "backup")} {
		if _, err := os.Stat(p); err == nil {
			t.Fatalf("a refused bundle was uploaded: %s exists", p)
		}
	}
}

// The level is decided again right before the upload (Recheck): content of a
// higher level merged after the build started refuses the upload
// (ErrBundleLevelRaised), so the bundle is not put at the old, lower level.
// A recheck that gives the same or a lower level keeps the given level; a
// recheck that fails uploads nothing.
func TestBundleRecheckLevelRaised(t *testing.T) {
	e := newBundleEnv(t)
	ctx := context.Background()
	const name = "race"
	if _, err := e.svc.CreateRepo(ctx, e.admin, core.CreateRepoRequest{Name: name}); err != nil {
		t.Fatal(err)
	}
	e.mergeChanges(t, "feat: start", change{"/race/a.txt", str("a\n")})
	day := time.Date(2026, 12, 20, 8, 0, 0, 0, time.UTC)
	noBundles := func(when string) {
		t.Helper()
		for _, p := range []string{filepath.Join(e.dirs.main, "backup"), filepath.Join(e.dirs.l2, "restricted", "backup")} {
			if _, err := os.Stat(p); err == nil {
				t.Fatalf("%s: a bundle was uploaded: %s exists", when, p)
			}
		}
	}

	// Built at level 1; between the build and the upload a merge brings in
	// a file the hook reports as level 2.
	calls := 0
	_, err := e.bridge.Bundle(ctx, e.admin, e.objects, gb.BundleRequest{Repo: name, Level: lv(1), Now: day,
		Recheck: func(ctx context.Context) (core.Level, error) {
			calls++
			e.mergeChanges(t, "feat: secret", change{"/race/secret.txt", str("s\n")})
			return 2, nil
		}})
	if !errors.Is(err, gb.ErrBundleLevelRaised) || calls != 1 {
		t.Fatalf("level raised before upload: err %v, %d rechecks", err, calls)
	}
	noBundles("level raised")

	if _, err := e.bridge.Bundle(ctx, e.admin, e.objects, gb.BundleRequest{Repo: name, Level: lv(1), Now: day,
		Recheck: func(context.Context) (core.Level, error) { return 0, errors.New("db down") }}); err == nil || !strings.Contains(err.Error(), "db down") {
		t.Fatalf("recheck error: %v", err)
	}
	noBundles("recheck error")

	// The caller runs again at the new level: the bundle (with the secret
	// file) goes to level 2's storage only.
	res, clone := e.bundleAndCheck(t, gb.BundleRequest{Repo: name, Level: lv(2), Now: day,
		Recheck: func(context.Context) (core.Level, error) { return 2, nil }})
	if res.Level != 2 || res.Key != gb.BundleKey(2, name, day) {
		t.Fatalf("rerun %+v", res)
	}
	if _, ok := fileAt(t, filepath.Join(clone, "secret.txt")); !ok {
		t.Fatal("secret.txt not in the level 2 bundle")
	}
	if _, ok := fileAt(t, filepath.Join(e.dirs.main, filepath.FromSlash(gb.BundleKey(1, name, day)))); ok {
		t.Fatal("level 1 bundle in the main directory")
	}
	// A lower level at the recheck keeps the given one.
	res, _ = e.bundleAndCheck(t, gb.BundleRequest{Repo: name, Level: lv(2), Key: "backup/bundles/l2/race/lower.bundle",
		Recheck: func(context.Context) (core.Level, error) { return 1, nil }})
	if res.Level != 2 {
		t.Fatalf("recheck lower: level %d", res.Level)
	}
}

// A key given by the caller must name this repo after the level: not another
// repo's directory, not a repo whose name only starts like it, and not the
// directory itself.
func TestBundleKeyNamesRepo(t *testing.T) {
	e := newBundleEnv(t)
	ctx := context.Background()
	const name = "kr"
	for _, r := range []string{name, "other"} {
		if _, err := e.svc.CreateRepo(ctx, e.admin, core.CreateRepoRequest{Name: r}); err != nil {
			t.Fatal(err)
		}
	}
	e.mergeChanges(t, "feat: start", change{"/kr/a.txt", str("a\n")})
	for _, key := range []string{"backup/bundles/l1/other/x.bundle", "backup/bundles/l1/krx/x.bundle", "backup/bundles/l1/k/r/x.bundle", "backup/bundles/l1/kr/"} {
		if _, err := e.bridge.Bundle(ctx, e.admin, e.objects, gb.BundleRequest{Repo: name, Level: lv(1), Key: key}); err == nil ||
			!strings.Contains(err.Error(), "backup/bundles/l1/kr/") {
			t.Fatalf("key %s for repo %s: %v", key, name, err)
		}
	}
	if _, err := os.Stat(filepath.Join(e.dirs.main, "backup")); err == nil {
		t.Fatal("a refused bundle was uploaded")
	}
	res, _ := e.bundleAndCheck(t, gb.BundleRequest{Repo: name, Level: lv(1), Key: "backup/bundles/l1/kr/extra/copy.bundle"})
	if res.Key != "backup/bundles/l1/kr/extra/copy.bundle" {
		t.Fatalf("key %s", res.Key)
	}
}
