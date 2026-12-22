package gitbridge

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

// ImportRequest is one import (POST /imports, 12.2).
type ImportRequest struct {
	Repo      string // repo name, e.g. "hum"; must exist with no content on main
	RemoteURL string // https URL or an absolute server path, plain or file:///abs/path (D22)
	Branch    string // default: the remote's HEAD branch; the one used is stored as repos.default_branch
	// Resume continues after this commit of the first-parent chain (from
	// bridge_jobs.progress.last_git_sha); nil starts from the root. Commits
	// already in git_map are idempotent anyway (AppendImported).
	Resume *core.SHA1
	// Progress is called after every imported commit.
	Progress func(ImportProgress)
}

// ImportProgress is what bridge_jobs.progress keeps for an import.
type ImportProgress struct {
	Done       int    `json:"done"`
	Total      int    `json:"total"`
	LastGitSHA string `json:"last_git_sha,omitempty"`
}

// ImportResult mirrors the ImportResult schema of api/openapi.yaml.
type ImportResult struct {
	CommitsImported   int    `json:"commits_imported"`
	SideCommitsMapped int    `json:"side_commits_mapped"`
	FilesVerified     int    `json:"files_verified"`
	TreeMismatches    int    `json:"tree_mismatches"`
	LegacyRef         string `json:"legacy_ref"`
	LegacyHeadSeq     int64  `json:"legacy_head_seq"`
	SnapshotSeq       int64  `json:"snapshot_seq"`
	SourceHead        string `json:"source_head"`
	// NotRebuildable counts commits whose raw object cannot be rebuilt byte
	// for byte from the parsed metadata (odd signature formatting). Their
	// trees still verify; only git_commits replay would differ.
	NotRebuildable int `json:"not_rebuildable,omitempty"`
}

// TreeMismatchError says which commit's tree did not match (12.2 step 5).
type TreeMismatchError struct {
	Commit core.SHA1 // source commit (import) or the commit being built (export)
	Seq    int64     // changeset seq (export)
	Want   core.SHA1 // tree in the source commit
	Got    core.SHA1 // tree recomputed in hum
	Where  string    // "local" (diff applied in gitbridge) or "core" (read back from core)
}

func (e *TreeMismatchError) Error() string {
	if e.Where == "export" {
		return fmt.Sprintf("gitbridge: export tree mismatch at main@%d: interval table %s, exporter %s", e.Seq, Hex(e.Want), Hex(e.Got))
	}
	return fmt.Sprintf("gitbridge: tree mismatch at commit %s (%s): source %s, hum %s", Hex(e.Commit), e.Where, Hex(e.Want), Hex(e.Got))
}

// Bridge does imports and exports for one deployment.
type Bridge struct {
	core Core
	cfg  Config
}

// New returns a Bridge over core.
func New(cc Core, cfg Config) *Bridge {
	c := cfg.withDefaults()
	if c.Content == nil {
		c.Content = readerContent{core: cc, http: c.HTTPClient}
	}
	return &Bridge{core: cc, cfg: c}
}

func (b *Bridge) git(home string) *gitRunner {
	return &gitRunner{bin: b.cfg.Git, home: home, creds: b.cfg.Credentials}
}

func invalid(msg string) error { return &core.Error{Code: apierr.InvalidArgument, Message: msg} }

func unixTime(sec int64) time.Time { return time.Unix(sec, 0).UTC() }

