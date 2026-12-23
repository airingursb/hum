package pgcore

import (
	"context"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

// Placeholders for the write pause methods added to core.Keys by the #83
// contract (DECISIONS D47), so the package builds before the
// implementation lands. Authenticate does not read write_pauses yet, so
// Caller.WritesPausedAt stays nil (and WritesPausedReason, WritesPausedKeyID
// empty) and no key is ever paused. Replace this
// file with the real implementation (PauseWrites, ResumeWrites, and the
// write_pauses lookup in Authenticate, GetKey and ListKeys).

// PauseWrites is not implemented yet.
func (s *Service) PauseWrites(context.Context, core.PauseWritesRequest) error {
	return cerr(apierr.Unavailable, "pausing writes is not implemented yet")
}

// ResumeWrites is not implemented yet.
func (s *Service) ResumeWrites(context.Context, core.Caller, string, *core.Idempotency) (core.KeyInfo, error) {
	return core.KeyInfo{}, cerr(apierr.Unavailable, "resuming writes is not implemented yet")
}
