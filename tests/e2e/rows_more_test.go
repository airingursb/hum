package e2e

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/client"
	"github.com/airingursb/hum/internal/core"
	"github.com/airingursb/hum/internal/events"
)

// Row 3: import git history. 19.7: import hum's own GitHub repo with its
// whole history; the commit count and every file's content match.
//
// The source defaults to this module's own repository with full history.
// A shallow or non-git checkout falls back to a small generated repository;
// HUM_E2E_IMPORT_REPO overrides the source. HUM_E2E_IMPORT_BRANCH picks a
// branch, otherwise HEAD is used. A detached HEAD is exposed as a branch in
// a temporary bare repository without changing the source checkout. The
// import runs through POST /imports, so the server must be able to read it.
func TestRow03Import(t *testing.T) {
	r := row(t, 3, "import git history: commit count and every file match")
	started := time.Now()
	src, branch := row3ImportBranch(r, row3ImportSource(r, E.root))
	head := strings.TrimSpace(git(r, src, "rev-parse", "refs/heads/"+branch))
	shas := gitLines(r, src, "rev-list", "--first-parent", "--reverse", head)
	total, err := strconv.Atoi(strings.TrimSpace(git(r, src, "rev-list", "--count", head)))
	if err != nil || len(shas) == 0 {
		r.Fatalf("invalid source history: total count error %v, first-parent commits %d", err, len(shas))
	}
	r.note("source history at %s: %d total commits, %d first-parent commits", head, total, len(shas))
	if E.srv == nil {
		r.note("external server: it must be able to read %s", src)
	}
	repo := repoName(3)
	E.createRepo(r, repo)
	E.cliNote(r, "import-git", "POST /imports")
	body := map[string]any{"repo": repo, "remote_url": src, "branch": branch}
	importStarted := time.Now()
	job := E.startJob(r, "imports", body, "imp-"+repo)
	if again := E.startJob(r, "imports", body, "imp-"+repo); again.JobID != job.JobID || !again.replayed {
		r.Fatalf("POST /imports replayed with the same Idempotency-Key gave job %s (replayed %v), want %s", again.JobID, again.replayed, job.JobID)
	}
	job = E.waitJob(r, "imports", job.JobID)
	r.note("POST /imports completed in %s", time.Since(importStarted).Round(time.Millisecond))
	var res struct {
		CommitsImported   int    `json:"commits_imported"`
		SideCommitsMapped *int   `json:"side_commits_mapped"`
		FilesVerified     int    `json:"files_verified"`
		TreeMismatches    int    `json:"tree_mismatches"`
		LegacyRef         string `json:"legacy_ref"`
		SnapshotSeq       int64  `json:"snapshot_seq"`
		SourceHead        string `json:"source_head"`
	}
	decode(r, job.Result, &res)
	if res.CommitsImported != len(shas) || res.TreeMismatches != 0 || res.SourceHead != head {
		r.Fatalf("import result %s: git has %d commits on the first-parent chain, head %s", job.Result, len(shas), head)
	}
	if res.SideCommitsMapped == nil || *res.SideCommitsMapped < 0 || total != len(shas)+*res.SideCommitsMapped {
		r.Fatalf("import result %s: git rev-list --count is %d, want %d first-parent commits + side_commits_mapped", job.Result, total, len(shas))
	}
	r.ok("POST /imports job %s succeeded: %d commits imported, as many as git rev-list --first-parent, 0 tree mismatches, %d files verified by the server; the same Idempotency-Key replays the job",
		job.JobID, res.CommitsImported, res.FilesVerified)

	// Read back: the first commit in full, then for every later first-parent
	// commit only the paths git reports changed against the previous one
	// (a path missing from the commit must be gone in hum too), then HEAD in
	// full on both git:<head> and main. Contents come from one long-lived
	// git cat-file --batch.
	key := E.writerKey(r, repo)
	c := E.client(key)
	row3Resolve(r, c, repo, src, head, shas, total, *res.SideCommitsMapped)
	blobs := openGitBlobs(r, src)
	defer blobs.close()
	readbackStarted := time.Now()
	checkAll := func(sha, ref string) int {
		r.Helper()
		files := gitPaths(r, src, "ls-tree", "-r", "--name-only", "-z", sha)
		for _, f := range files {
			want, ok := blobs.read(r, sha, f)
			if !ok {
				r.Fatalf("%s at %s: listed by git ls-tree but git cat-file reports it missing", f, sha[:12])
			}
			if readMain(r, c, "/"+repo+"/"+f, ref) != want {
				r.Fatalf("%s at %q: hum and git %s differ", f, ref, sha[:12])
			}
		}
		return len(files)
	}
	reads, deleted := checkAll(shas[0], "git:"+shas[0]), 0
	for i := 1; i < len(shas); i++ {
		sha := shas[i]
		for _, f := range gitPaths(r, src, "diff-tree", "-r", "--no-commit-id", "--name-only", "-z", shas[i-1], sha) {
			want, ok := blobs.read(r, sha, f)
			if !ok {
				readGone(r, c, "/"+repo+"/"+f, "git:"+sha)
				deleted++
				continue
			}
			if readMain(r, c, "/"+repo+"/"+f, "git:"+sha) != want {
				r.Fatalf("%s at %s: hum and git differ", f, sha[:12])
			}
			reads++
		}
	}
	headFiles := checkAll(head, "git:"+head)
	checkAll(head, "main")
	r.ok("the first commit in full, then every changed file of the other %d first-parent commits read back identical by git sha (%d reads, %d deletions confirmed absent); all %d files of %s read back identical by git sha and on main",
		len(shas)-1, reads, deleted, headFiles, head)
	r.note("file readback took %s; row 3 completed in %s", time.Since(readbackStarted).Round(time.Millisecond), time.Since(started).Round(time.Millisecond))
	r.finish()
}

