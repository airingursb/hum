package gitbridge

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/airingursb/hum/internal/core"
)

var t0 = time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC)

func ada() core.Provenance {
	return core.Provenance{Author: "user:ada", AuthorName: "Ada Example", AuthorEmail: "ada@example.com", ActorKind: core.ActorHuman}
}

func agent() core.Provenance {
	return core.Provenance{Author: "user:ada", AuthorName: "Ada Example", AuthorEmail: "ada@example.com", ActorKind: core.ActorAgent,
		AgentSession: "s_42", AgentRuntime: "claude-code", AgentModel: "opus", Ticket: "HUM-7"}
}

// seedHistory writes the same small history on main of a fresh fake: repo
// "kb" plus one changeset of another repo in between.
func seedHistory(fc *fakeCore) {
	fc.addRepo("kb")
	fc.addRepo("other")
	fc.commitMain("init", ada(), t0, map[string]*string{
		"/kb/README.md": ptr("hello\n"), "/kb/docs/a.md": ptr("a\n"), "/kb/bin/run": ptr("x:#!/bin/sh\n"),
	})
	fc.commitMain("other repo", ada(), t0.Add(time.Minute), map[string]*string{"/other/x": ptr("x\n")})
	fc.commitMain("feat: link and submodule\n\nCo-authored-by: Bo <bo@example.com>", agent(), t0.Add(2*time.Minute), map[string]*string{
		"/kb/link": ptr("l:docs/a.md"), "/kb/vendor/lib": ptr("g:" + strings.Repeat("2", 40)), "/kb/bin/run": ptr("#!/bin/sh\n"),
	})
	cs := fc.commitMain("docs: a.md becomes a dir", ada(), t0.Add(3*time.Minute), map[string]*string{
		"/kb/docs/a.md": nil, "/kb/docs/a.md/inner.md": ptr("inner\n"), "/kb/README.md": nil,
	})
	_ = cs
}

func bareRemote(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "remote.git")
	gitIn(t, filepath.Dir(dir), nil, "", "init", "-q", "--bare", "-b", "main", dir)
	return dir
}

