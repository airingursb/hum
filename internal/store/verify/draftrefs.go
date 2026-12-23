package verify

import (
	"context"
	"fmt"
	"time"

	"github.com/airingursb/hum/internal/core"
)

// draftRefWindow is how long after closed_at an abandoned or expired draft's
// content still counts as referenced: the restore window of 7.1
// (core.DraftRestoreWindow, 30 days) plus one day. It must equal
// draftRefWindow of the retention reclaim job (ReclaimBlobs in
// internal/core/pgcore/retention_jobs.go, R5 of the retention proposal),
// which keeps that content for the extra day to cover clock skew between
// the humd that restores a draft and the one that reclaims. A shorter
// window here would report content the job is still bound to keep as
// fine; a longer one would report content it may already delete.
const draftRefWindow = core.DraftRestoreWindow + 24*time.Hour

// draftRefsSQL finds content that drafts and uploads still use but whose
// every blobs row was reclaimed by retention and not purged (6.13 step 4:
// the reclaim re-checks references and must keep such content). The drafts
// that count are the ones ReclaimBlobs counts: state 1-4 (open, in review,
// mergeable, conflicted), and state 6/7 (abandoned, expired) with closed_at
// after $1 (now - draftRefWindow), i.e. still restorable. Their content is
// draft_files.base_blob / new_blob, draft_file_revs.base_blob / new_blob and
// draft_conflicts.base_blob / target_blob / draft_blob; plus uploads of
// those drafts in state 1-4 (receiving .. attached) with expires_at after
// $2 (now). Like ReclaimBlobs, an upload counts only through a draft that
// counts.
//
// "Reclaimed" is what blob_reclaimed uses: some row has reclaimed_at set and
// no row of the same sha256 is unreclaimed or purged. One row per
// (table, column, row) that names such content; uploads have no path and no
// revision (path_id and rev NULL). Ordered so that the first max+1 rows are
// stable.
const draftRefsSQL = `WITH gone AS (SELECT DISTINCT b.sha256 FROM blobs b
       WHERE b.reclaimed_at IS NOT NULL
         AND NOT EXISTS (SELECT 1 FROM blobs l WHERE l.sha256 = b.sha256
              AND (l.reclaimed_at IS NULL OR l.purged_at IS NOT NULL))),
     live AS (SELECT draft_id, state, closed_at FROM drafts
       WHERE state IN (1, 2, 3, 4) OR (state IN (6, 7) AND closed_at > $1)),
     used AS (
       SELECT f.draft_id, f.path_id, f.rev, 'draft_files.base_blob' AS src, f.base_blob AS blob FROM draft_files f JOIN live USING (draft_id)
       UNION ALL
       SELECT f.draft_id, f.path_id, f.rev, 'draft_files.new_blob', f.new_blob FROM draft_files f JOIN live USING (draft_id)
       UNION ALL
       SELECT f.draft_id, f.path_id, f.rev, 'draft_file_revs.base_blob', f.base_blob FROM draft_file_revs f JOIN live USING (draft_id)
       UNION ALL
       SELECT f.draft_id, f.path_id, f.rev, 'draft_file_revs.new_blob', f.new_blob FROM draft_file_revs f JOIN live USING (draft_id)
       UNION ALL
       SELECT f.draft_id, f.path_id, f.rev, 'draft_conflicts.base_blob', f.base_blob FROM draft_conflicts f JOIN live USING (draft_id)
       UNION ALL
       SELECT f.draft_id, f.path_id, f.rev, 'draft_conflicts.target_blob', f.target_blob FROM draft_conflicts f JOIN live USING (draft_id)
       UNION ALL
       SELECT f.draft_id, f.path_id, f.rev, 'draft_conflicts.draft_blob', f.draft_blob FROM draft_conflicts f JOIN live USING (draft_id)
       UNION ALL
       SELECT u.draft_id, NULL::bigint, NULL::int,
              'uploads.sha256 of ' || u.upload_id || ' (state ' || u.state || ', expires ' ||
              to_char(u.expires_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS"Z"') || ')',
              u.sha256
         FROM uploads u JOIN live USING (draft_id)
        WHERE u.state IN (1, 2, 3, 4) AND u.expires_at > $2)
SELECT u.draft_id, l.state, l.closed_at, u.path_id, u.rev, u.src, u.blob
  FROM used u
  JOIN gone g ON g.sha256 = u.blob
  JOIN live l ON l.draft_id = u.draft_id
 ORDER BY u.draft_id, u.path_id NULLS LAST, u.rev, u.src`

// draftStateNames are the drafts.state values draftRefsSQL can return.
var draftStateNames = map[int16]string{
	1: "open", 2: "in_review", 3: "mergeable", 4: "conflicted", 6: "abandoned", 7: "expired",
}

// draftRefs runs draftRefsSQL (Full only). Problems name the draft in Chain
// as "draft/<id>", the draft revision of the row in Seq (0 for an upload),
// the file in Path (empty for an upload), the content in Blob, and the
// table and column (or the upload) and the draft's state in Detail.
func (t *treeCheck) draftRefs(ctx context.Context, now time.Time) error {
	q := draftRefsSQL + fmt.Sprintf(" LIMIT %d", t.c.max+1)
	rows, err := t.pool.Query(ctx, q, now.Add(-draftRefWindow), now)
	if err != nil {
		return fmt.Errorf("retention check %s: %w", ProblemBlobReclaimedDraft, err)
	}
	type hit struct {
		draft, src string
		state      int16
		closed     *time.Time
		path       *int64
		rev        *int32
		blob       []byte
	}
	var hits []hit
	ids := map[int64]fileState{}
	for rows.Next() {
		var h hit
		if err := rows.Scan(&h.draft, &h.state, &h.closed, &h.path, &h.rev, &h.src, &h.blob); err != nil {
			rows.Close()
			return fmt.Errorf("retention check %s: %w", ProblemBlobReclaimedDraft, err)
		}
		hits = append(hits, h)
		if h.path != nil {
			ids[*h.path] = fileState{}
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return fmt.Errorf("retention check %s: %w", ProblemBlobReclaimedDraft, err)
	}
	if err := t.loadNames(ctx, ids); err != nil {
		return err
	}
	for _, h := range hits {
		state, ok := draftStateNames[h.state]
		if !ok {
			state = fmt.Sprintf("state %d", h.state)
		}
		if h.closed != nil {
			state += " at " + h.closed.UTC().Format(time.RFC3339)
		}
		p := Problem{
			Kind:   ProblemBlobReclaimedDraft,
			Chain:  "draft/" + h.draft,
			Blob:   hashText(h.blob),
			Detail: fmt.Sprintf("%s (draft %s): every blobs row of its content is reclaimed", h.src, state),
		}
		if h.rev != nil {
			p.Seq = int64(*h.rev)
		}
		if h.path != nil {
			p.Path = t.name(*h.path)
		}
		t.c.add(p)
	}
	return nil
}
