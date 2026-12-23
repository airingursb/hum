package api

import (
	"context"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

// Secrets used by the tests (valid format, no meaning).
var (
	secretAdmin    = "hum_" + strings.Repeat("A", 43)
	secretReadOnly = "hum_" + strings.Repeat("B", 42) + "A"
	secretWriter   = "hum_" + strings.Repeat("C", 42) + "A"
	secretExpired  = "hum_" + strings.Repeat("D", 42) + "A"
	secretUnknown  = "hum_" + strings.Repeat("E", 42) + "A"
	secretNoRead   = "hum_" + strings.Repeat("G", 42) + "A"
)

var t0 = time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)

var callers = map[string]core.Caller{
	secretAdmin: {KeyID: "k_01JFR3ZB8W1V2Q6X7Y8Z9A0B1C", Principal: "user:alice", Kind: core.KeyPerson,
		Paths: []string{"/"}, Ops: []core.Op{core.OpRead, core.OpWrite, core.OpMerge, core.OpAdmin, core.OpIssue}, MaxLevel: 2},
	secretReadOnly: {KeyID: "k_01JFR3ZB8W1V2Q6X7Y8Z9A0B2D", Principal: "user:bob", Kind: core.KeyPerson,
		Paths: []string{"/hum/docs/"}, Ops: []core.Op{core.OpRead}},
	secretWriter: {KeyID: "k_01JFR3ZB8W1V2Q6X7Y8Z9A0B3E", Principal: "user:carol", Kind: core.KeySession,
		Paths: []string{"/hum/"}, Ops: []core.Op{core.OpRead, core.OpWrite}},
	secretNoRead: {KeyID: "k_01JFR3ZB8W1V2Q6X7Y8Z9A0B4F", Principal: "app:issuer", Kind: core.KeyService,
		Paths: []string{"/hum/"}, Ops: []core.Op{core.OpIssue}},
}

// fakeCore implements Core. Methods the tests do not set panic through the
// nil embedded interfaces, which the server turns into INTERNAL.
type fakeCore struct {
	core.Reader
	core.Drafts
	core.Merger
	core.Keys
	core.Repos
	core.Audit

	mu    sync.Mutex
	calls map[string]int
	idems map[string]*core.Idempotency

	openDraft    func(core.Caller, core.OpenDraftRequest) (core.OpenDraftResult, error)
	writeChanges func(core.Caller, core.WriteChangesRequest) (core.WriteChangesResult, error)
	merge        func(core.Caller, core.MergeRequest) (core.MergeResult, error)
	readFiles    func(core.Caller, core.ReadFilesRequest) (core.ReadFilesResult, error)
	getDraft     func(core.Caller, string) (core.Draft, error)
	createRepo   func(core.Caller, core.CreateRepoRequest) (core.Repo, error)
	listRepos    func(core.Caller) ([]core.Repo, error)
	listDrafts   func(core.Caller, core.ListDraftsRequest) (core.DraftPage, error)
	draftDiff    func(core.Caller, core.DraftDiffRequest) (core.DiffResult, error)
	conflicts    func(core.Caller, string) (*core.ConflictDetails, error)
	restore      func(core.Caller, string) (core.Draft, error)
	setScope     func(core.Caller, core.ScopeRequest) (core.ScopeResult, error)
	checkUploads func(core.Caller, string, []core.UploadProbe) ([]core.UploadProbeResult, error)
	upload       func(core.Caller, string, core.Hash, int64, io.Reader) (core.UploadResult, error)
	changeset    func(core.Caller, string, int64) (core.Changeset, error)
	resolveGit   func(core.Caller, string, string) (core.GitResolution, error)
	retention    func(core.Caller, string, string) (core.RetentionInfo, error)
	listAudit    func(core.Caller, core.AuditQuery) (core.AuditPage, error)
	verifyAudit  func(core.Caller, core.VerifyOptions) (core.VerifyReport, error)
	rebase       func(core.Caller, core.RebaseRequest) (core.WriteChangesResult, error)
	resolve      func(core.Caller, core.ResolveRequest) (core.WriteChangesResult, error)
	abandon      func(core.Caller, string) (core.Draft, error)
	resumeWrites func(core.Caller, string) (core.KeyInfo, error)
	levels       func() core.LevelConfig
	issueKey     func(core.Caller, core.IssueKeyRequest) (core.IssuedKey, error)
	listReclass  func(core.Caller, core.ListReclassifyRequest) (core.ReclassifyPage, error)
}