func TestExportPushAndFidelity(t *testing.T) {
	needGit(t)
	fc := newFakeCore()
	seedHistory(fc)
	remote := bareRemote(t)
	b := newBridge(t, fc)
	res, err := b.Export(context.Background(), admin, ExportRequest{Repo: "kb", Push: true, Remote: remote})
	if err != nil {
		t.Fatal(err)
	}
	if res.CommitsWritten != 3 || !res.Pushed || res.FromSeq != 0 || res.ToSeq != 4 {
		t.Fatalf("result %+v", res)
	}
	head := gitIn(t, remote, nil, "", "rev-parse", "refs/heads/main")
	if head != res.Head {
		t.Fatalf("remote head %s, result %s", head, res.Head)
	}
	gitIn(t, remote, nil, "", "fsck", "--no-dangling", "--strict")
	if n := gitIn(t, remote, nil, "", "rev-list", "--count", "main"); n != "3" {
		t.Fatalf("remote has %s commits", n)
	}
	for _, rec := range fc.records {
		if got := gitIn(t, remote, nil, "", "rev-parse", Hex(rec.CommitSHA)+"^{tree}"); got != Hex(rec.RootTreeSHA) {
			t.Fatalf("seq %d: tree %s, recorded %s", rec.Seq, got, Hex(rec.RootTreeSHA))
		}
		if rec.ChangedTrees["/kb/"] != rec.RootTreeSHA {
			t.Fatalf("seq %d: root not in ChangedTrees", rec.Seq)
		}
	}
	if got := gitIn(t, remote, nil, "", "cat-file", "-p", "main:docs/a.md/inner.md"); got != "inner" {
		t.Fatalf("content %q", got)
	}
	ls := gitIn(t, remote, nil, "", "ls-tree", "-r", "main")
	for _, want := range []string{"100644 blob", "120000 blob", "160000 commit " + strings.Repeat("2", 40) + "\tvendor/lib"} {
		if !strings.Contains(ls, want) {
			t.Fatalf("ls-tree lacks %q:\n%s", want, ls)
		}
	}
	msg := gitIn(t, remote, nil, "", "log", "-1", "--format=%B", "main~1")
	wantMsg := "feat: link and submodule\n\nCo-authored-by: Bo <bo@example.com>\nHum-Changeset: main@3\nHum-Session: s_42\nHum-Agent: claude-code/opus\nHum-Ticket: HUM-7"
	if msg != wantMsg {
		t.Fatalf("message\n%s\nwant\n%s", msg, wantMsg)
	}
	who := gitIn(t, remote, nil, "", "log", "-1", "--format=%an <%ae> %at %ai|%cn <%ce> %ct", "main")
	if who != "Ada Example <ada@example.com> "+strconv.FormatInt(t0.Add(3*time.Minute).Unix(), 10)+" 2026-12-19 09:03:00 +0000|hum <hum@noreply.example.com> "+strconv.FormatInt(t0.Add(3*time.Minute).Unix(), 10) {
		t.Fatalf("signature %q", who)
	}

	// git itself rebuilds the same commit id from the same fields.
	tree := gitIn(t, remote, nil, "", "rev-parse", "main^{tree}")
	parent := gitIn(t, remote, nil, "", "rev-parse", "main^")
	body := gitIn(t, remote, nil, "", "log", "-1", "--format=%B", "main") + "\n"
	when := strconv.FormatInt(t0.Add(3*time.Minute).Unix(), 10) + " +0000"
	cmd := []string{"-c", "user.name=x", "commit-tree", tree, "-p", parent}
	env := append(gitEnv(when), "GIT_COMMITTER_NAME=hum", "GIT_COMMITTER_EMAIL=hum@noreply.example.com")
	if again := runGitEnv(t, remote, env, []byte(body), cmd...); again != head {
		t.Fatalf("git commit-tree gives %s, exporter %s", again, head)
	}

	// Incremental export: fast-forward on the remote.
	fc.commitMain("more", ada(), t0.Add(10*time.Minute), map[string]*string{"/kb/docs/b.md": ptr("b\n")})
	res2, err := b.Export(context.Background(), admin, ExportRequest{Repo: "kb", Push: true, Remote: remote})
	if err != nil {
		t.Fatal(err)
	}
	if res2.CommitsWritten != 1 || res2.FromSeq != 4 {
		t.Fatalf("second export %+v", res2)
	}
	if p := gitIn(t, remote, nil, "", "rev-parse", "main^"); p != head {
		t.Fatalf("parent %s, want previous head %s", p, head)
	}
	// Nothing new: no commit, no push.
	res3, err := b.Export(context.Background(), admin, ExportRequest{Repo: "kb", Push: true, Remote: remote})
	if err != nil || res3.CommitsWritten != 0 || res3.Pushed {
		t.Fatalf("third export %+v %v", res3, err)
	}
}

// goldenHead is the head commit id of seedHistory's export under export rule
// version 1. If this changes, exported ids changed: that breaks 12.4 (frozen
// rules) unless ExportRuleVersion was bumped on purpose.
const goldenHeadFile = "testdata/export_golden.txt"

func TestExportDeterministic(t *testing.T) {
	needGit(t)
	heads := map[string]bool{}
	for i := 0; i < 2; i++ {
		fc := newFakeCore()
		fc.pageLimit = 2 + i // different paging must not matter
		seedHistory(fc)
		res, err := newBridge(t, fc).Export(context.Background(), admin, ExportRequest{Repo: "kb"})
		if err != nil {
			t.Fatal(err)
		}
		if res.Pushed || len(fc.records) != 3 || fc.records[0].Pushed {
			t.Fatalf("no-push export %+v", res)
		}
		heads[res.Head] = true
		// Re-export from scratch into a fresh remote: same ids again.
		fc.repos["kb"].LastExportedSeq, fc.repos["kb"].LastExportedSHA = 0, nil
		fc.records = nil
		remote := bareRemote(t)
		res2, err := newBridge(t, fc).Export(context.Background(), admin, ExportRequest{Repo: "kb", Push: true, Remote: remote})
		if err != nil {
			t.Fatal(err)
		}
		heads[res2.Head] = true
		heads[gitIn(t, remote, nil, "", "rev-parse", "main")] = true
	}
	if len(heads) != 1 {
		t.Fatalf("exports differ: %v", heads)
	}
	var head string
	for h := range heads {
		head = h
	}
	golden, err := os.ReadFile(goldenHeadFile)
	if err != nil {
		t.Fatal(err)
	}
	if want := strings.TrimSpace(string(golden)); head != want {
		t.Fatalf("export head %s, golden %s (export rules changed?)", head, want)
	}
}

