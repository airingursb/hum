package verify

import (
	"context"
	"fmt"
)

// opDelete is changeset_files.op for a delete (migrations/0001_init.sql:
// 1 add, 2 modify, 3 delete, 4 mode only).
const opDelete = 3

// retentionChecks are the Full checks of the retention tables (6.13) over
// every line, not only Options.Ref: a prune or a reclaim that went wrong on
// any line is reported. Each query returns, in this order, the line
// (ref_id), the file (path_id), the version to report (Problem.Seq), the
// blob to report (NULL when none) and the detail text, and is ordered so
// that the first max+1 rows are stable.
//
//   - interval_in_pruned_range: a path_versions row overlaps a pruned_ranges
//     row of the same file on the same line, both [from_seq, to_seq) with a
//     NULL path_versions.to_seq meaning "still live". The prune removed every
//     interval inside the range; one left there (or written there later)
//     contradicts the range. Seq is the interval's from_seq.
//   - bad_pruned_range: from_seq >= to_seq.
//   - pruned_range_overlap: a range of a file on a line starts before some
//     earlier range of the same file ends (the max to_seq of every range
//     before it, not only the previous one: [1,10), [2,3), [5,6) reports
//     both later ones). Seq is the later range's from_seq. Adjacent ranges
//     (to_seq of one = from_seq of the next) are allowed.
//   - pruned_change_count: change_count is not the number of changeset_files
//     rows of the file with seq in [from_seq, to_seq) (each dropped version
//     is one change of the file).
//   - pruned_range_has_delete: a delete of the file lies in [from_seq,
//     to_seq): the file existed through the whole range, a delete-and-re-add
//     splits it in two. Seq is the delete's version.
//   - pruned_latest_version: the range holds the file's latest version on
//     its line (open or closed), which 6.13 step 2 always keeps: no
//     path_versions row of the same file on the same line starts at or after
//     to_seq, or to_seq is past the line's head_seq. Without this a file
//     whose every interval was pruned, and its content reclaimed, would pass
//     the rebuild (a pruned file is not expected in path_versions) while its
//     content at the head is gone. A file deleted at to_seq and never added
//     back is reported too: the closed interval ending at the delete is its
//     latest version. Ranges with from_seq >= to_seq are bad_pruned_range
//     only. Seq is the range's from_seq.
//   - blob_reclaimed: a path_versions row (any line, open or closed) names a
//     blob whose every blobs row was reclaimed by retention and not purged
//     (reclaimed_at set, purged_at NULL): the content it shows was deleted
//     (6.13 step 4 must not reclaim a referenced blob; G1 of the retention
//     proposal). One row not reclaimed, or purged (an admin hard delete,
//     before or after a reclaim), and the blob is not a retention error. A
//     blob with no blobs row at all is blob_not_registered instead and is
//     not reported here. On Options.Ref, the (blob, file) pairs that line
//     already reported at a rebuilt version are left out ($1 ref_id, $2
//     blobs, $3 path_ids), so Full does not report them twice. Intervals of
//     Options.Ref that no rebuilt version covers, with a pair line did not
//     report, still are.
var retentionChecks = []struct {
	kind, sql string
	skipLine  bool // takes $1..$3 from treeCheck.reclaimedSeen
}{
	{ProblemInPrunedRange, `SELECT pv.ref_id, pv.path_id, pv.from_seq, NULL::bytea,
	       'interval ' || pv.from_seq || ' to ' || coalesce(pv.to_seq::text, 'now') ||
	       ' overlaps pruned range ' || pr.from_seq || ' to ' || pr.to_seq
	  FROM pruned_ranges pr
	  JOIN path_versions pv ON pv.ref_id = pr.ref_id AND pv.path_id = pr.path_id
	 WHERE pv.from_seq < pr.to_seq AND (pv.to_seq IS NULL OR pv.to_seq > pr.from_seq)
	 ORDER BY pv.ref_id, pv.path_id, pv.from_seq, pr.from_seq`, false},
	{ProblemBadPrunedRange, `SELECT ref_id, path_id, from_seq, NULL::bytea,
	       'pruned range ' || from_seq || ' to ' || to_seq || ': from_seq >= to_seq'
	  FROM pruned_ranges
	 WHERE from_seq >= to_seq
	 ORDER BY ref_id, path_id, from_seq`, false},
	{ProblemPrunedOverlap, `SELECT x.ref_id, x.path_id, x.from_seq, NULL::bytea,
	       'pruned range ' || x.from_seq || ' to ' || x.to_seq ||
	       ' overlaps an earlier range ending at ' || x.pto
	  FROM (SELECT ref_id, path_id, from_seq, to_seq,
	               max(to_seq) OVER (PARTITION BY ref_id, path_id ORDER BY from_seq
	                    ROWS BETWEEN UNBOUNDED PRECEDING AND 1 PRECEDING) AS pto
	          FROM pruned_ranges) x
	 WHERE x.pto > x.from_seq
	 ORDER BY x.ref_id, x.path_id, x.from_seq`, false},
	{ProblemPrunedCount, `SELECT pr.ref_id, pr.path_id, pr.from_seq, NULL::bytea,
	       'pruned range ' || pr.from_seq || ' to ' || pr.to_seq || ': change_count ' ||
	       pr.change_count || ', change log ' || c.n
	  FROM pruned_ranges pr
	 CROSS JOIN LATERAL (SELECT count(*) AS n FROM changeset_files cf
	        WHERE cf.ref_id = pr.ref_id AND cf.path_id = pr.path_id
	          AND cf.seq >= pr.from_seq AND cf.seq < pr.to_seq) c
	 WHERE c.n <> pr.change_count
	 ORDER BY pr.ref_id, pr.path_id, pr.from_seq`, false},
	{ProblemPrunedDelete, `SELECT pr.ref_id, pr.path_id, cf.seq, NULL::bytea,
	       'delete at ' || cf.seq || ' inside pruned range ' || pr.from_seq || ' to ' || pr.to_seq
	  FROM pruned_ranges pr
	  JOIN changeset_files cf ON cf.ref_id = pr.ref_id AND cf.path_id = pr.path_id
	   AND cf.seq >= pr.from_seq AND cf.seq < pr.to_seq
	 WHERE cf.op = ` + fmt.Sprint(opDelete) + `
	 ORDER BY pr.ref_id, pr.path_id, cf.seq`, false},
	{ProblemPrunedLatest, `SELECT pr.ref_id, pr.path_id, pr.from_seq, NULL::bytea,
	       'pruned range ' || pr.from_seq || ' to ' || pr.to_seq ||
	       CASE WHEN pr.to_seq > r.head_seq THEN ' runs past head ' || r.head_seq
	            ELSE ': no interval of the file from ' || pr.to_seq || ' on' END ||
	       ', so it holds the latest version'
	  FROM pruned_ranges pr
	  JOIN refs r ON r.ref_id = pr.ref_id
	 WHERE pr.from_seq < pr.to_seq
	   AND (pr.to_seq > r.head_seq OR NOT EXISTS (SELECT 1 FROM path_versions pv
	        WHERE pv.ref_id = pr.ref_id AND pv.path_id = pr.path_id AND pv.from_seq >= pr.to_seq))
	 ORDER BY pr.ref_id, pr.path_id, pr.from_seq`, false},
	{ProblemBlobReclaimed, `SELECT pv.ref_id, pv.path_id, pv.from_seq, pv.blob,
	       'interval ' || pv.from_seq || ' to ' || coalesce(pv.to_seq::text, 'now') ||
	       ': every blobs row of its content is reclaimed'
	  FROM (SELECT DISTINCT b.sha256 FROM blobs b
	         WHERE b.reclaimed_at IS NOT NULL
	           AND NOT EXISTS (SELECT 1 FROM blobs l WHERE l.sha256 = b.sha256
	                AND (l.reclaimed_at IS NULL OR l.purged_at IS NOT NULL))) r
	  JOIN path_versions pv ON pv.blob = r.sha256
	 WHERE NOT (pv.ref_id = $1 AND (pv.blob, pv.path_id) IN
	        (SELECT s.blob, s.path_id FROM unnest($2::bytea[], $3::bigint[]) AS s(blob, path_id)))
	 ORDER BY pv.ref_id, pv.path_id, pv.from_seq`, true},
}

