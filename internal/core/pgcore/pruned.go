package pgcore

import (
	"context"
	"encoding/hex"
	"strconv"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
	"github.com/airingursb/hum/internal/merge"
)

// Reads of versions the retention prune job removed (8.6, #119 4.5, D42).

// retentionMatcher is the one matcher the prune job, GET /retention and git
// export agree on (D42): lowest Ord wins, a trailing ** needs a segment.
var retentionMatcher core.RetentionMatcher = merge.RetentionMatcher{}

// matchRetention returns the rule of set that applies to absolute path p
// under repo r, or nil.
func matchRetention(set core.RetentionRuleSet, r repoRow, p string) *core.RetentionRule {
	rel, ok := merge.RelPath(r.prefix, p)
	if !ok {
		return nil
	}
	return retentionMatcher.Match(set, rel)
}

// oldestKept is "<ref>@N" for the smallest from_seq of the path's interval
// rows on the line, the same value GET /retention returns (Q13); "" when
// the path has none.
func oldestKept(ctx context.Context, tx q, refID int16, ref string, pathID int64) (string, error) {
	var first *int64
	if err := tx.QueryRow(ctx, `SELECT min(from_seq) FROM path_versions WHERE ref_id = $1 AND path_id = $2`, refID, pathID).Scan(&first); err != nil {
		return "", internal(err, "oldest version")
	}
	if first == nil {
		return "", nil
	}
	return ref + "@" + strconv.FormatInt(*first, 10), nil
}

// prunedDetails fills VersionPrunedDetails for path p (path_id id) read at
// rv, whose line version is inside pr (8.6): the range, the oldest version
// still readable, and the rule of the rule set that allowed the prune.
func (s *Service) prunedDetails(ctx context.Context, tx q, rv core.ResolvedVersion, p string, id int64, pr *prunedRow) (*core.VersionPrunedDetails, error) {
	det := &core.VersionPrunedDetails{Path: p, Version: versionName(rv),
		Pruned: core.PrunedRange{
			From:    rv.Ref + "@" + strconv.FormatInt(pr.from, 10),
			To:      rv.Ref + "@" + strconv.FormatInt(pr.to, 10),
			Changes: pr.changes, FirstAt: pr.firstAt, LastAt: pr.lastAt,
		}}
	var err error
	if det.OldestKept, err = oldestKept(ctx, tx, rv.RefID, rv.Ref, id); err != nil {
		return nil, err
	}
	repos, err := s.loadRepos(ctx, tx)
	if err != nil {
		return nil, err
	}
	r := repoOf(repos, p)
	if r == nil {
		return det, nil
	}
	set, err := s.ruleSetAt(ctx, tx, *r, pr.ruleSetSeq)
	if err != nil {
		return nil, err
	}
	if rule := matchRetention(set, *r, p); rule != nil {
		det.Rule = core.RetentionRuleRef{Repo: r.prefix, Pattern: rule.Pattern, KeepVersions: rule.KeepVersions, KeepDays: rule.KeepDays}
	}
	return det, nil
}

// reclaimedDetails is VERSION_PRUNED for content whose object was deleted by
// retention but which no pruned_ranges row explains: a closed draft's
// revision or a draft diff (Q2). Only Path and Version are set; the API
// leaves pruned and oldest_kept out (R7).
func reclaimedDetails(p string, rv core.ResolvedVersion) *core.VersionPrunedDetails {
	return &core.VersionPrunedDetails{Path: p, Version: versionName(rv)}
}

// reclaimedNext is the next step for reclaimed content (Q2): look at the
// draft, or at the path's history.
func reclaimedNext(rv core.ResolvedVersion, p string) []string {
	if rv.DraftID != "" {
		return []string{"hum draft show " + rv.DraftID, "hum log " + p}
	}
	return []string{"hum log " + p}
}

// prunedError is 410 VERSION_PRUNED for a single read or write that cannot
// go on without the pruned version.
func prunedError(det *core.VersionPrunedDetails, next ...string) error {
	return withDetails(&core.Error{Code: apierr.VersionPruned, Message: det.Path + " at " + det.Version + " was pruned by retention", Next: next}, det)
}

// errReclaimed is readBlob's answer for an object retention deleted (G9):
// 410, not the retryable 503 a failed object read gives. The caller knows
// the path and version and should report them through prunedError or a
// FileResult.Pruned mark; this one only covers callers that do not.
func errReclaimed(h core.Hash) error {
	return &core.Error{Code: apierr.VersionPruned, Message: "content " + hex.EncodeToString(h[:6]) + " was reclaimed by retention"}
}