func TestExportRetentionSkip(t *testing.T) {
	needGit(t)
	fc := newFakeCore()
	fc.addRepo("kb")
	fc.commitMain("init", ada(), t0, map[string]*string{"/kb/docs/a.md": ptr("a\n"), "/kb/state/s.json": ptr("{}\n")})
	cs2 := fc.commitMain("retention on", ada(), t0.Add(time.Minute), map[string]*string{"/kb/.hum/merge.yaml": ptr("retention:\n  - paths: [\"state/**\"]\n    keep_versions: 1\n")})
	fc.setRetention("kb", cs2.Seq, core.RetentionRule{Ord: 1, Pattern: "state/**", KeepVersions: 1, Export: core.ExportSkip})
	fc.commitMain("state only", agent(), t0.Add(2*time.Minute), map[string]*string{"/kb/state/s.json": ptr("{\"v\":2}\n")})
	fc.commitMain("doc", ada(), t0.Add(3*time.Minute), map[string]*string{"/kb/docs/a.md": ptr("a2\n"), "/kb/state/s.json": ptr("{\"v\":3}\n")})
	cs5 := fc.commitMain("retention off", ada(), t0.Add(4*time.Minute), map[string]*string{"/kb/.hum/merge.yaml": ptr("rules: []\n")})
	fc.setRetention("kb", cs5.Seq)
	fc.commitMain("state only again", agent(), t0.Add(5*time.Minute), map[string]*string{"/kb/state/s.json": ptr("{\"v\":4}\n")})
	cs7 := fc.commitMain("retention on again", ada(), t0.Add(6*time.Minute), map[string]*string{"/kb/.hum/merge.yaml": ptr("retention:\n  - paths: [\"state/**\"]\n    keep_versions: 1\n")})
	fc.setRetention("kb", cs7.Seq, core.RetentionRule{Ord: 1, Pattern: "state/**", KeepVersions: 1, Export: core.ExportSkip})
	fc.commitMain("trailing state only", agent(), t0.Add(7*time.Minute), map[string]*string{"/kb/state/s.json": ptr("{\"v\":5}\n")})

	remote := bareRemote(t)
	res, err := newBridge(t, fc).Export(context.Background(), admin, ExportRequest{Repo: "kb", Push: true, Remote: remote})
	if err != nil {
		t.Fatal(err)
	}
	var seqs []string
	for _, r := range fc.records {
		seqs = append(seqs, strconv.FormatInt(r.Seq, 10))
	}
	// 3 (state only) and 8 (trailing state only) export nothing (D31).
	if strings.Join(seqs, ",") != "1,2,4,5,6,7" {
		t.Fatalf("exported seqs %v", seqs)
	}
	if fc.repos["kb"].LastExportedSeq != 8 || res.ToSeq != 8 {
		t.Fatalf("last_exported_seq %d (SkippedThrough), to_seq %d", fc.repos["kb"].LastExportedSeq, res.ToSeq)
	}
	commitOf := func(seq int64) string {
		for _, r := range fc.records {
			if r.Seq == seq {
				return Hex(r.CommitSHA)
			}
		}
		t.Fatalf("no commit for %d", seq)
		return ""
	}
	lsAt := func(seq int64) string {
		return gitIn(t, remote, nil, "", "ls-tree", "-r", "--name-only", commitOf(seq))
	}
	if ls := lsAt(2); strings.Contains(ls, "state/") {
		t.Fatalf("state exported after rule was added:\n%s", ls)
	}
	if msg := gitIn(t, remote, nil, "", "log", "-1", "--format=%B", commitOf(2)); !strings.HasSuffix(msg, "Hum-Changeset: main@2\nHum-Retention: skip state/**") {
		t.Fatalf("trailer missing:\n%s", msg)
	}
	if got := gitIn(t, remote, nil, "", "cat-file", "-p", commitOf(5)+":state/s.json"); got != "{\"v\":3}" {
		t.Fatalf("state reappears with content at that version, got %q", got)
	}
	if got := gitIn(t, remote, nil, "", "cat-file", "-p", commitOf(6)+":state/s.json"); got != "{\"v\":4}" {
		t.Fatalf("state exported normally while no rule, got %q", got)
	}
	if ls := lsAt(7); strings.Contains(ls, "state/") {
		t.Fatalf("state exported after rule re-added:\n%s", ls)
	}
}

