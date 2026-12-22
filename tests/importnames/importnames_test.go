// Package importnames holds gitbridge's pre-import name check against the
// real pgcore on PostgreSQL (#105, 12.2).
//
// gitbridge refuses a source repo whose trees hold a name core would refuse
// (pgcore normPath, 6.2) before it writes anything; its checkName copies the
// rules. This test is what catches the two drifting apart: for every kind of
// bad name it imports through the real pgcore and checks that the import
// fails with INVALID_PATH and the reason pgcore itself gives for that path,
// and that the database holds nothing of the import afterwards.
//
// Needs HUM_TEST_PG_DSN (skipped without it) and git.
package importnames

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
	"github.com/airingursb/hum/internal/core/pgcore"
	"github.com/airingursb/hum/internal/gitbridge"
	"github.com/airingursb/hum/internal/merge"
	"github.com/airingursb/hum/internal/store"
	"github.com/airingursb/hum/internal/store/pgtest"
)

var (
	cafeNFD = "cafe" + string(rune(0x0301)) // e + combining acute accent
	cafeNFC = "caf" + string(rune(0x00e9))  // precomposed e-acute
	// 21 segments of 200 bytes: over 4096 in total, every segment legal.
	pathTooLong = strings.TrimSuffix(strings.Repeat(strings.Repeat("d", 199)+"/", 21), "/") + "x.md"
)

// cases is every kind of name normPath refuses that a git tree can carry,
// plus NFD (accepted by pgcore but stored NFC, so gitbridge refuses it).
// pgReason is what pgcore says for the path ("" = accepted); reason is what
// the import must say.
var cases = []struct {
	name, path, pgReason, reason string
}{
	{"nfd file", cafeNFD + ".md", "", "not_nfc"},
	{"nfd dir", "docs/" + cafeNFD + "/menu.md", "", "not_nfc"},
	{".git segment", ".git/config", "reserved", "reserved"},
	{".GIT segment", "a/.GIT/x", "reserved", "reserved"},
	{"backslash", `a\b.md`, "backslash", "backslash"},
	{"control char 0x01", "a\x01b.md", "control_char", "control_char"},
	{"invalid utf-8", "a\xffb.md", "control_char", "control_char"},
	{"segment 256 bytes", "d/" + strings.Repeat("s", 256), "segment_too_long", "segment_too_long"},
	{"path over 4096", pathTooLong, "too_long", "too_long"},
	{"dot segment", "a/./b", "dotdot", "dotdot"},
	{"dotdot segment", "a/../b", "dotdot", "dotdot"},
}

type env struct {
	ctx    context.Context
	db     *pgtest.DB
	svc    *pgcore.Service
	admin  core.Caller
	bridge *gitbridge.Bridge
}

func newEnv(t *testing.T) *env {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git binary not installed")
	}
	db := pgtest.New(t) // skips without HUM_TEST_PG_DSN
	ctx := context.Background()
	objects, err := store.NewFSStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	svc, err := pgcore.New(pgcore.Config{Pool: db.Pool, Objects: objects, Merger: merge.Merger{}, ConfigParser: merge.ConfigParser{}})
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
	b := gitbridge.New(svc, gitbridge.Config{WorkDir: t.TempDir(), VerifyEvery: 1,
		Committer: gitbridge.Identity{Name: "hum", Email: "hum@noreply.example.com"}})
	return &env{ctx: ctx, db: db, svc: svc, admin: admin, bridge: b}
}

// pgReason asks pgcore what it thinks of a file path: History runs normPath
// on it before anything else.
func (e *env) pgReason(t *testing.T, path string) string {
	t.Helper()
	_, err := e.svc.History(e.ctx, e.admin, core.HistoryRequest{Path: path})
	var ce *core.Error
	if errors.As(err, &ce) && ce.Code == apierr.InvalidPath {
		d, _ := ce.Details.(*core.InvalidPathDetails)
		if d == nil {
			t.Fatalf("pgcore INVALID_PATH for %+q without details", path)
		}
		return d.Reason
	}
	return ""
}

func (e *env) count(t *testing.T, q string, args ...any) int {
	t.Helper()
	var n int
	if err := e.db.Pool.QueryRow(e.ctx, q, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	return n
}

// tableCounts is what an import would add to: changesets and path_versions
// of every line, the repo's git_map rows.
func (e *env) tableCounts(t *testing.T, repo string) [3]int {
	return [3]int{
		e.count(t, `SELECT count(*) FROM changesets`),
		e.count(t, `SELECT count(*) FROM path_versions`),
		e.count(t, `SELECT count(*) FROM git_map g JOIN repos r USING (repo_id) WHERE r.name = $1`, repo),
	}
}

// ---------- source repos ----------

type srcRepo struct {
	t    *testing.T
	dir  string
	tick int64
}

func newSrc(t *testing.T) *srcRepo {
	r := &srcRepo{t: t, dir: t.TempDir(), tick: 1700000000}
	r.git(nil, "init", "-q", "-b", "main")
	return r
}

func (r *srcRepo) git(stdin []byte, args ...string) string {
	r.t.Helper()
	r.tick += 60
	date := strconv.FormatInt(r.tick, 10) + " +0000"
	cmd := exec.Command("git", args...)
	cmd.Dir = r.dir
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"), "HOME=" + os.TempDir(),
		"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + os.DevNull,
		"GIT_AUTHOR_NAME=Ada Example", "GIT_AUTHOR_EMAIL=ada@example.com",
		"GIT_COMMITTER_NAME=Ada Example", "GIT_COMMITTER_EMAIL=ada@example.com",
		"GIT_AUTHOR_DATE=" + date, "GIT_COMMITTER_DATE=" + date, "LC_ALL=C",
	}
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		r.t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, errb.String())
	}
	return strings.TrimSpace(out.String())
}

