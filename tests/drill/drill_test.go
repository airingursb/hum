// Package drill_test is the restore drill of design 16.3 (issue #116), run
// as a test: it builds a history with some weight, then goes through the
// monthly drill on it and writes a drill report.
//
//  1. logical export of the source database (backup.Export);
//  2. restore into a new, migrated, empty schema (backup.Restore), which also
//     recomputes path_versions / dir_versions;
//  3. verify.Run on the restored database, Full and every version of every
//     line (the same run on the source, to tell a bad source from a bad
//     restore); it must be all green;
//  4. a git bundle of every repo from the source and from the restored
//     database with the same committer, at the repo's highest level (the
//     way tools/humbundle decides it), under backup/bundles/l{level}/; the
//     head commits must be equal;
//  5. read the restored database's bundle back by repo, level and day
//     (gitbridge.OpenRepoBundle), clone it with plain git and compare the
//     tree of every commit that stands for a hum version with that version
//     read back through the restored hum; then check that a bundle under the
//     key from before levels (backup/bundles/<repo>/<day>.bundle) is still
//     read back.
//
// Content is stored at two levels: the object store is a store.LevelRouter
// (OpenLevelRouter) on a main directory with level 2 in a directory of its
// own, and before the export every blob that only kb refers to is moved to
// level 2 (its blobs row and its object; restrictRepo). So kb's highest
// level is 2 and the other repos' is the default level 1: verify reads kb's
// content from the level 2 directory, kb's bundle is stored under
// backup/bundles/l2/ in that directory and nowhere in the main one, the
// other repos' bundles under backup/bundles/l1/ in the main directory and
// nowhere in the level 2 one, and both are read back from where they are.
//
// Each step's time, row counts, object counts and bundle sizes go into a
// JSON and a Markdown report under t.TempDir() (and, to keep them, under the
// directory given with -drill.out or $HUM_DRILL_OUT); the summary is logged
// with t.Logf. At the end the drill corrupts one interval row of the restored
// database and checks that verify reports it, so a green drill is not a
// verify that cannot fail.
//
// Two sizes: by default (CI) a small history of 60 concurrent merges that
// runs in about 15 seconds; with HUM_DRILL_FULL=1 the full size of the
// monthly drill (8 agents × 40 = 320 concurrent merges, 330 in main). The
// drill calls the library functions (backup, verify, gitbridge); the flag
// wiring of tools/humbackup, tools/humverify and tools/humbundle is covered by
// their own tests and by the manual drill of docs/drill.md.
//
// Needs HUM_TEST_PG_DSN and a git binary; skipped without either, and with
// -short.
package drill_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/airingursb/hum/internal/api"
	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
	"github.com/airingursb/hum/internal/core/pgcore"
	gb "github.com/airingursb/hum/internal/gitbridge"
	"github.com/airingursb/hum/internal/merge"
	"github.com/airingursb/hum/internal/store"
	"github.com/airingursb/hum/internal/store/backup"
	"github.com/airingursb/hum/internal/store/pgtest"
	"github.com/airingursb/hum/internal/store/verify"
)

const (
	backupPrefix = "backups/hum"
	verifySeed   = 20261219
)

// scale is the size of the generated history: workers concurrent agents,
// each merging mergesPerWorker times.
type scale struct {
	Name            string `json:"name"`
	Workers         int    `json:"workers"`
	MergesPerWorker int    `json:"merges_per_worker"`
}

var (
	smallScale = scale{Name: "small", Workers: 6, MergesPerWorker: 10} // CI: 60 concurrent merges
	fullScale  = scale{Name: "full", Workers: 8, MergesPerWorker: 40}  // monthly drill: 320 concurrent merges
)

// drillScale is fullScale with HUM_DRILL_FULL=1, smallScale otherwise.
func drillScale() scale {
	if os.Getenv("HUM_DRILL_FULL") == "1" {
		return fullScale
	}
	return smallScale
}

// committer is the export identity; source and restored bundles use the same.
var committer = gb.Identity{Name: "hum", Email: "hum@noreply.example.com"}

var repoNames = []string{"kb", "app", "edge"} // edge is imported from git

// restrictedRepo's own content is moved to restrictedLevel before the
// export (restrictRepo); restrictedLevel has a directory of its own in the
// drill's object store. The other repos stay at the default level, on the
// main directory.
const (
	restrictedRepo  = "kb"
	restrictedLevel = core.Level(2)
)

var drillOut = flag.String("drill.out", "", "also write the drill report into this directory (default $HUM_DRILL_OUT)")

// ---------------------------------------------------------------------------
// one hum database plus the services on it

type hum struct {
	t       *testing.T
	ctx     context.Context
	db      *pgtest.DB
	objects *store.LevelRouter
	svc     *pgcore.Service
	bridge  *gb.Bridge
	root    core.Caller
}

func newHum(t *testing.T, db *pgtest.DB, objects *store.LevelRouter) *hum {
	t.Helper()
	svc, err := pgcore.New(pgcore.Config{Pool: db.Pool, Objects: objects, Merger: merge.Merger{}})
	if err != nil {
		t.Fatal(err)
	}
	b := gb.New(svc, gb.Config{WorkDir: t.TempDir(), Committer: committer})
	return &hum{t: t, ctx: context.Background(), db: db, objects: objects, svc: svc, bridge: b}
}

// repoLevel is the level a bundle of repo is stored at, decided as
// tools/humbundle does (store.RepoLevel on the repo's prefix); the default
// level when the repo has no interval row.
func (h *hum) repoLevel(repo string) core.Level {
	h.t.Helper()
	var prefix string
	h.must(h.db.Pool.QueryRow(h.ctx, `SELECT prefix FROM repos WHERE name = $1`, repo).Scan(&prefix))
	level, err := store.RepoLevel(h.ctx, h.db.Pool, prefix, core.DefaultLevelConfig().Default)
	h.must(err)
	return level
}

// restrictRepo moves every blob that only repo's files refer to (interval
// rows of any line, open or closed) from the default level to level, the
// way a reclassify of the whole repo would leave it: the blobs row gets the
// new level and the object moves to the new level's key, which the router
// puts in that level's backend. Blobs that files of another repo refer to
// as well stay where they are. Returns how many blobs moved.
func (h *hum) restrictRepo(repo string, level core.Level) int {
	h.t.Helper()
	def := core.DefaultLevelConfig().Default
	var prefix string
	h.must(h.db.Pool.QueryRow(h.ctx, `SELECT prefix FROM repos WHERE name = $1`, repo).Scan(&prefix))
	like := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(prefix) + "%"
	rows, err := h.db.Pool.Query(h.ctx, `SELECT b.sha256, b.compression FROM blobs b
	  WHERE b.level = $2
	    AND EXISTS (SELECT 1 FROM path_versions pv JOIN paths p ON p.path_id = pv.path_id
	                WHERE pv.blob = b.sha256 AND p.path LIKE $1 ESCAPE '\')
	    AND NOT EXISTS (SELECT 1 FROM path_versions pv JOIN paths p ON p.path_id = pv.path_id
	                    WHERE pv.blob = b.sha256 AND p.path NOT LIKE $1 ESCAPE '\')
	    AND NOT EXISTS (SELECT 1 FROM blobs o WHERE o.sha256 = b.sha256 AND o.level <> b.level)
	  ORDER BY b.sha256`, like, int16(def))
	h.must(err)
	type blob struct {
		sum  core.Hash
		zstd bool
	}
	var move []blob
	for rows.Next() {
		var raw []byte
		var comp int16
		h.must(rows.Scan(&raw, &comp))
		var b blob
		copy(b.sum[:], raw)
		b.zstd = comp == 1
		move = append(move, b)
	}
	h.must(rows.Err())
	rows.Close()
	for _, b := range move {
		from, to := store.BlobKey(int16(def), b.sum, b.zstd), store.BlobKey(int16(level), b.sum, b.zstd)
		h.must(h.objects.Copy(h.ctx, from, to))
		tag, err := h.db.Pool.Exec(h.ctx, `UPDATE blobs SET level = $2 WHERE sha256 = $1 AND level = $3`, b.sum[:], int16(level), int16(def))
		h.must(err)
		if tag.RowsAffected() != 1 {
			h.t.Fatalf("restrict %s: blob %x: %d rows updated", repo, b.sum[:6], tag.RowsAffected())
		}
		h.must(h.objects.Delete(h.ctx, from))
	}
	return len(move)
}

