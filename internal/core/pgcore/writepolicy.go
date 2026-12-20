package pgcore

import (
	"fmt"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
	"github.com/airingursb/hum/internal/core/policy"
)

// Write-side level checks (4.4 of #118, DECISIONS D43 Q6): every write is
// decided by policy.CanWrite.

// writeDeny turns a failed policy.CanWrite into the error the API sends
// (D43 Q6, Q8): 403 PATH_FORBIDDEN, never "does not exist"; need_level and
// path_level only when the key's level was the reason and the level is not
// concealed.
func (s *Service) writeDeny(c core.Caller, p string, d core.Decision) error {
	if d.OK {
		return nil
	}
	det := &core.PathForbiddenDetails{Path: p, Need: core.OpWrite, KeyID: c.KeyID,
		KeyPaths: append([]string(nil), c.Paths...), KeyOps: append([]core.Op(nil), c.Ops...)}
	msg := fmt.Sprintf("key %s cannot write %s", c.KeyID, p)
	switch d.Reason {
	case core.DenyLevel:
		if def, ok := s.levelDef(d.PathLevel); ok && !def.Conceal {
			need, at := d.PathLevel, d.PathLevel
			det.NeedLevel, det.PathLevel = &need, &at
			msg = fmt.Sprintf("key %s cannot write %s: the path is at level %d, above the key's max_level %d", c.KeyID, p, d.PathLevel, c.MaxLevel)
		}
	case core.DenyAgent:
		msg = fmt.Sprintf("key %s cannot write %s: the directory's agent_read condition does not admit this session key", c.KeyID, p)
	}
	return withDetails(cerr(apierr.PathForbidden, msg), det)
}

// checkWrites runs policy.CanWrite on each path under snap (4.4).
func (s *Service) checkWrites(c core.Caller, snap core.PolicySnapshot, paths ...string) error {
	for _, p := range paths {
		if err := s.writeDeny(c, p, policy.CanWrite(c, snap, s.levels, p)); err != nil {
			return err
		}
	}
	return nil
}
