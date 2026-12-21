package pgcore

import (
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"
)

// Plan checks for the retention job's statements on a database shaped like a
// year of use: many closed drafts whose rows stay in the draft tables, a
// small live working set, and a queue spread over several repos. Gated by
// HUM_RETENTION_EXPLAIN=1 or "go test -args -retention-explain" (it loads
// several hundred thousand rows);
// HUM_RETENTION_EXPLAIN_DRAFTS sets the number of closed drafts (default
// 30000). Each statement is explained with a custom plan and a generic plan
// (pgx's statement cache gets the generic one from the sixth run on a
// connection), and the plan tree is checked node by node.

var retentionExplain = flag.Bool("retention-explain", false, "run TestRetentionPlanExplain (same as HUM_RETENTION_EXPLAIN=1)")

// reclaimRefCheckSQLBefore is the reference re-check before it read the draft
// tables by draft_id = ANY(live ids). Only explained and timed for contrast.
const reclaimRefCheckSQLBefore = `WITH live AS (SELECT draft_id FROM drafts
    WHERE state IN (1, 2, 3, 4) OR (state IN (6, 7) AND closed_at > $2))
SELECT h.sha FROM unnest($1::bytea[]) AS h(sha)
 WHERE EXISTS (SELECT 1 FROM path_versions pv WHERE pv.blob = h.sha)
UNION
SELECT unnest(ARRAY[f.base_blob, f.new_blob]) FROM draft_files f JOIN live USING (draft_id)
 WHERE f.base_blob = ANY($1) OR f.new_blob = ANY($1)
UNION
SELECT unnest(ARRAY[f.base_blob, f.new_blob]) FROM draft_file_revs f JOIN live USING (draft_id)
 WHERE f.base_blob = ANY($1) OR f.new_blob = ANY($1)
UNION
SELECT unnest(ARRAY[f.base_blob, f.target_blob, f.draft_blob]) FROM draft_conflicts f JOIN live USING (draft_id)
 WHERE f.base_blob = ANY($1) OR f.target_blob = ANY($1) OR f.draft_blob = ANY($1)
UNION
SELECT u.sha256 FROM uploads u JOIN live USING (draft_id)
 WHERE u.sha256 = ANY($1) AND u.state IN (1, 2, 3, 4) AND u.expires_at > $3`

const retentionMoreDueSQLBefore = `SELECT EXISTS (SELECT 1 FROM retention_queue WHERE repo_id = $1 AND due_at <= $2)`

type planNode struct {
	NodeType    string     `json:"Node Type"`
	Relation    string     `json:"Relation Name"`
	Index       string     `json:"Index Name"`
	IndexCond   string     `json:"Index Cond"`
	Filter      string     `json:"Filter"`
	ActualRows  float64    `json:"Actual Rows"`
	ActualLoops float64    `json:"Actual Loops"`
	RowsRemoved float64    `json:"Rows Removed by Filter"`
	Plans       []planNode `json:"Plans"`
}

type explainOut struct {
	Plan          planNode `json:"Plan"`
	ExecutionTime float64  `json:"Execution Time"`
}

func (n planNode) walk(f func(planNode)) {
	f(n)
	for _, c := range n.Plans {
		c.walk(f)
	}
}

// line is one node in the form EXPLAIN's text output uses, for the log.
func (n planNode) line() string {
	var b strings.Builder
	b.WriteString(n.NodeType)
	if n.Index != "" {
		b.WriteString(" using " + n.Index)
	}
	if n.Relation != "" {
		b.WriteString(" on " + n.Relation)
	}
	fmt.Fprintf(&b, " (actual rows=%.0f loops=%.0f)", n.ActualRows, n.ActualLoops)
	// The batch is written out as a 1000-element literal; cut it.
	clip := func(s string) string {
		if len(s) > 120 {
			return s[:120] + "…"
		}
		return s
	}
	if n.IndexCond != "" {
		b.WriteString(" Index Cond: " + clip(n.IndexCond))
	}
	if n.Filter != "" {
		b.WriteString(" Filter: " + clip(n.Filter))
	}
	if n.RowsRemoved > 0 {
		fmt.Fprintf(&b, " Rows Removed by Filter: %.0f", n.RowsRemoved)
	}
	if n.NodeType == "Bitmap Heap Scan" {
		for _, a := range n.access() {
			b.WriteString(" <- " + a.line())
		}
	}
	return b.String()
}

