package main

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"
)

// pgChecks read humd's PostgreSQL directly (schema in migrations/). They
// only read. Without a pool every check is SKIPPED with why.
type pgChecks struct {
	pool         *pgxpool.Pool
	why          string
	repo, dir    string
	keepVersions int
}

// Draft states and audit results as stored (migrations/0001_init.sql).
const (
	draftConflicted = 4
	draftMerged     = 5
	auditOK         = 1
	auditDenied     = 2
	auditUnchanged  = 3
	idemDone        = 2
)

func (p *pgChecks) skipped(c Check) Check {
	c.Status, c.Via, c.Detail = Skipped, "pg", p.why
	return c
}

// keys: each merge key that got an answer has exactly one finished
// idempotency record on the merge route with the matching status, and
// exactly one draft.merge audit entry with the matching result.
func (p *pgChecks) keys(ctx context.Context, outs []Outcome) Check {
	c := Check{ID: "20.a.server", Name: "server records one idempotency record and one audit entry per merge key", Via: "pg", Status: Pass}
	if p.pool == nil {
		return p.skipped(c)
	}
	want := map[string]Outcome{}
	var keys []string
	for _, o := range outs {
		if o.Result != resError && o.Key != "" {
			want[o.Key] = o
			keys = append(keys, o.Key)
		}
	}
	type idemRow struct{ state, status int }
	idem := map[string][]idemRow{}
	rows, err := p.pool.Query(ctx, `SELECT idem_key, state, coalesce(status_code, 0) FROM idempotency_keys
		WHERE idem_key = ANY($1) AND route LIKE '%/merge'`, keys)
	if err != nil {
		c.Status, c.Detail = Fail, err.Error()
		return c
	}
	for rows.Next() {
		var k string
		var r idemRow
		if err := rows.Scan(&k, &r.state, &r.status); err != nil {
			rows.Close()
			c.Status, c.Detail = Fail, err.Error()
			return c
		}
		idem[k] = append(idem[k], r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		c.Status, c.Detail = Fail, err.Error()
		return c
	}
	audit := map[string][]int{}
	rows, err = p.pool.Query(ctx, `SELECT idem_key, result FROM audit_log WHERE action = 'draft.merge' AND idem_key = ANY($1)`, keys)
	if err != nil {
		c.Status, c.Detail = Fail, err.Error()
		return c
	}
	for rows.Next() {
		var k string
		var r int
		if err := rows.Scan(&k, &r); err != nil {
			rows.Close()
			c.Status, c.Detail = Fail, err.Error()
			return c
		}
		audit[k] = append(audit[k], r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		c.Status, c.Detail = Fail, err.Error()
		return c
	}
	var bad []string
	for k, o := range want {
		wantStatus, wantAudit := 200, auditOK
		switch o.Result {
		case resUnchanged:
			wantAudit = auditUnchanged
		case resConflict:
			wantStatus, wantAudit = 409, auditDenied
		}
		if rs := idem[k]; len(rs) != 1 || rs[0].state != idemDone || rs[0].status != wantStatus {
			bad = append(bad, fmt.Sprintf("%s (%s): idempotency records %v, want one done with HTTP %d", k, o.Result, rs, wantStatus))
		}
		if as := audit[k]; len(as) != 1 || as[0] != wantAudit {
			bad = append(bad, fmt.Sprintf("%s (%s): draft.merge audit results %v, want [%d]", k, o.Result, as, wantAudit))
		}
	}
	sort.Strings(bad)
	c.Detail = fmt.Sprintf("%d merge keys looked up in idempotency_keys and audit_log", len(want))
	if len(bad) > 0 {
		c.Status, c.Evidence = Fail, evidence(bad, 20)
	}
	return c
}

// changesets: main's changesets are contiguous 1..head_seq, and seqs in
// (start, end] belong to exactly this run's merged drafts.
func (p *pgChecks) changesets(ctx context.Context, c Check, outs []Outcome, start, end int64, why string) Check {
	if p.pool == nil {
		c = p.skipped(c)
		c.Detail = why + " and " + p.why
		return c
	}
	c.Via = "pg"
	var n, lo, hi, head int64
	err := p.pool.QueryRow(ctx, `SELECT count(*), coalesce(min(c.seq), 0), coalesce(max(c.seq), 0), r.head_seq
		FROM refs r LEFT JOIN changesets c ON c.ref_id = r.ref_id WHERE r.name = 'main' GROUP BY r.head_seq`).Scan(&n, &lo, &hi, &head)
	if err != nil {
		c.Status, c.Detail = Fail, err.Error()
		return c
	}
	var bad []string
	if n != hi || (n > 0 && lo != 1) || head != hi {
		bad = append(bad, fmt.Sprintf("main: %d changesets, seq %d..%d, refs.head_seq %d", n, lo, hi, head))
	}
	want := mergedDrafts(outs)
	got := map[string][]int64{}
	rows, err := p.pool.Query(ctx, `SELECT c.seq, coalesce(c.draft_id, '') FROM changesets c JOIN refs r ON r.ref_id = c.ref_id
		WHERE r.name = 'main' AND c.seq > $1 AND c.seq <= $2 ORDER BY c.seq`, start, end)
	if err != nil {
		c.Status, c.Detail = Fail, err.Error()
		return c
	}
	inWindow := 0
	for rows.Next() {
		var seq int64
		var draft string
		if err := rows.Scan(&seq, &draft); err != nil {
			rows.Close()
			c.Status, c.Detail = Fail, err.Error()
			return c
		}
		inWindow++
		got[draft] = append(got[draft], seq)
		if want[draft] != seq {
			bad = append(bad, fmt.Sprintf("seq %d: draft %q, which this run saw merge at %d", seq, draft, want[draft]))
		}
	}
	rows.Close()
	for draft, seq := range want {
		if gs := got[draft]; len(gs) != 1 || gs[0] != seq {
			bad = append(bad, fmt.Sprintf("draft %s: merged at %d per the client, changesets in window %v", draft, seq, gs))
		}
	}
	sort.Strings(bad)
	c.Detail = fmt.Sprintf("%s; PG: main has %d changesets 1..%d (head_seq %d), %d in this run's window %d..%d",
		why, n, hi, head, inWindow, start+1, end)
	if len(bad) > 0 {
		c.Status, c.Evidence = Fail, evidence(bad, 20)
	}
	return c
}

func (p *pgChecks) conflictedDrafts(ctx context.Context) ([]string, error) {
	rows, err := p.pool.Query(ctx, `SELECT draft_id FROM drafts WHERE state = $1`, draftConflicted)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// unchanged: drafts whose merge came back unchanged are closed as merged
// with merged_unchanged and the version they matched, and no changeset
// carries their id.
func (p *pgChecks) unchanged(ctx context.Context, outs []Outcome) Check {
	c := Check{ID: "20.f.server", Name: "unchanged drafts closed with merged_unchanged and no changeset", Via: "pg", Status: Pass}
	if p.pool == nil {
		return p.skipped(c)
	}
	want := map[string]int64{}
	var ids []string
	for _, o := range outs {
		if o.Result == resUnchanged {
			want[o.Draft] = o.Seq
			ids = append(ids, o.Draft)
		}
	}
	if len(ids) == 0 {
		c.Status, c.Detail = Skipped, "no unchanged merges"
		return c
	}
	var bad []string
	rows, err := p.pool.Query(ctx, `SELECT draft_id, state, coalesce(merged_seq, -1), merged_unchanged FROM drafts WHERE draft_id = ANY($1)`, ids)
	if err != nil {
		c.Status, c.Detail = Fail, err.Error()
		return c
	}
	seen := map[string]bool{}
	for rows.Next() {
		var id string
		var state int
		var seq int64
		var unch bool
		if err := rows.Scan(&id, &state, &seq, &unch); err != nil {
			rows.Close()
			c.Status, c.Detail = Fail, err.Error()
			return c
		}
		seen[id] = true
		if state != draftMerged || !unch || seq != want[id] {
			bad = append(bad, fmt.Sprintf("%s: state %d, merged_seq %d, merged_unchanged %v; want state %d, %d, true", id, state, seq, unch, draftMerged, want[id]))
		}
	}
	rows.Close()
	for _, id := range ids {
		if !seen[id] {
			bad = append(bad, id+": no drafts row")
		}
	}
	var withCS int
	if err := p.pool.QueryRow(ctx, `SELECT count(*) FROM changesets WHERE draft_id = ANY($1)`, ids).Scan(&withCS); err != nil {
		c.Status, c.Detail = Fail, err.Error()
		return c
	}
	if withCS > 0 {
		bad = append(bad, fmt.Sprintf("%d changesets carry the id of an unchanged draft", withCS))
	}
	sort.Strings(bad)
	c.Detail = fmt.Sprintf("%d unchanged drafts", len(ids))
	if len(bad) > 0 {
		c.Status, c.Evidence = Fail, evidence(bad, 20)
	}
	return c
}

// rules: .hum/merge.yaml compiled into merge_rules (append) and
// retention_rules (keep_versions) for this run's directory.
func (p *pgChecks) rules(ctx context.Context) Check {
	c := Check{ID: "20.setup", Name: "merge.yaml compiled: append rule and retention rule in force", Via: "pg", Status: Pass}
	if p.pool == nil {
		return p.skipped(c)
	}
	appendPat, keepPat := p.dir+"/log/**", p.dir+"/state/**"
	var strategy int
	err := p.pool.QueryRow(ctx, `SELECT m.strategy FROM merge_rules m JOIN repos r ON r.repo_id = m.repo_id
		WHERE r.name = $1 AND m.pattern = $2`, p.repo, appendPat).Scan(&strategy)
	var bad []string
	if err != nil {
		bad = append(bad, fmt.Sprintf("merge_rules %q: %v", appendPat, err))
	} else if strategy != 2 {
		bad = append(bad, fmt.Sprintf("merge_rules %q: strategy %d, want 2 (append)", appendPat, strategy))
	}
	var keep *int
	err = p.pool.QueryRow(ctx, `SELECT t.keep_versions FROM retention_rules t JOIN repos r ON r.repo_id = t.repo_id
		WHERE r.name = $1 AND t.pattern = $2
		  AND t.source_seq = (SELECT max(source_seq) FROM retention_rule_sets s WHERE s.repo_id = r.repo_id)`, p.repo, keepPat).Scan(&keep)
	if err != nil {
		bad = append(bad, fmt.Sprintf("retention_rules %q in the newest rule set: %v", keepPat, err))
	} else if keep == nil || *keep != p.keepVersions {
		bad = append(bad, fmt.Sprintf("retention_rules %q: keep_versions %v, want %d", keepPat, keep, p.keepVersions))
	}
	c.Detail = fmt.Sprintf("%s -> append; %s -> keep last %d", appendPat, keepPat, p.keepVersions)
	if len(bad) > 0 {
		c.Status, c.Evidence = Fail, bad
		c.Detail += "; " + strings.Join(bad, "; ")
	}
	return c
}
