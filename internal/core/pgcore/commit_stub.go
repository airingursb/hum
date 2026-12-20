package pgcore

import (
	"context"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

// Commit is the placeholder of POST /commit (#84, D45) until the
// implementation lands: the contract is in core.Committer.
func (s *Service) Commit(context.Context, core.Caller, core.CommitRequest) (core.CommitResult, error) {
	return core.CommitResult{}, cerr(apierr.Unavailable, "POST /commit is not implemented yet")
}
