package pgcore

import (
	"context"
	"crypto/sha256"
	"errors"
	"log/slog"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

// The v0.2 retention prune job (6.13 steps 1-4, D42, proposal #119 4.1-4.4):
// core.RetentionJobs on *Service. Only humd's retention loop calls it (R6),
// on the concrete type; it is not part of core.Service.
//
// Dependencies on work not merged yet (keep the job off, HUM_RETENTION
// unset, until both are in):
//   - R3 (Airing): reads of a pruned version answer 410 VERSION_PRUNED.
//     Before R3 a read of a pruned interval looks like "file absent".
//   - R4 (Airing; reviveBlobs in reuse.go): a writer that reuses a blob
//     whose reclaim_after or reclaimed_at is set locks the blobs rows in
//     (sha256, level) order and, under the lock, makes sure the object is
//     there (storing it again if it holds the content) before it clears the
//     columns. ReclaimBlobs locks the rows it deletes
//     (FOR UPDATE SKIP LOCKED) and re-checks every reference inside that
//     transaction, so a reference committed before the check always keeps
//     the content. A writer that reuses the row without R4's lock, and
//     commits its reference after the check, can still end up pointing at a
//     deleted object: that window is what R4 closes.
//
// Every method runs in one transaction whose first statement renews lease
// retention-prune for run.Holder (as #79 does for bridge jobs); every
// comparison with the current time uses run.Now, never now().

// RetentionConfig is the deployment configuration of the prune job.
type RetentionConfig struct {
	// Enabled mirrors HUM_RETENTION=on. pgcore only reports it
	// (RetentionStatus.Enabled); humd decides whether to run the loop (R6).
	Enabled bool
	// MinAge is HUM_RETENTION_MIN_AGE: a version replaced less than this ago
	// is never pruned. Zero means the D26 initial value
	// (core.RetentionMinAge), so a config that only sets Enabled does not
	// prune versions the moment they are replaced. A soak run that wants
	// (almost) no minimum age passes a tiny positive value such as 1ns.
	MinAge time.Duration
	// Grace is HUM_RETENTION_GRACE: interval rows deleted -> object deleted.
	// Zero means core.RetentionGracePeriod.
	Grace time.Duration
	// SweepPaths caps the paths one EnqueueRetention call reads for the rule
	// change sweep; <= 0 means core.RetentionSweepPaths.
	SweepPaths int
	// MaxHold is HUM_RETENTION_MAX_HOLD: HoldRetention refuses an until
	// later than now + MaxHold with INVALID_ARGUMENT. A hold on any repo
	// stops ReclaimBlobs for the whole deployment (D42, Q15), so it must
	// end. Zero means RetentionMaxHold.
	MaxHold time.Duration
}

// RetentionMaxHold is the default of RetentionConfig.MaxHold
// (HUM_RETENTION_MAX_HOLD, Airing in #135): the longest a repo can be put on
// hold, measured from the time of the HoldRetention call.
const RetentionMaxHold = 30 * 24 * time.Hour

// DefaultRetentionConfig is the D26/D42 default: off, initial values.
func DefaultRetentionConfig() RetentionConfig {
	return RetentionConfig{MinAge: core.RetentionMinAge, Grace: core.RetentionGracePeriod, SweepPaths: core.RetentionSweepPaths,
		MaxHold: RetentionMaxHold}
}

// withRetentionDefaults fills the zero fields of c with the D26 initial
// values; negative durations are left for the caller to reject.
func withRetentionDefaults(c RetentionConfig) RetentionConfig {
	d := DefaultRetentionConfig()
	if c.MinAge == 0 {
		c.MinAge = d.MinAge
	}
	if c.Grace == 0 {
		c.Grace = d.Grace
	}
	if c.SweepPaths <= 0 {
		c.SweepPaths = d.SweepPaths
	}
	if c.MaxHold == 0 {
		c.MaxHold = d.MaxHold
	}
	return c
}

var _ core.RetentionJobs = (*Service)(nil)

// draftRefWindow is how long after closed_at an abandoned/expired draft's
// content still counts as referenced for ReclaimBlobs: the restore window
// plus one day. Restore (POST /drafts/{id}/restore) judges
// now <= closed_at + DraftRestoreWindow by the clock of whichever humd
// instance serves it, and the reclaim judges by run.Now from another one;
// with clock skew between them, an exact 30-day cut could delete the
// content of a draft that can still be restored. The extra day covers any
// skew a running deployment can have, and only delays a delete.
const draftRefWindow = core.DraftRestoreWindow + 24*time.Hour

// RetentionLeaseName is the leases row the prune job holds (6.8).
const RetentionLeaseName = "retention-prune"

// inRetentionTx is inTx with the isolation level written out: PruneBatch
// and ReclaimBlobs run READ COMMITTED whatever default_transaction_isolation
// the database or role has (Airing in #162, proposal 4.4 step 1). Their
// locking reads depend on it: under READ COMMITTED a row another
// transaction changed and committed (an R4 writer that revived a blob and
// cleared its reclaim_after) is re-checked against the WHERE clause when
// FOR UPDATE reaches it, instead of failing with a serialization error, and
// the reference re-check, a later statement, sees every reference committed
// before it started.
func (s *Service) inRetentionTx(ctx context.Context, fn func(tx pgx.Tx, st *txState) error) error {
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

// errRetentionHeld rolls a job transaction back when the repo (PruneBatch)
// or any repo (ReclaimBlobs) is on hold; the caller turns it into a report.
var errRetentionHeld = errors.New("pgcore: retention hold")

func normRun(run core.RetentionRun) core.RetentionRun {
	run.Now = run.Now.UTC().Truncate(time.Microsecond)
	if run.LeaseTTL <= 0 {
		run.LeaseTTL = core.RetentionLeaseTTL
	}
	return run
}

// renewRetentionLease is the first statement of every job transaction
// (proposal 4.1, G7). The row lock it takes is held to commit, so another
// instance taking the lease over (store.Leases.Acquire's upsert) waits for
// this transaction; afterwards holder has changed and our next renewal
// changes no row.
func renewRetentionLease(ctx context.Context, tx q, run core.RetentionRun) error {
	tag, err := tx.Exec(ctx, `UPDATE leases SET until = $3, version = version + 1 WHERE name = $1 AND holder = $2`,
		RetentionLeaseName, run.Holder, run.Now.Add(run.LeaseTTL))
	if err != nil {
		return internal(err, "renew retention lease")
	}
	if tag.RowsAffected() != 1 {
		return core.ErrRetentionLeaseLost
	}
	return nil
}

// retentionRepo is one repos row as the job sees it.
type retentionRepo struct {
	id     int16
	name   string
	prefix string
	hold   *time.Time
	reason *string
}

// loadRuleSets reads every rule set of a repo with its rules, source_seq
// ascending.
func loadRuleSets(ctx context.Context, tx q, repoID int16, prefix string) ([]core.RetentionRuleSet, error) {
	rows, err := tx.Query(ctx, `SELECT s.source_seq, s.created_at, r.ord, r.pattern, r.keep_versions, r.keep_days, r.export_mode
	  FROM retention_rule_sets s LEFT JOIN retention_rules r ON r.repo_id = s.repo_id AND r.source_seq = s.source_seq
	 WHERE s.repo_id = $1 ORDER BY s.source_seq, r.ord`, repoID)
	if err != nil {
		return nil, internal(err, "read retention rule sets")
	}
	defer rows.Close()
	var out []core.RetentionRuleSet
	for rows.Next() {
		var seq int64
		var at time.Time
		var ord *int32
		var pattern *string
		var kv, kd *int32
		var em *int16
		if err := rows.Scan(&seq, &at, &ord, &pattern, &kv, &kd, &em); err != nil {
			return nil, internal(err, "scan retention rule set")
		}
		if len(out) == 0 || out[len(out)-1].SourceSeq != seq {
			out = append(out, core.RetentionRuleSet{Repo: prefix, SourceSeq: seq, CreatedAt: at.UTC()})
		}
		if ord == nil {
			continue // empty set: the section was removed
		}
		rr := core.RetentionRule{Ord: int(*ord), Pattern: *pattern}
		if kv != nil {
			rr.KeepVersions = int(*kv)
		}
		if kd != nil {
			rr.KeepDays = int(*kd)
		}
		if em != nil {
			rr.Export = core.RetentionExport(*em)
		}
		set := &out[len(out)-1]
		set.Rules = append(set.Rules, rr)
	}
	return out, internal(rows.Err(), "read retention rule sets")
}

// setAt returns the rule set in force at seq (largest source_seq <= seq), or
// an empty set when there is none.
func setAt(sets []core.RetentionRuleSet, prefix string, seq int64) core.RetentionRuleSet {
	i := sort.Search(len(sets), func(i int) bool { return sets[i].SourceSeq > seq }) - 1
	if i < 0 {
		return core.RetentionRuleSet{Repo: prefix}
	}
	return sets[i]
}

// upsertQueue puts paths in retention_queue due at due, or moves an existing
// row earlier; it returns the rows inserted or moved (idempotent, 4.2).
func upsertQueue(ctx context.Context, tx q, repoID int16, ids []int64, due time.Time, reason int16) (int, error) {
	if len(ids) == 0 {
		return 0, nil
	}
	tag, err := tx.Exec(ctx, `INSERT INTO retention_queue (repo_id, path_id, due_at, reason)
	  SELECT $1, id, $3, $4 FROM unnest($2::bigint[]) AS id
	  ON CONFLICT (repo_id, path_id) DO UPDATE SET due_at = EXCLUDED.due_at, reason = EXCLUDED.reason
	  WHERE retention_queue.due_at > EXCLUDED.due_at`, repoID, dedupIDs(ids), due, reason)
	if err != nil {
		return 0, internal(err, "enqueue retention paths")
	}
	return int(tag.RowsAffected()), nil
}

func dedupIDs(ids []int64) []int64 {
	out := append([]int64(nil), ids...)
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	n := 0
	for i, id := range out {
		if i == 0 || id != out[n-1] {
			out[n] = id
			n++
		}
	}
	return out[:n]
}

// ---------- EnqueueRetention (6.13 step 1, proposal 4.2) ----------

// EnqueueRetention implements core.RetentionJobs. One transaction: lease,
// then per repo with rule sets (repo_id order) its retention_progress row
// (FOR UPDATE), the incremental pass over at most maxSeqs main seqs, and one
// slice of the rule change sweep. Locks: leases, retention_progress rows,
// retention_queue rows (upsert); nothing a merge holds.
func (s *Service) EnqueueRetention(ctx context.Context, run core.RetentionRun, maxSeqs int) (core.EnqueueReport, error) {
	run = normRun(run)
	if maxSeqs <= 0 {
		maxSeqs = core.RetentionEnqueueSeqs
	}
	var rep core.EnqueueReport
	err := s.inTx(ctx, func(tx pgx.Tx, _ *txState) error {
		rep = core.EnqueueReport{}
		if err := renewRetentionLease(ctx, tx, run); err != nil {
			return err
		}
		var head int64
		if err := tx.QueryRow(ctx, `SELECT head_seq FROM refs WHERE ref_id = $1`, mainRefID).Scan(&head); err != nil {
			return internal(err, "read main head")
		}
		rows, err := tx.Query(ctx, `SELECT r.repo_id, r.name, r.prefix FROM repos r
		 WHERE EXISTS (SELECT 1 FROM retention_rule_sets s WHERE s.repo_id = r.repo_id) ORDER BY r.repo_id`)
		if err != nil {
			return internal(err, "list retention repos")
		}
		repos, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (retentionRepo, error) {
			var r retentionRepo
			return r, row.Scan(&r.id, &r.name, &r.prefix)
		})
		if err != nil {
			return internal(err, "list retention repos")
		}
		budget := s.ret.SweepPaths
		for _, r := range repos {
			used, err := s.enqueueRepo(ctx, tx, run, r, head, maxSeqs, budget, &rep)
			if err != nil {
				return err
			}
			budget -= used
		}
		return nil
	})
	if err != nil {
		return core.EnqueueReport{}, err
	}
	return rep, nil
}

// enqueueRepo runs steps 2-5 of 4.2 for one repo; it returns the sweep
// paths it read.
func (s *Service) enqueueRepo(ctx context.Context, tx pgx.Tx, run core.RetentionRun, r retentionRepo, head int64, maxSeqs, budget int, rep *core.EnqueueReport) (int, error) {
	sets, err := loadRuleSets(ctx, tx, r.id, r.prefix)
	if err != nil || len(sets) == 0 {
		return 0, err
	}
	// Versions written before the first rule set are not eligible (their
	// from_seq is outside any rule), so the cursor starts just before it.
	if _, err := tx.Exec(ctx, `INSERT INTO retention_progress (repo_id, last_seq) VALUES ($1, $2) ON CONFLICT (repo_id) DO NOTHING`,
		r.id, max(sets[0].SourceSeq-1, 0)); err != nil {
		return 0, internal(err, "start retention progress")
	}
	var last, swept int64
	var target, after *int64
	if err := tx.QueryRow(ctx, `SELECT last_seq, swept_rule_set_seq, sweep_target_seq, sweep_after_id
	  FROM retention_progress WHERE repo_id = $1 FOR UPDATE`, r.id).Scan(&last, &swept, &target, &after); err != nil {
		return 0, internal(err, "read retention progress")
	}

	// Incremental: paths changed in (last, upper] that matched the rule set
	// in force at that seq.
	upper := min(head, last+int64(maxSeqs))
	if upper > last {
		rows, err := tx.Query(ctx, `SELECT cf.seq, cf.path_id, p.path FROM changeset_files cf JOIN paths p ON p.path_id = cf.path_id
		 WHERE cf.ref_id = $1 AND cf.seq > $2 AND cf.seq <= $3 AND starts_with(p.path, $4)`, mainRefID, last, upper, r.prefix)
		if err != nil {
			return 0, internal(err, "read changed paths")
		}
		var ids []int64
		for rows.Next() {
			var seq, id int64
			var path string
			if err := rows.Scan(&seq, &id, &path); err != nil {
				rows.Close()
				return 0, internal(err, "scan changed path")
			}
			if retentionMatcher.Match(setAt(sets, r.prefix, seq), strings.TrimPrefix(path, r.prefix)) != nil {
				ids = append(ids, id)
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return 0, internal(err, "read changed paths")
		}
		n, err := upsertQueue(ctx, tx, r.id, ids, run.Now, queueChanged)
		if err != nil {
			return 0, err
		}
		rep.Changesets += int(upper - last)
		rep.Paths += n
		last = upper
	}

	// Rule change sweep (Q4): one slice of at most budget file paths of the
	// repo, in path_id order after the cursor sweep_after_id (#132). The sweep
	// only has to visit every path of the repo once; the order carries no
	// meaning, so it follows the paths primary key (an integer compare: no
	// collation can make the ORDER BY and the cursor compare disagree, and
	// no slice sorts the repo's paths). A path whose row commits behind the
	// cursor (paths rows are inserted outside the merge transaction) is
	// missed by this sweep, which is harmless: it can only get a version
	// through a changeset, and the incremental pass above enqueues that.
	used := 0
	newest := sets[len(sets)-1].SourceSeq
	if target == nil && newest > swept {
		t := newest
		target, after = &t, nil
	}
	if target != nil && budget > 0 {
		tset := setAt(sets, r.prefix, *target)
		done := len(tset.Rules) == 0 // section removed: nothing can match
		if !done {
			rows, err := tx.Query(ctx, `SELECT path_id, path FROM paths
			 WHERE path_id > coalesce($2::bigint, 0) AND NOT is_dir AND starts_with(path, $1)
			 ORDER BY path_id LIMIT $3`, r.prefix, after, budget)
			if err != nil {
				return 0, internal(err, "sweep paths")
			}
			var ids []int64
			var lastID int64
			for rows.Next() {
				var path string
				if err := rows.Scan(&lastID, &path); err != nil {
					rows.Close()
					return 0, internal(err, "scan swept path")
				}
				used++
				if retentionMatcher.Match(tset, strings.TrimPrefix(path, r.prefix)) != nil {
					ids = append(ids, lastID)
				}
			}
			rows.Close()
			if err := rows.Err(); err != nil {
				return 0, internal(err, "sweep paths")
			}
			n, err := upsertQueue(ctx, tx, r.id, ids, run.Now, queueRuleSet)
			if err != nil {
				return 0, err
			}
			rep.Paths += n
			rep.SweptPaths += used
			if used < budget {
				done = true
			} else {
				after = &lastID
			}
		}
		if done {
			swept, target, after = *target, nil, nil
		}
	}
	if _, err := tx.Exec(ctx, `UPDATE retention_progress SET last_seq = $2, swept_rule_set_seq = $3, sweep_target_seq = $4, sweep_after_id = $5
	  WHERE repo_id = $1`, r.id, last, swept, target, after); err != nil {
		return 0, internal(err, "write retention progress")
	}
	rep.LastSeq = max(rep.LastSeq, last)
	return used, nil
}

// ---------- RetentionRepos ----------

// RetentionRepos implements core.RetentionJobs: repo names with due queue
// rows and no hold at run.Now, by name.
func (s *Service) RetentionRepos(ctx context.Context, run core.RetentionRun) ([]string, error) {
	run = normRun(run)
	var out []string
	err := s.inTx(ctx, func(tx pgx.Tx, _ *txState) error {
		if err := renewRetentionLease(ctx, tx, run); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT r.name FROM repos r
		 WHERE (r.retention_hold_until IS NULL OR r.retention_hold_until <= $1)
		   AND EXISTS (SELECT 1 FROM retention_queue q WHERE q.repo_id = r.repo_id AND q.due_at <= $1)
		 ORDER BY r.name`, run.Now)
		if err != nil {
			return internal(err, "list due repos")
		}
		out, err = pgx.CollectRows(rows, pgx.RowTo[string])
		return internal(err, "list due repos")
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// ---------- PruneBatch (6.13 steps 2-3, proposal 4.3) ----------

// prRow is one pruned_ranges row of a path.
type prRow struct {
	from, to int64
	count    int
	firstAt  time.Time
	lastAt   time.Time
	bytes    int64
	prunedAt time.Time
}

// retentionPrunedPayload is RetentionPrunedData on the wire (openapi).
type retentionPrunedPayload struct {
	Repo           string   `json:"repo"`
	RuleSetSeq     int64    `json:"rule_set_seq"`
	PathCount      int      `json:"path_count"`
	VersionCount   int      `json:"version_count"`
	Bytes          int64    `json:"bytes"`
	FromSeq        int64    `json:"from_seq"`
	ToSeq          int64    `json:"to_seq"`
	Files          []string `json:"files"`
	FilesTruncated bool     `json:"files_truncated"`
}

// PruneBatch implements core.RetentionJobs. One READ COMMITTED transaction
// (inRetentionTx); locks in this
// order: leases row; the repos row FOR SHARE (HoldRetention's UPDATE waits
// for the batch); due retention_queue rows FOR UPDATE SKIP LOCKED; the
// closed path_versions rows of the batch's paths FOR UPDATE, path_id then
// from_seq ascending (the live rows are read without a lock, so a merge of
// the same path never waits for the batch); their pruned_ranges rows; the
// blobs rows of the deleted rows in (sha256, level) order; audit_chain_head;
// the outbox lock at commit. The blobs rows come before audit_chain_head and
// the outbox lock, as in R4's writers (reviveBlobs), so neither waits for
// the other while holding what the other needs.
//
// retentionHook, when set (tests only), runs after the locking reads
// ("prune:locked") and after the blobs rows are locked ("prune:blobs").
func (s *Service) PruneBatch(ctx context.Context, run core.RetentionRun, repo string, limit int) (core.PruneReport, error) {
	run = normRun(run)
	if limit <= 0 {
		limit = core.RetentionBatchPaths
	}
	var rep core.PruneReport
	err := s.inRetentionTx(ctx, func(tx pgx.Tx, st *txState) error {
		rep = core.PruneReport{}
		return s.pruneBatch(ctx, tx, st, run, repo, limit, &rep)
	})
	if errors.Is(err, errRetentionHeld) {
		return core.PruneReport{Repo: rep.Repo, Held: true}, nil
	}
	if err != nil {
		return core.PruneReport{}, err
	}
	return rep, nil
}

func (s *Service) pruneBatch(ctx context.Context, tx pgx.Tx, st *txState, run core.RetentionRun, repo string, limit int, rep *core.PruneReport) error {
	// Step 0: lease, then the repo row FOR SHARE.
	if err := renewRetentionLease(ctx, tx, run); err != nil {
		return err
	}
	r, err := lockRetentionRepo(ctx, tx, repo, "FOR SHARE")
	if err != nil {
		return err
	}
	rep.Repo = r.prefix
	if r.hold != nil && r.hold.After(run.Now) {
		return errRetentionHeld
	}
	// Step 1: due queue rows.
	rows, err := tx.Query(ctx, `SELECT path_id FROM retention_queue WHERE repo_id = $1 AND due_at <= $2
	  ORDER BY due_at, path_id LIMIT $3 FOR UPDATE SKIP LOCKED`, r.id, run.Now, limit)
	if err != nil {
		return internal(err, "read retention queue")
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return internal(err, "read retention queue")
	}
	if len(ids) == 0 {
		rep.Drained = true
		return nil
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })

	// Step 2: rule sets, protected versions, paths.
	var head int64
	if err := tx.QueryRow(ctx, `SELECT head_seq FROM refs WHERE ref_id = $1`, mainRefID).Scan(&head); err != nil {
		return internal(err, "read main head")
	}
	sets, err := loadRuleSets(ctx, tx, r.id, r.prefix)
	if err != nil {
		return err
	}
	headSet := setAt(sets, r.prefix, head)
	rep.RuleSetSeq = headSet.SourceSeq
	// Open drafts' current bases (Q9). A stacked draft's base_seq is already
	// the base of the draft below it (drafts.base_seq), so the chain's
	// bottom base is in this set.
	rows, err = tx.Query(ctx, `SELECT DISTINCT base_seq FROM drafts WHERE ref_id = $1 AND state IN (1, 2, 3, 4) ORDER BY 1`, mainRefID)
	if err != nil {
		return internal(err, "read protected versions")
	}
	protected, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return internal(err, "read protected versions")
	}
	paths := make(map[int64]string, len(ids))
	rows, err = tx.Query(ctx, `SELECT path_id, path FROM paths WHERE path_id = ANY($1)`, ids)
	if err != nil {
		return internal(err, "read paths")
	}
	for rows.Next() {
		var id int64
		var p string
		if err := rows.Scan(&id, &p); err != nil {
			rows.Close()
			return internal(err, "scan path")
		}
		paths[id] = p
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return internal(err, "read paths")
	}

	// Step 3: (a) closed rows, locked, path_id then from_seq ascending;
	// (b) live rows without a lock. A merge committing between (a) and (b)
	// makes (b) see its new live row while the row it closed is in neither
	// read: that row is simply kept this time (never deleted, not locked).
	byPath := make(map[int64][]pvRow, len(ids))
	readRows := func(sql string) error {
		rows, err := tx.Query(ctx, sql, mainRefID, ids)
		if err != nil {
			return internal(err, "read path versions")
		}
		defer rows.Close()
		for rows.Next() {
			var id int64
			var to *int64
			var pv pvRow
			if err := rows.Scan(&id, &pv.from, &to, &pv.blob, &pv.size, &pv.parentID, &pv.nameFold); err != nil {
				return internal(err, "scan path version")
			}
			if to != nil {
				pv.to = *to
			}
			byPath[id] = append(byPath[id], pv)
		}
		return internal(rows.Err(), "read path versions")
	}
	if err := readRows(`SELECT path_id, from_seq, to_seq, blob, size, parent_id, name_fold FROM path_versions
	  WHERE ref_id = $1 AND path_id = ANY($2) AND to_seq IS NOT NULL ORDER BY path_id, from_seq FOR UPDATE`); err != nil {
		return err
	}
	if err := readRows(`SELECT path_id, from_seq, to_seq, blob, size, parent_id, name_fold FROM path_versions
	  WHERE ref_id = $1 AND path_id = ANY($2) AND to_seq IS NULL`); err != nil {
		return err
	}
	existing := make(map[int64][]prRow)
	rows, err = tx.Query(ctx, `SELECT path_id, from_seq, to_seq, change_count, first_at, last_at, reclaimed_bytes, pruned_at
	  FROM pruned_ranges WHERE ref_id = $1 AND path_id = ANY($2) ORDER BY path_id, from_seq FOR UPDATE`, mainRefID, ids)
	if err != nil {
		return internal(err, "read pruned ranges")
	}
	for rows.Next() {
		var id int64
		var x prRow
		if err := rows.Scan(&id, &x.from, &x.to, &x.count, &x.firstAt, &x.lastAt, &x.bytes, &x.prunedAt); err != nil {
			rows.Close()
			return internal(err, "scan pruned range")
		}
		existing[id] = append(existing[id], x)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return internal(err, "read pruned ranges")
	}
	times, err := changesetTimes(ctx, tx, byPath)
	if err != nil {
		return err
	}
	if s.retentionHook != nil {
		s.retentionHook("prune:locked")
	}

	// Steps 4-7, path by path.
	type listEntry struct {
		path            string
		from, to, count int64
	}
	var list []listEntry
	var prunedPaths []string
	deleted := map[string][]byte{}
	for _, id := range ids {
		pvs := byPath[id]
		sort.Slice(pvs, func(i, j int) bool { return pvs[i].from < pvs[j].from })
		path, ok := paths[id]
		if !ok || !strings.HasPrefix(path, r.prefix) || len(pvs) == 0 {
			if err := dropQueue(ctx, tx, r.id, id); err != nil {
				return err
			}
			continue
		}
		// Every interval end needs its changeset time: a missing one would
		// read as the zero time, i.e. "replaced long ago", and the row would
		// pass the minimum age and keep_days (fail-open). Should a changesets
		// row be missing, the path is left alone and looked at again in an
		// hour, like an overlap below; it counts in Requeued.
		var missing int64
		for i := range pvs {
			at, ok := times[pvs[i].from]
			if !ok {
				missing = pvs[i].from
				break
			}
			pvs[i].versionAt = at
			if pvs[i].to != 0 {
				if pvs[i].replaced, ok = times[pvs[i].to]; !ok {
					missing = pvs[i].to
					break
				}
			}
		}
		if missing != 0 {
			slog.Warn("retention: changeset time missing, path skipped", "repo", r.name, "path_id", id, "seq", missing)
			if _, err := tx.Exec(ctx, `UPDATE retention_queue SET due_at = $3, reason = $4 WHERE repo_id = $1 AND path_id = $2`,
				r.id, id, run.Now.Add(time.Hour), queueTimer); err != nil {
				return internal(err, "requeue path")
			}
			rep.Requeued++
			continue
		}
		plan := planPath(planInput{rel: strings.TrimPrefix(path, r.prefix), rows: pvs, head: headSet, sets: sets,
			protected: protected, now: run.Now, minAge: s.ret.MinAge, recheck: core.RetentionDeferRecheck})
		if plan.noRule {
			// The head rule set has no rule for the path: nothing of it is
			// pruned (6.13 step 2).
			if err := dropQueue(ctx, tx, r.id, id); err != nil {
				return err
			}
			continue
		}
		if overlaps(existing[id], plan.segments) {
			// Invariant broken (a pruned range overlaps a live interval row):
			// leave the path alone and look again in an hour rather than fail
			// the whole batch (4.3 "failure").
			if _, err := tx.Exec(ctx, `UPDATE retention_queue SET due_at = $3, reason = $4 WHERE repo_id = $1 AND path_id = $2`,
				r.id, id, run.Now.Add(time.Hour), queueTimer); err != nil {
				return internal(err, "requeue path")
			}
			continue
		}
		for _, seg := range plan.segments {
			froms := make([]int64, len(seg.rows))
			for i, pv := range seg.rows {
				froms[i] = pv.from
				deleted[string(pv.blob)] = pv.blob
			}
			tag, err := tx.Exec(ctx, `DELETE FROM path_versions WHERE ref_id = $1 AND path_id = $2 AND from_seq = ANY($3) AND to_seq IS NOT NULL`,
				mainRefID, id, froms)
			if err != nil {
				return internal(err, "delete path versions")
			}
			if int(tag.RowsAffected()) != len(froms) {
				return internal(errors.New("deleted "+strconv.FormatInt(tag.RowsAffected(), 10)+" rows, want "+strconv.Itoa(len(froms))), "delete path versions")
			}
			merged, err := writePrunedRange(ctx, tx, id, seg, existing[id], headSet.SourceSeq, run.Now)
			if err != nil {
				return err
			}
			existing[id] = merged
			list = append(list, listEntry{path, seg.from, seg.to, int64(seg.changeCnt)})
			rep.Rows += seg.changeCnt
			rep.Ranges++
			rep.Bytes += seg.bytes
		}
		if len(plan.segments) > 0 {
			rep.Paths++
			prunedPaths = append(prunedPaths, path)
		}
		if plan.deferred {
			rep.Deferred++
		}
		// Step 7: requeue or drop.
		if plan.nextDue == nil {
			if err := dropQueue(ctx, tx, r.id, id); err != nil {
				return err
			}
			continue
		}
		if _, err := tx.Exec(ctx, `UPDATE retention_queue SET due_at = $3, reason = $4 WHERE repo_id = $1 AND path_id = $2`,
			r.id, id, *plan.nextDue, plan.reason); err != nil {
			return internal(err, "requeue path")
		}
		rep.Requeued++
	}

	// Step 6: reclaim_after on the deleted rows' content, rows locked in
	// (sha256, level) order like R4's writers. reclaim_after is never set
	// less than a grace period ahead (s.ret.Grace, positive: New fills zero
	// with core.RetentionGracePeriod and rejects negative values), and never
	// moved earlier: R4's writers reuse an unmarked row without a lock, which
	// is safe only because a row is marked at least a grace period before
	// the reclaim may delete its object.
	if len(deleted) > 0 {
		hs := make([][]byte, 0, len(deleted))
		for _, b := range deleted {
			hs = append(hs, b)
		}
		if _, err := tx.Exec(ctx, `SELECT 1 FROM blobs WHERE sha256 = ANY($1) AND reclaimed_at IS NULL AND purged_at IS NULL
		  ORDER BY sha256, level FOR UPDATE`, hs); err != nil {
			return internal(err, "lock blobs")
		}
		if _, err := tx.Exec(ctx, `UPDATE blobs SET reclaim_after = greatest(coalesce(reclaim_after, '-infinity'::timestamptz), $2)
		  WHERE sha256 = ANY($1) AND reclaimed_at IS NULL AND purged_at IS NULL`, hs, run.Now.Add(s.ret.Grace)); err != nil {
			return internal(err, "mark blobs for reclaim")
		}
		if s.retentionHook != nil {
			s.retentionHook("prune:blobs")
		}
	}
	var one int
	switch err := tx.QueryRow(ctx, retentionMoreDueSQL, r.id, run.Now).Scan(&one); {
	case isNoRows(err):
		rep.Drained = true
	case err != nil:
		return internal(err, "check retention queue")
	}
	if rep.Rows == 0 {
		return nil // no audit, no event (D42)
	}

	// Steps 8-9: one audit entry (no paths, 13.11) and one event.
	sort.Slice(list, func(i, j int) bool {
		if list[i].path != list[j].path {
			return list[i].path < list[j].path
		}
		return list[i].from < list[j].from
	})
	var enc strings.Builder
	enc.WriteString("hum-retention-list-v1\n")
	fromSeq, toSeq := list[0].from, list[0].to
	for _, l := range list {
		enc.WriteString(l.path + "\t" + strconv.FormatInt(l.from, 10) + "\t" + strconv.FormatInt(l.to, 10) + "\t" + strconv.FormatInt(l.count, 10) + "\n")
		fromSeq, toSeq = min(fromSeq, l.from), max(toSeq, l.to)
	}
	rep.ListSHA256 = sha256.Sum256([]byte(enc.String()))
	sort.Strings(prunedPaths)
	files, truncated := prunedPaths, false
	if len(files) > core.EventFilesLimit {
		files, truncated = files[:core.EventFilesLimit], true
	}
	// outbox.paths is exactly data.files: full file paths, never the repo
	// prefix (R5, Airing in #hum-dev). Delivery (internal/store visibleTo)
	// passes an event through unredacted when every touched path is visible
	// to the key; with only "/kb/" as the touched path, a key covering just
	// /kb/docs/ would count as seeing all of it and get every entry of files.
	// With the file paths it sees the event only if it can read some of
	// them, and files is cut to those.
	//
	// When files is truncated (FilesTruncated), paths is cut to the same
	// first EventFilesLimit paths (conservative): the visibility decision is
	// made on exactly the paths the event discloses, and the outbox row stays
	// bounded however large the batch. The cost: a key that can read only
	// paths past the cut does not get this event (it could have seen nothing
	// but the counts); those paths are still pruned, and the audit entry's
	// list_sha256 covers the whole batch.
	if err := s.emit(ctx, tx, st, systemCaller, run.Now, outboxEvent{typ: core.EventRetentionPruned, refID: mainRefID, paths: files,
		payload: retentionPrunedPayload{Repo: r.prefix, RuleSetSeq: rep.RuleSetSeq, PathCount: rep.Paths, VersionCount: rep.Rows,
			Bytes: rep.Bytes, FromSeq: fromSeq, ToSeq: toSeq, Files: files, FilesTruncated: truncated}}); err != nil {
		return err
	}
	a := auditFor(systemCaller, run.Now, "retention.prune", "repo/"+r.name, nil)
	a.Detail = map[string]any{"rule_set_seq": rep.RuleSetSeq, "paths": rep.Paths, "rows": rep.Rows, "ranges": rep.Ranges,
		"bytes": rep.Bytes, "list_sha256": wHash(rep.ListSHA256)}
	_, err = appendAudit(ctx, tx, a)
	return err
}

// lockRetentionRepo reads a repo by name ("kb") or prefix ("/kb/") with the
// given row lock.
func lockRetentionRepo(ctx context.Context, tx q, repo, lock string) (retentionRepo, error) {
	var r retentionRepo
	name := strings.Trim(repo, "/")
	err := tx.QueryRow(ctx, `SELECT repo_id, name, prefix, retention_hold_until, retention_hold_reason FROM repos WHERE name = $1 `+lock, name).
		Scan(&r.id, &r.name, &r.prefix, &r.hold, &r.reason)
	if isNoRows(err) {
		return r, cerrf(apierr.NotFound, "repo %s not found", repo)
	}
	if err != nil {
		return r, internal(err, "read repo")
	}
	return r, nil
}

func dropQueue(ctx context.Context, tx q, repoID int16, pathID int64) error {
	_, err := tx.Exec(ctx, `DELETE FROM retention_queue WHERE repo_id = $1 AND path_id = $2`, repoID, pathID)
	return internal(err, "drop queue row")
}

// changesetTimes reads changesets.created_at of every from/to seq of the rows.
func changesetTimes(ctx context.Context, tx q, byPath map[int64][]pvRow) (map[int64]time.Time, error) {
	seen := map[int64]bool{}
	var seqs []int64
	for _, pvs := range byPath {
		for _, pv := range pvs {
			for _, s := range []int64{pv.from, pv.to} {
				if s != 0 && !seen[s] {
					seen[s] = true
					seqs = append(seqs, s)
				}
			}
		}
	}
	out := make(map[int64]time.Time, len(seqs))
	if len(seqs) == 0 {
		return out, nil
	}
	rows, err := tx.Query(ctx, `SELECT seq, created_at FROM changesets WHERE ref_id = $1 AND seq = ANY($2)`, mainRefID, seqs)
	if err != nil {
		return nil, internal(err, "read changeset times")
	}
	defer rows.Close()
	for rows.Next() {
		var seq int64
		var at time.Time
		if err := rows.Scan(&seq, &at); err != nil {
			return nil, internal(err, "scan changeset time")
		}
		out[seq] = at.UTC()
	}
	return out, internal(rows.Err(), "read changeset times")
}

// overlaps: some pruned range already covers part of a segment about to be
// written (it should not: those versions still have interval rows).
func overlaps(existing []prRow, segs []pruneSegment) bool {
	for _, seg := range segs {
		for _, x := range existing {
			if x.from < seg.to && x.to > seg.from {
				return true
			}
		}
	}
	return false
}

// writePrunedRange writes seg into pruned_ranges, joined with the range
// ending at seg.from and the one starting at seg.to (6.13 step 3): from_seq
// and first_at of the leftmost piece, to_seq and last_at of the rightmost,
// change_count and reclaimed_bytes summed, rule_set_seq of this batch,
// pruned_at the earliest of the pieces (when the range was first pruned).
// It returns the path's ranges afterwards.
func writePrunedRange(ctx context.Context, tx q, pathID int64, seg pruneSegment, existing []prRow, ruleSetSeq int64, now time.Time) ([]prRow, error) {
	nr := prRow{from: seg.from, to: seg.to, count: seg.changeCnt, firstAt: seg.firstAt, lastAt: seg.lastAt, bytes: seg.bytes, prunedAt: now}
	var drop []int64
	rest := existing[:0:0]
	for _, x := range existing {
		switch {
		case x.to == seg.from:
			nr.from, nr.firstAt = x.from, x.firstAt
			nr.count += x.count
			nr.bytes += x.bytes
			if x.prunedAt.Before(nr.prunedAt) {
				nr.prunedAt = x.prunedAt
			}
			drop = append(drop, x.from)
		case x.from == seg.to:
			nr.to, nr.lastAt = x.to, x.lastAt
			nr.count += x.count
			nr.bytes += x.bytes
			if x.prunedAt.Before(nr.prunedAt) {
				nr.prunedAt = x.prunedAt
			}
			drop = append(drop, x.from)
		default:
			rest = append(rest, x)
		}
	}
	if len(drop) > 0 {
		if _, err := tx.Exec(ctx, `DELETE FROM pruned_ranges WHERE ref_id = $1 AND path_id = $2 AND from_seq = ANY($3)`, mainRefID, pathID, drop); err != nil {
			return nil, internal(err, "join pruned ranges")
		}
	}
	if _, err := tx.Exec(ctx, `INSERT INTO pruned_ranges (ref_id, path_id, from_seq, to_seq, parent_id, name_fold, change_count,
	    first_at, last_at, reclaimed_bytes, rule_set_seq, pruned_at)
	  VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)`,
		mainRefID, pathID, nr.from, nr.to, seg.parentID, seg.nameFold, nr.count, nr.firstAt, nr.lastAt, nr.bytes, ruleSetSeq, nr.prunedAt); err != nil {
		return nil, internal(err, "write pruned range")
	}
	rest = append(rest, nr)
	sort.Slice(rest, func(i, j int) bool { return rest[i].from < rest[j].from })
	return rest, nil
}

// retentionMoreDueSQL: does repo $1 still have queue rows due at $2? A row,
// or none. Written as ORDER BY due_at LIMIT 1 rather than EXISTS so the plan
// is a range read of retention_queue_due (repo_id, due_at) that stops at the
// first row; the EXISTS form was planned as a Seq Scan of the whole queue,
// reading other repos' rows first (the planner drops ORDER BY/LIMIT inside
// EXISTS, so they have to be at the top level).
const retentionMoreDueSQL = `SELECT 1 FROM retention_queue WHERE repo_id = $1 AND due_at <= $2 ORDER BY due_at LIMIT 1`

// ---------- ReclaimBlobs (6.13 step 4, proposal 4.4) ----------

// reclaimRefCheckSQL returns the hashes of $1 (bytea[], the locked batch)
// that are still referenced. $2: closed drafts count when closed after it
// (now - draftRefWindow); $3: now, for uploads.expires_at. One statement, one
// set query per table over the whole batch (no per-hash subplan).
//
//   - h: the batch, deduplicated. Each table's hash test is a semi-join
//     against h, not "col = ANY($1)":
//     with pgx's statement cache a connection switches to the generic plan
//     from the sixth run, and there "= ANY($1)" cannot be hashed and compares
//     every row with every candidate.
//   - path_versions: pv_blob index. A semi-join from h, so each hash is one
//     index probe that stops at the first row: a hash used by many rows (an
//     empty file) costs one probe.
//   - live: drafts that count (Q1), open, or abandoned/expired within the
//     restore window + 1 day. state IN (1, 2, 3, 4) and IN (6, 7) are ranges
//     of drafts_expiry (state, expires_at); closed_at is a filter, so the
//     closed part reads every abandoned/expired draft ever (small rows, one
//     per draft). Aggregated to one array, computed once; each table below
//     reads it as an InitPlan parameter.
//   - draft_files, draft_file_revs, draft_conflicts: no index on the content
//     columns (0003 header, proposal 3c). Each is read through its primary
//     key (draft_id, ...) with "draft_id = ANY(live ids)" as the index
//     condition (a Bitmap Index Scan on the pkey, custom and generic plan
//     alike), so only the working set of open drafts plus 31 days of
//     closed ones is read (a draft touches tens of paths, a few revisions
//     each), not the tables' history, which keeps every merged draft's rows
//     for a year. A join with live (the earlier form) got a Seq Scan of the
//     whole table plus a Hash Join in the generic plan: seconds per run.
//   - uploads: uploads_draft (draft_id, sha256) by draft_id = ANY(live ids),
//     and/or uploads_gc (state, expires_at) for the live states; either way
//     only live rows are read.
//
// TestRetentionPlanExplain (HUM_RETENTION_EXPLAIN=1) checks these plans.
//
// The LATERAL VALUES turn a row's content columns into one value each, so
// only the columns that matched (never NULL) come back.
const reclaimRefCheckSQL = `WITH live AS (SELECT coalesce(array_agg(draft_id), '{}') AS ids FROM drafts
    WHERE state IN (1, 2, 3, 4) OR (state IN (6, 7) AND closed_at > $2)),
  h AS (SELECT DISTINCT sha FROM unnest($1::bytea[]) AS h(sha))
SELECT h.sha FROM h
 WHERE EXISTS (SELECT 1 FROM path_versions pv WHERE pv.blob = h.sha)
UNION
SELECT x.b FROM draft_files f CROSS JOIN LATERAL (VALUES (f.base_blob), (f.new_blob)) AS x(b)
 WHERE f.draft_id = ANY ((SELECT ids FROM live)::text[]) AND x.b IN (SELECT sha FROM h)
UNION
SELECT x.b FROM draft_file_revs f CROSS JOIN LATERAL (VALUES (f.base_blob), (f.new_blob)) AS x(b)
 WHERE f.draft_id = ANY ((SELECT ids FROM live)::text[]) AND x.b IN (SELECT sha FROM h)
UNION
SELECT x.b FROM draft_conflicts f CROSS JOIN LATERAL (VALUES (f.base_blob), (f.target_blob), (f.draft_blob)) AS x(b)
 WHERE f.draft_id = ANY ((SELECT ids FROM live)::text[]) AND x.b IN (SELECT sha FROM h)
UNION
SELECT u.sha256 FROM uploads u
 WHERE u.draft_id = ANY ((SELECT ids FROM live)::text[]) AND u.sha256 IN (SELECT sha FROM h)
   AND u.state IN (1, 2, 3, 4) AND u.expires_at > $3`

// reclaimRefPathsSQL is reclaimRefCheckSQL with the referencing paths: for
// each hash of $1 that is still referenced, the distinct paths that
// reference it (same tables, same live drafts, same $2/$3), and one row
// with a NULL path when a live upload references it (an upload has no path:
// its level is not known). ReclaimBlobs runs it instead of
// reclaimRefCheckSQL when paths are not all at one level, to find the
// levels each hash is referenced at.
//
// Unlike reclaimRefCheckSQL, which stops at the first path_versions row of a
// hash, it reads every path_versions row of the hash to collect the paths:
// content shared by very many versions (an empty file) costs as many index
// entries. Only multi-level deployments pay it.
const reclaimRefPathsSQL = `WITH live AS (SELECT coalesce(array_agg(draft_id), '{}') AS ids FROM drafts
    WHERE state IN (1, 2, 3, 4) OR (state IN (6, 7) AND closed_at > $2)),
  h AS (SELECT DISTINCT sha FROM unnest($1::bytea[]) AS h(sha)),
  ref AS (
SELECT pv.blob AS sha, pv.path_id FROM path_versions pv WHERE pv.blob IN (SELECT sha FROM h)
UNION
SELECT x.b, f.path_id FROM draft_files f CROSS JOIN LATERAL (VALUES (f.base_blob), (f.new_blob)) AS x(b)
 WHERE f.draft_id = ANY ((SELECT ids FROM live)::text[]) AND x.b IN (SELECT sha FROM h)
UNION
SELECT x.b, f.path_id FROM draft_file_revs f CROSS JOIN LATERAL (VALUES (f.base_blob), (f.new_blob)) AS x(b)
 WHERE f.draft_id = ANY ((SELECT ids FROM live)::text[]) AND x.b IN (SELECT sha FROM h)
UNION
SELECT x.b, f.path_id FROM draft_conflicts f CROSS JOIN LATERAL (VALUES (f.base_blob), (f.target_blob), (f.draft_blob)) AS x(b)
 WHERE f.draft_id = ANY ((SELECT ids FROM live)::text[]) AND x.b IN (SELECT sha FROM h))
SELECT ref.sha, p.path FROM ref JOIN paths p ON p.path_id = ref.path_id
UNION
SELECT u.sha256, NULL::text FROM uploads u
 WHERE u.draft_id = ANY ((SELECT ids FROM live)::text[]) AND u.sha256 IN (SELECT sha FROM h)
   AND u.state IN (1, 2, 3, 4) AND u.expires_at > $3`

// blobRefs is where one hash is still referenced: at every level (a live
// upload, whose path is not known) or at the levels in levels.
type blobRefs struct {
	every  bool
	levels map[int16]bool
}

// reclaimRefs re-checks the references of hs (the locked batch's hashes)
// and returns, for each hash still referenced, the levels it is referenced
// at: the current level of each path whose path_versions rows or live
// drafts' blob columns hold it (reclaimRefPathsSQL). A hash absent from the
// map has no reference left.
//
// The levels come from the policy read in the job transaction, after the
// blobs rows are locked, with policy_head held FOR SHARE until commit. A
// policy change bumps policy_head, so it waits for this job: otherwise it
// could commit while the job runs and move a referencing path to a level L'
// with no (h, L') copy yet, after this job deleted copies by the levels it
// read, and the regrade job, which writes (h, L') from the copy at the old
// level, would find no source.
func (s *Service) reclaimRefs(ctx context.Context, tx q, hs [][]byte, run core.RetentionRun) (map[string]*blobRefs, error) {
	//
	// The merge that changes a policy and bumps policy_head (13.3) is not
	// written yet; until it is, nothing takes the other side of this lock.
	// That merge must not take blobs row locks after its UPDATE of
	// policy_head, or it and this job wait on each other (PostgreSQL then
	// aborts one). The lock is held for the whole batch, object deletes
	// included, so such a merge waits that long.
	if _, err := tx.Exec(ctx, `SELECT 1 FROM policy_head WHERE one FOR SHARE`); err != nil {
		return nil, internal(err, "pin policy head")
	}
	snap, err := s.policyOn(ctx, tx)
	if err != nil {
		return nil, err
	}
	out := map[string]*blobRefs{}
	at := func(sha []byte) *blobRefs {
		r := out[string(sha)]
		if r == nil {
			r = &blobRefs{levels: map[int16]bool{}}
			out[string(sha)] = r
		}
		return r
	}
	// No policy merged yet (policy_head.version 0, 0004_levels.sql): every
	// path is at the one default level, so the paths are not needed and
	// reclaimRefCheckSQL (one index probe per hash) answers.
	if snap.Version() == 0 {
		lv := int16(snap.LevelOf("/"))
		rows, err := tx.Query(ctx, reclaimRefCheckSQL, hs, run.Now.Add(-draftRefWindow), run.Now)
		if err != nil {
			return nil, internal(err, "check blob references")
		}
		used, err := pgx.CollectRows(rows, pgx.RowTo[[]byte])
		if err != nil {
			return nil, internal(err, "check blob references")
		}
		for _, sha := range used {
			if sha != nil {
				at(sha).levels[lv] = true
			}
		}
		return out, nil
	}
	rows, err := tx.Query(ctx, reclaimRefPathsSQL, hs, run.Now.Add(-draftRefWindow), run.Now)
	if err != nil {
		return nil, internal(err, "check blob references")
	}
	defer rows.Close()
	for rows.Next() {
		var sha []byte
		var path *string
		if err := rows.Scan(&sha, &path); err != nil {
			return nil, internal(err, "scan blob reference")
		}
		if sha == nil {
			continue
		}
		r := at(sha)
		if path == nil {
			r.every = true
			continue
		}
		r.levels[int16(snap.LevelOf(*path))] = true
	}
	return out, internal(rows.Err(), "check blob references")
}

// aliveLevels reads the levels at which each hash of hs still has a copy
// (a blobs row not reclaimed and not purged), the batch's own rows included.
//
// The rows are read FOR SHARE SKIP LOCKED. FOR SHARE: keepCopy deletes a
// copy on the strength of another level's copy being alive, so that copy
// must stay alive until this transaction commits. Nothing excludes purge
// (13.9) from this job otherwise: purge is not written yet (purged_at is
// always NULL in v0.1, 0001_init.sql) and its design (13.9) shares no lock
// with this job: not the retention lease, not the repos rows. Whatever else
// it takes, it marks a copy purged with an UPDATE of the blobs row, which
// waits for this lock, so it cannot take away the copy the decision relied
// on before the deletes are committed. SKIP LOCKED: the job never
// waits for a blobs row (PruneBatch and R4's writers lock every level of a
// hash in (sha256, level) order and may hold (h, L') while waiting for a
// row of the batch). A skipped row is left out of the result, which only
// keeps more copies: a level with no copy read here makes keepCopy keep.
// The batch's own rows are locked by this transaction and never skipped.
func aliveLevels(ctx context.Context, tx q, hs [][]byte) (map[string]map[int16]bool, error) {
	out := map[string]map[int16]bool{}
	if len(hs) == 0 {
		return out, nil
	}
	rows, err := tx.Query(ctx, `SELECT sha256, level FROM blobs WHERE sha256 = ANY($1) AND reclaimed_at IS NULL AND purged_at IS NULL
	  FOR SHARE SKIP LOCKED`, hs)
	if err != nil {
		return nil, internal(err, "read blob copies")
	}
	defer rows.Close()
	for rows.Next() {
		var sha []byte
		var level int16
		if err := rows.Scan(&sha, &level); err != nil {
			return nil, internal(err, "scan blob copy")
		}
		if out[string(sha)] == nil {
			out[string(sha)] = map[int16]bool{}
		}
		out[string(sha)][level] = true
	}
	return out, internal(rows.Err(), "read blob copies")
}

// keepCopy decides whether the copy (sha, level) must stay (R5, K-5 #177).
// It stays when it is referenced at its level: some referencing path is
// currently at level, or a live upload references the hash (level unknown,
// so every level counts). A copy not referenced at its level still stays
// while it may be the last copy of the content: some referencing path's
// current level L' has no live (sha, L') row yet, and the regrade job that
// writes that row copies it from a copy at another level, this one among
// them. Content with no reference at all is deleted at every level.
func keepCopy(refs *blobRefs, alive map[int16]bool, level int16) bool {
	if refs == nil {
		return false
	}
	if refs.every || refs.levels[level] {
		return true
	}
	for l := range refs.levels {
		if !alive[l] {
			return true
		}
	}
	return false
}

// reclaimDueSQL takes ReclaimBlobs' batch: $2 rows due at $1 (now). The
// batch is the rows due longest (due, read without a lock); they are then
// locked in (sha256, level) order, the order R4's writers use (ORDER BY is
// applied before FOR UPDATE: LockRows over a Sort). The due test is repeated
// on b: under READ COMMITTED FOR UPDATE re-checks it against the latest
// version of a row changed since the statement began, so a row a writer
// revived and committed meanwhile is left out; one a writer still holds is
// skipped (SKIP LOCKED), never waited for.
const reclaimDueSQL = `WITH due AS (SELECT sha256, level FROM blobs
   WHERE reclaim_after <= $1 AND reclaimed_at IS NULL AND purged_at IS NULL
   ORDER BY reclaim_after, sha256, level LIMIT $2)
 SELECT b.sha256, b.level, b.compression, b.size FROM blobs b JOIN due ON b.sha256 = due.sha256 AND b.level = due.level
 WHERE b.reclaim_after <= $1 AND b.reclaimed_at IS NULL AND b.purged_at IS NULL
 ORDER BY b.sha256, b.level FOR UPDATE OF b SKIP LOCKED`

// ReclaimBlobs implements core.RetentionJobs. One READ COMMITTED
// transaction (inRetentionTx, #162); locks: leases row; every repos row FOR
// SHARE in repo_id order (HoldRetention waits for the step; any hold skips
// it, Q15); up to limit due blobs rows FOR UPDATE SKIP LOCKED, taken in
// (sha256, level) order like R4's writers (reviveBlobs). References are
// re-checked inside the transaction, after the row locks (proposal 4.4 step
// 3, D42 Q1), and the objects are deleted while the locks are held, before
// the commit (Q11); a failed delete leaves the row as it was (no
// reclaimed_at). It writes no audit entry (D42: only PruneBatch does); if
// it ever does, the entry goes after every blobs row lock, as in PruneBatch.
//
// Lock order against R4: the job never waits for a blobs row (SKIP LOCKED
// skips a row a writer holds, and the writer clears its reclaim_after), and
// a writer waiting for a row the job holds waits only for the commit: the
// job holds nothing else a writer takes after its blobs rows.
func (s *Service) ReclaimBlobs(ctx context.Context, run core.RetentionRun, limit int) (core.ReclaimReport, error) {
	run = normRun(run)
	if limit <= 0 {
		limit = core.RetentionReclaimBatch
	}
	if s.objects == nil {
		return core.ReclaimReport{}, internal(errors.New("no object store"), "reclaim blobs")
	}
	var rep core.ReclaimReport
	err := s.inRetentionTx(ctx, func(tx pgx.Tx, _ *txState) error {
		rep = core.ReclaimReport{}
		if err := renewRetentionLease(ctx, tx, run); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT retention_hold_until FROM repos ORDER BY repo_id FOR SHARE`)
		if err != nil {
			return internal(err, "check retention holds")
		}
		holds, err := pgx.CollectRows(rows, pgx.RowTo[*time.Time])
		if err != nil {
			return internal(err, "check retention holds")
		}
		for _, h := range holds {
			if h != nil && h.After(run.Now) {
				return errRetentionHeld
			}
		}
		type cand struct {
			sha         []byte
			level, comp int16
			size        int64
		}
		rows, err = tx.Query(ctx, reclaimDueSQL, run.Now, limit)
		if err != nil {
			return internal(err, "read due blobs")
		}
		cands, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (cand, error) {
			var c cand
			return c, row.Scan(&c.sha, &c.level, &c.comp, &c.size)
		})
		if err != nil {
			return internal(err, "read due blobs")
		}
		if len(cands) == 0 {
			return nil
		}
		if s.retentionHook != nil {
			s.retentionHook("reclaim:locked")
		}
		hs := make([][]byte, 0, len(cands))
		seen := make(map[string]bool, len(cands))
		for _, c := range cands {
			if !seen[string(c.sha)] {
				seen[string(c.sha)] = true
				hs = append(hs, c.sha)
			}
		}
		// Reference re-check, after the blobs rows are locked, by (sha256,
		// level) (R5, K-5 #177): a copy is kept when the content is still
		// referenced at that level, or while it may be the content's last
		// copy for a level some reference needs (keepCopy). One statement
		// for the references (reclaimRefs), one for the live copies of the
		// referenced hashes.
		refs, err := s.reclaimRefs(ctx, tx, hs, run)
		if err != nil {
			return err
		}
		var refd [][]byte
		for _, sha := range hs {
			if refs[string(sha)] != nil {
				refd = append(refd, sha)
			}
		}
		alive, err := aliveLevels(ctx, tx, refd)
		if err != nil {
			return err
		}
		for _, c := range cands {
			// A copy kept because it is the last one has reclaim_after
			// cleared like a referenced one: it is out of the job's way
			// until a prune marks it again; the regrade job, once it has
			// written the copy at the new level, marks the old one.
			if keepCopy(refs[string(c.sha)], alive[string(c.sha)], c.level) {
				if _, err := tx.Exec(ctx, `UPDATE blobs SET reclaim_after = NULL WHERE sha256 = $1 AND level = $2`, c.sha, c.level); err != nil {
					return internal(err, "keep blob")
				}
				rep.Kept++
				continue
			}
			if err := s.objects.Delete(ctx, blobKey(mustHash(c.sha), c.level, c.comp)); err != nil {
				// Left as is: the next round checks and deletes it again.
				rep.Failed++
				continue
			}
			if _, err := tx.Exec(ctx, `UPDATE blobs SET reclaimed_at = $3, reclaim_after = NULL WHERE sha256 = $1 AND level = $2`,
				c.sha, c.level, run.Now); err != nil {
				return internal(err, "mark blob reclaimed")
			}
			rep.Deleted++
			rep.Bytes += c.size
		}
		if s.retentionHook != nil {
			s.retentionHook("reclaim:deleted")
		}
		return nil
	})
	if errors.Is(err, errRetentionHeld) {
		return core.ReclaimReport{SkippedHeld: true}, nil
	}
	if err != nil {
		return core.ReclaimReport{}, err
	}
	return rep, nil
}