func (h *hum) must(err error) {
	h.t.Helper()
	if err != nil {
		h.t.Fatal(err)
	}
}

func (h *hum) auth(secret string) core.Caller {
	h.t.Helper()
	c, err := h.svc.Authenticate(h.ctx, secret)
	h.must(err)
	return c
}

func (h *hum) key(name string, paths ...string) (core.Caller, string) {
	h.t.Helper()
	k, err := h.svc.IssueKey(h.ctx, h.root, core.IssueKeyRequest{Name: name, Kind: core.KeyService, Paths: paths,
		Ops: []core.Op{core.OpRead, core.OpWrite, core.OpMerge}})
	h.must(err)
	return h.auth(k.Secret), k.Secret
}

func hashOf(s string) *core.Hash { x := core.Hash(sha256.Sum256([]byte(s))); return &x }

func add(p, content string) core.Change {
	return core.Change{Path: p, Op: core.OpAdd, Content: []byte(content)}
}

func modify(p, old, content string) core.Change {
	return core.Change{Path: p, Op: core.OpModify, BaseBlob: hashOf(old), Content: []byte(content)}
}

func del(p, old string) core.Change {
	return core.Change{Path: p, Op: core.OpDelete, BaseBlob: hashOf(old)}
}

func chmod(p, old string, m core.Mode) core.Change {
	return core.Change{Path: p, Op: core.OpChmod, BaseBlob: hashOf(old), Mode: m}
}

func (h *hum) draft(c core.Caller, title string, ch ...core.Change) (string, int) {
	h.t.Helper()
	d, err := h.svc.OpenDraft(h.ctx, c, core.OpenDraftRequest{Title: title})
	h.must(err)
	r, err := h.svc.WriteChanges(h.ctx, c, core.WriteChangesRequest{DraftID: d.Draft.ID, Changes: ch})
	h.must(err)
	return d.Draft.ID, r.Rev
}

// mergeRetry merges a draft, merging again on REF_MOVED as clients do (7.4).
func (h *hum) mergeRetry(c core.Caller, id string, rev int) (int64, error) {
	for try := 0; ; try++ {
		m, err := h.svc.Merge(h.ctx, c, core.MergeRequest{DraftID: id, Rev: rev})
		var ce *core.Error
		if err != nil && errors.As(err, &ce) && ce.Code == apierr.RefMoved && try < 50 {
			continue
		}
		return m.Seq, err
	}
}

func (h *hum) commit(c core.Caller, title string, ch ...core.Change) int64 {
	h.t.Helper()
	id, rev := h.draft(c, title, ch...)
	seq, err := h.mergeRetry(c, id, rev)
	if err != nil {
		h.t.Fatalf("merge %q: %v", title, err)
	}
	return seq
}

// file is one file of a version read through the read path.
type file struct {
	blob core.Hash
	mode core.Mode
}

// walk lists every file under dir at version through ListTree.
func (h *hum) walk(version, dir string) map[string]file {
	h.t.Helper()
	out := map[string]file{}
	var rec func(dir string)
	rec = func(dir string) {
		cursor := ""
		for {
			p, err := h.svc.ListTree(h.ctx, h.root, core.ListTreeRequest{Version: version, Path: dir,
				Page: core.Page{Cursor: cursor, Limit: core.MaxPageLimit}})
			var ce *core.Error
			if errors.As(err, &ce) && ce.Code == apierr.NotFound && dir != "/" {
				return // the repo directory does not exist at this version
			}
			h.must(err)
			for _, e := range p.Entries {
				if e.Type == core.EntryDir {
					rec(dir + e.Name + "/")
				} else {
					out[dir+e.Name] = file{e.Blob, e.Mode}
				}
			}
			if p.NextCursor == "" {
				return
			}
			cursor = p.NextCursor
		}
	}
	rec(dir)
	return out
}

func (h *hum) refs() map[string]int64 {
	h.t.Helper()
	refs, err := h.svc.Refs(h.ctx, h.root)
	h.must(err)
	out := map[string]int64{}
	for _, r := range refs {
		out[r.Name] = r.HeadSeq
	}
	return out
}

func (h *hum) count(table string) int64 {
	h.t.Helper()
	var n int64
	h.must(h.db.Pool.QueryRow(h.ctx, `SELECT count(*) FROM `+table).Scan(&n))
	return n
}

// tableDigest is a stable digest of a table's rows.
func (h *hum) tableDigest(table string) string {
	h.t.Helper()
	var n int64
	var sum string
	h.must(h.db.Pool.QueryRow(h.ctx, `SELECT count(*), COALESCE(md5(string_agg(x, E'\n' ORDER BY x)), '')
	  FROM (SELECT row_to_json(t)::text AS x FROM `+table+` t) s`).Scan(&n, &sum))
	return fmt.Sprintf("%d rows md5 %s", n, sum)
}

// gitSHA1s maps every registered blob's sha256 to its git blob id.
func (h *hum) gitSHA1s() map[core.Hash]string {
	h.t.Helper()
	rows, err := h.db.Pool.Query(h.ctx, `SELECT sha256, git_sha1 FROM blobs`)
	h.must(err)
	defer rows.Close()
	out := map[core.Hash]string{}
	for rows.Next() {
		var s, g []byte
		h.must(rows.Scan(&s, &g))
		var k core.Hash
		copy(k[:], s)
		out[k] = hex.EncodeToString(g)
	}
	h.must(rows.Err())
	return out
}

// ---------------------------------------------------------------------------
// plain git

func gitEnv() []string {
	return []string{
		"PATH=" + os.Getenv("PATH"), "HOME=" + os.TempDir(),
		"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + os.DevNull, "LC_ALL=C",
		"GIT_AUTHOR_NAME=Ada Example", "GIT_AUTHOR_EMAIL=ada@example.com",
		"GIT_COMMITTER_NAME=Ada Example", "GIT_COMMITTER_EMAIL=ada@example.com",
	}
}

func gitRun(t *testing.T, dir, date string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = gitEnv()
	if date != "" {
		cmd.Env = append(cmd.Env, "GIT_AUTHOR_DATE="+date, "GIT_COMMITTER_DATE="+date)
	}
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		t.Fatalf("git %s: %v: %s", strings.Join(args, " "), err, errb.String())
	}
	return strings.TrimRight(out.String(), "\n")
}

// source is the git repo the edge repo is imported from.
type source struct {
	t    *testing.T
	dir  string
	tick int64
}

func (s *source) git(args ...string) string {
	s.tick += 60
	return gitRun(s.t, s.dir, strconv.FormatInt(s.tick, 10)+" +0800", args...)
}

func (s *source) write(path, content string, mode os.FileMode) {
	p := filepath.Join(s.dir, path)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		s.t.Fatal(err)
	}
	os.Remove(p)
	if err := os.WriteFile(p, []byte(content), mode); err != nil {
		s.t.Fatal(err)
	}
}

func (s *source) commit(msg string) {
	s.git("add", "-A")
	s.git("commit", "-q", "--allow-empty", "-m", msg)
}

