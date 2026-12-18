// Package store is hum's storage layer: the PostgreSQL pool and migrations,
// object storage (S3-compatible and a local directory), ID generation, the
// 'hum_events' LISTEN/NOTIFY pair, and the PostgreSQL versions of the stores
// that internal/api (idempotency) and internal/events (webhook delivery)
// declare. cmd/humd wires these into core (core.ObjectStore, core.IDs,
// core.Notifier) and into the HTTP and delivery layers.
//
// Core's own tables (refs, changesets, path_versions, drafts, ...) are read
// and written by core's SQL; this package only opens the pool they use.
package store

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Session timeouts set on every hum connection (16.7). The merge transaction
// takes 5-20 ms, so both can be short; they stop a forgotten transaction from
// holding back vacuum on the refs row.
const (
	DefaultStatementTimeout         = 30 * time.Second
	DefaultIdleInTransactionTimeout = 10 * time.Second
)

// DBConfig configures Open.
type DBConfig struct {
	// DSN is a libpq URL or key=value string (HUM_PG_DSN).
	DSN string
	// MaxConns caps the pool; 0 keeps pgxpool's default (max(4, NumCPU)).
	MaxConns int32
	// StatementTimeout and IdleInTransactionTimeout are sent as session
	// settings; 0 means the defaults above, a negative value leaves the
	// server's setting alone.
	StatementTimeout         time.Duration
	IdleInTransactionTimeout time.Duration
	// SearchPath, when set, is sent as search_path (tests use one schema per
	// test).
	SearchPath string
}

// Open opens a pgx pool and checks that the server answers. It does not
// check the schema, so callers can run Migrate on the returned pool; call
// Ready afterwards (and from /readyz) to check that the schema is there.
func Open(ctx context.Context, cfg DBConfig) (*pgxpool.Pool, error) {
	pc, err := pgxpool.ParseConfig(cfg.DSN)
	if err != nil {
		return nil, fmt.Errorf("store: parse dsn: %w", err)
	}
	if cfg.MaxConns > 0 {
		pc.MaxConns = cfg.MaxConns
	}
	rp := pc.ConnConfig.RuntimeParams
	if d := orDefault(cfg.StatementTimeout, DefaultStatementTimeout); d > 0 {
		rp["statement_timeout"] = ms(d)
	}
	if d := orDefault(cfg.IdleInTransactionTimeout, DefaultIdleInTransactionTimeout); d > 0 {
		rp["idle_in_transaction_session_timeout"] = ms(d)
	}
	if cfg.SearchPath != "" {
		rp["search_path"] = cfg.SearchPath
	}
	if _, ok := rp["application_name"]; !ok {
		rp["application_name"] = "humd"
	}
	pool, err := pgxpool.NewWithConfig(ctx, pc)
	if err != nil {
		return nil, fmt.Errorf("store: open pool: %w", err)
	}
	pctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := pool.Ping(pctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("store: ping: %w", err)
	}
	return pool, nil
}

// Ready is the database part of GET /readyz: one round trip that also proves
// the schema is there (the main line row exists after migration 0001).
func Ready(ctx context.Context, pool *pgxpool.Pool) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	var n int
	err := pool.QueryRow(ctx, `SELECT count(*) FROM refs WHERE ref_id = 1`).Scan(&n)
	if err != nil {
		var pe *pgconn.PgError
		if errors.As(err, &pe) && pe.Code == "42P01" { // undefined_table
			return fmt.Errorf("store: not ready: schema not migrated")
		}
		return fmt.Errorf("store: not ready: %w", err)
	}
	if n != 1 {
		return fmt.Errorf("store: not ready: main line missing")
	}
	return nil
}

// Querier is what a pool, a connection and a transaction have in common, so
// helpers here work inside core's business transaction or on their own.
type Querier interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

var (
	_ Querier = (*pgxpool.Pool)(nil)
	_ Querier = (pgx.Tx)(nil)
)

func orDefault(d, def time.Duration) time.Duration {
	if d == 0 {
		return def
	}
	return d
}

func ms(d time.Duration) string { return strconv.FormatInt(d.Milliseconds(), 10) }