// row3Resolve asks GET /resolve for every commit reachable from head, so
// the commit count is checked against the git_map rows hum stored, not
// against the importer's own count. A first-parent commit maps one to one,
// with seq strictly increasing along the chain; a side commit maps
// side_merge to the changeset of the first-parent merge that brought it in,
// the commits git rev-list <other parents> ^<first parent> lists for it.
func row3Resolve(r *R, c *client.Client, repo, src, head string, shas []string, total, sideMapped int) {
	r.Helper()
	started := time.Now()
	resolve := func(sha string) *client.GitResolution {
		r.Helper()
		ctx, cancel := ctxT()
		defer cancel()
		g, err := c.ResolveGit(ctx, repo, sha)
		if err != nil {
			r.Fatalf("GET /resolve %s in %s: %v", sha[:12], repo, err)
		}
		return g
	}
	seqs := make(map[string]int64, len(shas))
	var prev int64
	for _, sha := range shas {
		g := resolve(sha)
		if g.Relation != "one_to_one" || g.Seq <= prev {
			r.Fatalf("GET /resolve %s: relation %q seq %d, want one_to_one with seq above %d (the previous first-parent commit): %s", sha[:12], g.Relation, g.Seq, prev, g.Raw)
		}
		prev = g.Seq
		seqs[sha] = g.Seq
	}
	side := 0
	for _, line := range strings.Split(strings.TrimSpace(git(r, src, "log", "--first-parent", "--format=%H %P", head)), "\n") {
		f := strings.Fields(line)
		if len(f) < 3 {
			continue // not a merge
		}
		merge, parents := f[0], f[1:]
		args := append([]string{"rev-list"}, parents[1:]...)
		args = append(args, "^"+parents[0], "--")
		for _, sha := range gitLines(r, src, args...) {
			g := resolve(sha)
			if g.Relation != "side_merge" || g.Seq != seqs[merge] {
				r.Fatalf("GET /resolve %s: relation %q seq %d, want side_merge at seq %d, the changeset of merge %s: %s", sha[:12], g.Relation, g.Seq, seqs[merge], merge[:12], g.Raw)
			}
			side++
		}
	}
	if side != sideMapped || len(shas)+side != total {
		r.Fatalf("GET /resolve found %d first-parent + %d side commits, git rev-list --count is %d and the import reported %d side commits", len(shas), side, total, sideMapped)
	}
	r.ok("all %d reachable git commits resolve through GET /resolve: %d first-parent commits one_to_one with increasing seq, %d side commits side_merge to the changeset of the merge that brought them in (%s)",
		total, len(shas), side, time.Since(started).Round(time.Millisecond))
}

// readGone checks that path does not exist at ref: GET /files answers 200
// with exists false (as the batch read does) or NOT_FOUND.
func readGone(r *R, c *client.Client, path, ref string) {
	r.Helper()
	ctx, cancel := ctxT()
	defer cancel()
	no := false
	f, err := c.ReadFile(ctx, client.ReadFileRequest{Path: path, Ref: ref, Hints: &no})
	if err == nil {
		if f.Exists {
			r.Fatalf("read %s at %q: exists in hum, but git has no such file there: %s", path, ref, f.Raw)
		}
		return
	}
	if ce, ok := client.AsError(err); !ok || ce.Code != apierr.NotFound {
		r.Fatalf("read %s at %q: %v, want exists false or NOT_FOUND since git has no such file there", path, ref, err)
	}
}

// gitBlobs reads file contents from one long-lived git cat-file --batch.
type gitBlobs struct {
	cmd *exec.Cmd
	in  io.WriteCloser
	out *bufio.Reader
}

func openGitBlobs(r *R, dir string) *gitBlobs {
	r.Helper()
	cmd := exec.Command("git", "-C", dir, "cat-file", "--batch")
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "HOME="+E.tmp)
	cmd.Stderr = os.Stderr
	in, err := cmd.StdinPipe()
	if err != nil {
		r.Fatalf("git cat-file --batch: %v", err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		r.Fatalf("git cat-file --batch: %v", err)
	}
	if err := cmd.Start(); err != nil {
		r.Fatalf("git cat-file --batch: %v", err)
	}
	return &gitBlobs{cmd: cmd, in: in, out: bufio.NewReaderSize(out, 1<<16)}
}

// read returns the blob at rev:path, or false if rev has no such path.
func (b *gitBlobs) read(r *R, rev, path string) (string, bool) {
	r.Helper()
	if strings.ContainsAny(path, "\n") {
		r.Fatalf("git cat-file --batch cannot name %q: path contains a newline", path)
	}
	if _, err := io.WriteString(b.in, rev+":"+path+"\n"); err != nil {
		r.Fatalf("git cat-file --batch: write %s:%s: %v", rev, path, err)
	}
	line, err := b.out.ReadString('\n')
	if err != nil {
		r.Fatalf("git cat-file --batch: read header for %s:%s: %v", rev, path, err)
	}
	line = strings.TrimSuffix(line, "\n")
	if strings.HasSuffix(line, " missing") {
		return "", false
	}
	// <oid> SP <type> SP <size> LF <contents> LF
	parts := strings.Split(line, " ")
	if len(parts) != 3 {
		r.Fatalf("git cat-file --batch: %s:%s: unexpected header %q", rev, path, line)
	}
	if parts[1] != "blob" {
		r.Fatalf("git cat-file --batch: %s:%s is a %s, not a file", rev, path, parts[1])
	}
	size, err := strconv.Atoi(parts[2])
	if err != nil {
		r.Fatalf("git cat-file --batch: %s:%s: bad size in %q", rev, path, line)
	}
	buf := make([]byte, size+1)
	if _, err := io.ReadFull(b.out, buf); err != nil {
		r.Fatalf("git cat-file --batch: read %s:%s: %v", rev, path, err)
	}
	return string(buf[:size]), true
}