// Import fetches the source repository into a temporary bare repo, appends
// its first-parent history to legacy/<repo> one changeset per commit,
// verifies every tree, then writes the import snapshot on main (12.2).
// A history whose new commits (side commits included) add, change or delete
// .hum/policy.yaml, or whose head has it, is refused with INVALID_ARGUMENT
// before anything is written (scanPolicy). A session key, or a caller whose
// max_level is below the highest level the repo's policy uses, is refused
// before anything is fetched (refuseSession, checkCallerLevel).
func (b *Bridge) Import(ctx context.Context, c core.Caller, req ImportRequest) (ImportResult, error) {
	var res ImportResult
	req.RemoteURL = NormalizeRemote(req.RemoteURL)
	if err := ValidateRemote(req.RemoteURL, false); err != nil {
		return res, err
	}
	if req.Branch != "" {
		if err := ValidateBranch(req.Branch); err != nil {
			return res, err
		}
	}
	if err := refuseSession(c); err != nil {
		return res, err
	}
	repo, err := findRepo(ctx, b.core, c, req.Repo)
	if err != nil {
		return res, err
	}
	// Checked again here, not only when the job was queued: the job runs as
	// its key re-authenticated, whose paths may have changed since.
	if err := requireRepoScope(c, repo); err != nil {
		return res, err
	}
	// The import verifies every tree it writes by reading it back as the
	// caller; a caller below the repo's levels would store content it then
	// cannot see. Refused here, before anything is fetched or written.
	if err := checkCallerLevel(ctx, b.core, c, repo, "import"); err != nil {
		return res, err
	}
	work, err := os.MkdirTemp(b.cfg.WorkDir, "hum-import-")
	if err != nil {
		return res, err
	}
	defer os.RemoveAll(work)
	g := b.git(work)
	if _, err := g.run(ctx, work, "", "", nil, "init", "--bare", "-q", "repo.git"); err != nil {
		return res, err
	}
	dir := work + "/repo.git"
	branch := req.Branch
	if branch == "" {
		if branch, err = g.defaultBranch(ctx, dir, req.RemoteURL, importProtocols); err != nil {
			return res, err
		}
		if err := ValidateBranch(branch); err != nil {
			return res, err
		}
	}
	if _, err := g.run(ctx, dir, req.RemoteURL, importProtocols, nil,
		"fetch", "--no-tags", "--quiet", "--", req.RemoteURL, "+refs/heads/"+branch+":refs/heads/"+branch); err != nil {
		return res, err
	}
	out, err := g.run(ctx, dir, "", "", nil, "rev-list", "--first-parent", "--reverse", "refs/heads/"+branch, "--")
	if err != nil {
		return res, err
	}
	var chain []core.SHA1
	for _, l := range strings.Fields(string(out)) {
		id, err := ParseSHA(l)
		if err != nil {
			return res, err
		}
		chain = append(chain, id)
	}
	if len(chain) == 0 {
		return res, invalid("source branch has no commits")
	}

	cat, err := g.startCatFile(ctx, dir)
	if err != nil {
		return res, err
	}
	defer cat.Close()

	im := &importer{ctx: ctx, b: b, c: c, g: g, dir: dir, cat: cat, prefix: repo.Prefix, repo: req.Repo, blobs: map[levelBlob]core.Hash{}}
	names := im.newNameCheck()
	start := 0
	model := NewTree()
	prevTree := EmptyTreeSHA
	if req.Resume != nil {
		idx := -1
		for i, id := range chain {
			if id == *req.Resume {
				idx = i
				break
			}
		}
		if idx < 0 {
			return res, invalid("resume commit is not on the source branch")
		}
		raw, err := cat.read(chain[idx], "commit")
		if err != nil {
			return res, err
		}
		pc, err := ParseCommit(raw)
		if err != nil {
			return res, err
		}
		if err := im.loadTree(pc.Tree, "", model); err != nil {
			return res, err
		}
		prevTree = pc.Tree
		start = idx + 1
	}

	// Refuse a history that touches .hum/policy.yaml before anything is
	// written: no legacy ref, content or metadata (see policyscan.go).
	sides := map[int][]core.SHA1{}
	hit, err := scanPolicy(ctx, im, chain, start, prevTree, sides)
	if err != nil {
		return res, err
	}
	if hit != nil {
		return res, policyRefused(hit, repo.Prefix)
	}
	// Every name, and every pair of names core would take for one
	// (CASE_COLLISION), is checked before the first write (EnsureLegacyRef), so a
	// rejected source leaves nothing behind in core. On a resume the resume
	// commit's whole tree is checked first: it is the base the next commits
	// are diffed against.
	checkFrom := start
	if req.Resume != nil {
		checkFrom = start - 1
	}
	if err := names.commits(EmptyTreeSHA, chain[checkFrom:]); err != nil {
		return res, err
	}

	legacy, err := b.core.EnsureLegacyRef(ctx, c, req.Repo)
	if err != nil {
		return res, err
	}
	res.LegacyRef = legacy.Name

	var last core.ChangesetRef
	for i := start; i < len(chain); i++ {
		id := chain[i]
		raw, err := cat.read(id, "commit")
		if err != nil {
			return res, err
		}
		pc, err := ParseCommit(raw)
		if err != nil {
			return res, fmt.Errorf("gitbridge: commit %s: %w", Hex(id), err)
		}
		if !Rebuildable(raw) {
			res.NotRebuildable++
		}
		if i > 0 && (len(pc.Parents) == 0 || pc.Parents[0] != chain[i-1]) {
			return res, fmt.Errorf("gitbridge: commit %s is not a first-parent child of %s", Hex(id), Hex(chain[i-1]))
		}
		changes, err := im.diff(prevTree, pc.Tree, "")
		if err != nil {
			return res, fmt.Errorf("gitbridge: commit %s: %w", Hex(id), err)
		}
		files, err := im.files(changes)
		if err != nil {
			return res, fmt.Errorf("gitbridge: commit %s: %w", Hex(id), err)
		}
		var side []core.SHA1
		var sideMeta []core.GitCommitMeta
		if len(pc.Parents) > 1 {
			side = sides[i] // listed by scanPolicy
			if sideMeta, err = im.commitMetas(side); err != nil {
				return res, err
			}
		}
		ic := core.ImportedChangeset{
			Repo: req.Repo, GitSHA: id, TreeSHA: pc.Tree, Parents: pc.Parents, SideCommits: side, SideCommitMeta: sideMeta,
			AuthorName: pc.Author.Name, AuthorEmail: pc.Author.Email, AuthorTime: unixTime(pc.Author.When), AuthorTZ: pc.Author.TZ,
			CommitterName: pc.Committer.Name, CommitterEmail: pc.Committer.Email, CommitterTime: unixTime(pc.Committer.When), CommitterTZ: pc.Committer.TZ,
			RawMessage: pc.Message, ExtraHeaders: pc.ExtraHeaders, Files: files,
		}
		if last, err = b.core.AppendImported(ctx, c, ic); err != nil {
			return res, fmt.Errorf("gitbridge: append commit %s: %w", Hex(id), err)
		}
		// Local check: the diff applied to our model gives the source tree.
		for _, ch := range changes {
			if ch.del {
				model.Delete(ch.path)
			} else {
				model.Set(ch.path, ch.entry)
			}
		}
		if got, _ := model.Hash(); got != pc.Tree {
			res.TreeMismatches++
			return res, &TreeMismatchError{Commit: id, Want: pc.Tree, Got: got, Where: "local"}
		}
		// Core check: re-read the version from core (12.2 step 5).
		if b.shouldVerify(i-start, i == len(chain)-1) {
			version := last.Ref + "@" + strconv.FormatInt(last.Seq, 10)
			t, _, err := coreTree(ctx, b.core, c, version, repo.Prefix, nil)
			if err != nil {
				return res, err
			}
			if got, _ := t.Hash(); got != pc.Tree {
				res.TreeMismatches++
				return res, &TreeMismatchError{Commit: id, Want: pc.Tree, Got: got, Where: "core"}
			}
			res.FilesVerified += t.Len()
		}
		res.CommitsImported++
		res.SideCommitsMapped += len(side)
		prevTree = pc.Tree
		if req.Progress != nil {
			req.Progress(ImportProgress{Done: i + 1, Total: len(chain), LastGitSHA: Hex(id)})
		}
	}
	head := chain[len(chain)-1]
	res.SourceHead = Hex(head)
	res.LegacyHeadSeq = last.Seq
	if start == len(chain) {
		// Resumed after the last commit: nothing appended this run.
		lh, err := b.core.EnsureLegacyRef(ctx, c, req.Repo)
		if err != nil {
			return res, err
		}
		res.LegacyHeadSeq = lh.HeadSeq
	}
	// Record the source so export pushes back to the branch imported here,
	// not to a guessed "main" (12.4). req.RemoteURL passed ValidateRemote: an
	// https URL without user info or a server path, so no credentials.
	snap, err := b.core.SnapshotToMain(ctx, c, req.Repo, head, core.ImportSource{RemoteURL: req.RemoteURL, SourceBranch: branch})
	if err != nil {
		return res, err
	}
	res.SnapshotSeq = snap.Seq
	headTree, _ := model.Hash()
	t, _, err := coreTree(ctx, b.core, c, snap.Ref+"@"+strconv.FormatInt(snap.Seq, 10), repo.Prefix, nil)
	if err != nil {
		return res, err
	}
	if got, _ := t.Hash(); got != headTree {
		res.TreeMismatches++
		return res, &TreeMismatchError{Commit: head, Want: headTree, Got: got, Where: "core"}
	}
	return res, nil
}