// access lists the index nodes a scan node reads its table through: itself
// for an index scan, its Bitmap Index Scan children for a bitmap scan, none
// for a Seq Scan.
func (n planNode) access() []planNode {
	switch n.NodeType {
	case "Index Scan", "Index Only Scan":
		return []planNode{n}
	case "Bitmap Heap Scan":
		var out []planNode
		n.walk(func(c planNode) {
			if c.NodeType == "Bitmap Index Scan" {
				out = append(out, c)
			}
		})
		return out
	}
	return nil
}

// explainLoad fills the tables the two statements read. Returns the
// candidate batch: half used by live drafts' rows, half only by closed ones.
func explainLoad(t *testing.T, e *env, now time.Time) [][]byte {
	t.Helper()
	closed := 30000
	if v := os.Getenv("HUM_RETENTION_EXPLAIN_DRAFTS"); v != "" {
		n, err := strconv.Atoi(v)
		must(t, err)
		closed = n
	}
	const open, files, revs = 100, 4, 3
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := e.pool.Exec(e.ctx, sql, args...); err != nil {
			t.Fatalf("%v\n%s", err, sql)
		}
	}
	// Drafts: open ones d_o<i>; closed d_c<i> spread over a year, every
	// tenth abandoned (half of those within the window), the rest merged.
	exec(`INSERT INTO drafts (draft_id, ref_id, base_seq, base_from, state, owner, key_id, last_active_at, expires_at, closed_at, created_at, updated_at)
	  SELECT 'd_o' || i, 1, 1, 1, 1, 'user:x', 'k_x', $1::timestamptz, $1::timestamptz + interval '14 days', NULL, $1::timestamptz, $1::timestamptz
	    FROM generate_series(1, $2) i`, now, open)
	exec(`INSERT INTO drafts (draft_id, ref_id, base_seq, base_from, state, owner, key_id, last_active_at, expires_at, closed_at, created_at, updated_at)
	  SELECT 'd_c' || i, 1, 1, 1, CASE WHEN i % 10 = 0 THEN 6 ELSE 5 END, 'user:x', 'k_x', c, c, c, c, c
	    FROM generate_series(1, $2) i,
	         LATERAL (SELECT $1::timestamptz - (i % 365) * interval '1 day' - interval '1 hour' AS c) t`, now, closed)
	// One content hash per (draft, file, rev); draft_files carries rev 0
	// as base and rev "f" as new.
	exec(`INSERT INTO draft_files (draft_id, path_id, base_blob, base_mode, new_blob, new_mode, rev)
	  SELECT draft_id, p, sha256(convert_to(draft_id || '/' || p || '/0', 'UTF8')), 1,
	         sha256(convert_to(draft_id || '/' || p || '/f', 'UTF8')), 1, $2
	    FROM drafts, generate_series(1, $1) p`, files, revs)
	exec(`INSERT INTO draft_file_revs (draft_id, rev, path_id, base_blob, base_mode, new_blob, new_mode)
	  SELECT draft_id, r, p, NULL, 1, sha256(convert_to(draft_id || '/' || p || '/' || r, 'UTF8')), 1
	    FROM drafts, generate_series(1, $1) p, generate_series(1, $2) r`, files, revs)
	exec(`INSERT INTO draft_conflicts (draft_id, path_id, rev, kind, against, base_blob, target_blob, draft_blob, created_at)
	  SELECT draft_id, p, 1, 1, 'main@1', NULL, sha256(convert_to(draft_id || '/c/' || p, 'UTF8')), NULL, created_at
	    FROM drafts, generate_series(1, 3) p WHERE state IN (1, 6)`)
	exec(`INSERT INTO uploads (upload_id, draft_id, key_id, sha256, size, state, staging_key, created_at, expires_at)
	  SELECT 'u_' || draft_id || '_' || p, draft_id, 'k_x', sha256(convert_to(draft_id || '/u/' || p, 'UTF8')), 1,
	         CASE WHEN state = 1 THEN 3 ELSE 5 END, 'staging/x', created_at, created_at + interval '1 day'
	    FROM drafts, generate_series(1, 2) p`)
	// Queue: 10 repos x 20000 paths, most of them due long ago in the other
	// repos; repo 1 has one due row at the far end of its range.
	exec(`INSERT INTO retention_queue (repo_id, path_id, due_at, reason)
	  SELECT r, p, CASE WHEN r = 1 THEN $1::timestamptz + interval '1 day' * (p % 30 + 1) ELSE $1::timestamptz - interval '1 day' END, 1
	    FROM generate_series(1, 10) r, generate_series(1, 20000) p`, now)
	exec(`UPDATE retention_queue SET due_at = $1::timestamptz - interval '1 minute' WHERE repo_id = 1 AND path_id = 19999`, now)
	exec(`ANALYZE`)

	// Candidates: 500 hashes of live drafts' rows (open drafts' revisions
	// and files, abandoned-in-window conflicts), 500 of merged drafts'.
	rows, err := e.pool.Query(e.ctx, `(SELECT new_blob FROM draft_file_revs WHERE draft_id LIKE 'd_o%' ORDER BY 1 LIMIT 400)
	  UNION ALL (SELECT new_blob FROM draft_files WHERE draft_id LIKE 'd_o%' ORDER BY 1 LIMIT 50)
	  UNION ALL (SELECT sha256 FROM uploads WHERE draft_id LIKE 'd_o%' ORDER BY 1 LIMIT 50)
	  UNION ALL (SELECT new_blob FROM draft_file_revs f JOIN drafts d USING (draft_id) WHERE d.state = 5 ORDER BY 1 LIMIT 500)`)
	must(t, err)
	var hs [][]byte
	for rows.Next() {
		var b []byte
		must(t, rows.Scan(&b))
		hs = append(hs, b)
	}
	must(t, rows.Err())
	if len(hs) != 1000 {
		t.Fatalf("candidates %d", len(hs))
	}
	return hs
}