func TestExportAfterImportFastForwards(t *testing.T) {
	src := buildSourceRepo(t)
	bare := filepath.Join(t.TempDir(), "src.git")
	gitIn(t, filepath.Dir(bare), nil, "", "clone", "-q", "--bare", src.dir, bare)
	oldHead := gitIn(t, bare, nil, "", "rev-parse", "main")

	fc := newFakeCore()
	r := fc.addRepo("hum")
	b := newBridge(t, fc)
	if _, err := b.Import(context.Background(), admin, ImportRequest{Repo: "hum", RemoteURL: bare}); err != nil {
		t.Fatal(err)
	}
	r.ExportRemote = bare
	fc.commitMain("feat: first change made in hum", agent(), t0, map[string]*string{"/hum/docs/new.md": ptr("new\n")})
	res, err := b.Export(context.Background(), admin, ExportRequest{Repo: "hum", Push: true})
	if err != nil {
		t.Fatal(err)
	}
	if res.CommitsWritten != 1 {
		t.Fatalf("result %+v", res)
	}
	if p := gitIn(t, bare, nil, "", "rev-parse", "main^"); p != oldHead {
		t.Fatalf("first export's parent %s, want source head %s", p, oldHead)
	}
	// The new tree = source head tree + docs/new.md.
	want := gitIn(t, bare, nil, "", "ls-tree", "-r", oldHead)
	got := gitIn(t, bare, nil, "", "ls-tree", "-r", "main")
	if strings.Replace(got, "100644 blob "+Hex(HashObject("blob", []byte("new\n")))+"\tdocs/new.md\n", "", 1) != want {
		t.Fatalf("tree after export:\n%s\nsource:\n%s", got, want)
	}
	gitIn(t, bare, nil, "", "fsck", "--no-dangling")
}

func TestExportRemoteMovedIsRefused(t *testing.T) {
	needGit(t)
	fc := newFakeCore()
	seedHistory(fc)
	remote := bareRemote(t)
	b := newBridge(t, fc)
	if _, err := b.Export(context.Background(), admin, ExportRequest{Repo: "kb", Push: true, Remote: remote}); err != nil {
		t.Fatal(err)
	}
	// Someone pushes around hum.
	wc := filepath.Join(t.TempDir(), "wc")
	gitIn(t, filepath.Dir(wc), nil, "", "clone", "-q", remote, wc)
	os.WriteFile(filepath.Join(wc, "rogue.txt"), []byte("x"), 0o644)
	gitIn(t, wc, nil, "", "add", "rogue.txt")
	gitIn(t, wc, nil, "", "commit", "-q", "-m", "rogue")
	gitIn(t, wc, nil, "", "push", "-q", "origin", "main")
	rogue := gitIn(t, wc, nil, "", "rev-parse", "HEAD")

	fc.commitMain("more", ada(), t0.Add(time.Hour), map[string]*string{"/kb/docs/c.md": ptr("c\n")})
	_, err := b.Export(context.Background(), admin, ExportRequest{Repo: "kb", Push: true, Remote: remote})
	if !errors.Is(err, ErrRemoteMoved) {
		t.Fatalf("want ErrRemoteMoved, got %v", err)
	}
	if h := gitIn(t, remote, nil, "", "rev-parse", "main"); h != rogue {
		t.Fatal("remote was overwritten")
	}
}

