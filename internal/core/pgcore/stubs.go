package pgcore

import (
	"context"
	"io"
	"time"

	"github.com/airingursb/hum/internal/core"
)

var _ core.Service = (*Service)(nil)

// Methods below are not implemented yet; each returns a core.Error with code
// INTERNAL and a "not implemented" message (see notImplemented).

func (s *Service) CreateRepo(ctx context.Context, c core.Caller, req core.CreateRepoRequest) (core.Repo, error) {
	return core.Repo{}, notImplemented("CreateRepo")
}
func (s *Service) ListRepos(ctx context.Context, c core.Caller) ([]core.Repo, error) {
	return nil, notImplemented("ListRepos")
}
func (s *Service) PutBlob(ctx context.Context, size int64, body io.Reader) (core.BlobInfo, error) {
	return core.BlobInfo{}, notImplemented("PutBlob")
}
func (s *Service) BlobInfo(ctx context.Context, hashes []core.Hash) (map[core.Hash]core.BlobInfo, error) {
	return nil, notImplemented("BlobInfo")
}
func (s *Service) EnsureLegacyRef(ctx context.Context, c core.Caller, repo string) (core.RefInfo, error) {
	return core.RefInfo{}, notImplemented("EnsureLegacyRef")
}
func (s *Service) AppendImported(ctx context.Context, c core.Caller, req core.ImportedChangeset) (core.ChangesetRef, error) {
	return core.ChangesetRef{}, notImplemented("AppendImported")
}
func (s *Service) SnapshotToMain(ctx context.Context, c core.Caller, repo string, headGitSHA core.SHA1) (core.ChangesetRef, error) {
	return core.ChangesetRef{}, notImplemented("SnapshotToMain")
}
func (s *Service) ChangesetsSince(ctx context.Context, ref string, afterSeq int64, prefix string, limit int) ([]core.Changeset, error) {
	return nil, notImplemented("ChangesetsSince")
}
func (s *Service) RecordExport(ctx context.Context, req core.ExportRecord) error {
	return notImplemented("RecordExport")
}
func (s *Service) RetentionRulesAt(ctx context.Context, repo string, seq int64) (core.RetentionRuleSet, error) {
	return core.RetentionRuleSet{}, notImplemented("RetentionRulesAt")
}
func (s *Service) OpenDraft(ctx context.Context, c core.Caller, req core.OpenDraftRequest) (core.OpenDraftResult, error) {
	return core.OpenDraftResult{}, notImplemented("OpenDraft")
}
func (s *Service) GetDraft(ctx context.Context, c core.Caller, draftID string) (core.Draft, error) {
	return core.Draft{}, notImplemented("GetDraft")
}
func (s *Service) ListDrafts(ctx context.Context, c core.Caller, req core.ListDraftsRequest) (core.DraftPage, error) {
	return core.DraftPage{}, notImplemented("ListDrafts")
}
func (s *Service) DraftDiff(ctx context.Context, c core.Caller, req core.DraftDiffRequest) (core.DiffResult, error) {
	return core.DiffResult{}, notImplemented("DraftDiff")
}
func (s *Service) Conflicts(ctx context.Context, c core.Caller, draftID string) (*core.ConflictDetails, error) {
	return nil, notImplemented("Conflicts")
}
func (s *Service) CheckUploads(ctx context.Context, c core.Caller, draftID string, probes []core.UploadProbe) ([]core.UploadProbeResult, error) {
	return nil, notImplemented("CheckUploads")
}
func (s *Service) Upload(ctx context.Context, c core.Caller, draftID string, sha256 core.Hash, size int64, body io.Reader) (core.UploadResult, error) {
	return core.UploadResult{}, notImplemented("Upload")
}
func (s *Service) WriteChanges(ctx context.Context, c core.Caller, req core.WriteChangesRequest) (core.WriteChangesResult, error) {
	return core.WriteChangesResult{}, notImplemented("WriteChanges")
}
func (s *Service) SetScope(ctx context.Context, c core.Caller, req core.ScopeRequest) (core.ScopeResult, error) {
	return core.ScopeResult{}, notImplemented("SetScope")
}
func (s *Service) Rebase(ctx context.Context, c core.Caller, req core.RebaseRequest) (core.WriteChangesResult, error) {
	return core.WriteChangesResult{}, notImplemented("Rebase")
}
func (s *Service) Resolve(ctx context.Context, c core.Caller, req core.ResolveRequest) (core.WriteChangesResult, error) {
	return core.WriteChangesResult{}, notImplemented("Resolve")
}
func (s *Service) Abandon(ctx context.Context, c core.Caller, draftID string, idem *core.Idempotency) (core.Draft, error) {
	return core.Draft{}, notImplemented("Abandon")
}
func (s *Service) Restore(ctx context.Context, c core.Caller, draftID string, idem *core.Idempotency) (core.Draft, error) {
	return core.Draft{}, notImplemented("Restore")
}
func (s *Service) ExpireDrafts(ctx context.Context, now time.Time) (int, error) {
	return 0, notImplemented("ExpireDrafts")
}
func (s *Service) Merge(ctx context.Context, c core.Caller, req core.MergeRequest) (core.MergeResult, error) {
	return core.MergeResult{}, notImplemented("Merge")
}
func (s *Service) ResolveVersion(ctx context.Context, c core.Caller, spec string) (core.ResolvedVersion, error) {
	return core.ResolvedVersion{}, notImplemented("ResolveVersion")
}
func (s *Service) Refs(ctx context.Context, c core.Caller) ([]core.RefInfo, error) {
	return nil, notImplemented("Refs")
}
func (s *Service) ReadFiles(ctx context.Context, c core.Caller, req core.ReadFilesRequest) (core.ReadFilesResult, error) {
	return core.ReadFilesResult{}, notImplemented("ReadFiles")
}
func (s *Service) ListTree(ctx context.Context, c core.Caller, req core.ListTreeRequest) (core.TreePage, error) {
	return core.TreePage{}, notImplemented("ListTree")
}
func (s *Service) History(ctx context.Context, c core.Caller, req core.HistoryRequest) (core.HistoryPage, error) {
	return core.HistoryPage{}, notImplemented("History")
}
func (s *Service) Changeset(ctx context.Context, c core.Caller, ref string, seq int64) (core.Changeset, error) {
	return core.Changeset{}, notImplemented("Changeset")
}
func (s *Service) Diff(ctx context.Context, c core.Caller, req core.DiffRequest) (core.DiffResult, error) {
	return core.DiffResult{}, notImplemented("Diff")
}
func (s *Service) ResolveGit(ctx context.Context, c core.Caller, repo string, gitSHA string) (core.GitResolution, error) {
	return core.GitResolution{}, notImplemented("ResolveGit")
}
func (s *Service) ActiveChanges(ctx context.Context, c core.Caller, paths []string, excludeDraft string) ([]core.ActiveChange, error) {
	return nil, notImplemented("ActiveChanges")
}
func (s *Service) Retention(ctx context.Context, c core.Caller, path string, version string) (core.RetentionInfo, error) {
	return core.RetentionInfo{}, notImplemented("Retention")
}