// explainOn explains stmt (prepared with the given parameter types) on one
// connection under plan_cache_mode = mode. EXECUTE's arguments cannot be
// bind parameters, so args are written out as SQL literals.
func explainOn(t *testing.T, e *env, mode, types, stmt string, args ...any) explainOut {
	t.Helper()
	conn, err := e.pool.Acquire(e.ctx)
	must(t, err)
	defer conn.Release()
	c := conn.Conn()
	_, err = c.Exec(e.ctx, `SET plan_cache_mode = `+mode)
	must(t, err)
	defer func() { _, _ = c.Exec(e.ctx, `RESET plan_cache_mode`) }()
	_, err = c.Exec(e.ctx, `PREPARE explain_me(`+types+`) AS `+stmt)
	must(t, err)
	defer func() { _, _ = c.Exec(e.ctx, `DEALLOCATE explain_me`) }()
	lits := make([]string, len(args))
	for i, a := range args {
		switch v := a.(type) {
		case [][]byte:
			hx := make([]string, len(v))
			for j, b := range v {
				hx[j] = `'\x` + hex.EncodeToString(b) + `'`
			}
			lits[i] = `ARRAY[` + strings.Join(hx, ", ") + `]::bytea[]`
		case time.Time:
			lits[i] = `'` + v.UTC().Format(time.RFC3339Nano) + `'::timestamptz`
		case int16:
			lits[i] = strconv.Itoa(int(v))
		default:
			t.Fatalf("no literal for %T", a)
		}
	}
	var raw []byte
	must(t, c.QueryRow(e.ctx, `EXPLAIN (ANALYZE, FORMAT JSON) EXECUTE explain_me(`+strings.Join(lits, ", ")+`)`).Scan(&raw))
	var out []explainOut
	if err := json.Unmarshal(raw, &out); err != nil || len(out) != 1 {
		t.Fatalf("explain json: %v\n%s", err, raw)
	}
	return out[0]
}

// logScans logs every scan node on the named tables and returns them.
func logScans(t *testing.T, label string, ex explainOut, tables ...string) map[string][]planNode {
	t.Helper()
	want := map[string]bool{}
	for _, tb := range tables {
		want[tb] = true
	}
	got := map[string][]planNode{}
	ex.Plan.walk(func(n planNode) {
		if want[n.Relation] {
			got[n.Relation] = append(got[n.Relation], n)
		}
	})
	var b strings.Builder
	fmt.Fprintf(&b, "%s: execution %.1f ms", label, ex.ExecutionTime)
	for _, tb := range tables {
		for _, n := range got[tb] {
			b.WriteString("\n  -> " + n.line())
		}
	}
	t.Log(b.String())
	return got
}

// timedRuns runs stmt n times on one connection through pgx's default
// statement cache and returns the durations.
func timedRuns(t *testing.T, e *env, n int, stmt string, args ...any) []time.Duration {
	t.Helper()
	conn, err := e.pool.Acquire(e.ctx)
	must(t, err)
	defer conn.Release()
	var out []time.Duration
	for i := 0; i < n; i++ {
		start := time.Now()
		rows, err := conn.Query(e.ctx, stmt, args...)
		must(t, err)
		for rows.Next() {
		}
		must(t, rows.Err())
		out = append(out, time.Since(start).Round(100*time.Microsecond))
	}
	return out
}