// buildSource makes a git history with a side branch merged twice, an
// executable, a symlink, a deep path, a non-ASCII path, CRLF, binary and
// empty files, a case-only rename and a run of plain commits.
func buildSource(t *testing.T) *source {
	t.Helper()
	s := &source{t: t, dir: t.TempDir(), tick: 1700000000}
	s.git("init", "-q", "-b", "main")
	s.write("README.md", "# edge\n", 0o644)
	s.write("src/main.go", "package main\n", 0o644)
	s.write("docs/guide.md", "guide 0\n", 0o644)
	s.commit("init")

	s.git("checkout", "-q", "-b", "side")
	s.write("side.txt", "side 1\n", 0o644)
	s.commit("side 1")
	s.write("side.txt", "side 2\n", 0o644)
	s.commit("side 2")
	s.git("checkout", "-q", "main")
	s.write("src/main.go", "package main\n\nfunc main() {}\n", 0o644)
	s.commit("main moves on")
	s.git("merge", "-q", "--no-ff", "-m", "Merge side", "side")

	s.write("tools/run.sh", "#!/bin/sh\necho hi\n", 0o755)
	s.write("a/b/c/d/e/f/deep.md", "deep\n", 0o644)
	s.write("文档/说明 文件.md", "中文\n", 0o644)
	s.write("crlf.txt", "one\r\ntwo\r\n", 0o644)
	s.write("empty.txt", "", 0o644)
	s.write("bin/blob.dat", "\x00\x01\x02\xff\xfe\x00tail", 0o644)
	if err := os.Symlink("README.md", filepath.Join(s.dir, "link")); err != nil {
		t.Fatal(err)
	}
	s.commit("content edge cases")

	s.git("checkout", "-q", "side")
	s.write("side.txt", "side 3\n", 0o644)
	s.write("side/extra.md", "extra\n", 0o644)
	s.commit("side 3")
	s.git("checkout", "-q", "main")
	s.git("merge", "-q", "--no-ff", "-m", "Merge side again", "side")

	for i := 1; i <= 8; i++ {
		s.write("docs/guide.md", fmt.Sprintf("guide %d\n", i), 0o644)
		s.write(fmt.Sprintf("docs/ch%02d.md", i), fmt.Sprintf("chapter %d\n", i), 0o644)
		s.commit(fmt.Sprintf("docs: chapter %d", i))
	}
	s.git("mv", "README.md", "Readme.md")
	s.git("rm", "-q", "link")
	if err := os.Symlink("Readme.md", filepath.Join(s.dir, "link")); err != nil {
		t.Fatal(err)
	}
	s.commit("rename README.md to Readme.md")
	return s
}

// ---------------------------------------------------------------------------
// the history

// history is what the drill needs to know about the generated history.
type history struct {
	rootSecret, aSecret, bSecret, revokedSecret string
	exportRemote                                string
	merges                                      int // merges in main, all repos
	concurrent                                  int // of which concurrent
	retries                                     int // REF_MOVED retries during the concurrent ones
	openDrafts, conflictDrafts                  int
	webhookID                                   string
	importResult                                gb.ImportResult
}

func buildHistory(t *testing.T, h *hum, sc scale) history {
	t.Helper()
	ctx := h.ctx
	var hs history
	issued, err := h.svc.Bootstrap(ctx, core.BootstrapRequest{Principal: "user:root", AuthorName: "Root", AuthorEmail: "root@example.com", Name: "root"})
	h.must(err)
	hs.rootSecret = issued.Secret
	h.root = h.auth(hs.rootSecret)

	// edge: imported from git, with an export remote holding that history
	src := buildSource(t)
	hs.exportRemote = filepath.Join(t.TempDir(), "edge-export.git")
	gitRun(t, filepath.Dir(hs.exportRemote), "", "clone", "-q", "--bare", src.dir, hs.exportRemote)
	for _, r := range repoNames {
		req := core.CreateRepoRequest{Name: r}
		if r == "edge" {
			req.ExportRemote = hs.exportRemote
		}
		_, err := h.svc.CreateRepo(ctx, h.root, req)
		h.must(err)
	}
	imp, err := h.bridge.Import(ctx, h.root, gb.ImportRequest{Repo: "edge", RemoteURL: src.dir})
	if err != nil {
		t.Fatalf("import: %v", err)
	}
	if imp.TreeMismatches != 0 || imp.SideCommitsMapped == 0 || imp.LegacyRef == "" {
		t.Fatalf("import %+v", imp)
	}
	hs.importResult = imp

	a, aSecret := h.key("agent-a", "/kb/", "/app/", "/edge/")
	b, bSecret := h.key("agent-b", "/kb/")
	hs.aSecret, hs.bSecret = aSecret, bSecret

	// a merge config (admin only), a few sequential edits, including the
	// imported files
	h.commit(h.root, "merge config", add("/app/.hum/merge.yaml", "rules:\n  - paths: [\"**/*.log\"]\n    strategy: append\n"),
		add("/app/main.go", "package main\n"), add("/app/run.sh", "#!/bin/sh\n"))
	h.commit(a, "kb start", add("/kb/x.md", "base\n"), add("/kb/deep/a/b/c.md", "c\n"), add("/kb/shared.md", "shared\n"))
	h.commit(a, "app exec", chmod("/app/run.sh", "#!/bin/sh\n", core.ModeExec), modify("/app/main.go", "package main\n", "package main\n\nfunc main() {}\n"))
	h.commit(a, "edge edits", modify("/edge/Readme.md", "# edge\n", "# edge\n\nedited in hum\n"), del("/edge/empty.txt", ""),
		chmod("/edge/docs/guide.md", "guide 8\n", core.ModeExec), add("/edge/hum/new.md", "new in hum\n"))
	h.commit(b, "kb case", add("/kb/Readme.md", "r\n"))
	h.commit(b, "kb case 2", del("/kb/Readme.md", "r\n"))
	h.commit(b, "kb case 3", add("/kb/README.md", "r\n"), del("/kb/deep/a/b/c.md", "c\n"))
	hs.merges = 7

	// a first export of edge and of kb, so the bundles rebuild commits the
	// export already recorded (the anchor check)
	if _, err := h.bridge.Export(ctx, h.root, gb.ExportRequest{Repo: "edge", Push: true}); err != nil {
		t.Fatalf("export edge: %v", err)
	}
	kbRemote := filepath.Join(t.TempDir(), "kb-export.git")
	gitRun(t, filepath.Dir(kbRemote), "", "init", "-q", "--bare", kbRemote)
	if _, err := h.bridge.Export(ctx, h.root, gb.ExportRequest{Repo: "kb", Push: true, Remote: kbRemote}); err != nil {
		t.Fatalf("export kb: %v", err)
	}

	// concurrent merges: every worker owns its files, spread over the repos
	var wg sync.WaitGroup
	var mu sync.Mutex
	errs := make(chan error, sc.Workers)
	for i := 0; i < sc.Workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			c := a
			repos := repoNames
			if i%4 == 3 {
				c, repos = b, []string{"kb"}
			}
			type state struct {
				content string
				exec    bool
			}
			files := map[string]*state{}
			var names []string // creation order, for deterministic picks
			for j := 0; j < sc.MergesPerWorker; j++ {
				repo := repos[(i+j)%len(repos)]
				var ch []core.Change
				var mine []string
				for _, n := range names {
					if files[n] != nil && strings.HasPrefix(n, "/"+repo+"/") {
						mine = append(mine, n)
					}
				}
				switch {
				case j%5 == 4 && len(mine) > 1:
					p := mine[j%len(mine)]
					ch = append(ch, del(p, files[p].content))
					files[p] = nil
				case j%7 == 5 && len(mine) > 0 && !files[mine[0]].exec:
					p := mine[0]
					ch = append(ch, chmod(p, files[p].content, core.ModeExec))
					files[p].exec = true
				case j%3 == 1 && len(mine) > 0:
					p := mine[len(mine)-1]
					next := fmt.Sprintf("%sworker %d step %d\n", files[p].content, i, j)
					ch = append(ch, modify(p, files[p].content, next))
					files[p].content = next
				default:
					for k := 0; k <= j%3; k++ {
						p := fmt.Sprintf("/%s/w%d/d%d/s%d/f%d-%d.md", repo, i, j%4, k, j, k)
						body := fmt.Sprintf("worker %d step %d file %d\n", i, j, k)
						if k == 2 {
							body = "same content in many files\n"
						}
						ch = append(ch, add(p, body))
						files[p] = &state{content: body}
						names = append(names, p)
					}
				}
				d, err := h.svc.OpenDraft(ctx, c, core.OpenDraftRequest{Title: fmt.Sprintf("w%d #%d", i, j)})
				if err != nil {
					errs <- err
					return
				}
				r, err := h.svc.WriteChanges(ctx, c, core.WriteChangesRequest{DraftID: d.Draft.ID, Changes: ch})
				if err != nil {
					errs <- fmt.Errorf("w%d #%d write: %w", i, j, err)
					return
				}
				for try := 0; ; try++ {
					_, err := h.svc.Merge(ctx, c, core.MergeRequest{DraftID: d.Draft.ID, Rev: r.Rev})
					var ce *core.Error
					if err != nil && errors.As(err, &ce) && ce.Code == apierr.RefMoved && try < 50 {
						mu.Lock()
						hs.retries++
						mu.Unlock()
						continue
					}
					if err != nil {
						errs <- fmt.Errorf("w%d #%d merge: %w", i, j, err)
						return
					}
					break
				}
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent merge: %v", err)
	}
	hs.concurrent = sc.Workers * sc.MergesPerWorker
	hs.merges += hs.concurrent

	// after the concurrent load: more edge history on top of the export
	h.commit(a, "edge after", add("/edge/hum/after.md", "after\n"), modify("/edge/docs/ch01.md", "chapter 1\n", "chapter one\n"))
	h.commit(a, "kb after", modify("/kb/x.md", "base\n", "base 2\n"))
	hs.merges += 2

	// open drafts: one with content, a conflicted one, an abandoned one
	h.draft(a, "open", add("/kb/wip.md", "wip\n"), modify("/kb/x.md", "base 2\n", "wip x\n"), add("/edge/hum/wip.md", "wip\n"))
	hs.openDrafts++
	da, ra := h.draft(a, "A", modify("/kb/shared.md", "shared\n", "mine a\n"))
	db, rb := h.draft(b, "B", modify("/kb/shared.md", "shared\n", "mine b\n"))
	_, err = h.svc.Merge(ctx, a, core.MergeRequest{DraftID: da, Rev: ra})
	h.must(err)
	hs.merges++
	_, err = h.svc.Merge(ctx, b, core.MergeRequest{DraftID: db, Rev: rb})
	var ce *core.Error
	if !errors.As(err, &ce) || ce.Code != apierr.MergeConflict {
		t.Fatalf("want MERGE_CONFLICT, got %v", err)
	}
	hs.conflictDrafts++
	gone, _ := h.draft(b, "gone", add("/kb/gone.md", "g\n"))
	_, err = h.svc.Abandon(ctx, b, gone, nil)
	h.must(err)

	// a revoked key
	kr, err := h.svc.IssueKey(ctx, h.root, core.IssueKeyRequest{Name: "leaked", Kind: core.KeyService, Paths: []string{"/kb/"}, Ops: []core.Op{core.OpRead}})
	h.must(err)
	hs.revokedSecret = kr.Secret
	_, err = h.svc.RevokeKey(ctx, h.root, kr.Info.KeyID, "leaked", nil)
	h.must(err)

	// a webhook
	ev, err := store.NewEventsAPI(store.EventsAPIConfig{Store: store.NewEventStore(h.db.Pool), Secrets: store.PlainSecrets{}})
	h.must(err)
	wh, err := ev.CreateWebhook(ctx, h.root, api.CreateWebhookRequest{URL: "https://hooks.example.com/hum",
		Types: []core.EventType{core.EventChangesetMerged}, Prefixes: []string{"/kb/"}})
	h.must(err)
	hs.webhookID = wh.Webhook.HookID
	return hs
}

