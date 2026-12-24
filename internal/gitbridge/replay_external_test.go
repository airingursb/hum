package gitbridge_test

// Replay test (design 17.1 ⑤, 12.2) against git repositories from outside
// the test, on the real core (pgcore on PostgreSQL). Meant for the edge-case
// repos CarterT27/scion builds and for real small repos; nothing of them is
// checked in, the paths come from the environment:
//
//	HUM_TEST_PG_DSN=... HUM_REPLAY_REPOS=/abs/repo1,/abs/repo2 \
//	  go test -count=1 -v -run ReplayExternal ./internal/gitbridge/
//
// Each path is a full (non-shallow) clone, bare or not, with HEAD on the
// branch to import. Per repo, in a schema of its own:
//
//   - import into a fresh repo; ImportResult must agree with git: every
//     first-parent commit imported, no tree mismatch, and side commits =
//     commits reachable from the head that are not on the first-parent chain
//     (each merge maps the commits its parents 2..n reach and its first
//     parent does not, so every such commit is counted exactly once);
//   - every legacy version has the tree hash of its git commit, and main
//     (the import snapshot) has the head's tree;
//   - one change made in hum exports onto a bare clone of the source as a
//     fast-forward of the source head, and git fsck is clean.
//
// Repos hum refuses by design stop the import with a designed error; the
// subtest then checks the refusal against git (the commit it names really has
// a case collision, a name 6.2 rejects, a mode hum has no equivalent for, or
// a blob over the upload limit) and that nothing reached main, and skips with
// the reason. Anything else is a failure.
//
// This is an external test package because internal/store (and so pgtest)
// imports gitbridge.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
	"github.com/airingursb/hum/internal/core/pgcore"
	gb "github.com/airingursb/hum/internal/gitbridge"
	"github.com/airingursb/hum/internal/merge"
	"github.com/airingursb/hum/internal/store"
	"github.com/airingursb/hum/internal/store/pgtest"
)

const replayRepo = "replay"

// replayPG is one migrated schema with pgcore over it and a bootstrap admin.
type replayPG struct {
	svc   *pgcore.Service
	admin core.Caller
}

func newReplayPG(t *testing.T) *replayPG {
	t.Helper()
	db := pgtest.New(t)
	objects, err := store.NewFSStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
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
	return &replayPG{svc: svc, admin: admin}
}

// replaySource is what git says about the source repo, read before the
// import so the assertions do not depend on the bridge.
type replaySource struct {
	branch string
	head   string
	chain  []string // first parent, oldest first
	total  int      // commits reachable from head
	files  int      // non-directory entries in head's tree
}

func (s replaySource) side() int { return s.total - len(s.chain) }

// replayOutcome is one line of the summary.
type replayOutcome struct {
	name    string
	src     replaySource
	took    time.Duration
	verdict string
}

func TestReplayExternal(t *testing.T) {
	list := os.Getenv("HUM_REPLAY_REPOS")
	if list == "" {
		t.Skip("HUM_REPLAY_REPOS not set (comma-separated local git repo paths)")
	}
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git binary not installed")
	}
	if os.Getenv(pgtest.EnvDSN) == "" {
		t.Skipf("%s not set", pgtest.EnvDSN)
	}
	var outcomes []*replayOutcome
	seen := map[string]int{}
	for _, p := range strings.Split(list, ",") {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		abs, err := filepath.Abs(p)
		if err != nil {
			t.Fatal(err)
		}
		name := filepath.Base(abs)
		if seen[name]++; seen[name] > 1 {
			name += "#" + strconv.Itoa(seen[name])
		}
		o := &replayOutcome{name: name, verdict: "FAIL"}
		outcomes = append(outcomes, o)
		t.Run(name, func(t *testing.T) {
			replayOne(t, newReplayPG(t), abs, o)
		})
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%-28s %8s %8s %6s %8s %10s  %s\n", "repo", "commits", "chain", "side", "files", "import", "result")
	for _, o := range outcomes {
		fmt.Fprintf(&b, "%-28s %8d %8d %6d %8d %10s  %s\n", o.name, o.src.total, len(o.src.chain), o.src.side(), o.src.files, o.took.Round(time.Millisecond), o.verdict)
	}
	t.Logf("replay summary:\n%s", b.String())
}

