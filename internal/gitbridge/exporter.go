package gitbridge

import (
	"bytes"
	"compress/zlib"
	"context"
	"crypto/sha1"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

// ExportRequest is one export run (POST /exports, 12.4).
type ExportRequest struct {
	Repo string
	// Push sends the new commits to Remote (or the repo's export_remote) with
	// the expected old head; false only computes and records them.
	Push   bool
	Remote string
	// Progress is called after every commit built.
	Progress func(ExportProgress)
}

// ExportProgress is what bridge_jobs.progress keeps for an export.
type ExportProgress struct {
	Done       int    `json:"done"`
	LastSeq    int64  `json:"last_seq"`
	LastGitSHA string `json:"last_git_sha,omitempty"`
}

// ExportResult mirrors the ExportResult schema of api/openapi.yaml.
type ExportResult struct {
	CommitsWritten int     `json:"commits_written"`
	FromSeq        int64   `json:"from_seq"`
	ToSeq          int64   `json:"to_seq"`
	Head           string  `json:"head,omitempty"`
	Pushed         bool    `json:"pushed"`
	Remote         *string `json:"remote"`
}

var (
	// ErrRemoteMoved: the remote branch head is not a commit hum exported
	// (someone pushed around hum). The push is refused; per 12.4 step 6 the
	// mount should be paused and a person decides (import as a draft, or
	// overwrite).
	ErrRemoteMoved = errors.New("gitbridge: remote branch moved outside hum")
	// ErrNoExportAnchor: the repo was imported but core has no
	// last_exported_sha, so the parent of the first exported commit (the
	// source head, 12.4) is unknown.
	ErrNoExportAnchor = errors.New("gitbridge: imported repo has no export anchor (repos.last_exported_sha)")
	// ErrNondeterministic: re-exporting already exported history gave a
	// different commit id than the one recorded. Never expected; stop.
	ErrNondeterministic = errors.New("gitbridge: re-export does not reproduce the recorded commit")
)

type builtCommit struct {
	rec    core.ExportRecord
	record bool // seq > last_exported_seq: new, to be recorded
}

type exportRun struct {
	b       *Bridge
	ctx     context.Context
	c       core.Caller
	repo    core.Repo
	prefix  string
	push    bool
	objDir  string // objects dir of the local bare repo when pushing
	commits int
	// paths are the absolute paths this export writes or may write (the
	// tree at its start, files its changesets add or change), kept while
	// export_max_level is set so they are checked again before every push.
	paths map[string]bool
	// levels caches LevelOf of paths under policy version levelsAt; it is
	// dropped when the policy version changes (countOver).
	levels   map[string]core.Level
	levelsAt int64
}

// testHookAfterLevelCheck, when set by a test, runs after checkLevels has
// passed and before anything is built or pushed.
var testHookAfterLevelCheck func()

// Export turns main changesets of a repo after the last export into git
// commits (12.4, 12.11), verifies each tree against core, optionally pushes
// them, then records progress through Bridge.RecordExport.
func (b *Bridge) Export(ctx context.Context, c core.Caller, req ExportRequest) (ExportResult, error) {
	var res ExportResult
	if b.cfg.Committer.Name == "" || b.cfg.Committer.Email == "" {
		return res, errors.New("gitbridge: Config.Committer is required for export")
	}
	repo, err := findRepo(ctx, b.core, c, req.Repo)
	if err != nil {
		return res, err
	}
	// Checked again here, not only when the job was queued (see Import).
	if err := requireRepoScope(c, repo); err != nil {
		return res, err
	}
	lastSeq, lastSHA := repo.LastExportedSeq, repo.LastExportedSHA
	if lastSHA == nil && repo.CutoverSeq > 0 {
		return res, ErrNoExportAnchor
	}
	branch := repo.DefaultBranch
	if branch == "" {
		branch = "main"
	}
	run := &exportRun{b: b, ctx: ctx, c: c, repo: repo, prefix: repo.Prefix, push: req.Push}
	startSeq, startSHA := lastSeq, lastSHA

	var g *gitRunner
	var dir, remote string
	var remoteHead, unknownRemote *core.SHA1
	if req.Push {
		remote = req.Remote
		if remote == "" {
			remote = repo.ExportRemote
		}
		if remote == "" {
			return res, invalid("repo has no export_remote; pass remote or push=false")
		}
		remote = NormalizeRemote(remote)
		if err := ValidateRemote(remote, true); err != nil {
			return res, err
		}
		res.Remote = &remote
		work, err := os.MkdirTemp(b.cfg.WorkDir, "hum-export-")
		if err != nil {
			return res, err
		}
		defer os.RemoveAll(work)
		g = b.git(work)
		if _, err := g.run(ctx, work, "", "", nil, "init", "--bare", "-q", "repo.git"); err != nil {
			return res, err
		}
		dir = filepath.Join(work, "repo.git")
		run.objDir = filepath.Join(dir, "objects")
		if remoteHead, err = g.lsRemoteHead(ctx, dir, remote, exportProtocols, branch); err != nil {
			return res, err
		}
		switch {
		case sameSHA(remoteHead, lastSHA):
		case remoteHead == nil:
			if repo.CutoverSeq > 0 {
				return res, fmt.Errorf("%w: branch %s is missing on the remote, which must hold the imported history", ErrRemoteMoved, branch)
			}
			startSeq, startSHA = 0, nil // re-export everything; ids must match
		default:
			gr, err := b.core.ResolveGit(ctx, c, repo.Name, Hex(*remoteHead))
			switch {
			case err == nil && gr.Relation == core.GitExported && gr.Ref == "main" && gr.Seq < lastSeq:
				startSeq, startSHA = gr.Seq, remoteHead // remote is behind: re-export from there
			case err == nil || isNotFound(err):
				// Maybe our own push whose RecordExport did not happen;
				// decided once the ids are rebuilt.
				unknownRemote = remoteHead
			default:
				return res, err
			}
		}
		if remoteHead != nil {
			if _, err := g.run(ctx, dir, remote, exportProtocols, nil, "fetch", "--no-tags", "--quiet", "--depth=1", "--",
				remote, "+refs/heads/"+branch+":refs/hum/remote"); err != nil {
				return res, err
			}
		}
	}
	res.FromSeq = startSeq

	rules, err := b.core.RetentionRulesAt(ctx, repo.Name, startSeq)
	if err != nil {
		return res, err
	}
	var model *Tree
	if startSeq == 0 {
		model = NewTree()
	} else {
		if model, _, err = coreTree(ctx, b.core, c, mainAt(startSeq), repo.Prefix, run.skipper(rules)); err != nil {
			return res, err
		}
	}
	model.Hash() // prime: these trees are already in the parent commit
	// Nothing has been pushed yet: refuse the whole export here rather than
	// stop halfway (D43 Q10). The export then stops at the head seen by the
	// check; changesets merged later are left to the next export.
	headSeq, err := run.checkLevels(model, startSeq, rules)
	if err != nil {
		return res, err
	}
	if testHookAfterLevelCheck != nil {
		testHookAfterLevelCheck()
	}

	parent := startSHA
	expected := remoteHead // lease for the next push
	generated := map[core.SHA1]bool{}
	anchorChecked := startSeq >= lastSeq
	checkAnchor := func() error {
		if anchorChecked {
			return nil
		}
		anchorChecked = true
		if !sameSHA(parent, lastSHA) {
			return ErrNondeterministic
		}
		return nil
	}
	var pending []builtCommit
	after := startSeq
	lastExamined := startSeq

	flush := func(final bool) error {
		if len(pending) == 0 {
			return nil
		}
		head := pending[len(pending)-1].rec.CommitSHA
		// The policy may have raised a path's level since checkLevels.
		if err := run.recheckLevels(); err != nil {
			return err
		}
		if req.Push {
			if unknownRemote != nil {
				if !generated[*unknownRemote] {
					if !final {
						return nil // keep building until we meet the remote head
					}
					return fmt.Errorf("%w: remote %s is at %s", ErrRemoteMoved, branch, Hex(*unknownRemote))
				}
				expected, unknownRemote = unknownRemote, nil
			}
			if expected == nil || *expected != head {
				if err := pushHead(ctx, g, dir, remote, branch, head, expected); err != nil {
					return err
				}
			}
			expected = &head
			res.Pushed = true
		}
		pending[len(pending)-1].rec.SkippedThrough = lastExamined
		for _, p := range pending {
			if !p.record {
				continue
			}
			p.rec.Pushed = req.Push
			if err := b.core.RecordExport(ctx, p.rec); err != nil {
				return err
			}
			res.CommitsWritten++
		}
		pending = nil
		return nil
	}

	for done := false; !done; {
		css, err := b.core.ChangesetsSince(ctx, "main", after, repo.Prefix, b.cfg.BatchSize)
		if err != nil {
			return res, err
		}
		done = len(css) < b.cfg.BatchSize
		for _, cs := range css {
			if cs.Seq > headSeq {
				done = true // merged after checkLevels: left to the next export
				break
			}
			after = cs.Seq
			if cs.Seq > lastSeq {
				if err := checkAnchor(); err != nil {
					return res, err
				}
			}
			bc, next, err := run.apply(cs, model, rules, parent)
			if err != nil {
				return res, err
			}
			rules = next
			lastExamined = cs.Seq
			if bc == nil {
				continue // D31: nothing exported in this changeset
			}
			bc.record = cs.Seq > lastSeq
			id := bc.rec.CommitSHA
			generated[id] = true
			parent = &id
			pending = append(pending, *bc)
			if req.Progress != nil {
				req.Progress(ExportProgress{Done: len(generated), LastSeq: cs.Seq, LastGitSHA: Hex(id)})
			}
		}
		if done {
			break
		}
		if err := flush(false); err != nil {
			return res, err
		}
	}
	if err := checkAnchor(); err != nil {
		return res, err
	}
	if err := flush(true); err != nil {
		return res, err
	}
	if unknownRemote != nil {
		return res, fmt.Errorf("%w: remote %s is at %s", ErrRemoteMoved, branch, Hex(*unknownRemote))
	}
	if req.Push && !sameSHA(expected, parent) && parent != nil {
		// Remote is behind but nothing new was built (cannot happen: a remote
		// behind means re-exported commits are pending). Guard anyway.
		if err := pushHead(ctx, g, dir, remote, branch, *parent, expected); err != nil {
			return res, err
		}
		res.Pushed = true
	}
	res.ToSeq = lastExamined
	if parent != nil {
		res.Head = Hex(*parent)
	}
	return res, nil
}

// checkLevels refuses an export while any path it would write is above the
// repo's export_max_level (22, DECISIONS D43 Q10): every file of the tree at
// from, and every file a changeset after from adds or changes. Paths are
// judged at their level under the current policy (core.Bridge.LevelOf), not
// the level they had when committed. Restricted paths are not skipped: that
// would make commit ids depend on the current policy (12.4). Files a
// retention rule keeps out of the export are checked too, which can only
// refuse more. nil export_max_level means no limit. The error counts the
// paths and never names them, so it does not leak restricted path names.
//
// It returns the seq of the last changeset it checked. The export goes no
// further, so a changeset merged after the check is left to the next export
// instead of being exported unchecked. With no limit it returns
// math.MaxInt64.
//
// The tree at from, and every tree the export builds, is read through
// core.Reader as the caller (core.Bridge has no listing that skips read
// authorization), and reads hide paths above the caller's max_level (K-3).
// A hidden file would be neither checked nor written: the export would pass
// and its commit ids would depend on the caller's level (D43 Q10). So first,
// with or without export_max_level, checkCaller refuses a caller below the
// highest level the repo's policy uses.
func (r *exportRun) checkLevels(model *Tree, from int64, rules core.RetentionRuleSet) (int64, error) {
	if err := r.checkCaller(); err != nil {
		return 0, err
	}
	limit := r.repo.ExportMaxLevel
	if limit == nil {
		return math.MaxInt64, nil
	}
	ctx, cc := r.ctx, r.b.core
	r.paths = map[string]bool{}
	if from > 0 {
		start := model
		if len(rules.Rules) > 0 {
			// model leaves out what retention rules skip; check that too.
			all, _, err := coreTree(ctx, cc, r.c, mainAt(from), r.prefix, nil)
			if err != nil {
				return 0, err
			}
			start = all
		}
		for rel := range start.Files() {
			r.paths[r.prefix+rel] = true
		}
	}
	head := from
	for {
		css, err := cc.ChangesetsSince(ctx, "main", head, r.prefix, r.b.cfg.BatchSize)
		if err != nil {
			return 0, err
		}
		for _, cs := range css {
			head = cs.Seq
			for _, p := range r.written(cs) {
				r.paths[p] = true
			}
		}
		if len(css) < r.b.cfg.BatchSize {
			break
		}
	}
	over, err := r.countOver(r.paths)
	if err != nil {
		return 0, err
	}
	if over > 0 {
		return 0, &core.Error{Code: apierr.PathForbidden,
			Message: fmt.Sprintf("export refused: %d path(s) in repo %s are above its export_max_level %d", over, r.repo.Name, *limit)}
	}
	return head, nil
}

// written lists the paths under the repo prefix that cs adds or changes,
// whether a retention rule skips them or not.
func (r *exportRun) written(cs core.Changeset) []string {
	var out []string
	for _, f := range cs.Files {
		if !strings.HasPrefix(f.Path, r.prefix) || f.Op == core.OpDelete || f.NewBlob == nil {
			continue
		}
		out = append(out, f.Path)
	}
	return out
}

// checkCaller refuses the export when the caller's max_level is below the
// highest level the repo's policy uses: its classification and the level of
// every rule, or the deployment default level when the repo has no policy.
// Only paths under a prefix above the caller are hidden from its reads, and
// no path of the repo is above that level, so a caller at it sees the whole
// repo. A caller below the highest level of the level config is fine as
// long as this repo uses no such level (the default deployment: levels
// 0/1/2, keys at 1, no policy).
//
// That level is LevelOf of /<repo>/.hum/policy.yaml: core.PolicySnapshot
// defines it as the highest level the repo's current policy file names, and
// never below what the rules give (D43 Q2). core.Bridge has no listing of a
// repo's rules, so this is the one question that answers it. The error
// names only levels and the repo, never a path.
func (r *exportRun) checkCaller() error {
	need, err := r.b.core.LevelOf(r.ctx, "/"+r.repo.Name+"/"+core.HumPolicyFile)
	if err != nil {
		return err
	}
	if r.c.MaxLevel < need {
		return &core.Error{Code: apierr.PathForbidden,
			Message: fmt.Sprintf("export refused: caller max_level %d is below %d, the highest level the policy of repo %s uses; "+
				"the export reads the repo as the caller and must see every file", r.c.MaxLevel, need, r.repo.Name)}
	}
	return nil
}

// countOver counts the paths above export_max_level under the policy now.
// Levels are cached under the policy version core.PolicyReader reports and
// asked from LevelOf again only once that version changes, so the check
// before every push does not call LevelOf for every path of the export each
// time. Policy reads policy_head.version on every call (13.3), so a raised
// level is seen at the next call. LevelOf may answer from a newer policy
// than the version it is cached under; that version is then already stale
// and the cache is dropped at the next call.
func (r *exportRun) countOver(paths map[string]bool) (int, error) {
	snap, err := r.b.core.Policy(r.ctx)
	if err != nil {
		return 0, err
	}
	if v := snap.Version(); r.levels == nil || v != r.levelsAt {
		r.levels, r.levelsAt = map[string]core.Level{}, v
	}
	over := 0
	for p := range paths {
		l, ok := r.levels[p]
		if !ok {
			if l, err = r.b.core.LevelOf(r.ctx, p); err != nil {
				return 0, err
			}
			r.levels[p] = l
		}
		if l > *r.repo.ExportMaxLevel {
			over++
		}
	}
	return over, nil
}

// checkChangeset checks the paths cs writes again under the policy now,
// before apply builds its commit, so a level raised after checkLevels stops
// the export before anything holding the path is pushed. checkCaller runs
// here too, with or without export_max_level: a rule above the caller added
// during the export hides files from the reads that build this commit.
func (r *exportRun) checkChangeset(cs core.Changeset) error {
	if err := r.checkCaller(); err != nil {
		return err
	}
	if r.repo.ExportMaxLevel == nil {
		return nil
	}
	ps := map[string]bool{}
	for _, p := range r.written(cs) {
		ps[p] = true
		r.paths[p] = true
	}
	over, err := r.countOver(ps)
	if err != nil {
		return err
	}
	if over > 0 {
		return &core.Error{Code: apierr.PathForbidden,
			Message: fmt.Sprintf("export stopped at main@%d: %d path(s) in repo %s are above its export_max_level %d", cs.Seq, over, r.repo.Name, *r.repo.ExportMaxLevel)}
	}
	return nil
}

// recheckLevels checks every path of this export again under the policy now,
// just before each push and record, so a level raised after checkLevels on a
// file the changesets do not touch (one of the starting tree) stops it too.
// Levels come from the cache of countOver while the policy version stays the
// same. A level raised after this check and before the push itself is not
// seen by the batch being pushed; that small window stays (12.4 step 2).
// checkCaller runs again too, with or without export_max_level, so a rule
// added above the caller during the export stops it as well.
func (r *exportRun) recheckLevels() error {
	if err := r.checkCaller(); err != nil {
		return err
	}
	if r.repo.ExportMaxLevel == nil {
		return nil
	}
	over, err := r.countOver(r.paths)
	if err != nil {
		return err
	}
	if over > 0 {
		return &core.Error{Code: apierr.PathForbidden,
			Message: fmt.Sprintf("export stopped: %d path(s) in repo %s are above its export_max_level %d", over, r.repo.Name, *r.repo.ExportMaxLevel)}
	}
	return nil
}

func mainAt(seq int64) string { return "main@" + strconv.FormatInt(seq, 10) }

func sameSHA(a, b *core.SHA1) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

func (r *exportRun) skipper(set core.RetentionRuleSet) func(string) bool {
	if len(set.Rules) == 0 {
		return nil
	}
	m := r.b.cfg.Matcher
	return func(rel string) bool { return skipExport(m, set, rel) }
}

// apply applies one changeset to model and builds its commit, or returns nil
// when the changeset exports nothing (D31). It returns the rule set in force
// after cs.
func (r *exportRun) apply(cs core.Changeset, model *Tree, rules core.RetentionRuleSet, parent *core.SHA1) (*builtCommit, core.RetentionRuleSet, error) {
	ctx, cc := r.ctx, r.b.core
	if err := r.checkChangeset(cs); err != nil {
		return nil, rules, err
	}
	next := rules
	for _, f := range cs.Files {
		if f.Path == r.prefix+core.HumConfigFile {
			// The rule set can only change where merge.yaml changed (6.13).
			var err error
			if next, err = cc.RetentionRulesAt(ctx, r.repo.Name, cs.Seq); err != nil {
				return nil, rules, err
			}
			break
		}
	}
	version := mainAt(cs.Seq)
	changed := map[string]core.Hash{} // rel path -> sha256 of new content (zero for deletes / gitlinks)
	transition := !sameSkipSet(rules, next)
	exported := 0
	if transition {
		// 12.11 rule 2: files under an added rule vanish, under a removed one
		// reappear with their content at this version. Rebuild from core.
		old := model.Files()
		t, blobs, err := coreTree(ctx, cc, r.c, version, r.prefix, r.skipper(next))
		if err != nil {
			return nil, rules, err
		}
		*model = *t
		for _, p := range Diff(old, model.Files()) {
			changed[p] = blobs[p]
		}
	} else {
		skip := r.skipper(next)
		var files []core.ChangesetFile
		var hashes []core.Hash
		for _, f := range cs.Files {
			if !strings.HasPrefix(f.Path, r.prefix) {
				continue // another repo's part of the changeset
			}
			rel := strings.TrimPrefix(f.Path, r.prefix)
			if skip != nil && skip(rel) {
				continue
			}
			files = append(files, f)
			if f.Op != core.OpDelete && f.NewBlob != nil && f.NewMode != core.ModeGitlink {
				hashes = append(hashes, *f.NewBlob)
			}
		}
		infos, err := blobInfos(ctx, cc, hashes)
		if err != nil {
			return nil, rules, err
		}
		// Deletes first, so a path that turns from file into directory (or
		// back) in one changeset ends up right.
		for pass := 0; pass < 2; pass++ {
			for _, f := range files {
				del := f.Op == core.OpDelete || f.NewBlob == nil
				if del != (pass == 0) {
					continue
				}
				rel := strings.TrimPrefix(f.Path, r.prefix)
				exported++
				if del {
					model.Delete(rel)
					changed[rel] = core.Hash{}
					continue
				}
				gm, err := GitMode(f.NewMode)
				if err != nil {
					return nil, rules, err
				}
				var id core.SHA1
				if f.NewMode == core.ModeGitlink {
					if id, err = readGitlink(ctx, cc, r.c, version, f.Path); err != nil {
						return nil, rules, err
					}
				} else {
					info, ok := infos[*f.NewBlob]
					if !ok {
						return nil, rules, fmt.Errorf("gitbridge: no blob info for %s at %s", f.Path, version)
					}
					id = info.GitSHA1
				}
				model.Set(rel, FileEntry{Mode: gm, ID: id})
				changed[rel] = *f.NewBlob
			}
		}
	}
	if !transition && exported == 0 {
		return nil, next, nil
	}
	root, trees := model.Hash()
	r.commits++
	if r.b.shouldVerify(r.commits-1, false) {
		t, _, err := coreTree(ctx, cc, r.c, version, r.prefix, r.skipper(next))
		if err != nil {
			return nil, rules, err
		}
		if got, _ := t.Hash(); got != root {
			return nil, rules, &TreeMismatchError{Where: "export", Seq: cs.Seq, Want: got, Got: root}
		}
	}
	var trailers []string
	if transition {
		trailers = addedSkipPatterns(rules, next)
	}
	commit := ExportCommit(cs, root, parent, r.b.cfg.Committer, trailers)
	data := commit.Encode()
	id := HashObject("commit", data)

	if r.push {
		for _, t := range trees {
			if err := writeLoose(r.objDir, "tree", t.Data); err != nil {
				return nil, rules, err
			}
		}
		for rel, blob := range changed {
			e, ok := model.Get(rel)
			if !ok || e.Mode == ModeGitlink {
				continue
			}
			if err := r.writeBlob(version, rel, blob, e.ID); err != nil {
				return nil, rules, err
			}
		}
		if err := writeLoose(r.objDir, "commit", data); err != nil {
			return nil, rules, err
		}
	}
	rec := core.ExportRecord{
		Repo: r.repo.Name, Seq: cs.Seq, CommitSHA: id, RootTreeSHA: root,
		ChangedTrees: map[string]core.SHA1{}, TreeEntries: map[string]int{}, SkippedThrough: cs.Seq,
	}
	for _, t := range trees {
		rec.ChangedTrees[r.prefix+t.Dir] = t.ID
		rec.TreeEntries[r.prefix+t.Dir] = t.Entries
	}
	return &builtCommit{rec: rec}, next, nil
}

func (r *exportRun) writeBlob(version, rel string, blob core.Hash, want core.SHA1) error {
	p := loosePath(r.objDir, want)
	if _, err := os.Stat(p); err == nil {
		return nil
	}
	infos, err := blobInfos(r.ctx, r.b.core, []core.Hash{blob})
	if err != nil {
		return err
	}
	info, ok := infos[blob]
	if !ok {
		return fmt.Errorf("gitbridge: no blob info for %s at %s", rel, version)
	}
	rc, err := r.b.cfg.Content.Open(r.ctx, r.c, version, r.prefix+rel, blob)
	if err != nil {
		return err
	}
	defer rc.Close()
	return writeLooseStream(r.objDir, "blob", info.Size, rc, want)
}

func loosePath(objDir string, id core.SHA1) string {
	h := Hex(id)
	return filepath.Join(objDir, h[:2], h[2:])
}

// writeLoose writes a loose object (zlib of "<kind> <len>\0<data>").
func writeLoose(objDir, kind string, data []byte) error {
	return writeLooseStream(objDir, kind, int64(len(data)), bytes.NewReader(data), HashObject(kind, data))
}

// writeLooseStream writes a loose object from a stream of known size and
// checks that its id is want.
func writeLooseStream(objDir, kind string, size int64, r io.Reader, want core.SHA1) error {
	final := loosePath(objDir, want)
	if _, err := os.Stat(final); err == nil {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(final), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(final), "tmp_obj_")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	zw := zlib.NewWriter(tmp)
	h := sha1.New()
	w := io.MultiWriter(zw, h)
	fmt.Fprintf(w, "%s %d\x00", kind, size)
	n, err := io.Copy(w, r)
	if err == nil && n != size {
		err = fmt.Errorf("gitbridge: object size %d, want %d", n, size)
	}
	if cerr := zw.Close(); err == nil {
		err = cerr
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	var got core.SHA1
	copy(got[:], h.Sum(nil))
	if got != want {
		return fmt.Errorf("gitbridge: content hashes to %s, want %s", Hex(got), Hex(want))
	}
	return os.Rename(tmp.Name(), final)
}

// pushHead pushes head to refs/heads/<branch> only if the remote branch is
// still at expected (nil: must not exist), so a branch moved by someone else
// is never overwritten (12.4 step 6).
func pushHead(ctx context.Context, g *gitRunner, dir, remote, branch string, head core.SHA1, expected *core.SHA1) error {
	lease := "--force-with-lease=refs/heads/" + branch + ":"
	if expected != nil {
		lease += Hex(*expected)
	}
	_, err := g.run(ctx, dir, remote, exportProtocols, nil, "push", "--quiet", "--no-verify", lease, "--",
		remote, Hex(head)+":refs/heads/"+branch)
	if err != nil {
		var ge *gitError
		if errors.As(err, &ge) && (strings.Contains(ge.stderr, "stale info") || strings.Contains(ge.stderr, "rejected")) {
			return fmt.Errorf("%w: %v", ErrRemoteMoved, err)
		}
		return &core.Error{Code: apierr.Unavailable, Message: "push failed", Cause: err}
	}
	return nil
}