// ---------------------------------------------------------------------------
// the report

type step struct {
	Name    string  `json:"name"`
	Seconds float64 `json:"seconds"`
	OK      bool    `json:"ok"`
	Note    string  `json:"note,omitempty"`
}

type tableRows struct {
	Table    string `json:"table"`
	Mode     string `json:"mode,omitempty"`
	Exported int64  `json:"exported"`
	Bytes    int64  `json:"bytes"`
	Source   int64  `json:"source"`
	Restored int64  `json:"restored"`
	Same     bool   `json:"same"` // row-for-row digest equal
}

type verifyRun struct {
	DB      string  `json:"db"` // source or restored
	Ref     string  `json:"ref"`
	Checks  string  `json:"checks"`
	OK      bool    `json:"ok"`
	Summary string  `json:"summary"`
	Seconds float64 `json:"seconds"`
}

type bundlePair struct {
	Repo       string     `json:"repo"`
	Level      core.Level `json:"level"`
	Key        string     `json:"key"`         // the restored side's bundle
	Dir        string     `json:"dir"`         // the object directory that holds it: "main" or "level N"
	LegacyRead bool       `json:"legacy_read"` // an old-format key of the same bytes read back (5b)
	SourceHead string     `json:"source_head"`
	RestHead   string     `json:"restored_head"`
	Same       bool       `json:"same"`
	Seq        int64      `json:"seq"`
	Commits    int        `json:"commits"`
	SourceSize int64      `json:"source_size"`
	RestSize   int64      `json:"restored_size"`
	Imported   string     `json:"imported_head,omitempty"`
}

type cloneCheck struct {
	Repo       string `json:"repo"`
	Commits    int    `json:"commits"`     // in the clone
	Compared   int    `json:"compared"`    // trees compared with a hum version
	SideMerged int    `json:"side_merged"` // side commits: only git_map rows in hum, no tree to compare
	Files      int    `json:"files"`       // file entries compared over all versions
}

type report struct {
	StartedAt time.Time `json:"started_at"`
	OK        bool      `json:"ok"`
	History   struct {
		Scale          scale            `json:"scale"`
		Repos          []string         `json:"repos"`
		Lines          map[string]int64 `json:"lines"`
		Merges         int              `json:"merges"`
		Concurrent     int              `json:"concurrent"`
		RefMovedRetry  int              `json:"ref_moved_retries"`
		OpenDrafts     int              `json:"open_drafts"`
		ConflictDrafts int              `json:"conflict_drafts"`
		Imported       gb.ImportResult  `json:"imported"`
		ContentObjects int              `json:"content_objects"`
		ContentBytes   int64            `json:"content_bytes"`
		// RestrictedRepo's blobs moved to RestrictedLevel; of the content
		// objects above, RestrictedObjects are in that level's directory.
		RestrictedRepo    string     `json:"restricted_repo"`
		RestrictedLevel   core.Level `json:"restricted_level"`
		RestrictedBlobs   int        `json:"restricted_blobs"`
		RestrictedObjects int        `json:"restricted_objects"`
	} `json:"history"`
	Steps  []step `json:"steps"`
	Export struct {
		ID    string      `json:"id"`
		Files int         `json:"files"`
		Rows  int64       `json:"rows"`
		Bytes int64       `json:"bytes"`
		Rate  string      `json:"rate"`
		Table []tableRows `json:"tables"`
	} `json:"export"`
	Recomputed []tableRows  `json:"recomputed"` // path_versions, dir_versions
	Verify     []verifyRun  `json:"verify"`
	Bundles    []bundlePair `json:"bundles"`
	Clones     []cloneCheck `json:"clones"`
	ReadyAfter float64      `json:"ready_after_seconds"` // restore + verify of the restored db + first write
	Problems   []string     `json:"problems,omitempty"`
}

func (r *report) step(name string, start time.Time, ok bool, note string) float64 {
	s := time.Since(start).Seconds()
	r.Steps = append(r.Steps, step{Name: name, Seconds: round(s), OK: ok, Note: note})
	return s
}

func round(s float64) float64 { return float64(int64(s*1000+0.5)) / 1000 }

