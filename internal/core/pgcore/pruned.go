package pgcore

import (
	"context"
	"encoding/hex"
	"errors"
	"strconv"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
	"github.com/airingursb/hum/internal/merge"
)

// Reads of versions the retention prune job removed (8.6, #119 4.5, D42).

// retentionMatcher (retention_plan.go) is the matcher used here too.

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
// still readable, and the rule of the rule set that allowed the prune. For
// one path; a batch uses a prunedLookup.
func (s *Service) prunedDetails(ctx context.Context, tx q, rv core.ResolvedVersion, p string, id int64, pr *prunedRow) (*core.VersionPrunedDetails, error) {
	return s.newPrunedLookup(tx).details(ctx, rv, p, id, pr)
}

// prunedLookup is prunedDetails for many paths of one request: the repos,
// each rule set and each path's oldest kept version are read once, not
// once per pruned file.
type prunedLookup struct {
	s      *Service
	tx     q
	repos  []repoRow
	loaded bool
	sets   map[ruleSetKey]core.RetentionRuleSet
	oldest map[oldestKey]string
}

type ruleSetKey struct {
	repo int16
	seq  int64
}

type oldestKey struct {
	ref  int16
	path int64
}

func (s *Service) newPrunedLookup(tx q) *prunedLookup {
	return &prunedLookup{s: s, tx: tx, sets: map[ruleSetKey]core.RetentionRuleSet{}, oldest: map[oldestKey]string{}}
}

// prefetchOldest reads oldestKept for the paths in one query; details then
// takes them from the map.
func (l *prunedLookup) prefetchOldest(ctx context.Context, refID int16, ref string, ids []int64) error {
	var todo []int64
	for _, id := range ids {
		if _, ok := l.oldest[oldestKey{refID, id}]; !ok {
			todo = append(todo, id)
		}
	}
	if len(todo) == 0 {
		return nil
	}
	rows, err := l.tx.Query(ctx, `SELECT path_id, min(from_seq) FROM path_versions WHERE ref_id = $1 AND path_id = ANY($2) GROUP BY path_id`, refID, todo)
	if err != nil {
		return internal(err, "oldest versions")
	}
	defer rows.Close()
	for _, id := range todo {
		l.oldest[oldestKey{refID, id}] = "" // no interval rows: ""
	}
	for rows.Next() {
		var id, first int64
		if err := rows.Scan(&id, &first); err != nil {
			return internal(err, "scan oldest version")
		}
		l.oldest[oldestKey{refID, id}] = ref + "@" + strconv.FormatInt(first, 10)
	}
	return internal(rows.Err(), "oldest versions")
}

// details' Version is the line version pr covers, rv.Ref@rv.Seq, also when
// rv is a draft or one of its revisions (D50): the range is on the line the
// draft is based on, so Version names that base, main@<base_seq>, rather
// than draft/<id>@rN, and Version, Pruned and OldestKept all name versions
// on the same line.
func (l *prunedLookup) details(ctx context.Context, rv core.ResolvedVersion, p string, id int64, pr *prunedRow) (*core.VersionPrunedDetails, error) {
	det := &core.VersionPrunedDetails{Path: p, Version: rv.Ref + "@" + strconv.FormatInt(rv.Seq, 10),
		Pruned: core.PrunedRange{
			From:    rv.Ref + "@" + strconv.FormatInt(pr.from, 10),
			To:      rv.Ref + "@" + strconv.FormatInt(pr.to, 10),
			Changes: pr.changes, FirstAt: pr.firstAt, LastAt: pr.lastAt,
		}}
	ok := oldestKey{rv.RefID, id}
	oldest, hit := l.oldest[ok]
	if !hit {
		var err error
		if oldest, err = oldestKept(ctx, l.tx, rv.RefID, rv.Ref, id); err != nil {
			return nil, err
		}
		l.oldest[ok] = oldest
	}
	det.OldestKept = oldest
	if !l.loaded {
		repos, err := l.s.loadRepos(ctx, l.tx)
		if err != nil {
			return nil, err
		}
		l.repos, l.loaded = repos, true
	}
	r := repoOf(l.repos, p)
	if r == nil {
		return det, nil
	}
	sk := ruleSetKey{r.id, pr.ruleSetSeq}
	set, hit := l.sets[sk]
	if !hit {
		var err error
		if set, err = l.s.ruleSetAt(ctx, l.tx, *r, pr.ruleSetSeq); err != nil {
			return nil, err
		}
		l.sets[sk] = set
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

// reclaimedAt gives readBlob's bare 410 for reclaimed content (errReclaimed)
// the path and version it was read for, so the answer carries the details
// VERSION_PRUNED requires (#216). Any other error, or a 410 that already has
// details, is returned as it is.
func reclaimedAt(err error, p, version string, next ...string) error {
	var ce *core.Error
	if !errors.As(err, &ce) || ce.Code != apierr.VersionPruned || ce.Details != nil {
		return err
	}
	if len(next) == 0 {
		next = []string{"hum log " + p}
	}
	return prunedError(&core.VersionPrunedDetails{Path: p, Version: version}, next...)
}

// draftVersion names revision rev of draft id, as versionName does.
func draftVersion(id string, rev int) string { return "draft/" + id + "@r" + strconv.Itoa(rev) }

// draftNext is the next step for a draft whose content was reclaimed: look
// at the draft, or at the path's history.
func draftNext(id, p string) []string { return []string{"hum draft show " + id, "hum log " + p} }

// errReclaimed is readBlob's answer for an object retention deleted (G9):
// 410, not the retryable 503 a failed object read gives. The caller knows
// the path and version and should report them through prunedError or a
// FileResult.Pruned mark; this one only covers callers that do not.
func errReclaimed(h core.Hash) error {
	return &core.Error{Code: apierr.VersionPruned, Message: "content " + hex.EncodeToString(h[:6]) + " was reclaimed by retention"}
}
