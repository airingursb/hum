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