func (r *report) markdown() string {
	var b strings.Builder
	status := "通过"
	if !r.OK {
		status = "失败"
	}
	fmt.Fprintf(&b, "# 恢复演练记录\n\n- 开始：%s\n- 结论：%s\n- 从开始恢复到能读写：%.3f 秒（恢复 + 新库校验 + 第一次写入）\n\n",
		r.StartedAt.Format(time.RFC3339), status, r.ReadyAfter)
	h := r.History
	var lines []string
	for n, s := range h.Lines {
		lines = append(lines, fmt.Sprintf("%s@%d", n, s))
	}
	sort.Strings(lines)
	fmt.Fprintf(&b, "## 历史\n\n- 规模：%s（%d 个 agent × 每个 %d 笔）\n", h.Scale.Name, h.Scale.Workers, h.Scale.MergesPerWorker)
	fmt.Fprintf(&b, "- 仓：%s\n- 线：%s\n- 主线合入 %d 笔（并发 %d 笔，REF_MOVED 重试 %d 次）\n- 开着的草稿 %d 份，冲突草稿 %d 份\n- git 导入：%d 个提交，%d 个旁支提交，legacy 线 %s@%d\n- 内容对象 %d 个，共 %d 字节；其中 %s 仓独有的 %d 个移到级别 %d，级别 %d 目录里有 %d 个\n\n",
		strings.Join(h.Repos, ", "), strings.Join(lines, ", "), h.Merges, h.Concurrent, h.RefMovedRetry, h.OpenDrafts, h.ConflictDrafts,
		h.Imported.CommitsImported, h.Imported.SideCommitsMapped, h.Imported.LegacyRef, h.Imported.LegacyHeadSeq, h.ContentObjects, h.ContentBytes,
		h.RestrictedRepo, h.RestrictedBlobs, h.RestrictedLevel, h.RestrictedLevel, h.RestrictedObjects)
	b.WriteString("## 步骤\n\n| 步骤 | 耗时（秒） | 结果 | 说明 |\n|---|---:|---|---|\n")
	for _, s := range r.Steps {
		ok := "ok"
		if !s.OK {
			ok = "**失败**"
		}
		fmt.Fprintf(&b, "| %s | %.3f | %s | %s |\n", s.Name, s.Seconds, ok, s.Note)
	}
	fmt.Fprintf(&b, "\n## 逻辑导出\n\n导出 `%s`：%d 个文件，%d 行，%d 字节（%s）。\n\n| 表 | 方式 | 导出行数 | 字节 | 原库行数 | 新库行数 | 逐行一致 |\n|---|---|---:|---:|---:|---:|---|\n",
		r.Export.ID, r.Export.Files, r.Export.Rows, r.Export.Bytes, r.Export.Rate)
	for _, t := range append(append([]tableRows{}, r.Export.Table...), r.Recomputed...) {
		mode := t.Mode
		if mode == "" {
			mode = "重算"
		}
		fmt.Fprintf(&b, "| %s | %s | %d | %d | %d | %d | %v |\n", t.Table, mode, t.Exported, t.Bytes, t.Source, t.Restored, t.Same)
	}
	b.WriteString("\n## 校验\n\n| 库 | 线 | 检查 | 结果 | 耗时（秒） | 摘要 |\n|---|---|---|---|---:|---|\n")
	for _, v := range r.Verify {
		fmt.Fprintf(&b, "| %s | %s | %s | %v | %.3f | %s |\n", v.DB, v.Ref, v.Checks, v.OK, v.Seconds, strings.ReplaceAll(v.Summary, "|", "\\|"))
	}
	b.WriteString("\n## git bundle\n\n| 仓 | 级别 | 新库 bundle 键 | 所在目录 | 原库头提交 | 新库头提交 | 一致 | 最后涉及该仓的主线版本 | hum 生成的提交 | 原库 bundle 字节 | 新库 bundle 字节 | 旧格式键能读回 |\n|---|---:|---|---|---|---|---|---:|---:|---:|---:|---|\n")
	for _, p := range r.Bundles {
		fmt.Fprintf(&b, "| %s | %d | `%s` | %s | %s | %s | %v | %d | %d | %d | %d | %v |\n", p.Repo, p.Level, p.Key, p.Dir, p.SourceHead, p.RestHead, p.Same, p.Seq, p.Commits, p.SourceSize, p.RestSize, p.LegacyRead)
	}
	b.WriteString("\n## 从新库 bundle 克隆后逐版本比树\n\n| 仓 | 克隆里的提交 | 比过的版本 | 旁支提交（不比） | 比过的文件条目 |\n|---|---:|---:|---:|---:|\n")
	for _, c := range r.Clones {
		fmt.Fprintf(&b, "| %s | %d | %d | %d | %d |\n", c.Repo, c.Commits, c.Compared, c.SideMerged, c.Files)
	}
	if len(r.Problems) > 0 {
		b.WriteString("\n## 问题\n\n")
		for _, p := range r.Problems {
			fmt.Fprintf(&b, "- %s\n", p)
		}
	}
	return b.String()
}

func (r *report) problem(t *testing.T, format string, args ...any) {
	t.Helper()
	msg := fmt.Sprintf(format, args...)
	r.Problems = append(r.Problems, msg)
	t.Error(msg)
}

func (r *report) write(t *testing.T) {
	t.Helper()
	js, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	md := r.markdown()
	dirs := []string{t.TempDir()}
	d := *drillOut
	if d == "" {
		d = os.Getenv("HUM_DRILL_OUT")
	}
	if d != "" {
		dirs = append(dirs, d)
	}
	name := "drill-" + r.StartedAt.UTC().Format("20060102T150405Z")
	for _, d := range dirs {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, name+".json"), js, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, name+".md"), []byte(md), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Logf("drill report: %s.{json,md}", filepath.Join(d, name))
	}
}

func (r *report) logSummary(t *testing.T) {
	t.Helper()
	t.Logf("drill %s (%s scale): %d merges (%d concurrent), lines %v", map[bool]string{true: "OK", false: "FAILED"}[r.OK], r.History.Scale.Name,
		r.History.Merges, r.History.Concurrent, r.History.Lines)
	for _, s := range r.Steps {
		t.Logf("  %-28s %8.3fs  ok=%v  %s", s.Name, s.Seconds, s.OK, s.Note)
	}
	t.Logf("  export %d files, %d rows, %d bytes; content objects %d (%d bytes), %s: %d blobs moved to level %d, %d objects in its dir",
		r.Export.Files, r.Export.Rows, r.Export.Bytes, r.History.ContentObjects, r.History.ContentBytes,
		r.History.RestrictedRepo, r.History.RestrictedBlobs, r.History.RestrictedLevel, r.History.RestrictedObjects)
	for _, p := range r.Bundles {
		t.Logf("  bundle %-5s l%d %s in %s head %s same=%v size %d/%d commits %d legacy_read=%v", p.Repo, p.Level, p.Key, p.Dir, p.RestHead, p.Same, p.SourceSize, p.RestSize, p.Commits, p.LegacyRead)
	}
	for _, c := range r.Clones {
		t.Logf("  clone  %-5s %d commits, %d versions compared, %d side commits, %d file entries", c.Repo, c.Commits, c.Compared, c.SideMerged, c.Files)
	}
	t.Logf("  ready after %.3fs", r.ReadyAfter)
}