// commitFile writes a file through the work tree and commits it.
func (r *srcRepo) commitFile(path, content, msg string) string {
	r.t.Helper()
	p := filepath.Join(r.dir, path)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		r.t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		r.t.Fatal(err)
	}
	r.git(nil, "add", "-A")
	r.git(nil, "commit", "-q", "-m", msg)
	return r.git(nil, "rev-parse", "HEAD")
}

// commitRaw adds a file at path (any bytes a tree entry can hold) on top of
// HEAD, building the trees with mktree: neither the file system nor git add
// takes .git, 256-byte names or 4096-byte paths.
func (r *srcRepo) commitRaw(path, msg string) string {
	r.t.Helper()
	blob := r.git([]byte("bad\n"), "hash-object", "-w", "--stdin")
	segs := strings.Split(path, "/")
	id, mode, typ := blob, "100644", "blob"
	for i := len(segs) - 1; i >= 1; i-- {
		id = r.git([]byte(mode+" "+typ+" "+id+"\t"+segs[i]+"\x00"), "mktree", "-z")
		mode, typ = "040000", "tree"
	}
	top := r.git(nil, "ls-tree", "-z", "HEAD")
	if top != "" && !strings.HasSuffix(top, "\x00") {
		top += "\x00"
	}
	tree := r.git([]byte(top+mode+" "+typ+" "+id+"\t"+segs[0]+"\x00"), "mktree", "-z")
	commit := r.git(nil, "commit-tree", tree, "-p", "HEAD", "-m", msg)
	r.git(nil, "update-ref", "refs/heads/main", commit)
	return commit
}

// ---------- tests ----------

func TestImportRefusesWhatPgcoreRefuses(t *testing.T) {
	e := newEnv(t)
	for i, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			repo := "r" + strconv.Itoa(i)
			r, err := e.svc.CreateRepo(e.ctx, e.admin, core.CreateRepoRequest{Name: repo})
			if err != nil {
				t.Fatal(err)
			}
			full := r.Prefix + c.path

			// The table above is what pgcore says today: if normPath
			// changes, this fails first and names the case.
			if got := e.pgReason(t, full); got != c.pgReason {
				t.Fatalf("pgcore reason for %+q is %q, table says %q: normPath changed, update gitbridge checkName", full, got, c.pgReason)
			}

			src := newSrc(t)
			src.commitFile("a.md", "a\n", "one")
			src.commitFile("b.md", "b\n", "two")
			bad := src.commitRaw(c.path, "three")

			before := e.tableCounts(t, repo)
			_, err = e.bridge.Import(e.ctx, e.admin, gitbridge.ImportRequest{Repo: repo, RemoteURL: src.dir})
			var ce *core.Error
			if !errors.As(err, &ce) || ce.Code != apierr.InvalidPath {
				t.Fatalf("import: want INVALID_PATH, got %v", err)
			}
			d, _ := ce.Details.(*core.InvalidPathDetails)
			if d == nil || d.Reason != c.reason || d.Path != full {
				t.Fatalf("import details %#v, want reason %q path %+q", ce.Details, c.reason, full)
			}
			if !strings.Contains(ce.Message, bad) {
				t.Fatalf("message %q does not name commit %s", ce.Message, bad)
			}
			msg := ce.Message
			if len(msg) > 160 {
				msg = msg[:160] + "..."
			}
			t.Logf("refused (%s): %s", d.Reason, msg)

			// Nothing of the import is in the database.
			if after := e.tableCounts(t, repo); after != before || after[2] != 0 {
				t.Fatalf("changesets, path_versions, git_map: %v before, %v after", before, after)
			}
			if n := e.count(t, `SELECT count(*) FROM refs WHERE name = $1`, "legacy/"+repo); n != 0 {
				t.Fatalf("%d legacy line(s) for %s", n, repo)
			}
			if n := e.count(t, `SELECT count(*) FROM repos WHERE name = $1 AND legacy_ref_id IS NOT NULL`, repo); n != 0 {
				t.Fatalf("repos.legacy_ref_id set for %s", repo)
			}
		})
	}
}

// Control: an NFC non-ASCII name imports through pgcore, three commits on
// the legacy line, each verified against the source tree.
func TestImportAcceptsNFCName(t *testing.T) {
	e := newEnv(t)
	if _, err := e.svc.CreateRepo(e.ctx, e.admin, core.CreateRepoRequest{Name: "ok"}); err != nil {
		t.Fatal(err)
	}
	src := newSrc(t)
	src.commitFile("a.md", "a\n", "one")
	src.commitFile("b.md", "b\n", "two")
	src.commitFile(cafeNFC+".md", "menu\n", "three")

	res, err := e.bridge.Import(e.ctx, e.admin, gitbridge.ImportRequest{Repo: "ok", RemoteURL: src.dir})
	if err != nil {
		t.Fatal(err)
	}
	if res.CommitsImported != 3 || res.TreeMismatches != 0 {
		t.Fatalf("result %+v", res)
	}
	if n := e.count(t, `SELECT count(*) FROM git_map g JOIN repos r USING (repo_id) WHERE r.name = 'ok'`); n != 3 {
		t.Fatalf("git_map rows %d, want 3", n)
	}
	if n := e.count(t, `SELECT count(*) FROM paths WHERE path = $1`, "/ok/"+cafeNFC+".md"); n != 1 {
		t.Fatalf("paths rows for the NFC name: %d", n)
	}
}
