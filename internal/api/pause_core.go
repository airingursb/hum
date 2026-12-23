package api

import (
	"context"

	"github.com/airingursb/hum/internal/core"
)

// KeyPauser is the part of core.Keys that CorePauser uses.
type KeyPauser interface {
	PauseWrites(ctx context.Context, req core.PauseWritesRequest) error
}

// CorePauser keeps pauses in core (9.8, D47): PauseWrites goes to
// core.Keys.PauseWrites, which writes write_pauses, the key.pause audit
// record and the session.paused event in one transaction, and
// WritesPaused reads the pause Authenticate put on the Caller, so it costs
// no extra round trip and every humd process sees the same pauses. humd
// passes it as RateLimitConfig.Pauser once pgcore implements PauseWrites
// and reads write_pauses in Authenticate.
type CorePauser struct {
	Keys KeyPauser
}

// NewCorePauser returns a CorePauser on keys (usually the server's Core).
func NewCorePauser(keys KeyPauser) *CorePauser { return &CorePauser{Keys: keys} }

func (p *CorePauser) PauseWrites(ctx context.Context, ps Pause) error {
	return p.Keys.PauseWrites(ctx, core.PauseWritesRequest{
		KeyID: ps.KeyID, Reason: ps.Reason, Class: string(ps.Class), Count: ps.Count,
	})
}

// WritesPaused reports the pause on c. The Caller does not say which key
// tipped the pause, so KeyID is left empty and SESSION_PAUSED names the
// calling key, which resumes the same pause (core.Keys.ResumeWrites lifts
// WritePauseSubject of the key it is given).
func (p *CorePauser) WritesPaused(_ context.Context, c core.Caller) (*Pause, error) {
	if c.WritesPausedAt == nil {
		return nil, nil
	}
	return &Pause{
		Subject: PauseSubject(c), Principal: c.Principal, AgentSession: c.AgentSession,
		Reason: c.WritesPausedReason, PausedAt: *c.WritesPausedAt,
	}, nil
}
