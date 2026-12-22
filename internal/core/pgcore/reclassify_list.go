package pgcore

import (
	"context"
	"encoding/base64"
	"strings"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
	"github.com/airingursb/hum/internal/core/policy"
)

// ListReclassify lists jobs newest first. Admin only; admin does not pass
// levels (D43 Q4), so jobs on a prefix the caller may not read are left
// out, as a listing leaves out what it may not see.
func (s *Service) ListReclassify(ctx context.Context, c core.Caller, req core.ListReclassifyRequest) (core.ReclassifyPage, error) {
	var page core.ReclassifyPage
	if err := requireAdmin(c); err != nil {
		return page, err
	}
	if req.Prefix != "" && !strings.HasPrefix(req.Prefix, "/") {
		return page, cerr(apierr.InvalidArgument, "prefix must be an absolute path")
	}
	if req.State < 0 || req.State > core.ReclassifyFailed {
		return page, cerrf(apierr.InvalidArgument, "unknown reclassify state %d", req.State)
	}
	after := ""
	if req.Page.Cursor != "" {
		b, err := base64.RawURLEncoding.DecodeString(req.Page.Cursor)
		if err != nil || !strings.HasPrefix(string(b), "j_") {
			return page, cerr(apierr.InvalidArgument, "bad cursor")
		}
		after = string(b)
	}
	snap, err := s.Policy(ctx)
	if err != nil {
		return page, err
	}
	limit := clampLimit(req.Page.Limit)
	pattern := "%"
	if req.Prefix != "" {
		pattern = likePrefix(req.Prefix)
	}
	for len(page.Jobs) <= limit {
		rows, err := s.pool.Query(ctx, `SELECT job_id, prefix, from_level, to_level, source_seq, state, copied, skipped, last_error, created_at, finished_at
		  FROM reclassify_jobs WHERE prefix LIKE $1 AND ($2 = 0 OR state = $2) AND ($3 = '' OR job_id < $3)
		  ORDER BY job_id DESC LIMIT $4`, pattern, int16(req.State), after, limit+1)
		if err != nil {
			return page, internal(err, "list reclassify jobs")
		}
		var batch []core.ReclassifyJob
		for rows.Next() {
			var j core.ReclassifyJob
			var from, to, state int16
			var lastErr *string
			if err := rows.Scan(&j.JobID, &j.Prefix, &from, &to, &j.SourceSeq, &state, &j.Copied, &j.Skipped, &lastErr, &j.CreatedAt, &j.FinishedAt); err != nil {
				rows.Close()
				return page, internal(err, "scan reclassify job")
			}
			j.From, j.To, j.State = core.Level(from), core.Level(to), core.ReclassifyState(state)
			if lastErr != nil {
				j.LastError = *lastErr
			}
			j.CreatedAt = j.CreatedAt.UTC()
			if j.FinishedAt != nil {
				t := j.FinishedAt.UTC()
				j.FinishedAt = &t
			}
			batch = append(batch, j)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return page, internal(err, "list reclassify jobs")
		}
		for _, j := range batch {
			after = j.JobID
			// The prefix itself, not CanReadDir: a key that reads only
			// something below the prefix would otherwise see a job on the
			// whole prefix (its levels and counts).
			if !policy.CanRead(c, snap, s.levels, j.Prefix).OK {
				continue
			}
			if page.Jobs = append(page.Jobs, j); len(page.Jobs) > limit {
				break
			}
		}
		if len(batch) <= limit {
			break
		}
	}
	if len(page.Jobs) > limit {
		page.Jobs = page.Jobs[:limit]
		page.NextCursor = base64.RawURLEncoding.EncodeToString([]byte(page.Jobs[limit-1].JobID))
	}
	return page, nil
}
