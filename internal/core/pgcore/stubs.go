package pgcore

import (
	"context"

	"github.com/airingursb/hum/internal/core"
)

var _ core.Service = (*Service)(nil)

// Methods below are not implemented yet; each returns a core.Error with code
// INTERNAL and a "not implemented" message (see notImplemented).

func (s *Service) AppendImported(ctx context.Context, c core.Caller, req core.ImportedChangeset) (core.ChangesetRef, error) {
	return core.ChangesetRef{}, notImplemented("AppendImported")
}
func (s *Service) SnapshotToMain(ctx context.Context, c core.Caller, repo string, headGitSHA core.SHA1) (core.ChangesetRef, error) {
	return core.ChangesetRef{}, notImplemented("SnapshotToMain")
}
func (s *Service) RecordExport(ctx context.Context, req core.ExportRecord) error {
	return notImplemented("RecordExport")
}
