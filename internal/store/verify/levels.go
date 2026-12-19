package verify

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/airingursb/hum/internal/core"
	"github.com/airingursb/hum/internal/core/policy"
)

// draftOpen are the drafts.state values of a draft that can still be merged
// (1 open, 2 in_review, 3 mergeable, 4 conflicted); 5..8 are terminal.
const draftOpen = `(1, 2, 3, 4)`

// reclassifyOpen are the reclassify_jobs.state values of a job that has not
// finished (1 pending, 2 running).
const reclassifyOpen = `(1, 2)`

// sampleSpace is the range of the per-reference sample key: the first 32 bits
// of a seeded md5, so a reference is picked when its key < Ratio*sampleSpace.
const sampleSpace = 1 << 32

// levelRefs streams the population of the level_coverage check: every
// distinct (file, content) pair referenced by a path_versions row of any line
// or by a draft_files row of a draft that is still open, with
//
//   - draft_only: no line references the pair, only open drafts;
//   - k: the seeded sample key in [0, sampleSpace);
//   - levels: the levels of the blobs rows that hold the content and were
//     neither purged nor reclaimed, ascending; NULL when there is none (those
//     references are the tree check's blob_not_registered / blob_reclaimed,
//     or a purge, and not a level question) and for references not picked
//     ($2), so the sample does not pay the blobs lookup for every reference.
//
// One statement, read as a stream: memory does not grow with the table.
// Ordered by path so the listed problems are stable.
const levelRefs = `
SELECT r.path_id, p.path, r.blob, r.draft_only, r.k,
       CASE WHEN r.k < $2::bigint THEN
         (SELECT array_agg(b.level ORDER BY b.level) FROM blobs b
           WHERE b.sha256 = r.blob AND ` + liveBlobs + `)
       END
  FROM (SELECT u.path_id, u.blob, bool_and(u.draft) AS draft_only,
               ('x' || substr(md5($1::text || ':' || u.path_id || ':' || encode(u.blob, 'hex')), 1, 8))::bit(32)::bigint AS k
          FROM (SELECT path_id, blob, false AS draft FROM path_versions
                UNION ALL
                SELECT df.path_id, df.new_blob, true FROM draft_files df
                  JOIN drafts d ON d.draft_id = df.draft_id
                 WHERE d.state IN ` + draftOpen + ` AND df.new_blob IS NOT NULL) u
         GROUP BY u.path_id, u.blob) r
  JOIN paths p ON p.path_id = r.path_id
 ORDER BY p.path, r.blob`

// openJob is an unfinished reclassify_jobs row.
type openJob struct {
	id, prefix string
	to         core.Level
	state      int16
}

// levelCheck is one run of the level_coverage check.
type levelCheck struct {
	c       *checker
	lc      core.LevelConfig
	snap    core.PolicySnapshot
	jobs    []openJob
	pending int // problems turned into pending entries, beyond the listed ones too
}

