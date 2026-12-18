package pgcore

import (
	"context"
	"io"

	"github.com/airingursb/hum/internal/core"
)

var _ core.Service = (*Service)(nil)

// Methods below are not implemented yet; each returns a core.Error with code
// INTERNAL and a "not implemented" message (see notImplemented).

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
func (s *Service) Merge(ctx context.Context, c core.Caller, req core.MergeRequest) (core.MergeResult, error) {
	return core.MergeResult{}, notImplemented("Merge")
}
func (s *Service) Rebase(ctx context.Context, c core.Caller, req core.RebaseRequest) (core.WriteChangesResult, error) {
	return core.WriteChangesResult{}, notImplemented("Rebase")
}
func (s *Service) Resolve(ctx context.Context, c core.Caller, req core.ResolveRequest) (core.WriteChangesResult, error) {
	return core.WriteChangesResult{}, notImplemented("Resolve")
}
