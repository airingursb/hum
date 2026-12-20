package gitbridge

import (
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

// fakeCore is an in-memory stand-in for the parts of core.Service gitbridge
// uses. Every line keeps a full file map per version, which is slow but
// obviously right.
type fakeCore struct {
	mu        sync.Mutex
	repos     map[string]*core.Repo
	blobs     map[core.Hash][]byte
	lines     map[string]*fakeLine
	gitmap    map[core.SHA1]core.GitResolution
	sideMeta  map[core.SHA1]core.GitCommitMeta // SideCommitMeta seen by AppendImported
	retention map[string][]core.RetentionRuleSet
	records   []core.ExportRecord

	// levels maps a path prefix to its level (LevelOf); blobLevels records
	// the levels PutBlob stored each hash at, like blobs.level rows.
	levels          map[string]core.Level
	blobLevels      map[core.Hash]map[core.Level]bool
	levelCalls      int
	policyFileCalls int
	// levelConfig is what Levels returns; nil = core.DefaultLevelConfig.
	// policyVersion is the Version of Policy snapshots; setLevel bumps it.
	levelConfig   *core.LevelConfig
	policyVersion int64
	// hideAbove: ListTree and ReadFiles hide paths above the caller's
	// MaxLevel, as reads do once levels are enforced (K-3).
	hideAbove bool
	// unstorable: PutBlob refuses these levels, like a level missing from
	// the level config (InvalidArgument).
	unstorable map[core.Level]bool

	// snapshotSetsAnchor: SnapshotToMain also sets last_exported_seq/sha to
	// the snapshot and the source head (what this package asks core to do).
	snapshotSetsAnchor bool
	pageLimit          int // ListTree page size, small to exercise cursors
	failAppendAt       int // fail AppendImported once at this call number (1-based)
	appendCalls        int
	failRecordAt       int // fail RecordExport once at this call number
	recordCalls        int
}

type fakeFile struct {
	mode core.Mode
	blob core.Hash
}

type fakeLine struct {
	name     string
	versions []map[string]fakeFile // versions[0] is empty
	sets     []core.Changeset      // sets[i] is seq i+1
}

func newFakeCore() *fakeCore {
	return &fakeCore{
		repos: map[string]*core.Repo{}, blobs: map[core.Hash][]byte{}, gitmap: map[core.SHA1]core.GitResolution{},
		sideMeta:  map[core.SHA1]core.GitCommitMeta{},
		lines:     map[string]*fakeLine{"main": {name: "main", versions: []map[string]fakeFile{{}}}},
		retention: map[string][]core.RetentionRuleSet{},
		levels:    map[string]core.Level{}, blobLevels: map[core.Hash]map[core.Level]bool{},
		snapshotSetsAnchor: true, pageLimit: 3,
	}
}

var _ Core = (*fakeCore)(nil)

func notFound(what string) error {
	return &core.Error{Code: apierr.NotFound, Message: what + " not found"}
}

func (f *fakeCore) addRepo(name string) *core.Repo {
	// DefaultBranch stays empty like a fresh repos row: only an import
	// (SnapshotToMain with an ImportSource) records it.
	r := &core.Repo{ID: int16(len(f.repos) + 1), Name: name, Prefix: "/" + name + "/", Mode: core.RepoNormal}
	f.repos[name] = r
	return r
}

func (f *fakeCore) put(data []byte) core.Hash {
	h := sha256.Sum256(data)
	f.blobs[h] = append([]byte(nil), data...)
	return h
}

// LevelOf: the longest prefix in levels that path starts with, else 1 (the
// default level of DefaultLevelConfig). /<repo>/.hum/policy.yaml is raised
// to the highest level of any prefix in levels under /<repo>/, like
// core.PolicySnapshot.LevelOf (D43 Q2). levelCalls counts the other paths
// only; policyFileCalls counts those.
func (f *fakeCore) LevelOf(_ context.Context, path string) (core.Level, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := fakePolicyFileRepo(path); ok {
		f.policyFileCalls++
	} else {
		f.levelCalls++
	}
	return f.levelLocked(path), nil
}

func (f *fakeCore) levelLocked(path string) core.Level {
	best, lv := -1, core.Level(1)
	for p, l := range f.levels {
		if strings.HasPrefix(path, p) && len(p) > best {
			best, lv = len(p), l
		}
	}
	if repo, ok := fakePolicyFileRepo(path); ok {
		for p, l := range f.levels {
			if strings.HasPrefix(p, "/"+repo+"/") && l > lv {
				lv = l
			}
		}
	}
	return lv
}

// fakePolicyFileRepo: path is /<repo>/.hum/policy.yaml.
func fakePolicyFileRepo(path string) (string, bool) {
	rest, ok := strings.CutSuffix(path, "/"+core.HumPolicyFile)
	if !ok || !strings.HasPrefix(rest, "/") || strings.Contains(rest[1:], "/") || rest == "/" {
		return "", false
	}
	return rest[1:], true
}

// hidden: hideAbove is set and path is above c's max_level.
func (f *fakeCore) hidden(c core.Caller, path string) bool {
	return f.hideAbove && f.levelLocked(path) > c.MaxLevel
}

func (f *fakeCore) Levels() core.LevelConfig {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.levelConfig != nil {
		return *f.levelConfig
	}
	return core.DefaultLevelConfig()
}

func (f *fakeCore) Policy(context.Context) (core.PolicySnapshot, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return fakePolicy{f: f, version: f.policyVersion}, nil
}

// fakePolicy is a snapshot of the fake's levels; only Version is read by
// the bridge.
type fakePolicy struct {
	f       *fakeCore
	version int64
}

func (p fakePolicy) LevelOf(path string) core.Level {
	p.f.mu.Lock()
	defer p.f.mu.Unlock()
	return p.f.levelLocked(path)
}

func (p fakePolicy) AgentRule(string) (core.AgentRead, map[string]string) {
	return core.AgentAllow, nil
}

func (p fakePolicy) Version() int64 { return p.version }

func (f *fakeCore) PutBlob(_ context.Context, level core.Level, size int64, body io.Reader) (core.BlobInfo, error) {
	data, err := io.ReadAll(io.LimitReader(body, size+1))
	if err != nil {
		return core.BlobInfo{}, err
	}
	if int64(len(data)) != size {
		return core.BlobInfo{}, fmt.Errorf("fake: size %d, got %d", size, len(data))
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.unstorable[level] {
		return core.BlobInfo{}, &core.Error{Code: apierr.InvalidArgument, Message: fmt.Sprintf("level %d is not in the level config", level)}
	}
	h := f.put(data)
	if f.blobLevels[h] == nil {
		f.blobLevels[h] = map[core.Level]bool{}
	}
	f.blobLevels[h][level] = true
	return core.BlobInfo{SHA256: h, GitSHA1: HashObject("blob", data), Size: size}, nil
}

func (f *fakeCore) BlobInfo(_ context.Context, hashes []core.Hash) (map[core.Hash]core.BlobInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := map[core.Hash]core.BlobInfo{}
	for _, h := range hashes {
		if d, ok := f.blobs[h]; ok {
			out[h] = core.BlobInfo{SHA256: h, GitSHA1: HashObject("blob", d), Size: int64(len(d))}
		}
	}
	return out, nil
}

func (f *fakeCore) EnsureLegacyRef(_ context.Context, _ core.Caller, repo string) (core.RefInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r, ok := f.repos[repo]
	if !ok {
		return core.RefInfo{}, notFound("repo")
	}
	name := "legacy/" + repo
	l, ok := f.lines[name]
	if !ok {
		l = &fakeLine{name: name, versions: []map[string]fakeFile{{}}}
		f.lines[name] = l
		r.LegacyRef = name
	}
	return core.RefInfo{Name: name, Kind: core.RefLegacy, HeadSeq: int64(len(l.sets))}, nil
}

// apply appends a version to a line; files with nil blob are deletes.
func (l *fakeLine) apply(cs core.Changeset, files map[string]*fakeFile) core.Changeset {
	cur := l.versions[len(l.versions)-1]
	next := make(map[string]fakeFile, len(cur))
	for k, v := range cur {
		next[k] = v
	}
	paths := make([]string, 0, len(files))
	for p := range files {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	for _, p := range paths {
		nf := files[p]
		old, had := cur[p]
		cf := core.ChangesetFile{Path: p}
		if had {
			ob := old.blob
			cf.OldBlob, cf.OldMode = &ob, old.mode
		}
		if nf == nil {
			delete(next, p)
			cf.Op = core.OpDelete
		} else {
			next[p] = *nf
			nb := nf.blob
			cf.NewBlob, cf.NewMode = &nb, nf.mode
			switch {
			case !had:
				cf.Op = core.OpAdd
			case old.blob == nf.blob:
				cf.Op = core.OpChmod
			default:
				cf.Op = core.OpModify
			}
		}
		cs.Files = append(cs.Files, cf)
	}
	cs.Ref = l.name
	cs.Seq = int64(len(l.sets) + 1)
	cs.FileCount = len(cs.Files)
	l.versions = append(l.versions, next)
	l.sets = append(l.sets, cs)
	return cs
}

func (f *fakeCore) AppendImported(_ context.Context, _ core.Caller, req core.ImportedChangeset) (core.ChangesetRef, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.appendCalls++
	if f.failAppendAt == f.appendCalls {
		return core.ChangesetRef{}, fmt.Errorf("fake: injected failure")
	}
	if g, ok := f.gitmap[req.GitSHA]; ok {
		return core.ChangesetRef{Ref: g.Ref, Seq: g.Seq}, nil
	}
	l := f.lines["legacy/"+req.Repo]
	if l == nil {
		return core.ChangesetRef{}, notFound("legacy line")
	}
	for _, m := range req.SideCommitMeta {
		if !slices.Contains(req.SideCommits, m.GitSHA) {
			return core.ChangesetRef{}, fmt.Errorf("fake: side commit metadata for %s, which is not in SideCommits", Hex(m.GitSHA))
		}
		f.sideMeta[m.GitSHA] = m
	}
	files := map[string]*fakeFile{}
	for _, file := range req.Files {
		if file.Op == core.OpDelete {
			files[file.Path] = nil
			continue
		}
		if _, ok := f.blobs[*file.Blob]; !ok {
			return core.ChangesetRef{}, fmt.Errorf("fake: blob for %s not stored", file.Path)
		}
		files[file.Path] = &fakeFile{mode: file.Mode, blob: *file.Blob}
	}
	cs := l.apply(core.Changeset{Kind: core.ChangesetImport, Message: string(req.RawMessage),
		By:        core.Provenance{Author: "import:" + req.AuthorEmail, AuthorName: req.AuthorName, AuthorEmail: req.AuthorEmail, ActorKind: core.ActorImport},
		CreatedAt: req.CommitterTime}, files)
	f.gitmap[req.GitSHA] = core.GitResolution{Repo: req.Repo, GitSHA: req.GitSHA, Ref: l.name, Seq: cs.Seq, Relation: core.GitOneToOne}
	for _, s := range req.SideCommits {
		f.gitmap[s] = core.GitResolution{Repo: req.Repo, GitSHA: s, Ref: l.name, Seq: cs.Seq, Relation: core.GitSideMerge}
	}
	return core.ChangesetRef{Ref: l.name, Seq: cs.Seq}, nil
}

func (f *fakeCore) SnapshotToMain(_ context.Context, _ core.Caller, repo string, head core.SHA1, source core.ImportSource) (core.ChangesetRef, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r := f.repos[repo]
	if source.RemoteURL != "" {
		r.RemoteURL = source.RemoteURL
	}
	if source.SourceBranch != "" {
		r.DefaultBranch = source.SourceBranch
	}
	legacy := f.lines["legacy/"+repo]
	main := f.lines["main"]
	cur := main.versions[len(main.versions)-1]
	src := legacy.versions[len(legacy.versions)-1]
	files := map[string]*fakeFile{}
	for p := range cur {
		if strings.HasPrefix(p, r.Prefix) {
			files[p] = nil
		}
	}
	for p, v := range src {
		v := v
		files[p] = &v
	}
	cs := main.apply(core.Changeset{Kind: core.ChangesetImport, Message: "import " + Hex(head),
		By: core.Provenance{Author: "app:gitbridge", AuthorName: "hum", AuthorEmail: "hum@example.invalid"}, CreatedAt: time.Unix(1700000000, 0).UTC()}, files)
	r.CutoverSeq = cs.Seq
	if f.snapshotSetsAnchor {
		r.LastExportedSeq = cs.Seq
		h := head
		r.LastExportedSHA = &h
	}
	return core.ChangesetRef{Ref: "main", Seq: cs.Seq}, nil
}

// commitMain writes a normal changeset on main. files: path -> content, a
// leading "x:" makes it executable, "l:" a symlink; nil deletes.
func (f *fakeCore) commitMain(msg string, by core.Provenance, at time.Time, files map[string]*string) core.Changeset {
	f.mu.Lock()
	defer f.mu.Unlock()
	fs := map[string]*fakeFile{}
	for p, c := range files {
		if c == nil {
			fs[p] = nil
			continue
		}
		mode, s := core.ModeFile, *c
		switch {
		case strings.HasPrefix(s, "x:"):
			mode, s = core.ModeExec, s[2:]
		case strings.HasPrefix(s, "l:"):
			mode, s = core.ModeSymlink, s[2:]
		case strings.HasPrefix(s, "g:"):
			mode, s = core.ModeGitlink, s[2:]
		}
		fs[p] = &fakeFile{mode: mode, blob: f.put([]byte(s))}
	}
	return f.lines["main"].apply(core.Changeset{Kind: core.ChangesetNormal, Message: msg, By: by, CreatedAt: at}, fs)
}

func (f *fakeCore) setRetention(repo string, seq int64, rules ...core.RetentionRule) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.retention[repo] = append(f.retention[repo], core.RetentionRuleSet{Repo: repo, SourceSeq: seq, Rules: rules})
}

func touches(cs core.Changeset, prefix string) bool {
	for _, file := range cs.Files {
		if strings.HasPrefix(file.Path, prefix) {
			return true
		}
	}
	return false
}

func (f *fakeCore) ChangesetsSince(_ context.Context, ref string, after int64, prefix string, limit int) ([]core.Changeset, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	l := f.lines[ref]
	var out []core.Changeset
	for _, cs := range l.sets {
		if cs.Seq > after && touches(cs, prefix) {
			out = append(out, cs)
			if len(out) == limit {
				break
			}
		}
	}
	return out, nil
}

func (f *fakeCore) RecordExport(_ context.Context, rec core.ExportRecord) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.recordCalls++
	if f.failRecordAt == f.recordCalls {
		return fmt.Errorf("fake: injected record failure")
	}
	r := f.repos[rec.Repo]
	f.records = append(f.records, rec)
	r.LastExportedSeq = rec.SkippedThrough
	sha := rec.CommitSHA
	r.LastExportedSHA = &sha
	f.gitmap[rec.CommitSHA] = core.GitResolution{Repo: rec.Repo, GitSHA: rec.CommitSHA, Ref: "main", Seq: rec.Seq, Relation: core.GitExported}
	return nil
}

func (f *fakeCore) RetentionRulesAt(_ context.Context, repo string, seq int64) (core.RetentionRuleSet, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	best := core.RetentionRuleSet{Repo: repo}
	for _, s := range f.retention[repo] {
		if s.SourceSeq <= seq && s.SourceSeq >= best.SourceSeq {
			best = s
		}
	}
	return best, nil
}

func (f *fakeCore) version(spec string) (map[string]fakeFile, error) {
	i := strings.LastIndexByte(spec, '@')
	if i < 0 {
		return nil, fmt.Errorf("fake: version %q needs @N", spec)
	}
	l := f.lines[spec[:i]]
	seq, err := strconv.Atoi(spec[i+1:])
	if l == nil || err != nil || seq >= len(l.versions) {
		return nil, notFound("version " + spec)
	}
	return l.versions[seq], nil
}

func (f *fakeCore) ListTree(_ context.Context, c core.Caller, req core.ListTreeRequest) (core.TreePage, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	files, err := f.version(req.Version)
	if err != nil {
		return core.TreePage{}, err
	}
	seen := map[string]bool{}
	var entries []core.TreeEntry
	for p, file := range files {
		if !strings.HasPrefix(p, req.Path) || f.hidden(c, p) {
			continue
		}
		rest := p[len(req.Path):]
		if i := strings.IndexByte(rest, '/'); i >= 0 {
			if !seen[rest[:i]] {
				seen[rest[:i]] = true
				entries = append(entries, core.TreeEntry{Name: rest[:i], Type: core.EntryDir})
			}
			continue
		}
		t := core.EntryFile
		switch file.mode {
		case core.ModeSymlink:
			t = core.EntrySymlink
		case core.ModeGitlink:
			t = core.EntryGitlink
		}
		entries = append(entries, core.TreeEntry{Name: rest, Type: t, Mode: file.mode, Blob: file.blob, Size: int64(len(f.blobs[file.blob]))})
	}
	if len(entries) == 0 {
		return core.TreePage{}, notFound("directory " + req.Path)
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name < entries[j].Name })
	start := 0
	if req.Page.Cursor != "" {
		start, _ = strconv.Atoi(req.Page.Cursor)
	}
	end := min(start+f.pageLimit, len(entries))
	page := core.TreePage{Path: req.Path, Entries: entries[start:end]}
	if end < len(entries) {
		page.NextCursor = strconv.Itoa(end)
	}
	return page, nil
}