// contentObjects counts and sizes the content objects (blobs/...) in the
// local object directory.
func contentObjects(t *testing.T, root string) (int, int64) {
	t.Helper()
	var n int
	var size int64
	err := filepath.WalkDir(filepath.Join(root, "blobs"), func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Type().IsRegular() {
			info, err := d.Info()
			if err != nil {
				return err
			}
			n++
			size += info.Size()
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return n, size
}

// ---------------------------------------------------------------------------
// the drill

func TestRestoreDrill(t *testing.T) {
	if testing.Short() {
		t.Skip("restore drill skipped with -short")
	}
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git binary not installed")
	}
	ctx := context.Background()
	// the object store: a main directory, and restrictedLevel in a
	// directory of its own (HUM_FS_DIR plus storage.dir in the level config)
	objRoot, restrictedRoot := t.TempDir(), t.TempDir()
	objects, err := store.OpenLevelRouter(store.Levels{
		Config:  core.DefaultLevelConfig(),
		Storage: map[core.Level]store.LevelStorage{restrictedLevel: {Dir: restrictedRoot}},
	}, store.MainBackend{FSDir: objRoot})
	if err != nil {
		t.Fatal(err)
	}
	// dirOf names the object directory that holds key, as the report shows
	// it; "" when neither does, "both" when both do.
	dirOf := func(key string) string {
		var in []string
		for _, d := range []struct{ name, root string }{{"main", objRoot}, {fmt.Sprintf("level %d", restrictedLevel), restrictedRoot}} {
			if _, err := os.Stat(filepath.Join(d.root, filepath.FromSlash(key))); err == nil {
				in = append(in, d.name)
			} else if !errors.Is(err, fs.ErrNotExist) {
				t.Fatal(err)
			}
		}
		if len(in) == 2 {
			return "both"
		}
		return strings.Join(in, "")
	}
	src := newHum(t, pgtest.New(t), objects)

	rep := &report{StartedAt: time.Now().UTC()}
	defer func() {
		rep.OK = !t.Failed()
		rep.write(t)
		rep.logSummary(t)
	}()

	sc := drillScale()
	rep.History.Scale = sc
	start := time.Now()
	hs := buildHistory(t, src, sc)
	rep.History.Repos = repoNames
	rep.History.Lines = src.refs()
	rep.History.Merges, rep.History.Concurrent, rep.History.RefMovedRetry = hs.merges, hs.concurrent, hs.retries
	rep.History.OpenDrafts, rep.History.ConflictDrafts, rep.History.Imported = hs.openDrafts, hs.conflictDrafts, hs.importResult
	rep.History.RestrictedRepo, rep.History.RestrictedLevel = restrictedRepo, restrictedLevel
	rep.History.RestrictedBlobs = src.restrictRepo(restrictedRepo, restrictedLevel)
	mainObjs, mainBytes := contentObjects(t, objRoot)
	resObjs, resBytes := contentObjects(t, restrictedRoot)
	rep.History.ContentObjects, rep.History.ContentBytes = mainObjs+resObjs, mainBytes+resBytes
	rep.History.RestrictedObjects = resObjs
	rep.step("0 build history", start, true, fmt.Sprintf("%d merges, %d lines; %d %s blobs at level %d", hs.merges, len(rep.History.Lines),
		rep.History.RestrictedBlobs, restrictedRepo, restrictedLevel))
	if main := rep.History.Lines["main"]; main < int64(hs.merges) {
		t.Fatalf("main@%d after %d merges", main, hs.merges)
	}
	// the restricted repo's own content is at its level, in its directory
	// and only there; the main directory holds no object of that level
	if rep.History.RestrictedBlobs <= 0 || resObjs != rep.History.RestrictedBlobs {
		t.Fatalf("%s: %d blobs moved to level %d, %d objects in its directory; want the same, > 0",
			restrictedRepo, rep.History.RestrictedBlobs, restrictedLevel, resObjs)
	}
	if _, err := os.Stat(filepath.Join(objRoot, "blobs", fmt.Sprintf("l%d", restrictedLevel))); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("main directory has level %d blobs (stat: %v)", restrictedLevel, err)
	}
	var levelRows int64
	src.must(src.db.Pool.QueryRow(ctx, `SELECT count(*) FROM blobs WHERE level = $1`, int16(restrictedLevel)).Scan(&levelRows))
	if levelRows != int64(rep.History.RestrictedBlobs) {
		t.Fatalf("%d blobs rows at level %d, moved %d", levelRows, restrictedLevel, rep.History.RestrictedBlobs)
	}

	// 1. logical export
	start = time.Now()
	wm, err := backup.Export(ctx, src.db.Pool, objects, backupPrefix, backup.Watermark{})
	if err != nil {
		rep.step("1 export", start, false, err.Error())
		t.Fatalf("export: %v", err)
	}
	exportSecs := time.Since(start).Seconds()
	idx, err := backup.ReadIndex(ctx, objects, backupPrefix)
	src.must(err)
	if len(idx.Exports) != 1 || !idx.Exports[0].Full {
		t.Fatalf("index after one full export: %+v", idx)
	}
	manifest := readManifest(t, objects, backupPrefix+"/"+idx.Exports[0].ID+"/manifest.json")
	rep.Export.ID = manifest.ID
	rep.Export.Files = len(manifest.Tables) + 2 // tables + manifest + index
	for _, tf := range manifest.Tables {
		rep.Export.Rows += tf.Rows
		rep.Export.Bytes += tf.Size
		rep.Export.Table = append(rep.Export.Table, tableRows{Table: tf.Table, Mode: tf.Mode, Exported: tf.Rows, Bytes: tf.Size})
	}
	if exportSecs > 0 {
		rep.Export.Rate = fmt.Sprintf("%.0f rows/s", float64(rep.Export.Rows)/exportSecs)
	}
	if rep.Export.Rows <= 0 {
		rep.problem(t, "export wrote %d rows", rep.Export.Rows)
	}
	rep.step("1 export", start, true, fmt.Sprintf("%d rows, %d bytes, watermark main@%d audit %d", rep.Export.Rows, rep.Export.Bytes, wm.Refs[1], wm.AuditID))

	// 2. restore into a new migrated schema
	dst := newHum(t, pgtest.New(t), objects)
	start = time.Now()
	if err := backup.Restore(ctx, dst.db.Pool, objects, backupPrefix); err != nil {
		rep.step("2 restore", start, false, err.Error())
		t.Fatalf("restore: %v", err)
	}
	restoreSecs := rep.step("2 restore", start, true, "")
	dst.root = dst.auth(hs.rootSecret)
	for i := range rep.Export.Table {
		tr := &rep.Export.Table[i]
		tr.Source, tr.Restored = src.count(tr.Table), dst.count(tr.Table)
		tr.Same = src.tableDigest(tr.Table) == dst.tableDigest(tr.Table)
		if !tr.Same {
			rep.problem(t, "table %s differs after restore: source %s, restored %s", tr.Table, src.tableDigest(tr.Table), dst.tableDigest(tr.Table))
		}
	}
	for _, tb := range []string{"path_versions", "dir_versions"} {
		tr := tableRows{Table: tb, Source: src.count(tb), Restored: dst.count(tb)}
		tr.Same = src.tableDigest(tb) == dst.tableDigest(tb)
		if !tr.Same {
			rep.problem(t, "recomputed %s differs: source %s, restored %s", tb, src.tableDigest(tb), dst.tableDigest(tb))
		}
		rep.Recomputed = append(rep.Recomputed, tr)
	}
	// the tables the drill is about must not be empty on either side, so a
	// "same" above is not two empty tables
	for _, tb := range []string{"changesets", "changeset_files", "path_versions", "dir_versions", "blobs"} {
		if s, d := src.count(tb), dst.count(tb); s <= 0 || d <= 0 {
			rep.problem(t, "table %s: source %d rows, restored %d rows, want both > 0", tb, s, d)
		}
	}
	if got := dst.refs(); fmt.Sprint(got) != fmt.Sprint(rep.History.Lines) {
		rep.problem(t, "lines after restore %v, source %v", got, rep.History.Lines)
	}

	// 3. verify: Full, every version of every line, on both databases
	var verifyRestoredSecs float64
	for _, side := range []struct {
		name string
		h    *hum
	}{{"source", src}, {"restored", dst}} {
		start = time.Now()
		ok := true
		var notes []string
		var refs []string
		for r := range rep.History.Lines {
			refs = append(refs, r)
		}
		sort.Strings(refs)
		// main first, with every check; then the tree check of every other line
		sort.SliceStable(refs, func(i, j int) bool { return refs[i] == "main" && refs[j] != "main" })
		for _, ref := range refs {
			opts := verify.Options{Full: true, Versions: -1, Ref: ref, Seed: verifySeed}
			if ref != "main" {
				opts.Checks = []string{verify.CheckTree}
			}
			vs := time.Now()
			vr, err := verify.Run(ctx, side.h.db.Pool, objects, opts)
			if err != nil {
				t.Fatalf("verify %s %s: %v", side.name, ref, err)
			}
			run := verifyRun{DB: side.name, Ref: ref, Checks: strings.Join(opts.Checks, ","), OK: vr.OK, Summary: vr.Summary, Seconds: round(time.Since(vs).Seconds())}
			if run.Checks == "" {
				run.Checks = strings.Join(verify.AllChecks, ",")
			}
			rep.Verify = append(rep.Verify, run)
			if tc := vr.Check(verify.CheckTree); tc == nil || tc.Checked != rep.History.Lines[ref] {
				rep.problem(t, "verify %s %s: tree check rebuilt %v versions, want every one of %d", side.name, ref, tc, rep.History.Lines[ref])
				ok = false
			}
			if !vr.OK {
				ok = false
				rep.problem(t, "verify %s %s: %s", side.name, ref, vr.Summary)
			}
			notes = append(notes, fmt.Sprintf("%s@%d", ref, rep.History.Lines[ref]))
		}
		s := rep.step("3 verify "+side.name, start, ok, "full, every version: "+strings.Join(notes, " "))
		if side.name == "restored" {
			verifyRestoredSecs = s
		}
	}

	// 4. bundles from both databases with the same committer, each at its
	// repo's highest level (decided the way humbundle does, on each side's
	// own database). Both sides share one object store: the restored side
	// takes the default key of bundleDay, the source side an extra key under
	// the same level directory.
	srcBundles := map[string]gb.BundleResult{}
	dstBundles := map[string]gb.BundleResult{}
	for _, side := range []struct {
		name string
		h    *hum
		out  map[string]gb.BundleResult
	}{{"source", src, srcBundles}, {"restored", dst, dstBundles}} {
		start = time.Now()
		var total int64
		for _, repo := range repoNames {
			level := side.h.repoLevel(repo)
			req := gb.BundleRequest{Repo: repo, Level: &level, Now: bundleDay}
			if side.name == "source" {
				req.Key = fmt.Sprintf("backup/bundles/l%d/%s/drill-source.bundle", level, repo)
			}
			res, err := side.h.bridge.Bundle(ctx, side.h.root, objects, req)
			if err != nil {
				rep.step("4 bundle "+side.name, start, false, repo+": "+err.Error())
				t.Fatalf("bundle %s from %s: %v", repo, side.name, err)
			}
			side.out[repo] = res
			total += res.Size
		}
		rep.step("4 bundle "+side.name, start, true, fmt.Sprintf("%d repos, %d bytes", len(repoNames), total))
	}
	for _, repo := range repoNames {
		s, d := srcBundles[repo], dstBundles[repo]
		p := bundlePair{Repo: repo, Level: d.Level, Key: d.Key, SourceHead: s.Head, RestHead: d.Head, Same: s.Head == d.Head && s.Head != "",
			Seq: d.Seq, Commits: d.Commits, SourceSize: s.Size, RestSize: d.Size, Imported: d.SourceHead}
		rep.Bundles = append(rep.Bundles, p)
		if !p.Same || s.Seq != d.Seq || s.Commits != d.Commits || s.Level != d.Level {
			rep.problem(t, "bundle %s: source %+v, restored %+v", repo, s, d)
		}
		if d.Commits <= 0 {
			rep.problem(t, "bundle %s: %d commits built from hum, want > 0", repo, d.Commits)
		}
		// the restricted repo at its level, the others at the default one
		wantLevel, wantDir := core.DefaultLevelConfig().Default, "main"
		if repo == restrictedRepo {
			wantLevel, wantDir = restrictedLevel, fmt.Sprintf("level %d", restrictedLevel)
		}
		for _, side := range []struct {
			name string
			h    *hum
			r    gb.BundleResult
		}{{"source", src, s}, {"restored", dst, d}} {
			if lvl := side.h.repoLevel(repo); lvl != wantLevel || side.r.Level != wantLevel {
				rep.problem(t, "bundle %s from %s: RepoLevel %d, bundle level %d, want %d", repo, side.name, lvl, side.r.Level, wantLevel)
			}
			// the key carries the level, and the file is in that level's
			// directory and not in the other one
			if lvl, ok, err := gb.BundleKeyLevel(side.r.Key); err != nil || !ok || lvl != side.r.Level {
				rep.problem(t, "bundle %s from %s: key %q has level segment %d (ok=%v, err=%v), bundle level %d", repo, side.name, side.r.Key, lvl, ok, err, side.r.Level)
			}
			if !strings.HasPrefix(side.r.Key, fmt.Sprintf("backup/bundles/l%d/", wantLevel)) {
				rep.problem(t, "bundle %s from %s: key %q, want it under backup/bundles/l%d/", repo, side.name, side.r.Key, wantLevel)
			}
			if got := dirOf(side.r.Key); got != wantDir {
				rep.problem(t, "bundle %s from %s: key %q is in %q, want only in %q", repo, side.name, side.r.Key, got, wantDir)
			}
		}
		rep.Bundles[len(rep.Bundles)-1].Dir = dirOf(d.Key)
		// backup/bundles/l{level}/<repo>/<day>.bundle
		if want := gb.BundleKey(wantLevel, repo, bundleDay); d.Key != want {
			rep.problem(t, "bundle %s: restored key %q, want %q", repo, d.Key, want)
		}
	}

	// 5. clone each restored bundle (read back by repo, level and day, as a
	// restore would) and compare every version's tree
	start = time.Now()
	gitIDs := dst.gitSHA1s()
	allOK := true
	for _, repo := range repoNames {
		cc, ok := compareClone(t, rep, dst, objects, repo, dstBundles[repo], gitIDs)
		rep.Clones = append(rep.Clones, cc)
		// every commit of the clone is either compared or a side commit, and
		// the comparison saw files
		if cc.Compared <= 0 || cc.Files <= 0 || cc.Compared+cc.SideMerged != cc.Commits {
			rep.problem(t, "clone %s: %d commits, %d compared, %d side commits, %d file entries; want compared > 0, files > 0, compared + side = commits",
				repo, cc.Commits, cc.Compared, cc.SideMerged, cc.Files)
			ok = false
		}
		if repo == "edge" && cc.SideMerged <= 0 {
			rep.problem(t, "clone edge: no side commit met, the side-branch path was not exercised")
			ok = false
		}
		allOK = allOK && ok
	}
	rep.step("5 clone and compare", start, allOK, "")

	// 5b. a bundle written before levels (backup/bundles/<repo>/<day>.bundle,
	// no level segment, main backend) is still read back by repo, level and
	// day: put each restored bundle's bytes there for legacyDay, where no
	// levelled bundle exists, and read it back. A stale old-format key on
	// bundleDay must not shadow the levelled bundle of that day.
	start = time.Now()
	legacyOK := true
	for i := range rep.Bundles {
		p := &rep.Bundles[i]
		repo := p.Repo
		d := dstBundles[repo]
		data, _ := readBundle(t, objects, d.Level, repo, bundleDay)
		ok := true
		legacy := gb.LegacyBundleKey(repo, legacyDay)
		if _, levelled, err := gb.BundleKeyLevel(legacy); levelled || err != nil {
			rep.problem(t, "old-format key %q read as levelled (ok=%v, err=%v)", legacy, levelled, err)
			ok = false
		}
		if err := objects.Put(ctx, legacy, int64(len(data)), bytes.NewReader(data)); err != nil {
			t.Fatal(err)
		}
		if got, key := readBundle(t, objects, d.Level, repo, legacyDay); key != legacy || !bytes.Equal(got, data) {
			rep.problem(t, "old-format bundle of %s: read %d bytes from %q, wrote %d bytes to %q", repo, len(got), key, len(data), legacy)
			ok = false
		}
		stale := []byte("not a bundle\n")
		if err := objects.Put(ctx, gb.LegacyBundleKey(repo, bundleDay), int64(len(stale)), bytes.NewReader(stale)); err != nil {
			t.Fatal(err)
		}
		if got, key := readBundle(t, objects, d.Level, repo, bundleDay); key != d.Key || !bytes.Equal(got, data) {
			rep.problem(t, "bundle of %s on %s: an old-format key shadows the levelled one (read %q, %d bytes)", repo, bundleDay.Format("2006-01-02"), key, len(got))
			ok = false
		}
		p.LegacyRead = ok
		legacyOK = legacyOK && ok
	}
	rep.step("5b read old-format keys", start, legacyOK, "backup/bundles/<repo>/"+legacyDay.Format("2006-01-02")+".bundle")

	// 6. the restored database reads and writes; keys came along
	start = time.Now()
	b := dst.auth(hs.bSecret)
	dst.auth(hs.aSecret)
	// a revoked key fails with KEY_EXPIRED (pgcore reports revoked and
	// expired keys alike), not with some other error
	if _, err := dst.svc.Authenticate(ctx, hs.revokedSecret); err == nil {
		rep.problem(t, "revoked key authenticates after restore")
	} else if ce := (*core.Error)(nil); !errors.As(err, &ce) || ce.Code != apierr.KeyExpired {
		rep.problem(t, "revoked key after restore: got %v, want %s", err, apierr.KeyExpired)
	}
	seq := dst.commit(b, "after restore", add("/kb/after-restore.md", "ok\n"))
	writeOK := seq == rep.History.Lines["main"]+1
	if !writeOK {
		rep.problem(t, "first merge after restore got main@%d, want main@%d", seq, rep.History.Lines["main"]+1)
	}
	var hooks int64
	src.must(dst.db.Pool.QueryRow(ctx, `SELECT count(*) FROM webhooks WHERE hook_id = $1`, hs.webhookID).Scan(&hooks))
	if hooks != 1 {
		rep.problem(t, "webhook %s missing after restore", hs.webhookID)
	}
	var drafts int64
	src.must(dst.db.Pool.QueryRow(ctx, `SELECT count(*) FROM draft_conflicts`).Scan(&drafts))
	if drafts == 0 {
		rep.problem(t, "no draft_conflicts rows after restore")
	}
	probe := rep.step("6 read/write probe", start, writeOK, fmt.Sprintf("merged main@%d with a restored key", seq))
	rep.ReadyAfter = round(restoreSecs + verifyRestoredSecs + probe)

	// 7. the detector itself: one live interval row of the restored database
	// gets another registered blob; verify must name it.
	start = time.Now()
	var pathID int64
	var from int64
	dst.must(dst.db.Pool.QueryRow(ctx, `UPDATE path_versions p SET blob = (SELECT sha256 FROM blobs b WHERE b.sha256 <> p.blob LIMIT 1)
	  WHERE (ref_id, path_id, from_seq) = (SELECT ref_id, path_id, from_seq FROM path_versions
	    WHERE ref_id = (SELECT ref_id FROM refs WHERE name = 'main') AND to_seq IS NULL ORDER BY path_id LIMIT 1)
	  RETURNING path_id, from_seq`).Scan(&pathID, &from))
	// every version, so the corrupted live row is rebuilt whatever the seed;
	// no cap on the problems listed, so the blob mismatch is not truncated
	vr, err := verify.Run(ctx, dst.db.Pool, objects, verify.Options{Full: true, Versions: -1, Ref: "main", Seed: verifySeed,
		Checks: []string{verify.CheckTree}, MaxProblems: 1 << 30})
	if err != nil {
		t.Fatal(err)
	}
	caught := false
	if tc := vr.Check(verify.CheckTree); !vr.OK && tc != nil {
		for _, p := range tc.Problems {
			if p.Kind == verify.ProblemBlobMismatch {
				caught = true
				break
			}
		}
	}
	if !caught {
		rep.problem(t, "a corrupted interval row (path_id %d from main@%d) was not reported: %s", pathID, from, vr.Summary)
	}
	rep.step("7 detector self-check", start, caught, "corrupted one live path_versions row of the restored db: "+vr.Summary)
}