func (b *Bridge) shouldVerify(n int, last bool) bool {
	if b.cfg.VerifyEvery < 0 {
		return last
	}
	return last || n%b.cfg.VerifyEvery == 0
}

type importer struct {
	ctx    context.Context
	b      *Bridge
	c      core.Caller
	g      *gitRunner
	dir    string
	cat    *catFile
	prefix string
	repo   string
	blobs  map[levelBlob]core.Hash // (level, git blob id) -> sha256 already stored
}

// levelBlob keys the importer's cache of stored content: the same git blob
// under paths of different levels is stored once per level (13.4).
type levelBlob struct {
	level core.Level
	id    core.SHA1
}

// change is one path changed between two trees (like a line of
// `git diff-tree -r --no-renames`).
type change struct {
	path  string
	del   bool
	old   *FileEntry
	entry FileEntry // new entry when !del
}

func (im *importer) treeEntries(id core.SHA1) (map[string]TreeEntry, error) {
	if id == EmptyTreeSHA {
		return map[string]TreeEntry{}, nil
	}
	data, err := im.cat.read(id, "tree")
	if err != nil {
		return nil, err
	}
	es, err := ParseTree(data)
	if err != nil {
		return nil, err
	}
	m := make(map[string]TreeEntry, len(es))
	for _, e := range es {
		if e.Mode != ModeTree {
			if _, err := CoreMode(e.Mode); err != nil {
				return nil, fmt.Errorf("%s: %w", e.Name, err)
			}
		}
		m[e.Name] = e
	}
	return m, nil
}

