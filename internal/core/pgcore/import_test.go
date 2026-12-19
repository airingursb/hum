package pgcore

import (
	"crypto/sha1"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

// fakeSHA stands in for a git commit id; core never recomputes commit ids.
func fakeSHA(s string) core.SHA1 { return sha1.Sum([]byte(s)) }

func shaBytes(s string) []byte {
	x := fakeSHA(s)
	return x[:]
}

func (e *env) blob(content string) *core.Hash {
	e.t.Helper()
	info, err := e.svc.PutBlob(e.ctx, int64(len(content)), strings.NewReader(content))
	if err != nil {
		e.t.Fatalf("put blob: %v", err)
	}
	return &info.SHA256
}

func (e *env) imported(sha string, parents []string, files ...core.ImportedFile) core.ImportedChangeset {
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC).Add(time.Duration(len(sha)) * time.Hour)
	req := core.ImportedChangeset{Repo: "kb", GitSHA: fakeSHA(sha), TreeSHA: fakeSHA("tree " + sha),
		AuthorName: "Ann <dev>", AuthorEmail: "ann@example.com", AuthorTime: at, AuthorTZ: 480,
		CommitterName: "Ann", CommitterEmail: "ann@example.com", CommitterTime: at.Add(time.Minute), CommitterTZ: -300,
		RawMessage: []byte(sha + " subject  \r\n\r\nbody line\n"), Files: files}
	for _, p := range parents {
		req.Parents = append(req.Parents, fakeSHA(p))
	}
	return req
}

func addFile(path string, blob *core.Hash, mode core.Mode) core.ImportedFile {
	return core.ImportedFile{Path: path, Op: core.OpAdd, Blob: blob, Mode: mode}
}

// importChain imports c1 <- c2 <- c3 (a merge bringing in side commit s1)
// into legacy/kb.
func (e *env) importChain() {
	e.t.Helper()
	e.repo("kb")
	ref, err := e.svc.EnsureLegacyRef(e.ctx, e.admin, "kb")
	must(e.t, err)
	if !ref.Frozen || ref.Reason == "" {
		e.t.Fatalf("legacy line should be frozen during import: %+v", ref)
	}
	steps := []core.ImportedChangeset{
		e.imported("c1", nil, addFile("/kb/a.md", e.blob("a1\n"), core.ModeFile), addFile("/kb/docs/b.sh", e.blob("b\n"), core.ModeExec)),
		e.imported("c2", []string{"c1"},
			core.ImportedFile{Path: "/kb/a.md", Op: core.OpModify, Blob: e.blob("a2\n"), Mode: core.ModeFile},
			core.ImportedFile{Path: "/kb/docs/b.sh", Op: core.OpDelete},
			addFile("/kb/link", e.blob("a.md"), core.ModeSymlink)),
	}
	c3 := e.imported("c3", []string{"c2", "s1"}, addFile("/kb/d.md", e.blob("d\n"), core.ModeFile))
	c3.SideCommits = []core.SHA1{fakeSHA("s1")}
	c3.SideCommitMeta = []core.GitCommitMeta{{GitSHA: fakeSHA("s1"), TreeSHA: fakeSHA("tree s1"), Parents: []core.SHA1{fakeSHA("c1")},
		AuthorName: "Bo", AuthorEmail: "bo@example.com", AuthorTime: time.Unix(1700000000, 0), CommitterName: "Bo",
		CommitterEmail: "bo@example.com", CommitterTime: time.Unix(1700000000, 0), RawMessage: []byte("side\n"), ExtraHeaders: []byte("gpgsig x\n")}}
	steps = append(steps, c3)
	for i, st := range steps {
		r, err := e.svc.AppendImported(e.ctx, e.admin, st)
		must(e.t, err)
		if r.Ref != "legacy/kb" || r.Seq != int64(i+1) {
			e.t.Fatalf("append %d: %+v", i, r)
		}
	}
}