func TestExportRemoteBehindIsReplayed(t *testing.T) {
	needGit(t)
	fc := newFakeCore()
	seedHistory(fc)
	b := newBridge(t, fc)
	res, err := b.Export(context.Background(), admin, ExportRequest{Repo: "kb"}) // record only
	if err != nil {
		t.Fatal(err)
	}
	remote := bareRemote(t)
	res2, err := b.Export(context.Background(), admin, ExportRequest{Repo: "kb", Push: true, Remote: remote})
	if err != nil {
		t.Fatal(err)
	}
	if res2.CommitsWritten != 0 || !res2.Pushed || res2.Head != res.Head {
		t.Fatalf("replay %+v (first %+v)", res2, res)
	}
	if h := gitIn(t, remote, nil, "", "rev-parse", "main"); h != res.Head {
		t.Fatalf("remote %s, want %s", h, res.Head)
	}
	// Remote one commit behind: replays from that commit.
	fc.commitMain("more", ada(), t0.Add(time.Hour), map[string]*string{"/kb/docs/c.md": ptr("c\n")})
	fc.commitMain("more 2", ada(), t0.Add(2*time.Hour), map[string]*string{"/kb/docs/d.md": ptr("d\n")})
	if _, err := b.Export(context.Background(), admin, ExportRequest{Repo: "kb"}); err != nil {
		t.Fatal(err)
	}
	res3, err := b.Export(context.Background(), admin, ExportRequest{Repo: "kb", Push: true, Remote: remote})
	if err != nil {
		t.Fatal(err)
	}
	if res3.FromSeq != 4 || !res3.Pushed || Hex(*fc.repos["kb"].LastExportedSHA) != gitIn(t, remote, nil, "", "rev-parse", "main") {
		t.Fatalf("behind replay %+v", res3)
	}
}

func TestExportRecoversUnrecordedPush(t *testing.T) {
	needGit(t)
	fc := newFakeCore()
	seedHistory(fc)
	fc.failRecordAt = 2 // pushed, then recording the 2nd commit fails
	remote := bareRemote(t)
	b := newBridge(t, fc)
	if _, err := b.Export(context.Background(), admin, ExportRequest{Repo: "kb", Push: true, Remote: remote}); err == nil {
		t.Fatal("expected injected failure")
	}
	pushed := gitIn(t, remote, nil, "", "rev-parse", "main")
	res, err := b.Export(context.Background(), admin, ExportRequest{Repo: "kb", Push: true, Remote: remote})
	if err != nil {
		t.Fatal(err)
	}
	if res.Head != pushed || Hex(*fc.repos["kb"].LastExportedSHA) != pushed || len(fc.records) != 3 {
		t.Fatalf("recovery %+v, records %d", res, len(fc.records))
	}
}

func TestExportVerifyCatchesCoreDisagreement(t *testing.T) {
	fc := newFakeCore()
	seedHistory(fc)
	b := newBridge(t, &lyingCore{fc})
	_, err := b.Export(context.Background(), admin, ExportRequest{Repo: "kb"})
	var tm *TreeMismatchError
	if !errors.As(err, &tm) || tm.Where != "export" || tm.Seq != 1 {
		t.Fatalf("want export tree mismatch at main@1, got %v", err)
	}
}

// lyingCore's ChangesetsSince drops a file, so the incremental tree and the
// interval table disagree.
type lyingCore struct{ *fakeCore }

func (l *lyingCore) ChangesetsSince(ctx context.Context, ref string, after int64, prefix string, limit int) ([]core.Changeset, error) {
	css, err := l.fakeCore.ChangesetsSince(ctx, ref, after, prefix, limit)
	for i := range css {
		if len(css[i].Files) > 1 {
			css[i].Files = css[i].Files[1:]
		}
	}
	return css, err
}