func (b *gitBlobs) close() {
	b.in.Close()
	b.cmd.Wait()
}

func row3ImportSource(r *R, root string) string {
	r.Helper()
	if src := os.Getenv("HUM_E2E_IMPORT_REPO"); src != "" {
		r.note("source repo from HUM_E2E_IMPORT_REPO: %s", src)
		return src
	}
	cmd := exec.Command("git", "-C", root, "rev-parse", "--is-shallow-repository")
	out, err := cmd.Output()
	if err == nil && strings.TrimSpace(string(out)) == "false" {
		r.note("source is hum's own repository with full history: %s", root)
		return root
	}
	if err == nil && strings.TrimSpace(string(out)) == "true" {
		r.note("module checkout is shallow: falling back to a generated 4-commit repo")
		r.gap("hum's own repository with its whole history: the checkout is shallow (check out with fetch-depth 0, or set HUM_E2E_IMPORT_REPO)")
	} else {
		r.note("module root is not an available git repository: falling back to a generated 4-commit repo")
		r.gap("hum's own repository with its whole history: the module root is not a git repository (set HUM_E2E_IMPORT_REPO to a full clone)")
	}
	return makeGitRepo(r)
}

// row3ImportBranch picks the branch of src to import: HUM_E2E_IMPORT_BRANCH,
// else the checked-out branch. The importer only fetches refs/heads/<branch>,
// so a detached HEAD (a CI checkout) is fetched into a temporary bare repo as
// branch e2e-import, with all of its history and without touching src.
func row3ImportBranch(r *R, src string) (string, string) {
	r.Helper()
	if branch := os.Getenv("HUM_E2E_IMPORT_BRANCH"); branch != "" {
		r.note("branch %s from HUM_E2E_IMPORT_BRANCH", branch)
		return src, branch
	}
	branch := strings.TrimSpace(git(r, src, "rev-parse", "--abbrev-ref", "HEAD"))
	if branch != "HEAD" {
		return src, branch
	}
	bare := r.TempDir()
	branch = "e2e-import"
	git(r, "", "init", "-q", "--bare", "-b", branch, bare)
	git(r, bare, "fetch", "--no-tags", "--quiet", "--", src, "HEAD:refs/heads/"+branch)
	r.note("detached source HEAD exposed as %s in a temporary bare repo", branch)
	return bare, branch
}

// jobReply is a bridge job as GET /imports|exports/{job_id} returns it.
type jobReply struct {
	JobID  string          `json:"job_id"`
	Kind   string          `json:"kind"`
	State  string          `json:"state"`
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
	replayed bool
}

// startJob POSTs /imports or /exports and expects 202; a server without a
// git bridge (503) or without the route skips the row.
func (e *env) startJob(r *R, kind string, body map[string]any, idemKey string) jobReply {
	r.Helper()
	x := e.do(r, http.MethodPost, "/api/v1/"+kind, e.adminKey, body, idemKey)
	switch {
	case x.status == http.StatusAccepted:
	case x.routeMissing():
		r.Skipf("POST /%s is not served by this server", kind)
	case x.status == http.StatusServiceUnavailable && x.errCode() == string(apierr.Unavailable):
		r.Skipf("POST /%s answers 503 UNAVAILABLE: this server runs without the git bridge (api.Config.Jobs unset)", kind)
	default:
		r.Fatalf("POST /%s: HTTP %d %s", kind, x.status, x.body)
	}
	var j jobReply
	decode(r, x.body, &j)
	j.replayed = x.hdr.Get("Idempotent-Replayed") == "true"
	return j
}

// waitJob polls GET /imports|exports/{id} until the job ends; a failed job
// fails the row with its error.
func (e *env) waitJob(r *R, kind, id string) jobReply {
	r.Helper()
	deadline := time.Now().Add(2 * time.Minute)
	for {
		x := e.do(r, http.MethodGet, "/api/v1/"+kind+"/"+id, e.adminKey, nil, "")
		if x.status != http.StatusOK {
			r.Fatalf("GET /%s/%s: HTTP %d %s", kind, id, x.status, x.body)
		}
		var j jobReply
		decode(r, x.body, &j)
		switch j.State {
		case "succeeded":
			return j
		case "failed":
			r.Fatalf("%s job %s failed: %s", kind, id, x.body)
		}
		if time.Now().After(deadline) {
			r.Fatalf("%s job %s still %s after 2 minutes", kind, id, j.State)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// cliNote notes when the hum CLI has no command for what a row drives over
// HTTP (siyao/cli-audit adds the git bridge and webhook commands).
func (e *env) cliNote(r *R, cmd, route string) {
	r.Helper()
	if res := e.hum(r, e.adminKey, nil, cmd, "--help"); commandMissing(res) {
		r.note("`hum %s` is not in this CLI yet; driven through %s", cmd, route)
	} else {
		r.note("`hum %s` exists; this row still drives %s directly", cmd, route)
	}
}

// makeGitRepo builds a small first-parent history and returns its path.
func makeGitRepo(r *R) string {
	r.Helper()
	dir := r.TempDir()
	steps := []struct {
		msg   string
		write map[string]string
		rm    []string
		exec  string
	}{
		{msg: "init", write: map[string]string{"README.md": "# demo\n", "docs/guide.md": lines(20, "guide")}},
		{msg: "add code", write: map[string]string{"src/main.go": "package main\n\nfunc main() {}\n", "scripts/run.sh": "#!/bin/sh\necho hi\n"}, exec: "scripts/run.sh"},
		{msg: "edit guide", write: map[string]string{"docs/guide.md": lines(25, "guide v2")}},
		{msg: "drop readme", rm: []string{"README.md"}, write: map[string]string{"docs/nested/deep/x.txt": "deep\n"}},
	}
	git(r, "", "init", "-q", "-b", "main", dir)
	for i, s := range steps {
		for p, content := range s.write {
			full := filepath.Join(dir, p)
			if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
				r.Fatalf("mkdir: %v", err)
			}
			if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
				r.Fatalf("write: %v", err)
			}
		}
		if s.exec != "" {
			_ = os.Chmod(filepath.Join(dir, s.exec), 0o755)
		}
		for _, p := range s.rm {
			git(r, dir, "rm", "-q", p)
		}
		git(r, dir, "add", "-A")
		date := fmt.Sprintf("2026-12-0%dT10:00:00Z", i+1)
		cmd := exec.Command("git", "-C", dir, "commit", "-q", "-m", s.msg)
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=Dev", "GIT_AUTHOR_EMAIL=dev@example.com", "GIT_COMMITTER_NAME=Dev",
			"GIT_COMMITTER_EMAIL=dev@example.com", "GIT_AUTHOR_DATE="+date, "GIT_COMMITTER_DATE="+date)
		if out, err := cmd.CombinedOutput(); err != nil {
			r.Fatalf("git commit: %v %s", err, out)
		}
	}
	return dir
}