func readManifest(t *testing.T, objects core.ObjectStore, key string) backup.Manifest {
	t.Helper()
	rc, err := objects.Get(context.Background(), key)
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()
	var m backup.Manifest
	if err := json.NewDecoder(rc).Decode(&m); err != nil {
		t.Fatalf("manifest %s: %v", key, err)
	}
	return m
}

// bundleDay dates the restored side's bundles (their default key);
// legacyDay is the day an old-format bundle key is planted for (5b).
var (
	bundleDay = time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)
	legacyDay = bundleDay.AddDate(0, 0, -1)
)

// readBundle opens repo's bundle of day the way a restore does
// (gitbridge.OpenRepoBundle) and returns its bytes and the key it came from.
func readBundle(t *testing.T, objects gb.BundleStore, level core.Level, repo string, day time.Time) ([]byte, string) {
	t.Helper()
	rc, key, err := gb.OpenRepoBundle(context.Background(), objects, level, repo, day)
	if err != nil {
		t.Fatalf("open bundle %s l%d %s: %v", repo, level, day.Format("2006-01-02"), err)
	}
	defer rc.Close()
	data, err := io.ReadAll(rc)
	if err != nil {
		t.Fatal(err)
	}
	return data, key
}

var humChangeset = regexp.MustCompile(`(?m)^Hum-Changeset: (\S+)@(\d+)$`)