func replayOne(t *testing.T, e *replayPG, dir string, o *replayOutcome) {
	ctx := context.Background()
	src := readReplaySource(t, dir)
	o.src = src

	repo, err := e.svc.CreateRepo(ctx, e.admin, core.CreateRepoRequest{Name: replayRepo})
	if err != nil {
		t.Fatal(err)
	}
	b := gb.New(e.svc, gb.Config{WorkDir: t.TempDir(), Committer: gb.Identity{Name: "hum", Email: "hum@noreply.example.com"}})
	start := time.Now()
	res, err := b.Import(ctx, e.admin, gb.ImportRequest{Repo: replayRepo, RemoteURL: dir, Branch: src.branch})
	o.took = time.Since(start)
	t.Logf("%s (branch %s): %d commits (%d first-parent, %d side), %d files at head, import %s",
		dir, src.branch, src.total, len(src.chain), src.side(), src.files, o.took.Round(time.Millisecond))
	if err != nil {
		reason, ok := replayRefusal(t, dir, err)
		if !ok {
			t.Fatalf("import: %v", err)
		}
		// A refused import leaves main alone: no snapshot, nothing under
		// the prefix.
		if _, n, err := gb.CoreTreeHash(ctx, e.svc, e.admin, "main", repo.Prefix); err == nil && n != 0 {
			t.Fatalf("main has %d files under %s after a refused import (%s)", n, repo.Prefix, reason)
		}
		o.verdict = "SKIP " + reason
		t.Skipf("hum refuses this repo by design: %s", reason)
	}

	if res.CommitsImported != len(src.chain) || res.TreeMismatches != 0 || res.SideCommitsMapped != src.side() ||
		res.LegacyHeadSeq != int64(len(src.chain)) || res.SourceHead != src.head {
		t.Fatalf("import result %+v; git: chain %d, side %d, head %s", res, len(src.chain), src.side(), src.head)
	}
	if res.NotRebuildable != 0 {
		t.Logf("%d commits not rebuildable byte for byte (trees still verified)", res.NotRebuildable)
	}

	// Every legacy version has the tree of its commit.
	for i, sha := range src.chain {
		want := gitOut(t, dir, "rev-parse", sha+"^{tree}")
		got, _, err := gb.CoreTreeHash(ctx, e.svc, e.admin, res.LegacyRef+"@"+strconv.Itoa(i+1), repo.Prefix)
		if err != nil {
			t.Fatalf("commit %d %s: %v", i+1, sha, err)
		}
		if gb.Hex(got) != want {
			t.Fatalf("commit %d %s (%s): hum tree %s, git tree %s", i+1, sha,
				gitOut(t, dir, "log", "-1", "--format=%s", sha), gb.Hex(got), want)
		}
	}
	headTree := gitOut(t, dir, "rev-parse", src.head+"^{tree}")
	got, _, err := gb.CoreTreeHash(ctx, e.svc, e.admin, "main", repo.Prefix)
	if err != nil {
		t.Fatal(err)
	}
	if gb.Hex(got) != headTree {
		t.Fatalf("main tree %s, source head tree %s", gb.Hex(got), headTree)
	}

	// One change in hum exports as a fast-forward of the source head.
	bare := filepath.Join(t.TempDir(), "src.git")
	gitOut(t, filepath.Dir(bare), "clone", "-q", "--bare", "--no-local", dir, bare)
	note := ".hum-replay/note.md"
	if _, err := gitTry(dir, "cat-file", "-e", src.head+":"+note); err == nil {
		t.Fatalf("source already has %s; pick another note path", note)
	}
	content := []byte("written in hum\n")
	d, err := e.svc.OpenDraft(ctx, e.admin, core.OpenDraftRequest{Title: "docs: add a replay note", Paths: []string{repo.Prefix + ".hum-replay/"}})
	if err != nil {
		t.Fatal(err)
	}
	w, err := e.svc.WriteChanges(ctx, e.admin, core.WriteChangesRequest{DraftID: d.Draft.ID,
		Changes: []core.Change{{Path: repo.Prefix + note, Op: core.OpAdd, Content: content}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.Merge(ctx, e.admin, core.MergeRequest{DraftID: d.Draft.ID, Rev: w.Rev}); err != nil {
		t.Fatal(err)
	}
	ex, err := b.Export(ctx, e.admin, gb.ExportRequest{Repo: replayRepo, Push: true, Remote: bare})
	if err != nil {
		t.Fatalf("export of a change on top of branch %s: %v", src.branch, err)
	}
	ref := "refs/heads/" + src.branch
	newHead := gitOut(t, bare, "rev-parse", ref)
	if ex.CommitsWritten != 1 || !ex.Pushed || ex.Head != newHead {
		landed := ""
		if ex.Head != "" {
			landed, _ = gitTry(bare, "for-each-ref", "--format=%(refname)", "--points-at", ex.Head)
		}
		t.Fatalf("export result %+v; imported branch %s is still at %s, the exported commit landed on [%s]",
			ex, ref, newHead, strings.ReplaceAll(landed, "\n", " "))
	}
	if p := gitOut(t, bare, "rev-parse", ref+"^"); p != src.head {
		t.Fatalf("exported commit's first parent %s, want source head %s", p, src.head)
	}
	if n := gitOut(t, bare, "rev-list", "--count", src.head+".."+ref); n != "1" {
		t.Fatalf("%s is %s commits ahead of the source head, want 1", ref, n)
	}
	want := gitOut(t, bare, "ls-tree", "-r", "--full-tree", src.head)
	added := "100644 blob " + gb.Hex(gb.HashObject("blob", content)) + "\t" + note
	var rest []string
	found := false
	for _, l := range strings.Split(gitOut(t, bare, "ls-tree", "-r", "--full-tree", ref), "\n") {
		if l == added {
			found = true
			continue
		}
		rest = append(rest, l)
	}
	if !found || strings.Join(rest, "\n") != want {
		t.Fatalf("exported tree minus %q differs from the source head", added)
	}
	gitOut(t, bare, "fsck", "--no-dangling", "--no-progress")
	o.verdict = "ok"
}

func readReplaySource(t *testing.T, dir string) replaySource {
	t.Helper()
	if gitOut(t, dir, "rev-parse", "--is-shallow-repository") == "true" {
		t.Fatalf("%s is a shallow clone; the replay needs full history", dir)
	}
	branch, err := gitTry(dir, "symbolic-ref", "--short", "-q", "HEAD")
	if err != nil || branch == "" {
		t.Fatalf("%s: HEAD is not on a branch; check out the branch to import", dir)
	}
	s := replaySource{branch: branch}
	s.head = gitOut(t, dir, "rev-parse", "refs/heads/"+branch)
	s.chain = strings.Fields(gitOut(t, dir, "rev-list", "--first-parent", "--reverse", s.head))
	if s.total, err = strconv.Atoi(gitOut(t, dir, "rev-list", "--count", s.head)); err != nil {
		t.Fatal(err)
	}
	if ls := gitOut(t, dir, "ls-tree", "-r", "-z", "--name-only", s.head); ls != "" {
		s.files = strings.Count(ls, "\x00") + 1 // the last NUL was trimmed
	}
	return s
}

// gitRaw runs git with a fixed environment and returns stdout untouched
// (tree objects are binary).
func gitRaw(dir string, args ...string) ([]byte, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + os.TempDir(),
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=" + os.DevNull,
		"LC_ALL=C",
	}
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("git %s: %v: %s", strings.Join(args, " "), err, errb.String())
	}
	return out.Bytes(), nil
}

// gitTry returns trimmed stdout, or the error.
func gitTry(dir string, args ...string) (string, error) {
	out, err := gitRaw(dir, args...)
	return strings.TrimSpace(string(out)), err
}

// gitOut returns trimmed stdout and fails the test on error.
func gitOut(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := gitTry(dir, args...)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

var shaRE = regexp.MustCompile(`[0-9a-f]{40}`)

// replayRefusal decides whether an import error is one of the refusals hum
// makes by design (6.2 path rules and case collisions, the git modes of
// 12.4, the upload limit) and confirms it against git: the commit the error
// names must really contain what it was refused for.
func replayRefusal(t *testing.T, dir string, err error) (string, bool) {
	t.Helper()
	sha := shaRE.FindString(err.Error())
	if sha == "" {
		return "", false
	}
	var kind string
	var ce *core.Error
	switch {
	case errors.As(err, &ce) && (ce.Code == apierr.CaseCollision || ce.Code == apierr.InvalidPath || ce.Code == apierr.TooLarge):
		kind = string(ce.Code)
	case strings.Contains(err.Error(), "has no hum equivalent"):
		kind = "UNSUPPORTED_MODE"
	default:
		return "", false
	}
	var found string
	walkRawTree(t, dir, gitOut(t, dir, "rev-parse", sha+"^{tree}"), "", func(dirPath string, es []gb.TreeEntry) {
		folded := map[string]string{}
		for _, e := range es {
			if found != "" {
				return
			}
			p := dirPath + e.Name
			switch kind {
			case string(apierr.CaseCollision):
				k := norm.NFC.String(cases.Fold().String(norm.NFC.String(e.Name)))
				if prev, ok := folded[k]; ok {
					found = fmt.Sprintf("%s and %s differ only by case", dirPath+prev, p)
				}
				folded[k] = e.Name
			case string(apierr.InvalidPath):
				if why := invalidHumName(e.Name); why != "" {
					found = fmt.Sprintf("%q: %s", p, why)
				}
			case "UNSUPPORTED_MODE":
				if e.Mode != gb.ModeTree {
					if _, err := gb.CoreMode(e.Mode); err != nil {
						found = fmt.Sprintf("%s has git mode %o", p, e.Mode)
					}
				}
			case string(apierr.TooLarge):
				if e.Mode == gb.ModeFile || e.Mode == gb.ModeExec {
					n, err := strconv.ParseInt(gitOut(t, dir, "cat-file", "-s", gb.Hex(e.ID)), 10, 64)
					if err == nil && n > core.MaxUploadSize {
						found = fmt.Sprintf("%s is %d bytes, over the %d byte limit", p, n, core.MaxUploadSize)
					}
				}
			}
		}
	})
	if found == "" {
		t.Errorf("import refused with %s at %s, but git shows no such entry in that commit: %v", kind, sha, err)
		return "", false
	}
	return fmt.Sprintf("%s at %s: %s", kind, sha[:12], found), true
}

// invalidHumName says why a git tree entry name breaks the 6.2 path rules,
// or "" if it does not. A name NFC normalisation would change is not in
// here: 6.2 normalises it rather than refusing it, so for the import it is
// not a designed refusal (if it breaks the tree hash, that is a failure).
func invalidHumName(name string) string {
	switch {
	case !utf8.ValidString(name):
		return "not valid UTF-8"
	case name == "." || name == "..":
		return "dot segment"
	case strings.EqualFold(name, ".git"):
		return ".git is reserved"
	case len(name) > 255:
		return "segment longer than 255 bytes"
	case strings.ContainsRune(name, '\\'):
		return "backslash"
	case strings.IndexFunc(name, unicode.IsControl) >= 0:
		return "control character"
	}
	return ""
}

// walkRawTree reads trees as raw objects (git ls-tree canonicalises modes,
// which would hide a mode like 100664) and calls fn once per directory.
func walkRawTree(t *testing.T, dir, tree, prefix string, fn func(dirPath string, es []gb.TreeEntry)) {
	t.Helper()
	raw, err := gitRaw(dir, "cat-file", "tree", tree)
	if err != nil {
		t.Fatal(err)
	}
	es, err := gb.ParseTree(raw)
	if err != nil {
		t.Fatalf("tree %s: %v", tree, err)
	}
	fn(prefix, es)
	for _, e := range es {
		if e.Mode == gb.ModeTree {
			walkRawTree(t, dir, gb.Hex(e.ID), prefix+e.Name+"/", fn)
		}
	}
}
