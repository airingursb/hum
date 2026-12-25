// Package pgcore implements core.Service on PostgreSQL (pgx/v5) and an
// injected core.ObjectStore. It follows plan sections 6-8 and 13 and the
// schema in migrations/0001_init.sql; section numbers in comments refer to
// docs/design.
//
// It lives in its own package so internal/core keeps only interfaces and
// types, and so the implementation can be replaced without touching them.
// Collaborators are injected through Config: the object store and the id
// generator (internal/store), the three-way FileMerger (internal/merge), an
// optional HumConfigParser and an in-process Notifier.
//
// Transactions: every state change writes its outbox rows, its idempotent
// result (core.Idempotency, D21) and its audit row (13.7, D18) in the same
// transaction. The audit row is appended last in the transaction's own
// work because it locks audit_chain_head; the outbox rows are written after
// it, at commit, under the outbox advisory lock (flushOutbox). Draft rows
// are always locked before either.
package pgcore

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/auth"
	"github.com/airingursb/hum/internal/core"
	"github.com/airingursb/hum/internal/core/policy"
)

// Config wires a Service.
type Config struct {
	// Pool is the PostgreSQL pool. Required.
	Pool *pgxpool.Pool
	// Objects stores file content (blobs/..., staging/...). Required for
	// anything that reads or writes content.
	Objects core.ObjectStore
	// IDs generates "<prefix>_" + ULID ids. nil means a built-in ULID
	// generator (internal/auth.NewULID).
	IDs core.IDs
	// Merger is the pure three-way merge (internal/merge). nil means every
	// merge that needs a real three-way merge reports a conflict.
	Merger core.FileMerger
	// ConfigParser parses /<repo>/.hum/merge.yaml. nil means the built-in
	// parser of this package.
	ConfigParser core.HumConfigParser
	// Notifier is told about outbox rows after commit. Optional.
	Notifier core.Notifier
	// Clock pins time in tests. nil means time.Now.
	Clock core.Clock
	// Rand is the randomness source for key secrets and ids. nil means
	// crypto/rand.
	Rand io.Reader
	// Retention configures the v0.2 prune job (6.13, D42). nil means
	// DefaultRetentionConfig(): job off, D26 initial values.
	Retention *RetentionConfig
	// Levels is the deployment level config (HUM_LEVELS_FILE, 13.4). nil
	// means core.DefaultLevelConfig.
	Levels *core.LevelConfig
	// LeaseHolder names this instance in the leases table for background
	// jobs run through core (the reclassify job). "" means a name made of
	// the host name and a random suffix, unique per process.
	LeaseHolder string
	// MergeMaxTextBytes is the largest file a three-way text merge reads
	// (HUM_MERGE_MAX_TEXT_BYTES). When base, main or the draft is bigger,
	// both sides having changed it is a conflict, as with strategy none.
	// 0 means DefaultMergeMaxTextBytes.
	MergeMaxTextBytes int64
}

// DefaultMergeMaxTextBytes is MergeMaxTextBytes when it is not set (#85).
const DefaultMergeMaxTextBytes = 16 << 20

// mergeMaxText is the size limit of a three-way text merge.
func (s *Service) mergeMaxText() int64 {
	if s.mergeMax > 0 {
		return s.mergeMax
	}
	return DefaultMergeMaxTextBytes
}

// Service implements core.Service.
type Service struct {
	pool    *pgxpool.Pool
	objects core.ObjectStore
	ids     core.IDs
	merger  core.FileMerger
	parser  core.HumConfigParser
	notify  core.Notifier
	clock   core.Clock
	rand    io.Reader
	// mergeMax is Config.MergeMaxTextBytes; read it with mergeMaxText.
	mergeMax int64
	ret      RetentionConfig
	// retentionHook runs inside PruneBatch ("prune:locked") and ReclaimBlobs
	// ("reclaim:locked") after their locking reads (tests).
	retentionHook func(stage string)
	// reuseHook runs inside reviveBlobs once the reused blobs rows are
	// locked ("reuse:locked", tests).
	reuseHook func(stage string)

	// pathIDs caches the append-only paths registry: "f:/a/b" or "d:/a".
	pathIDs sync.Map

	// policy caches the compiled policy keyed by policy_head.version
	// (readpolicy.go, 13.3).
	policy policyCache
	// levels is the deployment level config (Config.Levels).
	levels core.LevelConfig
	// levelsUsed caches levels known to be in levels_used (core.Level ->
	// true), so each level is inserted once per process (blobs.go).
	levelsUsed sync.Map
	// afterMergePrecheck, when set (tests only), runs once a merge's
	// precheck is done, before its CAS loop.
	afterMergePrecheck func()

	// holder is this instance in the leases table (Config.LeaseHolder).
	holder string
	// afterReclassifyCopy, when set (tests only), runs once a reclassify
	// batch has copied its objects, before its transaction.
	afterReclassifyCopy func()
	// afterReclassifyLock, when set (tests only), runs inside a reclassify
	// batch transaction once it holds its source rows, before it inserts.
	afterReclassifyLock func()

	// purgeHook, when set (tests only), is called at the purge's crash
	// points (purge.go); an error stops the purge there.
	purgeHook purgeHookFn
	// healWG tracks background deletes of purged content a refused write
	// may have stored (healLater).
	healWG sync.WaitGroup
}

