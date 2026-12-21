package store

import (
	"context"
	"fmt"
	"sync"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/airingursb/hum/internal/core"
	"github.com/airingursb/hum/internal/core/policy"
	"github.com/airingursb/hum/migrations"
)

// MigrateUpTo applies the embedded migrations up to version and no further,
// so a migration test can look at the schema just before the migration it
// tests. Test-only: humd always runs Migrate.
func MigrateUpTo(ctx context.Context, pool *pgxpool.Pool, version int64) error {
	p, db, err := newMigrator(pool, migrations.FS, nil)
	if err != nil {
		return err
	}
	defer db.Close()
	if _, err := p.UpTo(ctx, version); err != nil {
		return fmt.Errorf("store: migrate up to %d: %w", version, err)
	}
	return nil
}

// LikePrefix exposes likePrefix to the external tests.
var LikePrefix = likePrefix

// RepoLevelSQL exposes RepoLevel's query to the external tests (EXPLAIN).
const RepoLevelSQL = repoLevelSQL

// TestNoPolicy is a core.PolicyReader with no policy file and the built-in
// level config: every path at core.DefaultLevelConfig().Default. Test-only;
// production has no such fallback (an unset policy fails closed).
var TestNoPolicy core.PolicyReader = testNoPolicy{}

type testNoPolicy struct{}

var (
	testNoPolicyOnce sync.Once
	testNoPolicySnap core.PolicySnapshot
	testNoPolicyErr  error
)

func (testNoPolicy) Policy(context.Context) (core.PolicySnapshot, error) {
	testNoPolicyOnce.Do(func() {
		testNoPolicySnap, testNoPolicyErr = policy.Compile(core.DefaultLevelConfig(), 0, nil)
	})
	return testNoPolicySnap, testNoPolicyErr
}

func (testNoPolicy) Levels() core.LevelConfig { return core.DefaultLevelConfig() }