func git(r *R, dir string, args ...string) string {
	r.Helper()
	if dir != "" {
		args = append([]string{"-C", dir}, args...)
	}
	cmd := exec.Command("git", args...)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "HOME="+E.tmp)
	out, err := cmd.Output()
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			r.Fatalf("git %s: %v %s", strings.Join(args, " "), err, ee.Stderr)
		}
		r.Fatalf("git %s: %v", strings.Join(args, " "), err)
	}
	return string(out)
}

func gitLines(r *R, dir string, args ...string) []string {
	r.Helper()
	return strings.Fields(git(r, dir, args...))
}

// gitPaths runs a git command given -z and splits its NUL-terminated path
// list, so names with spaces or non-ASCII bytes come back unquoted.
func gitPaths(r *R, dir string, args ...string) []string {
	r.Helper()
	out := strings.TrimSuffix(git(r, dir, args...), "\x00")
	if out == "" {
		return nil
	}
	return strings.Split(out, "\x00")
}

// Row 8: concurrency loses nothing. 19.7: 20 processes submit
// non-conflicting changes at once; all merge, versions are contiguous,
// none is lost.
func TestRow08Concurrent(t *testing.T) {
	r := row(t, 8, "20 concurrent hum processes: all merge, versions contiguous")
	const n = 20
	repo := repoName(8)
	E.createRepo(r, repo)
	key := E.writerKey(r, repo)
	ids := make([]string, n)
	for i := range ids {
		p := fmt.Sprintf("/%s/f%02d.txt", repo, i)
		ids[i] = str(E.humOK(r, key, nil, "draft", "new", fmt.Sprintf("writer %d", i), "--paths", p).obj, "draft_id")
		E.humOK(r, key, []byte(fmt.Sprintf("from writer %d\n", i)), "write", p, "--draft", ids[i])
	}
	before := E.mainSeq(r)

	// All 20 `hum submit` processes start together.
	type out struct {
		res  cliResult
		err  error
		took time.Duration
	}
	outs := make([]out, n)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range ids {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			ctx, cancel := ctxT()
			defer cancel()
			cmd := exec.CommandContext(ctx, E.humBin, "submit", ids[i], "--rev", "1")
			cmd.Env = E.humEnv(key)
			var so, se bytes.Buffer
			cmd.Stdout, cmd.Stderr = &so, &se
			<-start
			t0 := time.Now()
			err := cmd.Run()
			o := out{res: cliResult{stdout: so.Bytes(), stderr: se.Bytes()}, took: time.Since(t0)}
			if ee, ok := err.(*exec.ExitError); ok {
				o.res.exit = ee.ExitCode()
			} else {
				o.err = err
			}
			_ = json.Unmarshal(bytes.TrimSpace(o.res.stdout), &o.res.obj)
			outs[i] = o
		}(i)
	}
	close(start)
	wg.Wait()

	seqs := map[int64]int{}
	maxAttempts := 0
	for i, o := range outs {
		if o.err != nil || o.res.exit != 0 || str(o.res.obj, "merged") != "true" {
			r.Fatalf("writer %d: %v %s", i, o.err, o.res)
		}
		var m client.MergeResponse
		decode(r, o.res.stdout, &m)
		seqs[m.Seq]++
		maxAttempts = max(maxAttempts, m.Attempts)
	}
	for s := before + 1; s <= before+n; s++ {
		if seqs[s] != 1 {
			r.Fatalf("merge seqs %v: main@%d taken %d times, want each of %d..%d once", seqs, s, seqs[s], before+1, before+n)
		}
	}
	if after := E.mainSeq(r); after != before+n {
		r.Fatalf("main is at %d, want %d", after, before+n)
	}
	r.ok("20 parallel `hum submit` all merged as main@%d..%d, each seq once (max CAS attempts %d)", before+1, before+n, maxAttempts)
	c := E.client(key)
	for i := range ids {
		p := fmt.Sprintf("/%s/f%02d.txt", repo, i)
		if got := readMain(r, c, p, "main"); got != fmt.Sprintf("from writer %d\n", i) {
			r.Fatalf("%s = %q", p, got)
		}
	}
	r.ok("all 20 files are on main")
	r.finish()
}