func (f *fakeCore) ListReclassify(_ context.Context, c core.Caller, req core.ListReclassifyRequest) (core.ReclassifyPage, error) {
	f.record("ListReclassify", nil)
	return f.listReclass(c, req)
}

func newFakeCore() *fakeCore {
	return &fakeCore{calls: map[string]int{}, idems: map[string]*core.Idempotency{}}
}

func (f *fakeCore) record(name string, idem *core.Idempotency) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls[name]++
	if idem != nil {
		f.idems[name] = idem
	}
}

func (f *fakeCore) count(name string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[name]
}

func (f *fakeCore) lastIdem(name string) *core.Idempotency {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.idems[name]
}

func (f *fakeCore) Authenticate(_ context.Context, secret string) (core.Caller, error) {
	if secret == secretExpired {
		return core.Caller{}, &core.Error{Code: apierr.KeyExpired, Message: "key k_x expired"}
	}
	c, ok := callers[secret]
	if !ok {
		return core.Caller{}, &core.Error{Code: apierr.Unauthenticated, Message: "unknown key"}
	}
	return c, nil
}

func (f *fakeCore) GetKey(_ context.Context, c core.Caller, id string) (core.KeyInfo, error) {
	f.record("GetKey", nil)
	if id != c.KeyID {
		return core.KeyInfo{}, &core.Error{Code: apierr.NotFound, Message: "no key " + id}
	}
	return core.KeyInfo{KeyID: c.KeyID, Kind: c.Kind, Principal: c.Principal, Paths: c.Paths, Ops: c.Ops, MaxLevel: c.MaxLevel, IssuedBy: "user:root", CreatedAt: t0}, nil
}

func (f *fakeCore) OpenDraft(_ context.Context, c core.Caller, req core.OpenDraftRequest) (core.OpenDraftResult, error) {
	f.record("OpenDraft", req.Idem)
	return f.openDraft(c, req)
}

func (f *fakeCore) GetDraft(_ context.Context, c core.Caller, id string) (core.Draft, error) {
	f.record("GetDraft", nil)
	return f.getDraft(c, id)
}

func (f *fakeCore) WriteChanges(_ context.Context, c core.Caller, req core.WriteChangesRequest) (core.WriteChangesResult, error) {
	f.record("WriteChanges", req.Idem)
	return f.writeChanges(c, req)
}

func (f *fakeCore) Merge(_ context.Context, c core.Caller, req core.MergeRequest) (core.MergeResult, error) {
	f.record("Merge", req.Idem)
	return f.merge(c, req)
}

func (f *fakeCore) ReadFiles(_ context.Context, c core.Caller, req core.ReadFilesRequest) (core.ReadFilesResult, error) {
	f.record("ReadFiles", nil)
	return f.readFiles(c, req)
}

func (f *fakeCore) Refs(context.Context, core.Caller) ([]core.RefInfo, error) {
	f.record("Refs", nil)
	return []core.RefInfo{{Name: "main", Kind: core.RefMain, HeadSeq: 1236, HeadHash: hashOf(7), CreatedAt: t0},
		{Name: "legacy/hum", Kind: core.RefLegacy, HeadSeq: 88, Frozen: true, Reason: "import"}}, nil
}