var _ core.Service = (*Service)(nil)

// New builds a Service.
func New(cfg Config) (*Service, error) {
	if cfg.Pool == nil {
		return nil, errors.New("pgcore: Config.Pool is required")
	}
	s := &Service{
		pool:     cfg.Pool,
		objects:  cfg.Objects,
		ids:      cfg.IDs,
		merger:   cfg.Merger,
		parser:   cfg.ConfigParser,
		notify:   cfg.Notifier,
		clock:    cfg.Clock,
		rand:     cfg.Rand,
		mergeMax: cfg.MergeMaxTextBytes,
	}
	if s.rand == nil {
		s.rand = rand.Reader
	}
	if s.ids == nil {
		s.ids = ulidIDs{s}
	}
	if s.parser == nil {
		s.parser = ConfigParser{}
	}
	s.ret = DefaultRetentionConfig()
	if cfg.Retention != nil {
		s.ret = withRetentionDefaults(*cfg.Retention)
		if s.ret.MinAge < 0 || s.ret.Grace < 0 || s.ret.MaxHold < 0 {
			return nil, errors.New("pgcore: Config.Retention durations must not be negative")
		}
	}
	s.holder = cfg.LeaseHolder
	if s.holder == "" {
		s.holder = defaultHolder(s.rand)
	}
	s.levels = core.DefaultLevelConfig()
	if cfg.Levels != nil {
		s.levels = *cfg.Levels
	}
	// Compile an empty policy once to reject a bad level config at start;
	// the policies themselves are read per request (readpolicy.go).
	if _, err := policy.Compile(s.levels, 0, nil); err != nil {
		return nil, fmt.Errorf("pgcore: level config: %w", err)
	}
	return s, nil
}

// now returns the current time in UTC truncated to microseconds, the
// precision PostgreSQL keeps; hashed timestamps must survive a round trip.
func (s *Service) now() time.Time {
	var t time.Time
	if s.clock != nil {
		t = s.clock.Now()
	} else {
		t = time.Now()
	}
	return t.UTC().Truncate(time.Microsecond)
}

type ulidIDs struct{ s *Service }

func (u ulidIDs) New(prefix string) string {
	id, err := auth.NewULID(time.Now(), u.s.rand)
	if err != nil {
		panic(fmt.Sprintf("pgcore: reading randomness: %v", err))
	}
	return prefix + "_" + id
}

// ---------- errors ----------

func cerr(code apierr.Code, msg string) *core.Error {
	return &core.Error{Code: code, Message: msg}
}

func cerrf(code apierr.Code, format string, args ...any) *core.Error {
	return &core.Error{Code: code, Message: fmt.Sprintf(format, args...)}
}

func withDetails(e *core.Error, d any) *core.Error {
	e.Details = d
	return e
}

// internal wraps an unexpected error. The HTTP layer renders any non-*Error
// as INTERNAL anyway; wrapping keeps the cause for logs.
func internal(err error, what string) error {
	if err == nil {
		return nil
	}
	var ce *core.Error
	if errors.As(err, &ce) {
		return err
	}
	return &core.Error{Code: apierr.Internal, Message: "internal error", Cause: fmt.Errorf("%s: %w", what, err)}
}

func notImplemented(what string) error {
	return &core.Error{Code: apierr.Internal, Message: what + " is not implemented in this core yet",
		Cause: errors.New("pgcore: not implemented: " + what)}
}

func isUniqueViolation(err error) bool {
	var pe *pgconn.PgError
	return errors.As(err, &pe) && pe.Code == "23505"
}

func isNoRows(err error) bool { return errors.Is(err, pgx.ErrNoRows) }

func coreCode(err error) apierr.Code {
	var ce *core.Error
	if errors.As(err, &ce) {
		return ce.Code
	}
	return apierr.Internal
}

// ---------- transactions ----------

// q is what both a pool and a transaction offer.
type q interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	SendBatch(ctx context.Context, b *pgx.Batch) pgx.BatchResults
}

// batchSize is how many statements go to the server in one round trip.
const batchSize = 500

// execMany runs n statements, queue adding the i-th to b, a batch at a time:
// one statement per file is one round trip per file otherwise, which for a
// commit of 200,000 files is an hour once the database is a few
// milliseconds away. They run in order; the first that fails stops the rest
// and is reported to fail with its index.
func execMany(ctx context.Context, tx q, n int, queue func(b *pgx.Batch, i int), fail func(i int, err error) error) error {
	return sendMany(ctx, tx, n, queue, func(br pgx.BatchResults, _ int) error {
		_, err := br.Exec()
		return err
	}, fail)
}