// Row 13: deterministic export. 19.7: exporting the same history twice
// gives identical git commit ids and the push works; in a second repo with
// a keep-latest retention rule those paths are not exported and changesets
// touching only them make no git commit (12.11).
//
// Exports run on the server through POST /exports and push to local bare
// repos (GitHub needs deploy credentials, D22), so the server must be able
// to write E.tmp.
func TestRow13Export(t *testing.T) {
	r := row(t, 13, "deterministic export; retention paths skipped")
	if E.srv == nil {
		r.note("external server: it must be able to write the bare remotes under %s", E.tmp)
	}
	repo := repoName(13)
	E.createRepo(r, repo)
	E.cliNote(r, "export-git", "POST /exports")
	c := E.client(E.writerKey(r, repo))
	commit(r, c, repo, "one", map[string]string{"/" + repo + "/a.txt": "a\n", "/" + repo + "/dir/b.txt": "b\n"})
	commit(r, c, repo, "two", map[string]string{"/" + repo + "/a.txt": "a2\n"})
	commit(r, c, repo, "three", map[string]string{"/" + repo + "/dir/c.txt": "c\n"})

	type exportRes struct {
		CommitsWritten int    `json:"commits_written"`
		Head           string `json:"head"`
		Pushed         bool   `json:"pushed"`
	}
	n := 0
	export := func(repo string) (exportRes, string, []string) {
		r.Helper()
		n++
		remote := filepath.Join(E.tmp, fmt.Sprintf("remote-%s-%d.git", repo, n))
		git(r, "", "init", "-q", "--bare", "-b", "main", remote)
		job := E.startJob(r, "exports", map[string]any{"repo": repo, "push": true, "remote": remote}, fmt.Sprintf("exp-%s-%d", repo, n))
		job = E.waitJob(r, "exports", job.JobID)
		var res exportRes
		decode(r, job.Result, &res)
		head := strings.TrimSpace(git(r, remote, "rev-parse", "refs/heads/main"))
		if !res.Pushed || res.Head != head {
			r.Fatalf("export job %s: result %s, remote head %s", job.JobID, job.Result, head)
		}
		return res, head, gitLines(r, remote, "rev-list", "refs/heads/main")
	}
	_, h1, l1 := export(repo)
	_, h2, l2 := export(repo)
	if h1 != h2 || !slices.Equal(l1, l2) {
		r.Fatalf("two exports differ: head %s vs %s", h1, h2)
	}
	if len(l1) != 3 {
		r.Fatalf("export has %d commits, want 3 (one per changeset)", len(l1))
	}
	r.ok("two POST /exports jobs pushed to two empty bare remotes give the same 3 commit ids (head %s)", h1[:12])
	r.note("pushed to local bare repos; pushing to GitHub needs deploy credentials (D22) and is not part of this run")

	ret := repoName(13) + "-ret"
	E.createRepo(r, ret)
	admin := E.client(E.adminKey)
	commit(r, admin, ret, "config and first files", map[string]string{
		"/" + ret + "/.hum/merge.yaml": "retention:\n  - paths: [\"state/**\"]\n    keep_versions: 2\n",
		"/" + ret + "/docs/a.md":       "a\n",
		"/" + ret + "/state/s.json":    "{\"n\":1}\n",
	})
	commit(r, admin, ret, "state only", map[string]string{"/" + ret + "/state/s.json": "{\"n\":2}\n"})
	commit(r, admin, ret, "docs", map[string]string{"/" + ret + "/docs/a.md": "a2\n"})
	_, rh, rl := export(ret)
	if len(rl) != 2 {
		r.Fatalf("retention repo exported %d commits, want 2 (the state-only changeset makes none)", len(rl))
	}
	tree := exportedTree(r, ret, rh)
	if slices.ContainsFunc(tree, func(s string) bool { return strings.HasPrefix(s, "state/") }) || !slices.Contains(tree, "docs/a.md") {
		r.Fatalf("exported tree %v: want docs/a.md and no state/", tree)
	}
	r.ok("with retention on state/**: 2 commits for 3 changesets, no state/ in the tree")
	x := E.do(r, http.MethodGet, "/api/v1/retention?path=/"+ret+"/state/s.json", E.adminKey, nil, "")
	var ri struct {
		Keep string `json:"keep"`
		Rule struct {
			Export string `json:"export"`
		} `json:"rule"`
	}
	if x.status != http.StatusOK {
		r.Fatalf("GET /retention: HTTP %d %s", x.status, x.body)
	}
	decode(r, x.body, &ri)
	if ri.Keep != "limited" || ri.Rule.Export != "skip" {
		r.Fatalf("GET /retention for state/s.json: %s", x.body)
	}
	r.ok("GET /retention reports the rule on state/s.json (keep limited, export skip)")
	r.finish()
}

// exportedTree lists the files of the bare remote of repo whose head is head.
func exportedTree(r *R, repo, head string) []string {
	r.Helper()
	matches, _ := filepath.Glob(filepath.Join(E.tmp, "remote-"+repo+"-*.git"))
	for _, m := range matches {
		if strings.TrimSpace(git(r, m, "rev-parse", "refs/heads/main")) == head {
			return gitPaths(r, m, "ls-tree", "-r", "--name-only", "-z", head)
		}
	}
	r.Fatalf("no remote with head %s", head)
	return nil
}