// diff compares two trees recursively, skipping identical subtrees.
func (im *importer) diff(a, b core.SHA1, prefix string) ([]change, error) {
	if a == b {
		return nil, nil
	}
	ea, err := im.treeEntries(a)
	if err != nil {
		return nil, err
	}
	eb, err := im.treeEntries(b)
	if err != nil {
		return nil, err
	}
	names := map[string]bool{}
	for n := range ea {
		names[n] = true
	}
	for n := range eb {
		names[n] = true
	}
	sorted := make([]string, 0, len(names))
	for n := range names {
		sorted = append(sorted, n)
	}
	sort.Strings(sorted)
	var out []change
	for _, n := range sorted {
		x, inA := ea[n]
		y, inB := eb[n]
		p := prefix + n
		aTree, bTree := inA && x.Mode == ModeTree, inB && y.Mode == ModeTree
		switch {
		case aTree && bTree:
			sub, err := im.diff(x.ID, y.ID, p+"/")
			if err != nil {
				return nil, err
			}
			out = append(out, sub...)
			continue
		case aTree:
			sub, err := im.diff(x.ID, EmptyTreeSHA, p+"/")
			if err != nil {
				return nil, err
			}
			out = append(out, sub...)
		case inA && (!inB || bTree || x != y):
			if !inB || bTree {
				old := FileEntry{Mode: x.Mode, ID: x.ID}
				out = append(out, change{path: p, del: true, old: &old})
			}
		}
		switch {
		case bTree && !aTree:
			sub, err := im.diff(EmptyTreeSHA, y.ID, p+"/")
			if err != nil {
				return nil, err
			}
			out = append(out, sub...)
		case inB && !bTree && (!inA || aTree || x != y):
			ch := change{path: p, entry: FileEntry{Mode: y.Mode, ID: y.ID}}
			if inA && !aTree {
				old := FileEntry{Mode: x.Mode, ID: x.ID}
				ch.old = &old
			}
			out = append(out, ch)
		}
	}
	return out, nil
}

// files turns changes into core's ImportedFile list, storing new content.
// Deletes come first so a file replaced by a directory (or the reverse) is
// closed before the new path opens.
func (im *importer) files(changes []change) ([]core.ImportedFile, error) {
	var dels, rest []core.ImportedFile
	for _, ch := range changes {
		abs := im.prefix + ch.path
		if ch.del {
			m, _ := CoreMode(ch.old.Mode)
			dels = append(dels, core.ImportedFile{Path: abs, Op: core.OpDelete, Mode: m})
			continue
		}
		m, err := CoreMode(ch.entry.Mode)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", ch.path, err)
		}
		op := core.OpAdd
		if ch.old != nil {
			op = core.OpModify
			if ch.old.ID == ch.entry.ID && ch.old.Mode != ch.entry.Mode {
				op = core.OpChmod
			}
		}
		h, err := im.storeContent(abs, ch.entry)
		if err != nil {
			var le *levelError
			if errors.As(err, &le) {
				// No path: the job status must not name a restricted path.
				// The caller adds the commit id.
				return nil, le.err
			}
			return nil, fmt.Errorf("%s: %w", ch.path, err)
		}
		rest = append(rest, core.ImportedFile{Path: abs, Op: op, Blob: &h, Mode: m})
	}
	return append(dels, rest...), nil
}