// checkLevels is the level_coverage check (13.4, #148): the content a path
// references must be stored at a level no lower than the level the path has
// under the current policy. For every picked reference it compares
// LevelOf(path) (the policy as compiled now, from policy_sets/policy_rules,
// with internal/core/policy, the same code humd decides with) with the
// highest live blobs row of the content.
//
// A reference under the prefix of an unfinished reclassify job (state
// pending or running) is not a failure: after a level change the job copies
// history and drafts to the new level (13.4 "补存"), and until it has, reads
// fall back to another row of the content and are still decided at the new
// level. Such references are listed in Check.Pending and noted, so a
// backfill that never finishes still shows; a failed job (state 5) does not
// excuse them.
//
// Everything is read in one repeatable-read read-only transaction, so the
// policy, the jobs it created and the references are one state: a merge that
// raises a level and creates its jobs in the same transaction is seen whole
// or not at all.
func checkLevels(ctx context.Context, pool *pgxpool.Pool, opts Options, c *checker) error {
	lc := core.DefaultLevelConfig()
	if opts.Levels != nil {
		lc = *opts.Levels
	}
	tx, err := pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return fmt.Errorf("begin: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // read-only; nothing to keep

	snap, err := loadPolicy(ctx, tx, lc)
	if err != nil {
		return err
	}
	l := &levelCheck{c: c, lc: lc, snap: snap}
	if err := l.loadJobs(ctx, tx); err != nil {
		return err
	}

	threshold := int64(sampleSpace)
	if !opts.Full && opts.Ratio < 1 {
		threshold = int64(math.Floor(opts.Ratio * sampleSpace))
	}
	seed := strconv.FormatInt(opts.Seed, 10)
	rows, err := tx.Query(ctx, levelRefs, seed, threshold)
	if err != nil {
		return fmt.Errorf("read references: %w", err)
	}
	// The reference with the smallest key, checked when the sample picked
	// nothing, so a non-empty population always has one reference checked.
	var first struct {
		ok    bool
		path  string
		blob  []byte
		draft bool
		k     int64
	}
	for rows.Next() {
		var (
			id     int64
			path   string
			blob   []byte
			draft  bool
			k      int64
			levels []int16
		)
		if err := rows.Scan(&id, &path, &blob, &draft, &k, &levels); err != nil {
			rows.Close()
			return fmt.Errorf("scan reference: %w", err)
		}
		c.res.Total++
		if !first.ok || k < first.k {
			first.ok, first.path, first.blob, first.draft, first.k = true, path, blob, draft, k
		}
		if k >= threshold {
			continue
		}
		c.res.Checked++
		l.judge(path, blob, draft, levels)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return fmt.Errorf("read references: %w", err)
	}
	if c.res.Checked == 0 && first.ok {
		var levels []int16
		if err := tx.QueryRow(ctx, `SELECT array_agg(level ORDER BY level) FROM blobs
		  WHERE sha256 = $1 AND `+liveBlobs, first.blob).Scan(&levels); err != nil {
			return fmt.Errorf("read blob levels: %w", err)
		}
		c.res.Checked++
		l.judge(first.path, first.blob, first.draft, levels)
	}
	if l.pending > 0 {
		c.res.Note = fmt.Sprintf("%d reference(s) below their path's level lie under a prefix with an unfinished reclassify job; "+
			"they are listed in pending and do not fail the check, since the backfill to the new level has not finished", l.pending)
	}
	return nil
}

// judge checks one reference. levels are the live blobs rows of the content,
// ascending; none means the content is not stored live at any level, which
// other checks report.
func (l *levelCheck) judge(path string, blob []byte, draft bool, levels []int16) {
	if len(levels) == 0 {
		return
	}
	need := l.snap.LevelOf(path)
	if core.Level(levels[len(levels)-1]) >= need {
		return
	}
	stored := make([]string, len(levels))
	for i, v := range levels {
		stored[i] = l.name(core.Level(v))
	}
	detail := fmt.Sprintf("needs level %s by the current policy, stored at %s", l.name(need), strings.Join(stored, ", "))
	if draft {
		detail += " (referenced by open drafts only)"
	}
	p := Problem{Kind: ProblemLevelNotCovered, Path: path, Blob: hashText(blob), Detail: detail}
	if j, ok := l.jobFor(path); ok {
		state := "pending"
		if j.state == 2 {
			state = "running"
		}
		p.Detail += fmt.Sprintf("; reclassify job %s on %s to level %s is %s", j.id, j.prefix, l.name(j.to), state)
		l.pending++
		if len(l.c.res.Pending) < l.c.max {
			l.c.res.Pending = append(l.c.res.Pending, p)
		}
		return
	}
	l.c.add(p)
}

// name renders a level as "2 (restricted)", or just the id when the level
// config does not know it.
func (l *levelCheck) name(v core.Level) string {
	for _, d := range l.lc.Levels {
		if d.ID == v && d.Name != "" {
			return fmt.Sprintf("%d (%s)", v, d.Name)
		}
	}
	return strconv.Itoa(int(v))
}

// jobFor returns the unfinished reclassify job with the longest prefix that
// covers path.
func (l *levelCheck) jobFor(path string) (openJob, bool) {
	var best openJob
	found := false
	for _, j := range l.jobs {
		if strings.HasPrefix(path, j.prefix) && (!found || len(j.prefix) > len(best.prefix)) {
			best, found = j, true
		}
	}
	return best, found
}

func (l *levelCheck) loadJobs(ctx context.Context, tx pgx.Tx) error {
	rows, err := tx.Query(ctx, `SELECT job_id, prefix, to_level, state FROM reclassify_jobs
	  WHERE state IN `+reclassifyOpen+` ORDER BY prefix, job_id`)
	if err != nil {
		return fmt.Errorf("read reclassify jobs: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var j openJob
		var to int16
		if err := rows.Scan(&j.id, &j.prefix, &to, &j.state); err != nil {
			return fmt.Errorf("scan reclassify job: %w", err)
		}
		j.to = core.Level(to)
		l.jobs = append(l.jobs, j)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("read reclassify jobs: %w", err)
	}
	return nil
}

// loadPolicy compiles the current policy of every repo from the tables of
// migration 0004: for each repo its newest policy_sets row and that set's
// policy_rules, compiled with policy.Compile at policy_head.version.
//
// It is private to verify because the core has no public loader yet: once
// K-1 lands the pgcore reload of policy_rules (core.PolicyReader), replace
// this with its exported loading function so the two cannot drift.
//
// Only levels matter here, so the rules are built without agent conditions
// (AgentRead 0, "not given"): the agent_read column defaults to 1 and cannot
// tell "allow" from "not given", and agent conditions never change a level.
// A set with no rules and no default level is a removed policy file and is
// left out (the repo then has the deployment default everywhere).
func loadPolicy(ctx context.Context, tx pgx.Tx, lc core.LevelConfig) (core.PolicySnapshot, error) {
	var version int64
	err := tx.QueryRow(ctx, `SELECT version FROM policy_head`).Scan(&version)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("read policy_head: %w", err)
	}

	const latest = `SELECT DISTINCT ON (repo_id) repo_id, source_seq, default_level, rule_count
	  FROM policy_sets ORDER BY repo_id, source_seq DESC`
	rows, err := tx.Query(ctx, `SELECT s.repo_id, r.name, s.default_level, s.rule_count
	  FROM (`+latest+`) s LEFT JOIN repos r ON r.repo_id = s.repo_id ORDER BY s.repo_id`)
	if err != nil {
		return nil, fmt.Errorf("read policy_sets: %w", err)
	}
	sets := map[int16]*core.HumPolicy{}
	var order []int16
	for rows.Next() {
		var (
			id    int16
			name  *string
			deflt *int16
			count int32
		)
		if err := rows.Scan(&id, &name, &deflt, &count); err != nil {
			rows.Close()
			return nil, fmt.Errorf("scan policy_sets: %w", err)
		}
		if name == nil {
			rows.Close()
			return nil, fmt.Errorf("policy_sets: repo_id %d has no repos row", id)
		}
		if count == 0 && deflt == nil {
			continue // policy file removed
		}
		hp := &core.HumPolicy{Repo: *name}
		if deflt != nil {
			v := core.Level(*deflt)
			hp.Default = &v
		}
		sets[id] = hp
		order = append(order, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read policy_sets: %w", err)
	}

	rows, err = tx.Query(ctx, `SELECT ru.repo_id, ru.prefix, ru.level
	  FROM policy_rules ru JOIN (`+latest+`) s ON s.repo_id = ru.repo_id AND s.source_seq = ru.source_seq
	 ORDER BY ru.repo_id, ru.ord`)
	if err != nil {
		return nil, fmt.Errorf("read policy_rules: %w", err)
	}
	for rows.Next() {
		var (
			id     int16
			prefix string
			level  *int16
		)
		if err := rows.Scan(&id, &prefix, &level); err != nil {
			rows.Close()
			return nil, fmt.Errorf("scan policy_rules: %w", err)
		}
		s := sets[id]
		if s == nil {
			continue // set left out above
		}
		r := core.PolicyRule{Prefix: prefix}
		if level != nil {
			v := core.Level(*level)
			r.Level = &v
		}
		s.Rules = append(s.Rules, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read policy_rules: %w", err)
	}

	ps := make([]core.HumPolicy, 0, len(order))
	for _, id := range order {
		ps = append(ps, *sets[id])
	}
	snap, err := policy.Compile(lc, version, ps)
	if err != nil {
		return nil, fmt.Errorf("compile policy: %w", err)
	}
	return snap, nil
}