func TestImportLegacyChain(t *testing.T) {
	e := newEnv(t)
	e.importChain()

	// content per version
	if f := e.read(e.admin, "legacy/kb@1", "/kb/docs/b.sh"); !f.Exists || f.Mode != core.ModeExec {
		t.Fatalf("b.sh at 1: %+v", f)
	}
	if f := e.read(e.admin, "legacy/kb@2", "/kb/docs/b.sh"); f.Exists {
		t.Fatal("b.sh should be deleted at 2")
	}
	if f := e.read(e.admin, "legacy/kb", "/kb/a.md"); string(f.Content) != "a2\n" {
		t.Fatalf("a.md at head: %+v", f)
	}
	if f := e.read(e.admin, "legacy/kb@2", "/kb/link"); f.Mode != core.ModeSymlink {
		t.Fatalf("link: %+v", f)
	}
	tree, err := e.svc.ListTree(e.ctx, e.admin, core.ListTreeRequest{Version: "legacy/kb@3", Path: "/kb/"})
	must(t, err)
	var names []string
	for _, en := range tree.Entries {
		names = append(names, en.Name)
	}
	sort.Strings(names)
	if strings.Join(names, ",") != "a.md,d.md,link" {
		t.Fatalf("tree at 3: %v", names)
	}
	// main is untouched
	if f := e.read(e.admin, "main", "/kb/a.md"); f.Exists {
		t.Fatal("main should not have imported files")
	}

	// changeset fields
	cs, err := e.svc.ChangesetsSince(e.ctx, "legacy/kb", 1, "", 1)
	must(t, err)
	c2 := cs[0]
	if c2.Kind != core.ChangesetImport || c2.By.Author != "import:ann@example.com" || c2.By.ActorKind != core.ActorImport ||
		c2.By.AuthorName != "Ann <dev>" || c2.Message != "c2 subject\n\nbody line" || c2.By.KeyID != "" ||
		!c2.CreatedAt.Equal(time.Date(2026, 1, 2, 5, 5, 5, 0, time.UTC)) || len(c2.Files) != 3 {
		t.Fatalf("c2 %+v", c2)
	}

	// idempotent through git_map
	again, err := e.svc.AppendImported(e.ctx, e.admin, e.imported("c2", []string{"c1"}))
	must(t, err)
	if again.Seq != 2 || again.Hash != c2.Hash {
		t.Fatalf("again %+v", again)
	}
	// a side commit cannot be appended
	_, err = e.svc.AppendImported(e.ctx, e.admin, e.imported("s1", []string{"c3"}))
	wantCode(t, err, apierr.AlreadyExists)
	// parent must be the head
	_, err = e.svc.AppendImported(e.ctx, e.admin, e.imported("c4", []string{"c2"}, addFile("/kb/e.md", e.blob("e"), core.ModeFile)))
	wantCode(t, err, apierr.InvalidArgument)
	_, err = e.svc.AppendImported(e.ctx, e.admin, e.imported("c4", nil))
	wantCode(t, err, apierr.InvalidArgument)
	// content must be stored first; paths must be inside the repo
	missing := h("never stored")
	_, err = e.svc.AppendImported(e.ctx, e.admin, e.imported("c4", []string{"c3"}, addFile("/kb/e.md", &missing, core.ModeFile)))
	wantCode(t, err, apierr.BlobMissing)
	_, err = e.svc.AppendImported(e.ctx, e.admin, e.imported("c4", []string{"c3"}, addFile("/ops/e.md", e.blob("e"), core.ModeFile)))
	wantCode(t, err, apierr.InvalidPath)
	_, err = e.svc.AppendImported(e.ctx, e.admin, e.imported("c4", []string{"c3"}, core.ImportedFile{Path: "/kb/nope", Op: core.OpDelete}))
	wantCode(t, err, apierr.InvalidArgument)
	a := e.agent("/kb/")
	_, err = e.svc.AppendImported(e.ctx, a, e.imported("c4", []string{"c3"}))
	wantCode(t, err, apierr.OpForbidden)
	// an empty commit is a changeset with no files
	empty, err := e.svc.AppendImported(e.ctx, e.admin, e.imported("c4", []string{"c3"}))
	must(t, err)
	if empty.Seq != 4 {
		t.Fatalf("empty %+v", empty)
	}

	// git_map and git_commits
	for sha, want := range map[string]core.GitResolution{
		"c2": {Ref: "legacy/kb", Seq: 2, Relation: core.GitOneToOne},
		"s1": {Ref: "legacy/kb", Seq: 3, Relation: core.GitSideMerge},
	} {
		s := fakeSHA(sha)
		got, err := e.svc.ResolveGit(e.ctx, e.admin, "kb", shaHex(s))
		must(t, err)
		if got.Ref != want.Ref || got.Seq != want.Seq || got.Relation != want.Relation {
			t.Fatalf("resolve %s: %+v", sha, got)
		}
	}
	var n int
	must(t, e.pool.QueryRow(e.ctx, `SELECT count(*) FROM git_commits`).Scan(&n))
	if n != 5 { // c1 c2 c3 c4 s1
		t.Fatalf("git_commits %d", n)
	}
	var msg, extra []byte
	var tz int16
	var parents [][]byte
	must(t, e.pool.QueryRow(e.ctx, `SELECT message, extra_headers, committer_tz, parents FROM git_commits WHERE git_sha = $1`, shaBytes("c3")).
		Scan(&msg, &extra, &tz, &parents))
	if string(msg) != "c3 subject  \r\n\r\nbody line\n" || extra != nil || tz != -300 || len(parents) != 2 {
		t.Fatalf("raw c3: %q %q %d %d", msg, extra, tz, len(parents))
	}
	must(t, e.pool.QueryRow(e.ctx, `SELECT extra_headers FROM git_commits WHERE git_sha = $1`, shaBytes("s1")).Scan(&extra))
	if string(extra) != "gpgsig x\n" {
		t.Fatalf("side extra %q", extra)
	}

	// the legacy line's chain verifies
	rep, err := e.svc.VerifyAudit(e.ctx, e.admin, core.VerifyOptions{})
	must(t, err)
	if !rep.OK {
		t.Fatalf("verify %+v", rep.FirstFailure)
	}
}