func (f *fakeCore) ListTree(_ context.Context, _ core.Caller, req core.ListTreeRequest) (core.TreePage, error) {
	f.record("ListTree", nil)
	return core.TreePage{Version: core.ResolvedVersion{Kind: core.VersionRefSeq, Ref: "main", Seq: 1236}, Path: req.Path,
		Entries:    []core.TreeEntry{{Name: "api", Type: core.EntryDir}, {Name: "doc.go", Type: core.EntryFile, Mode: core.ModeFile, Blob: hashOf(4), Size: 312, Level: 1}},
		NextCursor: ""}, nil
}

func (f *fakeCore) History(_ context.Context, _ core.Caller, req core.HistoryRequest) (core.HistoryPage, error) {
	f.record("History", nil)
	nb := hashOf(5)
	return core.HistoryPage{Entries: []core.HistoryEntry{{Kind: core.HistoryChange, Ref: "main", Seq: 1237, Op: core.OpModify, NewBlob: &nb,
		Message: "m", DraftID: "d_x", DraftRev: 1, By: core.Provenance{Author: "user:alice", Ticket: "hum#42"}, CreatedAt: t0}}, NextCursor: "c2"}, nil
}

func (f *fakeCore) Diff(_ context.Context, _ core.Caller, req core.DiffRequest) (core.DiffResult, error) {
	f.record("Diff", nil)
	ob := hashOf(1)
	return core.DiffResult{From: core.ResolvedVersion{Ref: "main", Seq: 1230}, To: core.ResolvedVersion{DraftID: "d_x", DraftRev: 2},
		Entries: []core.DiffEntry{{Path: "/hum/a", Op: core.OpDelete, OldBlob: &ob, OldMode: core.ModeFile}}}, nil
}

func (f *fakeCore) ActiveChanges(_ context.Context, _ core.Caller, paths []string, exclude string) ([]core.ActiveChange, error) {
	f.record("ActiveChanges", nil)
	if len(paths) != 2 || exclude != "d_me" {
		return nil, &core.Error{Code: apierr.InvalidArgument, Message: "unexpected args"}
	}
	return nil, nil
}

func (f *fakeCore) IssueKey(_ context.Context, c core.Caller, req core.IssueKeyRequest) (core.IssuedKey, error) {
	f.record("IssueKey", req.Idem)
	if f.issueKey != nil {
		return f.issueKey(c, req)
	}
	exp := t0.Add(req.ExpiresIn)
	return core.IssuedKey{Secret: "hum_" + strings.Repeat("Z", 42) + "A", Info: core.KeyInfo{KeyID: "k_01JFR3ZB8W1V2Q6X7Y8Z9A0B9Z", Kind: req.Kind,
		Principal: c.Principal, Paths: req.Paths, Ops: req.Ops, ParentKeyID: c.KeyID, AgentSession: req.AgentSession, ExpiresAt: &exp, CreatedAt: t0}}, nil
}

func (f *fakeCore) RevokeKey(_ context.Context, c core.Caller, id, reason string, idem *core.Idempotency) (core.KeyInfo, error) {
	f.record("RevokeKey", idem)
	return core.KeyInfo{KeyID: id, Kind: core.KeySession, Principal: c.Principal, RevokedAt: &t0, RevokedReason: reason, CreatedAt: t0}, nil
}

func (f *fakeCore) PauseWrites(_ context.Context, req core.PauseWritesRequest) error {
	f.record("PauseWrites", nil)
	return nil
}

func (f *fakeCore) ResumeWrites(_ context.Context, c core.Caller, id string, idem *core.Idempotency) (core.KeyInfo, error) {
	f.record("ResumeWrites", idem)
	if f.resumeWrites != nil {
		return f.resumeWrites(c, id)
	}
	return core.KeyInfo{KeyID: id, Kind: core.KeySession, Principal: c.Principal, CreatedAt: t0}, nil
}

func (f *fakeCore) ListKeys(_ context.Context, _ core.Caller, req core.ListKeysRequest) (core.KeyPage, error) {
	f.record("ListKeys", nil)
	return core.KeyPage{}, nil
}