// Row 14: merge golden vectors. 19.7: all 90 three-way cases of
// CarterT27/scion pass. Pure functions: this runs internal/merge's golden
// test of this checkout, whatever server is under test.
func TestRow14Golden(t *testing.T) {
	r := row(t, 14, "scion's 90 three-way merge golden cases pass")
	ctx, cancel := ctxT()
	defer cancel()
	cmd := exec.CommandContext(ctx, "go", "test", "-count=1", "-json", "-run", "^TestGolden$", "./internal/merge/")
	cmd.Dir = E.root
	out, err := cmd.Output()
	pass, fail := 0, []string{}
	sc := bufio.NewScanner(bytes.NewReader(out))
	for sc.Scan() {
		var ev struct {
			Action string `json:"Action"`
			Test   string `json:"Test"`
		}
		if json.Unmarshal(sc.Bytes(), &ev) != nil || !strings.HasPrefix(ev.Test, "TestGolden/") {
			continue
		}
		switch ev.Action {
		case "pass":
			pass++
		case "fail":
			fail = append(fail, strings.TrimPrefix(ev.Test, "TestGolden/"))
		}
	}
	if err != nil || len(fail) > 0 || pass != 90 {
		r.Fatalf("go test ./internal/merge -run TestGolden: %d passed, failed %v, err %v", pass, fail, err)
	}
	r.ok("90 of 90 golden cases pass (44 diff, 46 merge)")
	r.finish()
}

// Row 15: an agent reads and writes over MCP. 19.7: Claude Code attached to
// `hum mcp` reads a file, opens a draft and submits. Claude Code is not
// available here, so an MCP client speaks to `hum mcp` over stdio the way
// Claude Code does.
func TestRow15MCP(t *testing.T) {
	r := row(t, 15, "agent over `hum mcp`: read, open draft, write, submit")
	repo := repoName(15)
	E.createRepo(r, repo)
	key := E.writerKey(r, repo)
	path := "/" + repo + "/notes.md"
	commit(r, E.client(key), repo, "seed", map[string]string{path: "# notes\n"})
	before := E.mainSeq(r)

	ctx, cancel := ctxT()
	defer cancel()
	cmd := exec.Command(E.humBin, "mcp")
	cmd.Env = E.humEnv(key)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "e2e-agent", Version: "0"}, nil).Connect(ctx, &mcp.CommandTransport{Command: cmd}, nil)
	if err != nil {
		r.Fatalf("connect to hum mcp: %v (stderr %s)", err, stderr.String())
	}
	defer cs.Close()
	call := func(name string, args map[string]any) map[string]any {
		r.Helper()
		res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
		if err != nil {
			r.Fatalf("%s: %v", name, err)
		}
		var text strings.Builder
		for _, c := range res.Content {
			if tc, ok := c.(*mcp.TextContent); ok {
				text.WriteString(tc.Text)
			}
		}
		if res.IsError {
			r.Fatalf("%s: tool error %s", name, text.String())
		}
		raw, _ := json.Marshal(res.StructuredContent)
		var m map[string]any
		if json.Unmarshal(raw, &m) != nil {
			_ = json.Unmarshal([]byte(text.String()), &m)
		}
		r.Logf("mcp %s -> %s", name, raw)
		return m
	}
	tools, err := cs.ListTools(ctx, nil)
	if err != nil {
		r.Fatalf("tools/list: %v", err)
	}
	var names []string
	for _, tl := range tools.Tools {
		names = append(names, tl.Name)
	}
	for _, want := range []string{"hum_read", "hum_draft_open", "hum_write", "hum_submit"} {
		if !slices.Contains(names, want) {
			r.Fatalf("hum mcp tools %v lack %s", names, want)
		}
	}
	if got := call("hum_read", map[string]any{"path": path}); str(got, "content") != "# notes\n" {
		r.Fatalf("hum_read: %v", got)
	}
	d := call("hum_draft_open", map[string]any{"title": "agent edit", "paths": []string{path}})
	id := str(d, "draft_id")
	call("hum_write", map[string]any{"draft": id, "path": path, "content": "# notes\n\nwritten by an agent\n"})
	m := call("hum_submit", map[string]any{"draft": id})
	if str(m, "merged") != "true" || str(m, "seq") != fmt.Sprint(before+1) {
		r.Fatalf("hum_submit: %v, want merged at main@%d", m, before+1)
	}
	if got := readMain(r, E.client(key), path, "main"); got != "# notes\n\nwritten by an agent\n" {
		r.Fatalf("file after the agent's merge: %q", got)
	}
	r.ok("over stdio: hum_read, hum_draft_open, hum_write (modify via the read blob), hum_submit -> main@%d", before+1)
	if res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "hum_draft_status", Arguments: map[string]any{"draft": id}}); err == nil && res.IsError {
		r.note("hum_draft_status fails against this server (it calls GET /drafts/{id}/diff and /conflicts, not served by internal/api, PR #7)")
	}
	r.note("driven by the MCP Go SDK client, not Claude Code itself")
	r.finish()
}