func TestImportSnapshotToMain(t *testing.T) {
	e := newEnv(t)
	e.importChain()
	cfg := "retention:\n  - paths: [\"state/**\"]\n    keep_versions: 3\n"
	_, err := e.svc.AppendImported(e.ctx, e.admin, e.imported("c4", []string{"c3"}, addFile("/kb/.hum/merge.yaml", e.blob(cfg), core.ModeFile)))
	must(t, err)
	// someone wrote under /kb/ on main before the snapshot
	a := e.agent("/kb/")
	e.commit(a, put("/kb/a.md", "other\n"), put("/kb/old.md", "old\n"))

	_, err = e.svc.SnapshotToMain(e.ctx, a, "kb", fakeSHA("c4"))
	wantCode(t, err, apierr.OpForbidden)
	_, err = e.svc.SnapshotToMain(e.ctx, e.admin, "kb", fakeSHA("c2"))
	wantCode(t, err, apierr.InvalidArgument)
	snap, err := e.svc.SnapshotToMain(e.ctx, e.admin, "kb", fakeSHA("c4"))
	must(t, err)
	if snap.Ref != "main" || snap.Seq != 2 {
		t.Fatalf("snapshot %+v", snap)
	}
	if f := e.read(a, "main", "/kb/a.md"); string(f.Content) != "a2\n" {
		t.Fatalf("a.md %+v", f)
	}
	if f := e.read(a, "main", "/kb/old.md"); f.Exists {
		t.Fatal("old.md should be gone: main now equals the legacy head")
	}
	if f := e.read(a, "main", "/kb/link"); f.Mode != core.ModeSymlink {
		t.Fatalf("link %+v", f)
	}
	tree, err := e.svc.ListTree(e.ctx, a, core.ListTreeRequest{Version: "main", Path: "/kb/"})
	must(t, err)
	var names []string
	for _, en := range tree.Entries {
		names = append(names, en.Name)
	}
	sort.Strings(names)
	if strings.Join(names, ",") != ".hum,a.md,d.md,link" {
		t.Fatalf("main tree %v", names)
	}
	cs, err := e.svc.ChangesetsSince(e.ctx, "main", 1, "", 1)
	must(t, err)
	if cs[0].Kind != core.ChangesetImport || cs[0].By.ActorKind != core.ActorImport || cs[0].By.Author != "user:root" || len(cs[0].Files) != 5 {
		t.Fatalf("snapshot changeset %+v", cs[0])
	}
	// the snapshot's .hum/merge.yaml is compiled like a merge
	set, err := e.svc.RetentionRulesAt(e.ctx, "kb", 2)
	must(t, err)
	if set.SourceSeq != 2 || len(set.Rules) != 1 {
		t.Fatalf("rules %+v", set)
	}
	// cutover and export anchor (12.12 item 1)
	repos, err := e.svc.ListRepos(e.ctx, e.admin)
	must(t, err)
	r := repos[0]
	if r.CutoverSeq != 2 || r.LastExportedSeq != 2 || r.LastExportedSHA == nil || *r.LastExportedSHA != fakeSHA("c4") {
		t.Fatalf("repo %+v", r)
	}
	if next, err := e.svc.ChangesetsSince(e.ctx, "main", r.LastExportedSeq, "/kb/", 0); err != nil || len(next) != 0 {
		t.Fatalf("nothing to export yet: %v %v", next, err)
	}
	// the legacy line is unfrozen; the source head still resolves to it (12.12 item 2)
	refs, err := e.svc.Refs(e.ctx, e.admin)
	must(t, err)
	for _, ref := range refs {
		if ref.Name == "legacy/kb" && (ref.Frozen || ref.HeadSeq != 4) {
			t.Fatalf("legacy %+v", ref)
		}
	}
	got, err := e.svc.ResolveGit(e.ctx, e.admin, "kb", shaHex(fakeSHA("c4")))
	must(t, err)
	if got.Ref != "legacy/kb" || got.Seq != 4 {
		t.Fatalf("resolve head %+v", got)
	}
	// idempotent for the same head; a different head is refused
	again, err := e.svc.SnapshotToMain(e.ctx, e.admin, "kb", fakeSHA("c4"))
	must(t, err)
	if again != snap {
		t.Fatalf("again %+v", again)
	}
	_, err = e.svc.SnapshotToMain(e.ctx, e.admin, "kb", fakeSHA("c3"))
	wantCode(t, err, apierr.AlreadyExists)
	// EnsureLegacyRef after the cutover does not freeze again
	ref, err := e.svc.EnsureLegacyRef(e.ctx, e.admin, "kb")
	must(t, err)
	if ref.Frozen {
		t.Fatal("legacy line frozen again after cutover")
	}
	rep, err := e.svc.VerifyAudit(e.ctx, e.admin, core.VerifyOptions{})
	must(t, err)
	if !rep.OK {
		t.Fatalf("verify %+v", rep.FirstFailure)
	}
}

