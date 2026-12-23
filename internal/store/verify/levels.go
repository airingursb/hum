package verify

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/airingursb/hum/internal/core"
	"github.com/airingursb/hum/internal/core/policy"
)

// draftOpen are the drafts.state values of a draft that can still be merged
// (1 open, 2 in_review, 3 mergeable, 4 conflicted); 5..8 are terminal.
const draftOpen = `(1, 2, 3, 4)`

// reclassify_jobs.state values (core.ReclassifyState).
const (
	jobPending    = 1
	jobRunning    = 2
	jobSuperseded = 4
)

// pgQueryCanceled is the SQLSTATE of a statement cancelled by
// statement_timeout (query_canceled).
const pgQueryCanceled = "57014"

// sampleSpace is the range of the per-reference sample key: the first 32 bits
// of a seeded md5, so a reference is picked when its key < Ratio*sampleSpace.
const sampleSpace = 1 << 32

// DefaultLevelsStatementTimeout is the statement_timeout the level_coverage
// transaction sets when Options.LevelsStatementTimeout is 0.
const DefaultLevelsStatementTimeout = 10 * time.Minute

// levelRefs streams the population of the level_coverage check: every
// distinct (file, content) pair that something still readable references:
//
//   - a path_versions row of any line;
//   - for a draft that can still be merged (draftOpen): its draft_files rows,
//     both new_blob (the draft now) and base_blob (the common ancestor of the
//     three-way merge, 7.4 step 4), and its draft_file_revs rows' new_blob
//     (the draft at every earlier revision, as draft/<id>@rN reads it).
//
// Uploads are not references: an upload is not in blobs until a write uses
// it, and then the draft's rows above name it.
//
// Per pair:
//
//   - draft_only: no line references the pair, only open drafts;
//   - k: the seeded sample key in [0, sampleSpace);
//   - levels: the levels of the blobs rows that hold the content and were
//     neither purged nor reclaimed, ascending; NULL when there is none (those
//     references are the tree check's blob_not_registered / blob_reclaimed,
//     or a purge, and not a level question) and for references not picked
//     ($2), so the sample does not pay the blobs lookup for every reference.
//
// One statement, read as a stream and not ordered: the server still groups
// the whole population (in memory or spilled to disk, per work_mem), but the
// client keeps only the capped problem lists (problemList) and sorts them.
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
                SELECT df.path_id, v.blob, true FROM draft_files df
                  JOIN drafts d ON d.draft_id = df.draft_id
                 CROSS JOIN LATERAL (VALUES (df.new_blob), (df.base_blob)) v(blob)
                 WHERE d.state IN ` + draftOpen + ` AND v.blob IS NOT NULL
                UNION ALL
                SELECT fr.path_id, fr.new_blob, true FROM draft_file_revs fr
                  JOIN drafts d ON d.draft_id = fr.draft_id
                 WHERE d.state IN ` + draftOpen + ` AND fr.new_blob IS NOT NULL) u
         GROUP BY u.path_id, u.blob) r
  JOIN paths p ON p.path_id = r.path_id`

// reclassifyJob is a reclassify_jobs row that was not superseded.
type reclassifyJob struct {
	id, prefix string
	to         core.Level
	state      int16
}

func (j reclassifyJob) open() bool { return j.state == jobPending || j.state == jobRunning }

// problemList keeps the max smallest problems by (path, blob) of a stream
// that arrives in no particular order, so the listed problems do not depend
// on how the server returned the rows. It holds at most 2*max problems.
type problemList struct {
	max int
	ps  []Problem
	n   int // problems added, kept or not
}

func (l *problemList) add(p Problem) {
	l.n++
	l.ps = append(l.ps, p)
	if len(l.ps) >= 2*l.max {
		l.trim()
	}
}

func (l *problemList) trim() {
	sort.Slice(l.ps, func(i, j int) bool {
		a, b := l.ps[i], l.ps[j]
		if a.Path != b.Path {
			return a.Path < b.Path
		}
		return a.Blob < b.Blob
	})
	if len(l.ps) > l.max {
		l.ps = l.ps[:l.max:l.max]
	}
}

// levelCheck is one run of the level_coverage check.
type levelCheck struct {
	lc       core.LevelConfig
	snap     core.PolicySnapshot
	jobs     []reclassifyJob
	problems problemList
	pending  problemList
}

// checkLevels is the level_coverage check (13.4, #148): the content a path
// references must be stored at a level no lower than the level the path has
// under the current policy. For every picked reference it compares
// LevelOf(path) (the policy as compiled now, from policy_sets/policy_rules,
// with internal/core/policy, the same code humd decides with) with the
// highest live blobs row of the content.
//
// A reference below its level is not a failure while the backfill that would
// fix it has not finished (13.4 "补存": until it has, reads fall back to
// another row of the content and are still decided at the new level); see
// excuse for which job counts. Such references are listed in Check.Pending
// and noted, so a backfill that never finishes still shows; a done or failed
// job does not excuse them.
//
// Everything is read in one repeatable-read read-only transaction, so the
// policy, the jobs it created and the references are one state: a merge that
// raises a level and creates its jobs in the same transaction is seen whole
// or not at all. The transaction sets its own statement_timeout
// (Options.LevelsStatementTimeout); a statement that runs past it ends the
// check with an error.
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

	timeout := opts.LevelsStatementTimeout
	if timeout == 0 {
		timeout = DefaultLevelsStatementTimeout
	}
	if timeout > 0 {
		ms := max(timeout.Milliseconds(), 1)
		if _, err := tx.Exec(ctx, `SET LOCAL statement_timeout = `+strconv.FormatInt(ms, 10)); err != nil {
			return fmt.Errorf("set statement_timeout: %w", err)
		}
	}
	err = runLevels(ctx, tx, opts, lc, c)
	var pe *pgconn.PgError
	if timeout > 0 && errors.As(err, &pe) && pe.Code == pgQueryCanceled {
		return fmt.Errorf("a statement ran past the check's statement_timeout of %s (Options.LevelsStatementTimeout): %w", timeout, err)
	}
	return err
}

func runLevels(ctx context.Context, tx pgx.Tx, opts Options, lc core.LevelConfig, c *checker) error {
	if opts.Levels == nil {
		if err := checkLevelsUsed(ctx, tx, lc); err != nil {
			return err
		}
	}
	snap, err := loadPolicy(ctx, tx, lc)
	if err != nil {
		return err
	}
	l := &levelCheck{lc: lc, snap: snap, problems: problemList{max: c.max}, pending: problemList{max: c.max}}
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

	l.problems.trim()
	c.res.Problems = append(c.res.Problems, l.problems.ps...)
	c.truncated += l.problems.n - len(l.problems.ps)
	l.pending.trim()
	c.res.Pending = l.pending.ps
	if l.pending.n > 0 {
		c.res.Note = fmt.Sprintf("%d reference(s) below their path's level lie under a prefix with an unfinished reclassify job; "+
			"they are listed in pending and do not fail the check, since the backfill to the new level has not finished", l.pending.n)
	}
	return nil
}

// checkLevelsUsed makes sure the default level config knows every level
// content was ever written at (levels_used, the table humd refuses to start
// against when its config lacks one). A deployment with its own
// HUM_LEVELS_FILE ends the check with an error here instead of being checked
// with levels it does not use.
func checkLevelsUsed(ctx context.Context, tx pgx.Tx, lc core.LevelConfig) error {
	rows, err := tx.Query(ctx, `SELECT level FROM levels_used ORDER BY level`)
	if err != nil {
		return fmt.Errorf("read levels_used: %w", err)
	}
	used, err := pgx.CollectRows(rows, pgx.RowTo[int16])
	if err != nil {
		return fmt.Errorf("read levels_used: %w", err)
	}
	var unknown []string
	for _, u := range used {
		known := false
		for _, d := range lc.Levels {
			if d.ID == core.Level(u) {
				known = true
				break
			}
		}
		if !known {
			unknown = append(unknown, strconv.Itoa(int(u)))
		}
	}
	if len(unknown) > 0 {
		return fmt.Errorf("levels_used has level(s) %s, which the default level config does not know: "+
			"the deployment runs with its own levels file; pass that config in Options.Levels", strings.Join(unknown, ", "))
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
	if j, why, ok := l.excuse(path, need); ok {
		state := "pending"
		if j.state == jobRunning {
			state = "running"
		}
		p.Detail += fmt.Sprintf("; reclassify job %s on %s to level %s is %s%s", j.id, j.prefix, l.name(j.to), state, why)
		l.pending.add(p)
		return
	}
	l.problems.add(p)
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

// excuse returns the unfinished job that excuses a reference of path stored
// below need, and a note when it is not the path's own job.
//
// The path's own job is the one with the longest prefix covering path among
// every job that was not superseded, finished or not: a done or failed job on
// /a/b/ decides /a/b/x even while a job on /a/ runs. It excuses only while it
// is unfinished and its target level reaches need (a job to a lower level
// cannot bring the content up to it). Prefixes end in "/", so a job on /a/
// does not cover /ab/x.
//
// /<repo>/.hum/policy.yaml and merge.yaml are a special case: LevelOf lifts
// them to the highest level the repo's policy names, so raising any prefix of
// the repo raises them too, while jobs are created for the changed prefix
// only. They are also excused by any unfinished job under /<repo>/ whose
// target level reaches need.
func (l *levelCheck) excuse(path string, need core.Level) (reclassifyJob, string, bool) {
	if j, ok := l.jobFor(path); ok && j.open() && j.to >= need {
		return j, "", true
	}
	repo, ok := policyFileRepo(path)
	if !ok {
		return reclassifyJob{}, "", false
	}
	root := "/" + repo + "/"
	for _, j := range l.jobs {
		if j.open() && j.to >= need && strings.HasPrefix(j.prefix, root) {
			return j, " (policy file: excused by any unfinished job of its repo)", true
		}
	}
	return reclassifyJob{}, "", false
}

// jobFor returns the job with the longest prefix that covers path; among
// jobs on the same prefix, the newest (loadJobs order).
func (l *levelCheck) jobFor(path string) (reclassifyJob, bool) {
	var best reclassifyJob
	found := false
	for _, j := range l.jobs {
		if strings.HasPrefix(path, j.prefix) && (!found || len(j.prefix) > len(best.prefix)) {
			best, found = j, true
		}
	}
	return best, found
}

// loadJobs reads every reclassify job that was not superseded, newest first
// per prefix.
func (l *levelCheck) loadJobs(ctx context.Context, tx pgx.Tx) error {
	rows, err := tx.Query(ctx, `SELECT job_id, prefix, to_level, state FROM reclassify_jobs
	  WHERE state <> `+strconv.Itoa(jobSuperseded)+`
	  ORDER BY prefix, source_seq DESC, created_at DESC, job_id DESC`)
	if err != nil {
		return fmt.Errorf("read reclassify jobs: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var j reclassifyJob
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

// policyFileRepo reports whether path is exactly /<repo>/.hum/policy.yaml or
// /<repo>/.hum/merge.yaml, and which repo: the paths LevelOf lifts to the
// repo's highest level (the same test as internal/core/policy, which does not
// export it).
func policyFileRepo(path string) (string, bool) {
	var rest string
	switch {
	case strings.HasSuffix(path, "/"+core.HumPolicyFile):
		rest = strings.TrimSuffix(path, "/"+core.HumPolicyFile)
	case strings.HasSuffix(path, "/.hum/merge.yaml"):
		rest = strings.TrimSuffix(path, "/.hum/merge.yaml")
	default:
		return "", false
	}
	if len(rest) < 2 || rest[0] != '/' || strings.IndexByte(rest[1:], '/') >= 0 {
		return "", false
	}
	return rest[1:], true
}

// loadPolicy compiles the current policy of every repo from the tables of
// migration 0004: for each repo its newest policy_sets row and that set's
// policy_rules, compiled with policy.Compile at policy_head.version.
//
// It is private to verify because the core has no public loader yet.
// TODO(K-1): once the pgcore reload of policy_rules (core.PolicyReader) lands
// with an exported loading function, call that here instead so the two
// cannot drift, and add a test that loading the same table data both ways
// compiles to the same result (same LevelOf for every rule prefix, the policy
// files and a path outside every rule).
//
// Only levels matter here, so the rules are built without agent conditions
// (AgentRead 0, "not given"): the agent_read column defaults to 1 and cannot
// tell "allow" from "not given", and agent conditions never change a level.
// A set with no rules and no default level is a removed policy file and is
// left out (the repo then has the deployment default everywhere).
//
// A policy that does not compile (for example one naming a level the config
// does not know) ends the whole check with an error, not one problem.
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
