package pgcore

import (
	"context"
	"time"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

// Placeholders for the level interfaces added to core.Service by #130 C-0,
// so the package builds before the implementation lands (K-0 to K-5). They
// describe the state before any policy is enforced: no policy_rules rows
// are written yet, so every path is at the default level 1, which is what
// v0.1 stores everything at. Replace this file with the real
// implementation.

// LevelOf: every path is at the default level until policies compile.
func (s *Service) LevelOf(context.Context, string) (core.Level, error) {
	return blobLevel, nil
}

// Levels: the built-in config until HUM_LEVELS_FILE is wired.
func (s *Service) Levels() core.LevelConfig { return core.DefaultLevelConfig() }

// ReclassifyStep: no job is created before policies compile.
func (s *Service) ReclassifyStep(context.Context, time.Time, int) (bool, error) {
	return true, nil
}

// ListReclassify is not implemented yet.
func (s *Service) ListReclassify(context.Context, core.Caller, core.ListReclassifyRequest) (core.ReclassifyPage, error) {
	return core.ReclassifyPage{}, cerr(apierr.Unavailable, "reclassify jobs are not implemented yet")
}