func TestRetentionPlanExplain(t *testing.T) {
	if os.Getenv("HUM_RETENTION_EXPLAIN") != "1" && !*retentionExplain {
		t.Skip("HUM_RETENTION_EXPLAIN=1 not set")
	}
	e := newEnv(t)
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	hs := explainLoad(t, e, now)
	since := now.Add(-draftRefWindow)

	draftTables := []string{"draft_files", "draft_file_revs", "draft_conflicts", "uploads"}
	t.Run("reclaim re-check", func(t *testing.T) {
		// Same answer as the earlier form and as a direct count.
		var want []string
		for _, sql := range []string{reclaimRefCheckSQLBefore, reclaimRefCheckSQL} {
			rows, err := e.pool.Query(e.ctx, sql, hs, since, now)
			must(t, err)
			set := map[string]bool{}
			for rows.Next() {
				var b []byte
				must(t, rows.Scan(&b))
				if b != nil {
					set[string(b)] = true
				}
			}
			must(t, rows.Err())
			n := 0
			for _, x := range hs {
				if set[string(x)] {
					n++
				}
			}
			want = append(want, strconv.Itoa(n))
		}
		if want[0] != want[1] || want[1] != "500" {
			t.Fatalf("in use: before %s, after %s, want 500", want[0], want[1])
		}

		for _, mode := range []string{"force_custom_plan", "force_generic_plan"} {
			logScans(t, "before, "+mode, explainOn(t, e, mode, "bytea[], timestamptz, timestamptz",
				reclaimRefCheckSQLBefore, hs, since, now), draftTables...)
			got := logScans(t, "after, "+mode, explainOn(t, e, mode, "bytea[], timestamptz, timestamptz",
				reclaimRefCheckSQL, hs, since, now), draftTables...)
			// The three draft tables through their primary key by draft_id.
			// uploads through uploads_draft by draft_id, or through
			// uploads_gc (state, expires_at): both read only live rows.
			for _, tb := range draftTables {
				if len(got[tb]) == 0 {
					t.Errorf("%s: no scan on %s", mode, tb)
				}
				for _, n := range got[tb] {
					acc := n.access()
					ok := len(acc) > 0
					for _, a := range acc {
						byDraft := a.Index == tb+"_pkey" || (tb == "uploads" && a.Index == "uploads_draft")
						if !(byDraft && strings.Contains(a.IndexCond, "draft_id")) && !(tb == "uploads" && a.Index == "uploads_gc") {
							ok = false
						}
					}
					if !ok {
						t.Errorf("%s: %s read by %s, want an index scan by draft_id", mode, tb, n.line())
					}
				}
			}
		}
		t.Logf("before, 8 runs on one connection: %v", timedRuns(t, e, 8, reclaimRefCheckSQLBefore, hs, since, now))
		t.Logf("after, 8 runs on one connection: %v", timedRuns(t, e, 8, reclaimRefCheckSQL, hs, since, now))
	})

	t.Run("more due", func(t *testing.T) {
		for _, mode := range []string{"force_custom_plan", "force_generic_plan"} {
			logScans(t, "before, "+mode, explainOn(t, e, mode, "smallint, timestamptz",
				retentionMoreDueSQLBefore, int16(1), now), "retention_queue")
			got := logScans(t, "after, "+mode, explainOn(t, e, mode, "smallint, timestamptz",
				retentionMoreDueSQL, int16(1), now), "retention_queue")
			ns := got["retention_queue"]
			if len(ns) != 1 || ns[0].Index != "retention_queue_due" || !strings.HasPrefix(ns[0].NodeType, "Index") {
				t.Errorf("%s: retention_queue read by %+v, want an index scan of retention_queue_due", mode, ns)
			}
		}
		// RetentionRepos' per-repo EXISTS (a copy of its statement), logged
		// only: it reads repos and probes the queue once per repo.
		for _, mode := range []string{"force_custom_plan", "force_generic_plan"} {
			logScans(t, "RetentionRepos, "+mode, explainOn(t, e, mode, "timestamptz", `SELECT r.name FROM repos r
			 WHERE (r.retention_hold_until IS NULL OR r.retention_hold_until <= $1)
			   AND EXISTS (SELECT 1 FROM retention_queue q WHERE q.repo_id = r.repo_id AND q.due_at <= $1)
			 ORDER BY r.name`, now), "repos", "retention_queue")
		}
		var one int
		must(t, e.pool.QueryRow(e.ctx, retentionMoreDueSQL, int16(1), now).Scan(&one))
		if err := e.pool.QueryRow(e.ctx, retentionMoreDueSQL, int16(1), now.Add(-time.Hour)).Scan(&one); !isNoRows(err) {
			t.Fatalf("nothing due an hour earlier: %v", err)
		}
	})
}