// retention runs retentionChecks. Its problems name the line in Chain, since
// they are not limited to Options.Ref.
func (t *treeCheck) retention(ctx context.Context) error {
	refs := map[int16]string{}
	rows, err := t.pool.Query(ctx, `SELECT ref_id, name FROM refs`)
	if err != nil {
		return fmt.Errorf("read refs: %w", err)
	}
	for rows.Next() {
		var id int16
		var name string
		if err := rows.Scan(&id, &name); err != nil {
			rows.Close()
			return fmt.Errorf("scan refs: %w", err)
		}
		refs[id] = name
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return fmt.Errorf("read refs: %w", err)
	}

	type hit struct {
		kind, detail string
		ref          int16
		seq, id      int64
		blob         []byte
	}
	var hits []hit
	ids := map[int64]fileState{}
	for _, rc := range retentionChecks {
		q := rc.sql + fmt.Sprintf(" LIMIT %d", t.c.max+1)
		var args []any
		if rc.skipLine {
			blobs, paths := t.reclaimedSeen.pairs()
			args = []any{t.refID, blobs, paths}
		}
		rows, err := t.pool.Query(ctx, q, args...)
		if err != nil {
			return fmt.Errorf("retention check %s: %w", rc.kind, err)
		}
		for rows.Next() {
			h := hit{kind: rc.kind}
			if err := rows.Scan(&h.ref, &h.id, &h.seq, &h.blob, &h.detail); err != nil {
				rows.Close()
				return fmt.Errorf("retention check %s: %w", rc.kind, err)
			}
			hits = append(hits, h)
			ids[h.id] = fileState{}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return fmt.Errorf("retention check %s: %w", rc.kind, err)
		}
	}
	if err := t.loadNames(ctx, ids); err != nil {
		return err
	}
	for _, h := range hits {
		chain, ok := refs[h.ref]
		if !ok {
			chain = fmt.Sprintf("ref_id %d", h.ref)
		}
		p := Problem{Kind: h.kind, Chain: chain, Seq: h.seq, Path: t.name(h.id), Detail: h.detail}
		if h.blob != nil {
			p.Blob = hashText(h.blob)
		}
		t.c.add(p)
	}
	return nil
}

// blobPath is a (blob, file) pair of Options.Ref that compare reported as
// blob_reclaimed.
type blobPath struct {
	blob string
	id   int64
}

type blobPaths map[blobPath]bool

// pairs returns the set as the two parallel arrays the blob_reclaimed query
// unnests; empty, not nil, so that they bind as empty arrays.
func (s blobPaths) pairs() (blobs [][]byte, paths []int64) {
	blobs, paths = [][]byte{}, []int64{}
	for k := range s {
		blobs = append(blobs, []byte(k.blob))
		paths = append(paths, k.id)
	}
	return blobs, paths
}
