// Package retinv checks the retention invariants of `verify --full` (#140,
// #142: internal/store/verify/retention.go on that branch) with plain SQL
// over every line, for genrepo retention and the retention kill -9 soak
// (tests/soak), until the verify package is on main; then call it instead.
// It only reads.
//
//   - interval_in_pruned_range: a path_versions row overlaps a pruned range
//     of the same file on the same line (both [from_seq, to_seq), NULL to_seq
//     = live).
//   - bad_pruned_range: from_seq >= to_seq.
//   - pruned_range_overlap: a range starts before an earlier range of the
//     file ends (adjacent is fine).
//   - pruned_change_count: change_count differs from the file's change log
//     rows inside the range.
//   - pruned_range_has_delete: a delete of the file lies inside the range.
//   - pruned_latest_version: the range holds the file's latest version (no
//     interval from to_seq on, or to_seq past the line head).
//   - blob_reclaimed: a path_versions row names content whose every blobs
//     row was reclaimed by retention and not purged.
package retinv

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// Invariants: each query returns the line name, the path, a version and a
// detail for every violation.
var Invariants = []struct{ Kind, SQL string }{
	{"interval_in_pruned_range", `SELECT r.name, p.path, pv.from_seq,
	       'interval ' || pv.from_seq || ' to ' || coalesce(pv.to_seq::text, 'now') ||
	       ' overlaps pruned range ' || pr.from_seq || ' to ' || pr.to_seq
	  FROM pruned_ranges pr
	  JOIN path_versions pv ON pv.ref_id = pr.ref_id AND pv.path_id = pr.path_id
	  JOIN refs r ON r.ref_id = pr.ref_id JOIN paths p ON p.path_id = pr.path_id
	 WHERE pv.from_seq < pr.to_seq AND (pv.to_seq IS NULL OR pv.to_seq > pr.from_seq)
	 ORDER BY 1, 2, 3`},
	{"bad_pruned_range", `SELECT r.name, p.path, pr.from_seq,
	       'pruned range ' || pr.from_seq || ' to ' || pr.to_seq || ': from_seq >= to_seq'
	  FROM pruned_ranges pr JOIN refs r ON r.ref_id = pr.ref_id JOIN paths p ON p.path_id = pr.path_id
	 WHERE pr.from_seq >= pr.to_seq
	 ORDER BY 1, 2, 3`},
	{"pruned_range_overlap", `SELECT r.name, p.path, x.from_seq,
	       'pruned range ' || x.from_seq || ' to ' || x.to_seq || ' overlaps an earlier range ending at ' || x.pto
	  FROM (SELECT ref_id, path_id, from_seq, to_seq,
	               max(to_seq) OVER (PARTITION BY ref_id, path_id ORDER BY from_seq
	                    ROWS BETWEEN UNBOUNDED PRECEDING AND 1 PRECEDING) AS pto
	          FROM pruned_ranges) x
	  JOIN refs r ON r.ref_id = x.ref_id JOIN paths p ON p.path_id = x.path_id
	 WHERE x.pto > x.from_seq
	 ORDER BY 1, 2, 3`},
	{"pruned_change_count", `SELECT r.name, p.path, pr.from_seq,
	       'pruned range ' || pr.from_seq || ' to ' || pr.to_seq || ': change_count ' || pr.change_count || ', change log ' || c.n
	  FROM pruned_ranges pr
	 CROSS JOIN LATERAL (SELECT count(*) AS n FROM changeset_files cf
	        WHERE cf.ref_id = pr.ref_id AND cf.path_id = pr.path_id AND cf.seq >= pr.from_seq AND cf.seq < pr.to_seq) c
	  JOIN refs r ON r.ref_id = pr.ref_id JOIN paths p ON p.path_id = pr.path_id
	 WHERE c.n <> pr.change_count
	 ORDER BY 1, 2, 3`},
	{"pruned_range_has_delete", `SELECT r.name, p.path, cf.seq,
	       'delete at ' || cf.seq || ' inside pruned range ' || pr.from_seq || ' to ' || pr.to_seq
	  FROM pruned_ranges pr
	  JOIN changeset_files cf ON cf.ref_id = pr.ref_id AND cf.path_id = pr.path_id
	   AND cf.seq >= pr.from_seq AND cf.seq < pr.to_seq
	  JOIN refs r ON r.ref_id = pr.ref_id JOIN paths p ON p.path_id = pr.path_id
	 WHERE cf.op = 3
	 ORDER BY 1, 2, 3`},
	{"pruned_latest_version", `SELECT r.name, p.path, pr.from_seq,
	       'pruned range ' || pr.from_seq || ' to ' || pr.to_seq ||
	       CASE WHEN pr.to_seq > r.head_seq THEN ' runs past head ' || r.head_seq
	            ELSE ': no interval of the file from ' || pr.to_seq || ' on' END || ', so it holds the latest version'
	  FROM pruned_ranges pr
	  JOIN refs r ON r.ref_id = pr.ref_id JOIN paths p ON p.path_id = pr.path_id
	 WHERE pr.from_seq < pr.to_seq
	   AND (pr.to_seq > r.head_seq OR NOT EXISTS (SELECT 1 FROM path_versions pv
	        WHERE pv.ref_id = pr.ref_id AND pv.path_id = pr.path_id AND pv.from_seq >= pr.to_seq))
	 ORDER BY 1, 2, 3`},
	{"blob_reclaimed", `SELECT r.name, p.path, pv.from_seq,
	       'interval ' || pv.from_seq || ' to ' || coalesce(pv.to_seq::text, 'now') || ': every blobs row of its content is reclaimed'
	  FROM (SELECT DISTINCT b.sha256 FROM blobs b
	         WHERE b.reclaimed_at IS NOT NULL
	           AND NOT EXISTS (SELECT 1 FROM blobs l WHERE l.sha256 = b.sha256
	                AND (l.reclaimed_at IS NULL OR l.purged_at IS NOT NULL))) rb
	  JOIN path_versions pv ON pv.blob = rb.sha256
	  JOIN refs r ON r.ref_id = pv.ref_id JOIN paths p ON p.path_id = pv.path_id
	 ORDER BY 1, 2, 3`},
}

// Querier is what Check reads with (*pgxpool.Pool, *pgx.Conn, pgx.Tx).
type Querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

// Check runs Invariants and returns one line per violation, at most max per
// invariant, each starting with the invariant's kind.
func Check(ctx context.Context, q Querier, max int) ([]string, error) {
	var bad []string
	for _, inv := range Invariants {
		rows, err := q.Query(ctx, inv.SQL+fmt.Sprintf(" LIMIT %d", max))
		if err != nil {
			return nil, fmt.Errorf("%s: %w", inv.Kind, err)
		}
		for rows.Next() {
			var line, path, detail string
			var seq int64
			if err := rows.Scan(&line, &path, &seq, &detail); err != nil {
				rows.Close()
				return nil, fmt.Errorf("%s: %w", inv.Kind, err)
			}
			bad = append(bad, fmt.Sprintf("%s: %s %s@%d: %s", inv.Kind, path, line, seq, detail))
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, fmt.Errorf("%s: %w", inv.Kind, err)
		}
	}
	return bad, nil
}