// sendMany is execMany for statements with results: read takes the i-th.
func sendMany(ctx context.Context, tx q, n int, queue func(b *pgx.Batch, i int), read func(br pgx.BatchResults, i int) error, fail func(i int, err error) error) error {
	for lo := 0; lo < n; lo += batchSize {
		hi := min(n, lo+batchSize)
		b := &pgx.Batch{}
		for i := lo; i < hi; i++ {
			queue(b, i)
		}
		br := tx.SendBatch(ctx, b)
		for i := lo; i < hi; i++ {
			if err := read(br, i); err != nil {
				br.Close()
				return fail(i, err)
			}
		}
		if err := br.Close(); err != nil {
			return fail(hi-1, err)
		}
	}
	return nil
}

// txState collects what to do after a successful commit.
type txState struct {
	pending []pendingEvent // outbox rows emit queued, written by flushOutbox
	events  []int64        // their event_ids, for the Notifier after commit
}

// inTx runs fn in a read-committed transaction, writes the outbox rows fn
// emitted (flushOutbox, under the outbox lock) and commits. fn's error
// rolls back. After commit the Notifier hears about outbox rows.
func (s *Service) inTx(ctx context.Context, fn func(tx pgx.Tx, st *txState) error) error {
	// READ COMMITTED written out, whatever default_transaction_isolation
	// says: the write path's row locks rely on it. A writer waiting on a
	// blobs row the reclaim job holds (reviveBlobs) must read the row as the
	// job committed it; under REPEATABLE READ it would fail with 40001.
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return internal(err, "begin")
	}
	st := &txState{}
	if err := fn(tx, st); err != nil {
		_ = tx.Rollback(context.WithoutCancel(ctx))
		return err
	}
	if err := flushOutbox(ctx, tx, st); err != nil {
		_ = tx.Rollback(context.WithoutCancel(ctx))
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return internal(err, "commit")
	}
	if s.notify != nil {
		for _, id := range st.events {
			s.notify.Notify(id)
		}
	}
	return nil
}

// ---------- idempotency (D21) ----------

// finalOutcome mirrors internal/api: 2xx and deterministic 4xx are stored;
// REF_MOVED, IDEM_IN_PROGRESS, RATE_LIMITED and 5xx are not.
func finalOutcome(status int, err error) bool {
	if status >= 500 || status < 200 {
		return false
	}
	if err != nil {
		switch coreCode(err) {
		case apierr.RefMoved, apierr.IdemInProgress, apierr.RateLimited:
			return false
		}
	}
	return true
}

// saveIdem writes the final result of a write into the placeholder row the
// HTTP layer reserved, inside the business transaction (D21). nil idem (git
// bridge, tests) does nothing. A row that is missing or already done is left
// alone. The body is stored as the exact bytes Encode returned: the column is
// bytea since migration 0002, so a replay sends what the first call sent.
//
// The update must hit exactly one row. Zero rows means another request with
// the same key already finished (it outlived its lease and the retry was
// handed the same placeholder), or the row is gone: the business change of
// this transaction must not commit a second time, so it rolls back with
// IDEM_IN_PROGRESS and the client's retry gets the stored result.
func saveIdem(ctx context.Context, tx q, idem *core.Idempotency, result any, callErr error) error {
	if idem == nil || idem.Encode == nil || len(idem.ScopeHash) == 0 {
		return nil
	}
	status, body, err := idem.Encode(result, callErr)
	if err != nil {
		return internal(err, "encode idempotent result")
	}
	if !finalOutcome(status, callErr) {
		return nil
	}
	tag, err := tx.Exec(ctx, `UPDATE idempotency_keys
	   SET state = 2, status_code = $2, response = $3, locked_until = NULL
	 WHERE scope_hash = $1 AND state = 1`, idem.ScopeHash, int16(status), body)
	if err != nil {
		return internal(err, "store idempotent result")
	}
	if tag.RowsAffected() != 1 {
		return cerr(apierr.IdemInProgress, "another request with this idempotency key already finished; retry to get its result")
	}
	return nil
}

func idemKey(idem *core.Idempotency) string {
	if idem == nil {
		return ""
	}
	return idem.Key
}

// ---------- small helpers ----------

func nullStr(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func strOr(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func hashBytes(h *core.Hash) []byte {
	if h == nil {
		return nil
	}
	return h[:]
}

func toHash(b []byte) *core.Hash {
	if len(b) != 32 {
		return nil
	}
	var h core.Hash
	copy(h[:], b)
	return &h
}

func mustHash(b []byte) core.Hash {
	var h core.Hash
	copy(h[:], b)
	return h
}

func hashEq(a, b *core.Hash) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}