func (f *fakeCore) CreateRepo(_ context.Context, c core.Caller, req core.CreateRepoRequest) (core.Repo, error) {
	f.record("CreateRepo", req.Idem)
	return f.createRepo(c, req)
}

func (f *fakeCore) Levels() core.LevelConfig {
	f.record("Levels", nil)
	if f.levels == nil {
		return core.DefaultLevelConfig()
	}
	return f.levels()
}

func (f *fakeCore) ListRepos(_ context.Context, c core.Caller) ([]core.Repo, error) {
	f.record("ListRepos", nil)
	return f.listRepos(c)
}

func (f *fakeCore) ListDrafts(_ context.Context, c core.Caller, req core.ListDraftsRequest) (core.DraftPage, error) {
	f.record("ListDrafts", nil)
	return f.listDrafts(c, req)
}

func (f *fakeCore) DraftDiff(_ context.Context, c core.Caller, req core.DraftDiffRequest) (core.DiffResult, error) {
	f.record("DraftDiff", nil)
	return f.draftDiff(c, req)
}

func (f *fakeCore) Conflicts(_ context.Context, c core.Caller, id string) (*core.ConflictDetails, error) {
	f.record("Conflicts", nil)
	return f.conflicts(c, id)
}

func (f *fakeCore) Restore(_ context.Context, c core.Caller, id string, idem *core.Idempotency) (core.Draft, error) {
	f.record("Restore", idem)
	return f.restore(c, id)
}

func (f *fakeCore) SetScope(_ context.Context, c core.Caller, req core.ScopeRequest) (core.ScopeResult, error) {
	f.record("SetScope", req.Idem)
	return f.setScope(c, req)
}

func (f *fakeCore) CheckUploads(_ context.Context, c core.Caller, id string, probes []core.UploadProbe) ([]core.UploadProbeResult, error) {
	f.record("CheckUploads", nil)
	return f.checkUploads(c, id, probes)
}

func (f *fakeCore) Upload(_ context.Context, c core.Caller, id string, sha core.Hash, size int64, body io.Reader) (core.UploadResult, error) {
	f.record("Upload", nil)
	return f.upload(c, id, sha, size, body)
}

func (f *fakeCore) Changeset(_ context.Context, c core.Caller, ref string, seq int64) (core.Changeset, error) {
	f.record("Changeset", nil)
	return f.changeset(c, ref, seq)
}

func (f *fakeCore) ResolveGit(_ context.Context, c core.Caller, repo, git string) (core.GitResolution, error) {
	f.record("ResolveGit", nil)
	return f.resolveGit(c, repo, git)
}

func (f *fakeCore) Retention(_ context.Context, c core.Caller, path, version string) (core.RetentionInfo, error) {
	f.record("Retention", nil)
	return f.retention(c, path, version)
}

func (f *fakeCore) ListAudit(_ context.Context, c core.Caller, q core.AuditQuery) (core.AuditPage, error) {
	f.record("ListAudit", nil)
	return f.listAudit(c, q)
}

func (f *fakeCore) VerifyAudit(_ context.Context, c core.Caller, o core.VerifyOptions) (core.VerifyReport, error) {
	f.record("VerifyAudit", nil)
	return f.verifyAudit(c, o)
}

func (f *fakeCore) Rebase(_ context.Context, c core.Caller, req core.RebaseRequest) (core.WriteChangesResult, error) {
	f.record("Rebase", req.Idem)
	return f.rebase(c, req)
}

func (f *fakeCore) Resolve(_ context.Context, c core.Caller, req core.ResolveRequest) (core.WriteChangesResult, error) {
	f.record("Resolve", req.Idem)
	return f.resolve(c, req)
}

func (f *fakeCore) Abandon(_ context.Context, c core.Caller, id string, idem *core.Idempotency) (core.Draft, error) {
	f.record("Abandon", idem)
	return f.abandon(c, id)
}