func (f *fakeCore) ReadFiles(_ context.Context, c core.Caller, req core.ReadFilesRequest) (core.ReadFilesResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	files, err := f.version(req.Version)
	if err != nil {
		return core.ReadFilesResult{}, err
	}
	var out core.ReadFilesResult
	for _, spec := range req.Files {
		file, ok := files[spec.Path]
		if !ok || f.hidden(c, spec.Path) {
			out.Files = append(out.Files, core.FileResult{Path: spec.Path})
			continue
		}
		d := f.blobs[file.blob]
		out.Files = append(out.Files, core.FileResult{Path: spec.Path, Exists: true, Blob: file.blob, Mode: file.mode, Size: int64(len(d)), Content: d})
	}
	return out, nil
}

func (f *fakeCore) ResolveGit(_ context.Context, _ core.Caller, repo string, sha string) (core.GitResolution, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	id, err := ParseSHA(sha)
	if err != nil {
		return core.GitResolution{}, err
	}
	g, ok := f.gitmap[id]
	if !ok || g.Repo != repo {
		return core.GitResolution{}, notFound("git commit")
	}
	return g, nil
}

func (f *fakeCore) ListRepos(_ context.Context, _ core.Caller) ([]core.Repo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []core.Repo
	for _, r := range f.repos {
		cp := *r
		if r.LastExportedSHA != nil {
			s := *r.LastExportedSHA
			cp.LastExportedSHA = &s
		}
		out = append(out, cp)
	}
	return out, nil
}