// Row 16: webhooks. 19.7: after a merge the webhook receives an event; with
// the receiver down, the event arrives once it is back.
func TestRow16Webhook(t *testing.T) {
	r := row(t, 16, "webhook gets the merge event; redelivered after receiver recovers")
	repo := repoName(16)
	E.createRepo(r, repo)
	key := E.writerKey(r, repo)
	c := E.client(key)

	var down atomic.Bool
	var mu sync.Mutex
	type got struct {
		id, seq int64
		typ     string
		attempt string
		sigOK   bool
	}
	var delivered []got
	var refused atomic.Int32
	var secret []byte // set from POST /webhooks before anything is merged
	recv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(req.Body)
		if down.Load() {
			refused.Add(1)
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		var ev struct {
			ID   int64  `json:"id"`
			Type string `json:"type"`
			Data struct {
				Seq int64 `json:"seq"`
			} `json:"data"`
		}
		_ = json.Unmarshal(body, &ev)
		mu.Lock()
		defer mu.Unlock()
		sigErr := events.Verify(req.Header.Get(events.HeaderSignature), body, secret, time.Now(), events.DefaultTolerance)
		delivered = append(delivered, got{id: ev.ID, seq: ev.Data.Seq, typ: ev.Type, attempt: req.Header.Get(events.HeaderAttempt), sigOK: sigErr == nil})
		w.WriteHeader(http.StatusNoContent)
	}))
	defer recv.Close()

	E.cliNote(r, "webhook", "POST/GET/DELETE /webhooks")
	x := E.do(r, http.MethodPost, "/api/v1/webhooks", E.adminKey, map[string]any{"url": recv.URL,
		"types": []string{"changeset.merged"}, "prefixes": []string{"/" + repo + "/"}}, "wh-"+repo)
	switch {
	case x.status == http.StatusCreated:
	case x.routeMissing():
		r.Skipf("POST /webhooks is not served by this server")
	case x.status == http.StatusServiceUnavailable && x.errCode() == string(apierr.Unavailable):
		r.Skipf("POST /webhooks answers 503 UNAVAILABLE: this server runs without webhooks (api.Config.Webhooks unset, e.g. humd without HUM_MASTER_KEY)")
	default:
		r.Fatalf("POST /webhooks: HTTP %d %s", x.status, x.body)
	}
	var created struct {
		Webhook struct {
			HookID string `json:"hook_id"`
			Cursor int64  `json:"cursor"`
			State  string `json:"state"`
		} `json:"webhook"`
		Secret string `json:"secret"`
	}
	decode(r, x.body, &created)
	if created.Secret == "" || created.Webhook.State != "active" {
		r.Fatalf("POST /webhooks reply %s", x.body)
	}
	mu.Lock()
	secret = []byte(created.Secret)
	mu.Unlock()
	hookID, startCursor := created.Webhook.HookID, created.Webhook.Cursor
	r.ok("POST /webhooks registered %s from event %d; the secret is returned once", hookID, startCursor)

	wait := func(what string, cond func() bool) {
		r.Helper()
		deadline := time.Now().Add(20 * time.Second)
		for !cond() {
			if time.Now().After(deadline) {
				mu.Lock()
				defer mu.Unlock()
				r.Fatalf("timed out waiting for %s; delivered %+v, refused %d", what, delivered, refused.Load())
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	has := func(seq int64) func() bool {
		return func() bool {
			mu.Lock()
			defer mu.Unlock()
			for _, d := range delivered {
				if d.seq == seq && d.typ == "changeset.merged" {
					return true
				}
			}
			return false
		}
	}

	s1 := commit(r, c, repo, "first", map[string]string{"/" + repo + "/a.txt": "a\n"})
	wait(fmt.Sprintf("changeset.merged for main@%d", s1), has(s1))
	r.ok("changeset.merged for main@%d delivered, signature verifies", s1)

	down.Store(true)
	s2 := commit(r, c, repo, "second", map[string]string{"/" + repo + "/a.txt": "a2\n"})
	wait("a refused attempt while the receiver is down", func() bool { return refused.Load() >= 2 })
	if has(s2)() {
		r.Fatalf("main@%d delivered while the receiver was down", s2)
	}
	down.Store(false)
	wait(fmt.Sprintf("redelivery of main@%d after recovery", s2), has(s2))
	mu.Lock()
	seen := slices.Clone(delivered)
	mu.Unlock()
	for _, d := range seen {
		if !d.sigOK {
			r.Fatalf("delivery %+v has a bad Hum-Signature", d)
		}
	}
	last := seen[len(seen)-1]
	if len(seen) != 2 || last.seq != s2 || last.attempt == "1" {
		r.Fatalf("deliveries %+v: want main@%d then main@%d on a retry", seen, s1, s2)
	}
	r.ok("receiver down: %d refused attempts; after recovery main@%d arrived on attempt %s, in order, nothing duplicated", refused.Load(), s2, last.attempt)
	lastEvent := last.id

	type hookRow struct {
		HookID string `json:"hook_id"`
		Cursor int64  `json:"cursor"`
		State  string `json:"state"`
	}
	var hooks struct {
		Webhooks []hookRow `json:"webhooks"`
	}
	i := -1
	// The receiver has the event as soon as it answers 200; the dispatcher
	// writes the hook's cursor and state back after that, so poll until
	// the row catches up instead of reading it once.
	wait(fmt.Sprintf("GET /webhooks to show %s active with cursor >= %d", hookID, lastEvent), func() bool {
		x = E.do(r, http.MethodGet, "/api/v1/webhooks", E.adminKey, nil, "")
		if x.status != http.StatusOK {
			r.Fatalf("GET /webhooks: HTTP %d %s", x.status, x.body)
		}
		hooks.Webhooks = nil
		decode(r, x.body, &hooks)
		i = slices.IndexFunc(hooks.Webhooks, func(h hookRow) bool { return h.HookID == hookID })
		return i >= 0 && hooks.Webhooks[i].Cursor >= lastEvent && hooks.Webhooks[i].State == "active"
	})
	r.ok("GET /webhooks shows the hook active with its cursor at event %d", hooks.Webhooks[i].Cursor)

	// Pull: the same events by cursor, filtered by the key's paths.
	pull := func(key string) []int64 {
		r.Helper()
		q := fmt.Sprintf("/api/v1/events?after=%d&types=changeset.merged&limit=100", startCursor)
		x := E.do(r, http.MethodGet, q, key, nil, "")
		if x.status != http.StatusOK {
			r.Fatalf("GET %s: HTTP %d %s", q, x.status, x.body)
		}
		var page struct {
			Events []struct {
				Data struct {
					Seq int64 `json:"seq"`
				} `json:"data"`
			} `json:"events"`
			NextAfter int64 `json:"next_after"`
		}
		decode(r, x.body, &page)
		var seqs []int64
		for _, e := range page.Events {
			seqs = append(seqs, e.Data.Seq)
		}
		return seqs
	}
	if seqs := pull(key); !slices.Contains(seqs, s1) || !slices.Contains(seqs, s2) {
		r.Fatalf("GET /events with the repo's writer key: seqs %v, want main@%d and main@%d", seqs, s1, s2)
	}
	other := repoName(16) + "-other"
	E.createRepo(r, other)
	if seqs := pull(E.writerKey(r, other)); slices.Contains(seqs, s1) || slices.Contains(seqs, s2) {
		r.Fatalf("GET /events with another repo's key shows main@%d/%d: %v", s1, s2, seqs)
	}
	r.ok("GET /events returns both merges to the repo's key and neither to a key on another repo")

	if x := E.do(r, http.MethodDelete, "/api/v1/webhooks/"+hookID, E.adminKey, nil, "whdel-"+repo); x.status != http.StatusNoContent {
		r.Fatalf("DELETE /webhooks/%s: HTTP %d %s", hookID, x.status, x.body)
	}
	if x := E.do(r, http.MethodDelete, "/api/v1/webhooks/"+hookID, E.adminKey, nil, "whdel2-"+repo); x.status != http.StatusNotFound {
		r.Fatalf("second DELETE /webhooks/%s: HTTP %d %s, want 404", hookID, x.status, x.body)
	}
	r.ok("DELETE /webhooks/{id} answers 204, then 404")
	r.finish()
}

// Row 17: the audit log is tamper-evident. 19.7: edit one audit row in the
// database by hand; `hum audit verify` names that row.
func TestRow17AuditTamper(t *testing.T) {
	r := row(t, 17, "tampered audit row is named by audit verify")
	var conn *pgx.Conn
	ctx, cancel := ctxT()
	defer cancel()
	switch {
	case E.srv != nil:
		pc, err := E.srv.Pool.Acquire(ctx)
		if err != nil {
			r.Fatalf("acquire: %v", err)
		}
		defer pc.Release()
		conn = pc.Conn()
	case E.pgDSN != "":
		var err error
		if conn, err = pgx.Connect(ctx, E.pgDSN); err != nil {
			r.Fatalf("connect HUM_E2E_PG_DSN: %v", err)
		}
		defer conn.Close(context.Background())
	default:
		r.Skipf("tampering needs the database: set HUM_E2E_PG_DSN for an external server")
	}

	repo := repoName(17)
	E.createRepo(r, repo)
	key := E.writerKey(r, repo)
	id := str(E.humOK(r, key, nil, "draft", "new", "audited", "--paths", "/"+repo+"/").obj, "draft_id")
	E.humOK(r, key, []byte("x\n"), "write", "/"+repo+"/x.txt", "--draft", id)
	idem := "e2e-row17-" + runID
	E.humOK(r, key, nil, "submit", id, "--idempotency-key", idem)

	cli := E.hum(r, E.adminKey, nil, "audit", "verify")
	cliMissing := commandMissing(cli)
	if cliMissing {
		r.gap("`hum audit verify` (CLI, PR #5)")
	}
	verify := func() (ok bool, chain string, failID int64, problem string) {
		r.Helper()
		x := E.do(r, http.MethodPost, "/api/v1/audit:verify", E.adminKey, map[string]any{}, "verify-"+fmt.Sprint(time.Now().UnixNano()))
		if !x.routeMissing() {
			var rep struct {
				OK           bool `json:"ok"`
				FirstFailure *struct {
					Chain   string `json:"chain"`
					ID      int64  `json:"id"`
					Problem string `json:"problem"`
				} `json:"first_failure"`
			}
			decode(r, x.body, &rep)
			if rep.FirstFailure == nil {
				return rep.OK, "", 0, ""
			}
			return rep.OK, rep.FirstFailure.Chain, rep.FirstFailure.ID, rep.FirstFailure.Problem
		}
		if E.srv == nil {
			r.Skipf("POST /audit:verify is not served (internal/api, PR #7)")
		}
		rep, err := E.srv.Core.VerifyAudit(ctx, E.srv.Admin, core.VerifyOptions{})
		if err != nil {
			r.Fatalf("core.VerifyAudit: %v", err)
		}
		if rep.FirstFailure == nil {
			return rep.OK, "", 0, ""
		}
		return rep.OK, rep.FirstFailure.Chain, rep.FirstFailure.ID, string(rep.FirstFailure.Problem)
	}
	if x := E.do(r, http.MethodPost, "/api/v1/audit:verify", E.adminKey, map[string]any{}, "probe-"+runID); x.routeMissing() {
		r.gap("POST /audit:verify and GET /audit routes (internal/api, PR #7): verified with core.VerifyAudit in-process")
	}
	if ok, chain, fid, _ := verify(); !ok {
		r.Fatalf("audit chain fails before any tampering: %s #%d", chain, fid)
	}
	r.ok("audit verify passes on the untouched log")

	var target int64
	if err := conn.QueryRow(ctx, `SELECT id FROM audit_log WHERE idem_key = $1 AND action = 'draft.merge'`, idem).Scan(&target); err != nil {
		r.Fatalf("find the merge's audit row: %v", err)
	}
	if _, err := conn.Exec(ctx, `UPDATE audit_log SET principal = 'user:mallory' WHERE id = $1`, target); err != nil {
		r.Fatalf("tamper: %v", err)
	}
	// The row stays edited: this row runs last, and an external server's
	// chain stays broken afterwards (tests/e2e/README.md).
	ok, chain, fid, problem := verify()
	if ok || chain != "audit" || fid != target || problem != string(core.VerifyContentChanged) {
		r.Fatalf("after editing audit row %d: ok=%v first_failure=%s #%d %s, want audit #%d content_changed", target, ok, chain, fid, problem, target)
	}
	r.ok("after editing audit row %d by hand, verify reports first_failure audit #%d content_changed", target, target)
	r.finish()
}