// levelError marks a failure to find or store at a path's level (LevelOf,
// PutBlob). Such failures concern restricted paths most of all, so they are
// reported with the commit id only, never the path (job status is visible to
// callers who may not see the path).
type levelError struct{ err error }

func (e *levelError) Error() string { return e.err.Error() }
func (e *levelError) Unwrap() error { return e.err }

// storeContent stores a blob (streamed from cat-file) or, for a gitlink, the
// submodule commit id as 40 hex characters, at the level of path abs under
// the current policy (core.Bridge.LevelOf, #130 S-4), so restricted content
// never lands at a lower level first.
//
// Errors from LevelOf and PutBlob (an unknown level, a level the store
// refuses) come back as *levelError, which files reports without the path.
func (im *importer) storeContent(abs string, e FileEntry) (core.Hash, error) {
	ctx := im.ctx
	level, err := im.b.core.LevelOf(ctx, abs)
	if err != nil {
		return core.Hash{}, &levelError{err}
	}
	if e.Mode == ModeGitlink {
		s := Hex(e.ID)
		info, err := im.b.core.PutBlob(ctx, level, int64(len(s)), strings.NewReader(s))
		if err != nil {
			return core.Hash{}, &levelError{err}
		}
		return info.SHA256, nil
	}
	key := levelBlob{level: level, id: e.ID}
	if h, ok := im.blobs[key]; ok {
		return h, nil
	}
	typ, size, r, err := im.cat.open(e.ID)
	if err != nil {
		return core.Hash{}, err
	}
	if typ != "blob" {
		return core.Hash{}, fmt.Errorf("object %s is a %s, want blob", Hex(e.ID), typ)
	}
	info, err := im.b.core.PutBlob(ctx, level, size, r)
	ferr := im.cat.finish()
	if err != nil {
		return core.Hash{}, &levelError{err}
	}
	if ferr != nil {
		return core.Hash{}, ferr
	}
	if info.GitSHA1 != e.ID {
		return core.Hash{}, fmt.Errorf("stored blob has git id %s, source %s", Hex(info.GitSHA1), Hex(e.ID))
	}
	im.blobs[key] = info.SHA256
	return info.SHA256, nil
}

// sideCommits lists commits a merge brings in: reachable from parents 2..n
// but not from the first parent (relation 2 in git_map).
func (im *importer) sideCommits(ctx context.Context, parents []core.SHA1) ([]core.SHA1, error) {
	args := []string{"rev-list", "--reverse", "--topo-order"}
	for _, p := range parents[1:] {
		args = append(args, Hex(p))
	}
	args = append(args, "^"+Hex(parents[0]), "--")
	out, err := im.g.run(ctx, im.dir, "", "", nil, args...)
	if err != nil {
		return nil, err
	}
	var ids []core.SHA1
	for _, l := range strings.Fields(string(out)) {
		id, err := ParseSHA(l)
		if err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, nil
}

// commitMetas reads the raw metadata of side commits, so core stores a
// git_commits row for each and they can be rebuilt with the same sha
// (12.2 step 3).
func (im *importer) commitMetas(ids []core.SHA1) ([]core.GitCommitMeta, error) {
	out := make([]core.GitCommitMeta, 0, len(ids))
	for _, id := range ids {
		raw, err := im.cat.read(id, "commit")
		if err != nil {
			return nil, err
		}
		pc, err := ParseCommit(raw)
		if err != nil {
			return nil, fmt.Errorf("gitbridge: side commit %s: %w", Hex(id), err)
		}
		out = append(out, core.GitCommitMeta{GitSHA: id, TreeSHA: pc.Tree, Parents: pc.Parents,
			AuthorName: pc.Author.Name, AuthorEmail: pc.Author.Email, AuthorTime: unixTime(pc.Author.When), AuthorTZ: pc.Author.TZ,
			CommitterName: pc.Committer.Name, CommitterEmail: pc.Committer.Email, CommitterTime: unixTime(pc.Committer.When),
			CommitterTZ: pc.Committer.TZ, RawMessage: pc.Message, ExtraHeaders: pc.ExtraHeaders})
	}
	return out, nil
}

// loadTree fills t with every file of a git tree (used when resuming).
func (im *importer) loadTree(id core.SHA1, prefix string, t *Tree) error {
	es, err := im.treeEntries(id)
	if err != nil {
		return err
	}
	for name, e := range es {
		if e.Mode == ModeTree {
			if err := im.loadTree(e.ID, prefix+name+"/", t); err != nil {
				return err
			}
			continue
		}
		t.Set(prefix+name, FileEntry{Mode: e.Mode, ID: e.ID})
	}
	return nil
}