// gitMode is the git tree mode of a hum file mode.
func gitMode(m core.Mode) string {
	switch m {
	case core.ModeExec:
		return "100755"
	case core.ModeSymlink:
		return "120000"
	case core.ModeGitlink:
		return "160000"
	default:
		return "100644"
	}
}

// compareClone fetches the bundle, clones it, and compares the tree of every
// commit that stands for a hum version (built from main, Hum-Changeset
// trailer; or imported, one to one with a legacy line version) with that
// version under the repo's directory, read through the restored hum.
func compareClone(t *testing.T, rep *report, h *hum, objects gb.BundleStore, repo string, res gb.BundleResult, gitIDs map[core.Hash]string) (cloneCheck, bool) {
	t.Helper()
	cc := cloneCheck{Repo: repo}
	ok := true
	data, key := readBundle(t, objects, res.Level, repo, bundleDay)
	if key != res.Key {
		rep.problem(t, "%s: bundle read back from %q, written to %q", repo, key, res.Key)
		ok = false
	}
	if int64(len(data)) != res.Size {
		rep.problem(t, "%s: bundle read back %d bytes, wrote %d", repo, len(data), res.Size)
		ok = false
	}
	tmp := t.TempDir()
	file := filepath.Join(tmp, repo+".bundle")
	if err := os.WriteFile(file, data, 0o644); err != nil {
		t.Fatal(err)
	}
	clone := filepath.Join(tmp, "clone")
	gitRun(t, tmp, "", "clone", "-q", file, clone)
	gitRun(t, clone, "", "fsck", "--no-dangling", "--strict")
	if head := gitRun(t, clone, "", "rev-parse", "HEAD"); head != res.Head {
		rep.problem(t, "%s: clone HEAD %s, bundle head %s", repo, head, res.Head)
		ok = false
	}
	prefix := "/" + repo + "/"
	var commits [][2]string // id, message
	for _, rec := range strings.Split(gitRun(t, clone, "", "log", "--format=%H%x01%B%x00", "HEAD"), "\x00") {
		if id, msg, found := strings.Cut(strings.TrimLeft(rec, "\n"), "\x01"); found {
			commits = append(commits, [2]string{id, msg})
		}
	}
	cc.Commits = len(commits)
	if n := gitRun(t, clone, "", "rev-list", "--count", "HEAD"); n != strconv.Itoa(len(commits)) {
		t.Fatalf("%s: parsed %d commits from git log, rev-list says %s", repo, len(commits), n)
	}
	seen := map[string]bool{}
	for _, c := range commits {
		sha, msg := c[0], c[1]
		var version string
		if m := humChangeset.FindStringSubmatch(msg); m != nil {
			version = m[1] + "@" + m[2]
		} else {
			gr, err := h.svc.ResolveGit(h.ctx, h.root, repo, sha)
			if err != nil {
				rep.problem(t, "%s: commit %s has no Hum-Changeset trailer and does not resolve: %v", repo, sha, err)
				ok = false
				continue
			}
			if gr.Relation != core.GitOneToOne {
				cc.SideMerged++
				continue
			}
			version = fmt.Sprintf("%s@%d", gr.Ref, gr.Seq)
		}
		if seen[version] {
			rep.problem(t, "%s: two commits stand for %s", repo, version)
			ok = false
		}
		seen[version] = true
		want := map[string]string{}
		for p, f := range h.walk(version, prefix) {
			g, found := gitIDs[f.blob]
			if !found {
				rep.problem(t, "%s %s: blob %x not registered", version, p, f.blob[:6])
				ok = false
			}
			want[strings.TrimPrefix(p, prefix)] = gitMode(f.mode) + " " + g
		}
		got := map[string]string{}
		for _, rec := range strings.Split(gitRun(t, clone, "", "ls-tree", "-r", "-z", "--full-tree", sha), "\x00") {
			if rec == "" {
				continue
			}
			meta, path, _ := strings.Cut(rec, "\t")
			f := strings.Fields(meta) // mode type id
			got[path] = f[0] + " " + f[2]
		}
		if fmt.Sprint(sortedMap(got)) != fmt.Sprint(sortedMap(want)) {
			rep.problem(t, "%s: commit %s tree differs from %s\nclone %v\nhum   %v", repo, sha, version, sortedMap(got), sortedMap(want))
			ok = false
		}
		cc.Compared++
		cc.Files += len(want)
	}
	return cc, ok
}

func sortedMap(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k, v := range m {
		out = append(out, k+" "+v)
	}
	sort.Strings(out)
	return out
}