// Issue #104: SnapshotToMain records the import source in repos.remote_url
// and default_branch; empty fields never overwrite what is stored.
func TestSnapshotRecordsImportSource(t *testing.T) {
	e := newEnv(t)
	e.importChain()
	source := func() (string, string) {
		t.Helper()
		repos, err := e.svc.ListRepos(e.ctx, e.admin)
		must(t, err)
		return repos[0].RemoteURL, repos[0].DefaultBranch
	}

	// Old callers (no source) leave both columns NULL.
	snap, err := e.svc.SnapshotToMain(e.ctx, e.admin, "kb", fakeSHA("c3"))
	must(t, err)
	if u, b := source(); u != "" || b != "" {
		t.Fatalf("no source given, got %q %q", u, b)
	}
	// Re-snapshotting the same head returns the existing snapshot and still
	// records the source.
	again, err := e.svc.SnapshotToMain(e.ctx, e.admin, "kb", fakeSHA("c3"), core.ImportSource{RemoteURL: "/srv/git/kb.git", SourceBranch: "master"})
	must(t, err)
	if again != snap {
		t.Fatalf("again %+v, want %+v", again, snap)
	}
	if u, b := source(); u != "/srv/git/kb.git" || b != "master" {
		t.Fatalf("recorded %q %q", u, b)
	}
	// Empty fields keep the stored values.
	_, err = e.svc.SnapshotToMain(e.ctx, e.admin, "kb", fakeSHA("c3"), core.ImportSource{})
	must(t, err)
	_, err = e.svc.SnapshotToMain(e.ctx, e.admin, "kb", fakeSHA("c3"))
	must(t, err)
	if u, b := source(); u != "/srv/git/kb.git" || b != "master" {
		t.Fatalf("empty source overwrote: %q %q", u, b)
	}
	_, err = e.svc.SnapshotToMain(e.ctx, e.admin, "kb", fakeSHA("c3"), core.ImportSource{SourceBranch: "trunk"})
	must(t, err)
	if u, b := source(); u != "/srv/git/kb.git" || b != "trunk" {
		t.Fatalf("branch only: %q %q", u, b)
	}
	_, err = e.svc.SnapshotToMain(e.ctx, e.admin, "kb", fakeSHA("c3"), core.ImportSource{RemoteURL: "https://git.example.com/kb.git"})
	must(t, err)
	if u, b := source(); u != "https://git.example.com/kb.git" || b != "trunk" {
		t.Fatalf("url only: %q %q", u, b)
	}
	// A refused snapshot writes nothing (same transaction).
	_, err = e.svc.SnapshotToMain(e.ctx, e.admin, "kb", fakeSHA("c2"), core.ImportSource{RemoteURL: "/elsewhere", SourceBranch: "other"})
	wantCode(t, err, apierr.AlreadyExists)
	if u, b := source(); u != "https://git.example.com/kb.git" || b != "trunk" {
		t.Fatalf("refused snapshot wrote %q %q", u, b)
	}
	// At most one source.
	_, err = e.svc.SnapshotToMain(e.ctx, e.admin, "kb", fakeSHA("c3"), core.ImportSource{}, core.ImportSource{})
	wantCode(t, err, apierr.InvalidArgument)
}
