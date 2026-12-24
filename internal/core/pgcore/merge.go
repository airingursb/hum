package pgcore

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/auth"
	"github.com/airingursb/hum/internal/core"
	"github.com/airingursb/hum/internal/merge"
)

// decision is the outcome of the per-file three-way step (7.4 step 4).
type decision struct {
	path     string
	pathID   int64
	base     fileState
	cur      fileState
	mine     fileState
	out      fileState
	drop     bool
	kind     core.MergeKind
	strategy core.Strategy
	conflict *core.Conflict
	// snap, when set, is the policy a three-way result is archived under
	// (a merge's policy after it commits); else the current one.
	snap core.PolicySnapshot
	// versions names base, cur and mine (the draft's base, the target on
	// main, the draft revision) for a 410 when their content was reclaimed.
	versions [3]string
	// merged is a three-way result decide archived at level mergedLv (out
	// is its hash): content the commit references and the writer holds, for
	// the reuse check (reviveBlobs).
	merged   []byte
	mergedLv core.Level
}

// ruleRow is one merge_rules row: the compiled rule plus what its options
// column says that core.MergeRule has no field for.
type ruleRow struct {
	core.MergeRule
	arrayKeys map[string]string // json: array field -> key field (options.array_keys)
}

// rulesFor returns the compiled merge rules of every repo (merge_rules).
//
// options is NULL on rows written before merge_rules.options was filled in
// (and on rules without options): such rules run json without array_keys.
// array_keys only take effect after that repo's .hum/merge.yaml is merged
// again or an import snapshot recompiles it (recompileConfigs).
//
// options that do not decode (not the shape OptionsJSON writes) are ignored
// with a warning, as if the rule had no array_keys: one bad row must not stop
// every merge on the server.
func (s *Service) rulesFor(ctx context.Context, tx q) (map[int16][]ruleRow, error) {
	rows, err := tx.Query(ctx, `SELECT repo_id, pattern, strategy, allow_auto_merge, options FROM merge_rules ORDER BY repo_id, ord`)
	if err != nil {
		return nil, internal(err, "read merge rules")
	}
	defer rows.Close()
	out := map[int16][]ruleRow{}
	for rows.Next() {
		var id, st int16
		var r ruleRow
		var opts []byte
		if err := rows.Scan(&id, &r.Pattern, &st, &r.AllowAutoMerge, &opts); err != nil {
			return nil, internal(err, "scan merge rule")
		}
		r.Strategy = core.Strategy(st)
		if len(opts) > 0 {
			var o struct {
				ArrayKeys map[string]string `json:"array_keys"`
			}
			if err := json.Unmarshal(opts, &o); err != nil {
				slog.Warn("pgcore: ignoring undecodable merge_rules.options; rule runs without array_keys",
					"repo_id", id, "pattern", r.Pattern, "options", string(opts), "err", err)
			} else {
				r.arrayKeys = o.ArrayKeys
			}
		}
		out[id] = append(out[id], r)
	}
	return out, internal(rows.Err(), "read merge rules")
}

// pathRule is what the three-way step needs to know about the rule that
// governs one path.
type pathRule struct {
	strategy  core.Strategy
	arrayKeys map[string]string
}

// ruleOf returns the first matching rule of p's repo; unmatched paths use
// text (binary content conflicts inside the merger, 7.5).
func ruleOf(repos []repoRow, rules map[int16][]ruleRow, p string) pathRule {
	r := repoOf(repos, p)
	if r == nil {
		return pathRule{strategy: core.StrategyText}
	}
	// .hum/policy.yaml is never auto-merged, whatever merge.yaml says: a
	// merge compiles the policy tables from the draft's copy (preparePolicy),
	// so what lands on main must be that copy. Both sides changed is a
	// conflict the draft resolves; the merge then compiles the resolved text.
	// .hum/merge.yaml likewise: prepareConfigs compiles merge_rules and the
	// retention rule set from the draft's copy, so it must be what lands.
	if p == r.prefix+core.HumPolicyFile || p == r.prefix+core.HumConfigFile {
		return pathRule{strategy: core.StrategyNone}
	}
	rel := strings.TrimPrefix(p, r.prefix)
	for _, x := range rules[r.id] {
		if merge.MatchPath(x.Pattern, rel) {
			return pathRule{strategy: x.Strategy, arrayKeys: x.arrayKeys}
		}
	}
	return pathRule{strategy: core.StrategyText}
}

func pathStrategy(repos []repoRow, rules map[int16][]ruleRow, p string) core.Strategy {
	return ruleOf(repos, rules, p).strategy
}

// keyedMerger is the optional form of core.FileMerger that takes the json
// array keys of the rule (internal/merge.Merger implements it). The map keeps
// this package free of internal/merge; core.FileMerger is left as it is.
type keyedMerger interface {
	Merge3ArrayKeys(strategy core.Strategy, arrayKeys map[string]string, base, target, draft []byte) (merged []byte, ok bool, hunks []core.Hunk, err error)
}

// optionsParser is the optional form of core.HumConfigParser that also
// returns each compiled rule's merge_rules.options (JSON, nil for none),
// index-aligned with HumConfig.MergeRules (internal/merge.ConfigParser
// implements it).
type optionsParser interface {
	OptionsJSON(repo string, data []byte) ([][]byte, error)
}

// parseConfig parses a .hum/merge.yaml and, when the parser can, the options
// of its rules.
func (s *Service) parseConfig(prefix string, b []byte) (*core.HumConfig, [][]byte, error) {
	cfg, err := s.parser.Parse(prefix, b)
	if err != nil {
		return nil, nil, err
	}
	var opts [][]byte
	if op, ok := s.parser.(optionsParser); ok {
		if opts, err = op.OptionsJSON(prefix, b); err != nil {
			return nil, nil, err
		}
		if len(opts) != len(cfg.MergeRules) {
			return nil, nil, internal(fmt.Errorf("parser gave %d rule options for %d rules", len(opts), len(cfg.MergeRules)), "parse "+prefix+core.HumConfigFile)
		}
	}
	return &cfg, opts, nil
}

func allTakes() []core.Take { return []core.Take{core.TakeDraft, core.TakeTarget, core.TakeContent} }

// decide runs the three-way step for one path. Merged content is archived
// (outside any transaction; content addressed).
func (s *Service) decide(ctx context.Context, rule pathRule, d decision) (decision, error) {
	strategy := rule.strategy
	d.strategy = strategy
	base, cur, mine := d.base, d.cur, d.mine
	if mine.same(cur) {
		d.out, d.drop = cur, true
		return d, nil
	}
	if base.same(cur) {
		d.out = mine
		return d, nil
	}
	conflict := func(kind core.ConflictKind, hunks []core.Hunk, takes []core.Take) (decision, error) {
		d.conflict = &core.Conflict{Path: d.path, Kind: kind, Strategy: strategy, Base: base.blobPtr(), Target: cur.blobPtr(),
			Draft: mine.blobPtr(), Hunks: hunks, Resolve: takes}
		return d, nil
	}
	// content
	var out fileState
	switch {
	case sameContent(base, cur):
		out = mine
	case sameContent(base, mine):
		out = cur
	case sameContent(cur, mine):
		out = cur
	case !base.exists && cur.exists && mine.exists:
		return conflict(core.ConflictAddAdd, nil, allTakes())
	case !cur.exists || !mine.exists:
		return conflict(core.ConflictModifyDelete, nil, []core.Take{core.TakeDraft, core.TakeTarget})
	default:
		switch strategy {
		case core.StrategyText, core.StrategyAppend, core.StrategyJSON:
		case core.StrategyRegenerate:
			return conflict(core.ConflictRegenerate, nil, allTakes())
		default: // none, and the reserved ast strategy
			return conflict(core.ConflictBothModified, nil, allTakes())
		}
		bb, bm, err := s.contentOf(ctx, s.pool, base.blob)
		if err != nil {
			return d, reclaimedAt(err, d.path, d.versions[0])
		}
		cb, cm, err := s.contentOf(ctx, s.pool, cur.blob)
		if err != nil {
			return d, reclaimedAt(err, d.path, d.versions[1])
		}
		mb, mm, err := s.contentOf(ctx, s.pool, mine.blob)
		if err != nil {
			return d, reclaimedAt(err, d.path, d.versions[2])
		}
		if !bm.isText || !cm.isText || !mm.isText {
			return conflict(core.ConflictBinary, nil, allTakes())
		}
		if s.merger == nil {
			return d, notImplemented("three-way merge (no FileMerger configured)")
		}
		var merged []byte
		var ok bool
		var hunks []core.Hunk
		if km, isKeyed := s.merger.(keyedMerger); isKeyed {
			merged, ok, hunks, err = km.Merge3ArrayKeys(strategy, rule.arrayKeys, bb, cb, mb)
		} else {
			merged, ok, hunks, err = s.merger.Merge3(strategy, bb, cb, mb)
		}
		if err != nil {
			return d, internal(err, "merge "+d.path)
		}
		if !ok {
			for i := range hunks {
				if len(hunks[i].Base)+len(hunks[i].Target)+len(hunks[i].Draft) > core.InlineContentLimit {
					hunks[i].Base, hunks[i].Target, hunks[i].Draft, hunks[i].Truncated = "", "", "", true
				}
			}
			return conflict(core.ConflictBothModified, hunks, allTakes())
		}
		var lv core.Level
		if d.snap != nil {
			lv = d.snap.LevelOf(d.path)
		} else {
			lvs, err := s.pathLevels(ctx, s.pool, []string{d.path})
			if err != nil {
				return d, err
			}
			lv = lvs[0]
		}
		h, _, err := s.putBlob(ctx, s.pool, merged, lv)
		if err != nil {
			return d, err
		}
		out = fileState{exists: true, blob: h}
		d.merged, d.mergedLv = merged, lv
		d.kind = core.MergeDiff3 // json too: there is no merge kind of its own for it
		if strategy == core.StrategyAppend && bytes.HasPrefix(merged, bb) {
			d.kind = core.MergeAppend
		}
	}
	// mode, decided on its own
	if out.exists {
		switch {
		case !cur.exists || !mine.exists || !base.exists:
			if out.blob == mine.blob && mine.exists {
				out.mode = mine.mode
			} else if cur.exists {
				out.mode = cur.mode
			} else {
				out.mode = mine.mode
			}
		case base.mode == cur.mode:
			out.mode = mine.mode
		case base.mode == mine.mode || cur.mode == mine.mode:
			out.mode = cur.mode
		default:
			return conflict(core.ConflictMode, nil, []core.Take{core.TakeDraft, core.TakeTarget})
		}
	}
	d.out = out
	if out.same(cur) {
		d.drop = true
		d.kind = core.MergeAsIs
	}
	return d, nil
}

// sameContent compares two states by existence and content, not mode.
func sameContent(a, b fileState) bool {
	if !a.exists || !b.exists {
		return a.exists == b.exists
	}
	return a.blob == b.blob
}

// targetChanges lists who changed path on the line in (after, upTo].
func targetChanges(ctx context.Context, tx q, refID int16, pathID int64, after, upTo int64) ([]core.TargetChange, error) {
	rows, err := tx.Query(ctx, `SELECT c.seq, c.author, COALESCE(c.agent_session, ''), COALESCE(c.draft_id, ''), COALESCE(c.ticket, '')
	  FROM changeset_files f JOIN changesets c ON c.ref_id = f.ref_id AND c.seq = f.seq
	 WHERE f.path_id = $1 AND f.ref_id = $2 AND f.seq > $3 AND f.seq <= $4 ORDER BY f.seq DESC LIMIT 5`, pathID, refID, after, upTo)
	if err != nil {
		return nil, internal(err, "read target changes")
	}
	defer rows.Close()
	out := []core.TargetChange{}
	for rows.Next() {
		var t core.TargetChange
		if err := rows.Scan(&t.Seq, &t.Author, &t.AgentSession, &t.DraftID, &t.Ticket); err != nil {
			return nil, internal(err, "scan target change")
		}
		out = append(out, t)
	}
	return out, internal(rows.Err(), "read target changes")
}

// nameConflicts checks the post-merge view (7.4 step 5): two live names
// differing only by case in one directory, or a file where a directory is.
func (s *Service) nameConflicts(ctx context.Context, tx q, refID int16, seq int64, entries map[string]pathEntry, ds []decision) ([]core.Conflict, error) {
	outBy := map[string]decision{}
	for _, d := range ds {
		outBy[d.path] = d
	}
	var cs []core.Conflict
	v := &view{rv: core.ResolvedVersion{RefID: refID, Seq: seq}, overlay: map[int64]overlayRow{}, byPath: map[string]overlayRow{}}
	for _, d := range ds {
		if d.drop || d.conflict != nil {
			continue
		}
		o := overlayRow{pathID: d.pathID, path: d.path, baseBlob: d.cur.blobPtr(), newBlob: d.out.blobPtr(), newMode: d.out.mode}
		v.overlay[d.pathID] = o // checkNames looks ancestors up by id
		v.byPath[d.path] = o
	}
	names := indexOverlay(v)
	var added []decision
	var pend []pendingFile
	for _, d := range ds {
		if d.drop || d.conflict != nil || !d.out.exists || d.cur.exists {
			continue
		}
		added = append(added, d)
		pend = append(pend, pendingFile{path: d.path, newSt: d.out})
	}
	// v holds every decision, so this also finds two new names that
	// collide with each other.
	bad, err := s.checkEachName(ctx, tx, v, names, entries, pend)
	if err != nil {
		return nil, err
	}
	for i, d := range added {
		if err := bad[i]; err != nil {
			ce, ok := err.(*core.Error)
			if !ok {
				return nil, err
			}
			det, _ := ce.Details.(*core.CollisionDetails)
			kind := core.ConflictCaseCollision
			if ce.Code == apierr.FileDirConflict {
				kind = core.ConflictFileDir
			} else if ce.Code != apierr.CaseCollision {
				return nil, err
			}
			c := core.Conflict{Path: d.path, Kind: kind, Strategy: d.strategy, Draft: d.out.blobPtr(), Resolve: []core.Take{core.TakeTarget, core.TakeContent}}
			if det != nil {
				c.OtherPath = det.OtherPath
			}
			cs = append(cs, c)
		}
	}
	return cs, nil
}

// normMessage normalises a changeset message (6.3 changesets.message).
func normMessage(m string) string {
	m = strings.ReplaceAll(m, "\r\n", "\n")
	m = strings.ReplaceAll(m, "\r", "\n")
	lines := strings.Split(m, "\n")
	for i := range lines {
		lines[i] = strings.TrimRight(lines[i], " \t")
	}
	return strings.Trim(strings.Join(lines, "\n"), "\n")
}

// mergeInput is what Merge prepared before the CAS loop.
type mergeInput struct {
	d        draftRow
	overlay  []overlayRow
	entries  map[string]pathEntry
	repos    []repoRow
	rules    map[int16][]ruleRow
	configs  map[int16]*core.HumConfig // repos whose .hum/merge.yaml the draft changes (nil = deleted)
	options  map[int16][][]byte        // merge_rules.options of configs[repo].MergeRules, index-aligned; nil when the parser gives none
	policy   *mergePolicy              // policy before and after the merge (mergepolicy.go)
	archived []archiveItem             // archiveOverlay's items, for the reuse check at commit
	message  string
	frozenOK bool
	commit   *commitMode // POST /commit merging its temporary draft; nil otherwise
}

// commitMode changes what a merge of POST /commit's temporary draft leaves
// behind (D45): the result also carries the draft id, the audit action is
// "commit", draft.state_changed is not sent on success, and a conflict
// either keeps the draft (draft.conflict only) or abandons it.
type commitMode struct {
	abandon bool   // on_conflict: abandon
	message string // the request's message, used for the changeset
	ticket  string // the request's ticket, used for the changeset when the key has none
}

// ticket is the merged changeset's ticket: the key's, or for POST /commit
// the request's when the key has none.
func (in *mergeInput) ticket(c core.Caller) string {
	if c.Ticket == "" && in.commit != nil {
		return in.commit.ticket
	}
	return c.Ticket
}

// reply is what the idempotency record stores for a successful merge.
func (in *mergeInput) reply(r core.MergeResult) any {
	if in.commit != nil {
		return core.CommitResult{MergeResult: r, DraftID: in.d.id}
	}
	return r
}

func (in *mergeInput) auditAction() string {
	if in.commit != nil {
		return "commit"
	}
	return "draft.merge"
}

func (s *Service) Merge(ctx context.Context, c core.Caller, req core.MergeRequest) (core.MergeResult, error) {
	r, err := s.merge(ctx, c, req, nil)
	if err != nil {
		s.auditDenied(ctx, c, "draft.merge", "draft/"+req.DraftID, req.Idem, err)
	}
	return r, err
}

func (s *Service) merge(ctx context.Context, c core.Caller, req core.MergeRequest, cm *commitMode) (core.MergeResult, error) {
	var res core.MergeResult
	if !hasOp(c, core.OpMerge) {
		d := auth.CheckOp(scopeOf(c), auth.OpMerge)
		e := denied(d).(*core.Error)
		e.Code = apierr.MergeNotAllowed
		return res, e
	}
	// 1 precheck, no locks
	d, err := s.loadDraft(ctx, s.pool, req.DraftID, false)
	if err != nil {
		return res, err
	}
	// One policy read for the whole precheck: the draft visibility check and
	// preparePolicy decide under the same version, which the transaction
	// checks again (step 6).
	pe, err := s.policyEntryOn(ctx, s.pool)
	if err != nil {
		return res, err
	}
	ra := readAuth{c: c, snap: pe.snap, lc: s.Levels()}
	if ok, err := s.canSeeDraftAuth(ctx, s.pool, c, d, &ra); err != nil {
		return res, err
	} else if !ok {
		return res, cerrf(apierr.NotFound, "draft %s not found", d.id)
	}
	if !live(d.state) {
		return res, closedErr(d)
	}
	if cm == nil { // merge of the draft's own POST /commit
		if err := refuseInFlight(d); err != nil {
			return res, err
		}
	}
	if d.rev != req.Rev {
		return res, withDetails(cerrf(apierr.RevMismatch, "draft %s is at rev %d, not %d", d.id, d.rev, req.Rev),
			&core.RevMismatchDetails{DraftID: d.id, Expected: req.Rev, Current: d.rev})
	}
	if d.stackedOn != "" {
		// 7.6: the draft below merges first; its merge moves this draft onto main.
		below, err := s.loadDraft(ctx, s.pool, d.stackedOn, false)
		if err != nil {
			return res, err
		}
		return res, stackNotReady(d, below)
	}
	if d.conflictsCnt > 0 {
		return res, cerrf(apierr.ConflictUnresolved, "draft %s has %d unresolved conflicts", d.id, d.conflictsCnt)
	}
	ov, err := s.draftOverlay(ctx, s.pool, d, 0, "")
	if err != nil {
		return res, err
	}
	paths := make([]string, len(ov))
	for i, o := range ov {
		paths[i] = o.path
	}
	if err := denied(auth.CheckPaths(scopeOf(c), auth.OpWrite, paths...)); err != nil {
		return res, err
	}
	_, head, err := s.refByName(ctx, s.pool, "main")
	if err != nil {
		return res, err
	}
	if head.Frozen {
		return res, cerrf(apierr.Frozen, "main is frozen: %s", head.Reason)
	}
	in := mergeInput{d: d, overlay: ov, commit: cm}
	if in.repos, err = s.loadRepos(ctx, s.pool); err != nil {
		return res, err
	}
	if in.rules, err = s.rulesFor(ctx, s.pool); err != nil {
		return res, err
	}
	if err := s.prepareConfigs(ctx, c, &in, head.HeadSeq); err != nil {
		return res, err
	}
	// .hum/policy.yaml (4.2 steps 1, 2, 5 of #118): the policy after this
	// merge, under which its paths are checked and archived.
	if in.policy, err = s.preparePolicy(ctx, c, &in, pe); err != nil {
		return res, err
	}
	// step 3: the write decision with levels and agent conditions
	if err := s.checkWrites(c, in.policy.after, paths...); err != nil {
		return res, err
	}
	// copy_from may not have brought content down a level (checkHeld).
	if err := s.checkHeld(ctx, c, in.policy, ov); err != nil {
		return res, err
	}
	// The draft's content is archived at the level of its path now (4.2
	// step 4 of #130): copy_from referenced the source's copy, and a level
	// may have changed since the write. Outside the transaction, like
	// inline content in a write; a blobs row before its reference is
	// harmless. Three-way results are archived where they are made (decide).
	if in.archived, err = s.archiveOverlay(ctx, in.policy.after, ov, in.d); err != nil {
		return res, err
	}
	// 2 register paths and directories outside the transaction
	if in.entries, err = s.ensurePaths(ctx, paths); err != nil {
		return res, err
	}
	if s.afterMergePrecheck != nil {
		s.afterMergePrecheck()
	}
	in.message = normMessage(d.title)
	if in.message == "" {
		var m *string
		_ = s.pool.QueryRow(ctx, `SELECT message FROM draft_revisions WHERE draft_id = $1 AND message IS NOT NULL AND message <> '' ORDER BY rev DESC LIMIT 1`, d.id).Scan(&m)
		in.message = normMessage(strOr(m))
	}
	if cm != nil && normMessage(cm.message) != "" {
		in.message = normMessage(cm.message)
	}
	if in.message == "" {
		in.message = "merge draft " + d.id
	}

	ids := make([]int64, len(ov))
	for i, o := range ov {
		ids[i] = o.pathID
	}
	decided := map[int64]decision{}
	var lastH int64 = -1
	for attempt := 1; attempt <= core.MergeCASAttempts; attempt++ {
		// 3 head. frozen is read with it on every attempt, not only in the
		// precheck: a freeze that lands mid-merge makes the CAS below lose
		// (AND NOT frozen), and the retry must answer FROZEN rather than spin
		// into REF_MOVED.
		var h, version int64
		var hh []byte
		var frozen bool
		var reason *string
		if err := s.pool.QueryRow(ctx, `SELECT head_seq, version, head_hash, frozen, frozen_reason FROM refs WHERE ref_id = 1`).
			Scan(&h, &version, &hh, &frozen, &reason); err != nil {
			return res, internal(err, "read head")
		}
		if frozen {
			return res, cerrf(apierr.Frozen, "main is frozen: %s", strOr(reason))
		}
		// 4 per file, only for paths touched since the last attempt
		redo := ids
		if lastH >= 0 && h > lastH {
			redo, err = touchedSince(ctx, s.pool, ids, lastH, h)
			if err != nil {
				return res, err
			}
		} else if lastH == h {
			redo = nil
		}
		if len(redo) > 0 {
			cur, err := lineStates(ctx, s.pool, mainRefID, h, redo)
			if err == nil {
				err = failIfPruned(cur, "line head")
			}
			if err != nil {
				return res, err
			}
			for _, o := range ov {
				if !slices.Contains(redo, o.pathID) {
					continue
				}
				x, err := s.decide(ctx, ruleOf(in.repos, in.rules, o.path),
					decision{path: o.path, pathID: o.pathID, base: o.baseState(), cur: cur[o.pathID], mine: o.state(), snap: in.policy.after,
						versions: decisionVersions(in.d, h)})
				if err != nil {
					return res, err
				}
				decided[o.pathID] = x
			}
		}
		lastH = h
		ds := make([]decision, 0, len(ov))
		for _, o := range ov {
			ds = append(ds, decided[o.pathID])
		}
		// 5 names, 6 conflicts
		names, err := s.nameConflicts(ctx, s.pool, mainRefID, h, in.entries, ds)
		if err != nil {
			return res, err
		}
		var cs []core.Conflict
		targetModes := map[string]core.Mode{}
		for _, x := range ds {
			if x.conflict != nil {
				cf := *x.conflict
				if cf.TargetChanges, err = targetChanges(ctx, s.pool, mainRefID, x.pathID, d.baseSeq, h); err != nil {
					return res, err
				}
				cs = append(cs, cf)
				if x.cur.exists {
					targetModes[x.path] = x.cur.mode
				}
			}
		}
		cs = append(cs, names...)
		if len(cs) > 0 {
			sort.Slice(cs, func(i, j int) bool { return cs[i].Path < cs[j].Path })
			return res, s.recordMergeConflict(ctx, c, req, in, h, cs, targetModes)
		}
		// the policy file that lands is the one preparePolicy compiled
		if err := in.policy.lands(in.repos, ds, attempt, h); err != nil {
			return res, err
		}
		var out []decision
		res.Dropped = []string{}
		for _, x := range ds {
			if x.drop {
				res.Dropped = append(res.Dropped, x.path)
			} else {
				out = append(out, x)
			}
		}
		res.Ref, res.Attempts = "main", attempt
		// 7a nothing left
		if len(out) == 0 {
			res.Seq, res.Unchanged, res.AutoMerged = h, true, []core.AutoMergedFile{}
			return res, s.closeUnchanged(ctx, c, req, in, h, res)
		}
		if in.commit != nil {
			if err := s.point(commitPointMerge); err != nil {
				return core.MergeResult{}, err
			}
		}
		ok, err := s.commitMerge(ctx, c, req, in, h, version, mustHash(hh), out, &res)
		if err != nil {
			return core.MergeResult{}, err
		}
		if ok {
			return res, nil
		}
	}
	var h int64
	var frozen bool
	var reason *string
	_ = s.pool.QueryRow(ctx, `SELECT head_seq, frozen, frozen_reason FROM refs WHERE ref_id = 1`).Scan(&h, &frozen, &reason)
	if frozen {
		// the last attempt lost to a freeze
		return core.MergeResult{}, cerrf(apierr.Frozen, "main is frozen: %s", strOr(reason))
	}
	return core.MergeResult{}, withDetails(cerrf(apierr.RefMoved, "main kept moving; merge again with the same idempotency key"),
		&core.RefMovedDetails{Ref: "main", Attempts: core.MergeCASAttempts, HeadSeq: h})
}

// archiveOverlay archives each new content of a draft's overlay at the
// level of its path under snap, the policy once the merge commits
// (archiveRefs). It returns the items archived, for the reuse check at
// commit (reviveBlobs). When archiving fails, content with no live copy left
// because retention reclaimed it is reported as 410 VERSION_PRUNED naming
// the path and the draft revision (#216), not the internal error archiveRefs
// gives for content that was never stored. The lookup runs only on that
// failure, so a normal merge reads blobs once (tests/iobudget).
func (s *Service) archiveOverlay(ctx context.Context, snap core.PolicySnapshot, ov []overlayRow, d draftRow) ([]archiveItem, error) {
	var ats []blobAt
	for _, o := range ov {
		if o.newBlob != nil {
			ats = append(ats, blobAt{*o.newBlob, snap.LevelOf(o.path)})
		}
	}
	items, err := s.archiveRefs(ctx, s.pool, ats)
	if err == nil {
		return items, nil
	}
	if isPurged(err) {
		return nil, err // hard-deleted, not reclaimed: 410 PURGED with the record
	}
	if perr := s.reclaimedInOverlay(ctx, ov, d); perr != nil {
		return nil, perr
	}
	return nil, err
}

// reclaimedInOverlay returns 410 VERSION_PRUNED for the first overlay path
// whose new content has blobs rows but none of them live (every row
// reclaimed and not purged), else nil.
func (s *Service) reclaimedInOverlay(ctx context.Context, ov []overlayRow, d draftRow) error {
	var raw [][]byte
	for _, o := range ov {
		if o.newBlob != nil {
			raw = append(raw, append([]byte(nil), o.newBlob[:]...))
		}
	}
	if len(raw) == 0 {
		return nil
	}
	rows, err := s.pool.Query(ctx, `SELECT sha256, bool_or(reclaimed_at IS NULL AND purged_at IS NULL) FROM blobs WHERE sha256 = ANY($1) GROUP BY sha256`, raw)
	if err != nil {
		return internal(err, "read blobs")
	}
	alive := map[core.Hash]bool{}
	for rows.Next() {
		var h []byte
		var ok bool
		if err := rows.Scan(&h, &ok); err != nil {
			rows.Close()
			return internal(err, "scan blob")
		}
		alive[mustHash(h)] = ok
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return internal(err, "read blobs")
	}
	for _, o := range ov {
		if o.newBlob == nil {
			continue
		}
		if ok, known := alive[*o.newBlob]; known && !ok {
			return prunedError(&core.VersionPrunedDetails{Path: o.path, Version: draftVersion(d.id, d.rev)}, draftNext(d.id, o.path)...)
		}
	}
	return nil
}

// decisionVersions names the three sides decide reads for draft d merged
// or rebased onto main@target: its base, the target and its revision. Only
// for drafts on main: a stacked draft cannot merge (STACK_NOT_READY) and is
// rebased by followStack, which names its sides itself.
func decisionVersions(d draftRow, target int64) [3]string {
	return [3]string{"main@" + strconv.FormatInt(d.baseSeq, 10), "main@" + strconv.FormatInt(target, 10), draftVersion(d.id, d.rev)}
}

func touchedSince(ctx context.Context, tx q, ids []int64, after, upTo int64) ([]int64, error) {
	rows, err := tx.Query(ctx, `SELECT DISTINCT path_id FROM changeset_files WHERE ref_id = 1 AND seq > $1 AND seq <= $2 AND path_id = ANY($3)`, after, upTo, ids)
	if err != nil {
		return nil, internal(err, "read touched paths")
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, internal(err, "scan touched path")
		}
		out = append(out, id)
	}
	return out, internal(rows.Err(), "read touched paths")
}

// prepareConfigs parses .hum/merge.yaml files the draft changes (6.13) and
// applies D30: a changed retention: section needs admin.
func (s *Service) prepareConfigs(ctx context.Context, c core.Caller, in *mergeInput, h int64) error {
	in.configs = map[int16]*core.HumConfig{}
	in.options = map[int16][][]byte{}
	for _, o := range in.overlay {
		r := repoOf(in.repos, o.path)
		if r == nil || o.path != r.prefix+core.HumConfigFile {
			continue
		}
		if sameContent(o.baseState(), o.state()) {
			// The draft's copy is its base: the merge lands main's copy,
			// whose rules are already current; compiling the draft's copy
			// would write older rules back.
			continue
		}
		var cfg *core.HumConfig
		if o.newBlob != nil {
			b, _, err := s.contentOf(ctx, s.pool, *o.newBlob)
			if err != nil {
				return reclaimedAt(err, o.path, draftVersion(in.d.id, in.d.rev), draftNext(in.d.id, o.path)...)
			}
			if cfg, in.options[r.id], err = s.parseConfig(r.prefix, b); err != nil {
				return err
			}
		}
		in.configs[r.id] = cfg
		cur, err := s.ruleSetAt(ctx, s.pool, *r, h)
		if err != nil {
			return err
		}
		var next []core.RetentionRule
		if cfg != nil {
			next = cfg.Retention
		}
		if !sameRetention(cur.Rules, next) && !hasOp(c, core.OpAdmin) {
			return withDetails(cerrf(apierr.OpForbidden, "changing the retention: section of %s needs an admin key", o.path),
				&core.PathForbiddenDetails{Path: o.path, Need: core.OpAdmin, KeyID: c.KeyID, KeyPaths: c.Paths, KeyOps: c.Ops})
		}
	}
	return nil
}

func sameRetention(a, b []core.RetentionRule) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].Pattern != b[i].Pattern || a[i].KeepVersions != b[i].KeepVersions || a[i].KeepDays != b[i].KeepDays || a[i].Export != b[i].Export {
			return false
		}
	}
	return true
}

func (s *Service) recordMergeConflict(ctx context.Context, c core.Caller, req core.MergeRequest, in mergeInput, h int64, cs []core.Conflict, targetModes map[string]core.Mode) error {
	now := s.now()
	det := &core.ConflictDetails{DraftID: in.d.id, Rev: in.d.rev, BaseSeq: in.d.baseSeq, Against: "main@" + strconv.FormatInt(h, 10), Conflicts: cs}
	next := []string{"hum conflicts " + in.d.id, "hum sync " + in.d.id}
	abandon := in.commit != nil && in.commit.abandon
	newState := core.DraftConflicted
	if abandon {
		newState, next = core.DraftAbandoned, []string{"hum draft restore " + in.d.id}
	}
	if in.commit != nil {
		det.DraftState = newState
	}
	cerrv := withDetails(cerrf(apierr.MergeConflict, "%d file(s) conflict with main@%d", len(cs), h), det)
	cerrv.Next = next
	ids := map[string]int64{}
	var paths []string
	for _, x := range cs {
		ids[x.Path] = in.entries[pathKey(x.Path, false)].id
		paths = append(paths, x.Path)
	}
	err := s.inTx(ctx, func(tx pgx.Tx, st *txState) error {
		// A temporary draft leaves the commit here, kept or abandoned: it is
		// its owner's now, so the key's link to it goes in this transaction
		// (D45) and a later request with the key never reaches it.
		sql := `UPDATE drafts SET state = 4, updated_at = $3, commit_scope = NULL, commit_request = NULL
		  WHERE draft_id = $1 AND rev = $2 AND state IN (1, 4)`
		if abandon {
			sql = `UPDATE drafts SET state = 6, closed_at = $3, updated_at = $3, commit_scope = NULL, commit_request = NULL
			  WHERE draft_id = $1 AND rev = $2 AND state = 1`
		}
		tag, err := tx.Exec(ctx, sql, in.d.id, in.d.rev, now)
		if err != nil {
			return internal(err, "mark draft conflicted")
		}
		if tag.RowsAffected() == 0 {
			return cerrf(apierr.RevMismatch, "draft %s changed during the merge", in.d.id)
		}
		if err := writeConflicts(ctx, tx, in.d.id, in.d.rev, det.Against, cs, ids, targetModes, now); err != nil {
			return err
		}
		// D45: a kept temporary draft announces only the conflict, an
		// abandoned one only its state.
		if !abandon {
			if err := s.emit(ctx, tx, st, c, now, outboxEvent{typ: core.EventDraftConflict, refID: mainRefID, seq: h, draftID: in.d.id, paths: paths,
				payload: map[string]any{"conflict": wConflicts(*det), "next": next}}); err != nil {
				return err
			}
		}
		if in.d.state != newState && (in.commit == nil || abandon) {
			if err := s.emit(ctx, tx, st, c, now, outboxEvent{typ: core.EventDraftStateChanged, refID: mainRefID, draftID: in.d.id, paths: paths,
				payload: draftStatePayload(in.d.id, in.d.state, newState, 0, false)}); err != nil {
				return err
			}
		}
		if err := saveIdem(ctx, tx, req.Idem, nil, cerrv); err != nil {
			return err
		}
		a := auditFor(c, now, in.auditAction(), "draft/"+in.d.id, req.Idem)
		a.Result, a.ErrorCode = core.AuditDenied, string(apierr.MergeConflict)
		a.Detail = map[string]any{"against": det.Against, "conflicts": len(cs)}
		if in.commit != nil {
			a.Detail["draft_state"] = wState(newState)
		}
		_, err = appendAudit(ctx, tx, a)
		return err
	})
	if err != nil {
		return err
	}
	return cerrv
}

func (s *Service) closeUnchanged(ctx context.Context, c core.Caller, req core.MergeRequest, in mergeInput, h int64, res core.MergeResult) error {
	now := s.now()
	return s.inTx(ctx, func(tx pgx.Tx, st *txState) error {
		tag, err := tx.Exec(ctx, `UPDATE drafts SET state = 5, merged_seq = $3, merged_unchanged = true, closed_at = $4, updated_at = $4,
		    commit_scope = NULL, commit_request = NULL
		  WHERE draft_id = $1 AND rev = $2 AND state = 1 AND stacked_on IS NULL`, in.d.id, in.d.rev, h, now)
		if err != nil {
			return internal(err, "close draft")
		}
		if tag.RowsAffected() == 0 {
			return cerrf(apierr.RevMismatch, "draft %s changed during the merge", in.d.id)
		}
		if err := unstackMerged(ctx, tx, in.d.id, h, now); err != nil {
			return err
		}
		if err := s.emit(ctx, tx, st, c, now, outboxEvent{typ: core.EventDraftStateChanged, refID: mainRefID, seq: h, draftID: in.d.id, paths: res.Dropped,
			payload: draftStatePayload(in.d.id, in.d.state, core.DraftMerged, h, true)}); err != nil {
			return err
		}
		if err := saveIdem(ctx, tx, req.Idem, in.reply(res), nil); err != nil {
			return err
		}
		a := auditFor(c, now, in.auditAction(), "main@"+strconv.FormatInt(h, 10), req.Idem)
		a.Result = core.AuditUnchanged
		a.Detail = map[string]any{"draft": in.d.id, "rev": in.d.rev, "unchanged": true}
		_, err = appendAudit(ctx, tx, a)
		return err
	})
}

// commitMerge runs step 10. ok=false means the CAS lost and the caller
// retries.
func (s *Service) commitMerge(ctx context.Context, c core.Caller, req core.MergeRequest, in mergeInput, h, version int64, headHash core.Hash, out []decision, res *core.MergeResult) (bool, error) {
	now := s.now()
	seq := h + 1
	files := make([]core.ChangesetFile, 0, len(out))
	auto := []core.AutoMergedFile{}
	for _, x := range out {
		f := core.ChangesetFile{Path: x.path, Op: opOf(x.cur, x.out), OldBlob: x.cur.blobPtr(), NewBlob: x.out.blobPtr(), MergeKind: x.kind}
		if x.cur.exists {
			f.OldMode = x.cur.mode
		}
		if x.out.exists {
			f.NewMode = x.out.mode
		}
		files = append(files, f)
		if x.kind == core.MergeDiff3 || x.kind == core.MergeAppend {
			auto = append(auto, core.AutoMergedFile{Path: x.path, WithSeq: h, WithRef: "main@" + strconv.FormatInt(h, 10), Strategy: x.strategy})
		}
	}
	sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })
	cs := core.Changeset{Ref: "main", Seq: seq, ParentHash: headHash, Kind: core.ChangesetNormal, Message: in.message,
		By: core.Provenance{Author: c.Principal, AuthorName: c.AuthorName, AuthorEmail: c.AuthorEmail, ActorKind: c.ActorKind, KeyID: c.KeyID,
			AgentSession: c.AgentSession, AgentRuntime: c.AgentRuntime, AgentModel: c.AgentModel, Ticket: in.ticket(c), Labels: c.Labels},
		DraftID: in.d.id, DraftRev: in.d.rev, AutoMergedFiles: len(auto), FileCount: len(files), Files: files, CreatedAt: now}
	cs.Hash = changesetHash(headHash, cs)
	lost := false
	err := s.inTx(ctx, func(tx pgx.Tx, st *txState) error {
		tag, err := tx.Exec(ctx, `UPDATE refs SET head_seq = $1, head_hash = $2, version = version + 1 WHERE ref_id = 1 AND version = $3 AND NOT frozen`,
			seq, cs.Hash[:], version)
		if err != nil {
			return internal(err, "advance main")
		}
		if tag.RowsAffected() == 0 {
			lost = true
			return errCASLost
		}
		// 4.2 step 6 of #118: the policy the precheck archived and checked
		// under must still be current.
		if moved, err := policyMoved(ctx, tx, in.policy.pv); err != nil {
			return err
		} else if moved {
			return withDetails(cerrf(apierr.RefMoved, "the policy changed during the merge; merge again with the same idempotency key"),
				&core.RefMovedDetails{Ref: "main", Attempts: res.Attempts, HeadSeq: h})
		}
		var labels *string
		if len(c.Labels) > 0 {
			b, _ := canonicalJSON(c.Labels)
			l := string(b)
			labels = &l
		}
		if _, err := tx.Exec(ctx, `INSERT INTO changesets (ref_id, seq, hash, parent_hash, kind, message, author, author_name, author_email,
		    on_behalf_of, actor_kind, key_id, agent_session, agent_runtime, agent_model, ticket, labels, draft_id, draft_rev,
		    auto_merged_files, file_count, created_at)
		  VALUES (1, $1, $2, $3, 1, $4, $5, $6, $7, NULL, $8, $9, $10, $11, $12, $13, $14::jsonb, $15, $16, $17, $18, $19)`,
			seq, cs.Hash[:], headHash[:], cs.Message, c.Principal, c.AuthorName, c.AuthorEmail, int16(c.ActorKind), nullStr(c.KeyID),
			nullStr(c.AgentSession), nullStr(c.AgentRuntime), nullStr(c.AgentModel), nullStr(cs.By.Ticket), labels, in.d.id, in.d.rev,
			len(auto), len(files), now); err != nil {
			return internal(err, "insert changeset")
		}
		if err := s.writeLineFiles(ctx, tx, mainRefID, h, seq, in.entries, out); err != nil {
			return err
		}
		tag, err = tx.Exec(ctx, `UPDATE drafts SET state = 5, merged_seq = $3, closed_at = $4, updated_at = $4, commit_scope = NULL, commit_request = NULL
		  WHERE draft_id = $1 AND rev = $2 AND state = 1 AND stacked_on IS NULL`, in.d.id, in.d.rev, seq, now)
		if err != nil {
			return internal(err, "close draft")
		}
		if tag.RowsAffected() == 0 {
			return cerrf(apierr.RevMismatch, "draft %s changed during the merge", in.d.id)
		}
		// 7.6: drafts stacked on this one are now based on main@seq.
		if err := unstackMerged(ctx, tx, in.d.id, seq, now); err != nil {
			return err
		}
		// The reuse check (reviveBlobs) for content this commit references
		// that no other reference vouched for when it was read: the draft's
		// content archived at its path's level (archiveOverlay) and
		// three-way results (decide). Here, after the refs row and the draft
		// rows (this draft, then the drafts stacked on it), and before
		// writePolicy's UPDATE of policy_head. Draft rows first: followStack
		// holds a stacked draft's row while decide archives on the pool, which
		// may wait for a blobs row. policy_head after: ReclaimBlobs holds blobs
		// rows while it waits for policy_head FOR SHARE, so a blobs row lock
		// taken after that UPDATE could deadlock with it.
		reused := mergedReuses(out)
		for _, it := range in.archived {
			reused = append(reused, itemReuse(it))
		}
		if err := s.reviveBlobs(ctx, tx, reused); err != nil {
			return err
		}
		if err := s.recompileConfigs(ctx, tx, in, seq, now); err != nil {
			return err
		}
		if err := s.writePolicy(ctx, tx, st, c, in.policy, seq, now); err != nil {
			return err
		}
		res.Seq, res.ChangesetHash, res.AutoMerged = seq, cs.Hash, auto
		paths := make([]string, len(files))
		for i, f := range files {
			paths[i] = f.Path
		}
		evFiles, trunc := files, false
		if len(evFiles) > core.EventFilesLimit {
			evFiles, trunc = evFiles[:core.EventFilesLimit], true
		}
		if err := s.emit(ctx, tx, st, c, now, outboxEvent{typ: core.EventChangesetMerged, refID: mainRefID, seq: seq, draftID: in.d.id, paths: paths,
			payload: map[string]any{"ref": "main", "seq": seq, "hash": wHash(cs.Hash), "kind": "normal",
				"draft": map[string]any{"id": in.d.id, "rev": in.d.rev}, "prefixes": topPrefixes(paths),
				"files": wChangesetFiles(evFiles), "files_truncated": trunc, "auto_merged": wAutoMergedList(auto)}}); err != nil {
			return err
		}
		if in.commit == nil { // D45: POST /commit announces only changeset.merged
			if err := s.emit(ctx, tx, st, c, now, outboxEvent{typ: core.EventDraftStateChanged, refID: mainRefID, seq: seq, draftID: in.d.id, paths: paths,
				payload: draftStatePayload(in.d.id, in.d.state, core.DraftMerged, seq, false)}); err != nil {
				return err
			}
		}
		if err := saveIdem(ctx, tx, req.Idem, in.reply(*res), nil); err != nil {
			return err
		}
		a := auditFor(c, now, in.auditAction(), "main@"+strconv.FormatInt(seq, 10), req.Idem)
		a.Detail = map[string]any{"draft": in.d.id, "rev": in.d.rev, "files": len(files), "hash": wHash(cs.Hash)}
		_, err = appendAudit(ctx, tx, a)
		return err
	})
	if lost {
		return false, nil
	}
	return err == nil, err
}

// writeLineFiles is the file part of a commit onto a line (7.4 step 10):
// changeset_files rows, path_versions intervals and dir_versions counts for
// refID moving from h to seq. Every interval is closed before any is opened,
// so a rename that only changes case does not trip the live-name index. Used
// by merges, imports onto legacy lines and the import snapshot (12.2).
func (s *Service) writeLineFiles(ctx context.Context, tx q, refID int16, h, seq int64, entries map[string]pathEntry, out []decision) error {
	// No line ever gets purged content (13.9): every content this commit
	// brings onto the line is checked under the purge lock (lockPurges,
	// then blobMetas reads purgedSQL), so a purge
	// either sees this commit (and refuses while main holds it) or this
	// commit sees the purge.
	var brought []core.Hash
	pathOf := map[core.Hash]string{}
	for _, x := range out {
		if x.out.exists && (!x.cur.exists || x.cur.blob != x.out.blob) {
			brought = append(brought, x.out.blob)
			if _, ok := pathOf[x.out.blob]; !ok {
				pathOf[x.out.blob] = x.path
			}
		}
	}
	if err := lockPurges(ctx, tx, brought); err != nil {
		return err
	}
	sizes, err := blobMetas(ctx, tx, outBlobs(out))
	if err != nil {
		return err
	}
	var hits []core.Hash
	hit := map[core.Hash]bool{}
	for _, h := range brought {
		if sizes[h].purged && !hit[h] {
			hit[h] = true
			hits = append(hits, h)
		}
	}
	if err := s.refusePurged(ctx, tx, hits, func(h core.Hash) string { return pathOf[h] }); err != nil {
		return err
	}
	dirDelta := map[string]int{}
	var closed, opened []decision
	for _, x := range out {
		if x.cur.exists {
			closed = append(closed, x)
		}
		if x.out.exists {
			opened = append(opened, x)
		}
		switch {
		case !x.cur.exists && x.out.exists:
			dirDelta[parentDir(x.path)]++
		case x.cur.exists && !x.out.exists:
			dirDelta[parentDir(x.path)]--
		}
	}
	modeOf := func(st fileState) *int16 {
		if !st.exists {
			return nil
		}
		m := int16(st.mode)
		return &m
	}
	err = execMany(ctx, tx, len(out), func(b *pgx.Batch, i int) {
		x := out[i]
		b.Queue(`INSERT INTO changeset_files (ref_id, seq, path_id, op, old_blob, new_blob, old_mode, new_mode, merge_kind)
		  VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`, refID, seq, entries[pathKey(x.path, false)].id, int16(opOf(x.cur, x.out)), hashBytes(x.cur.blobPtr()),
			hashBytes(x.out.blobPtr()), modeOf(x.cur), modeOf(x.out), int16(x.kind))
	}, func(_ int, err error) error { return internal(err, "insert changeset file") })
	if err != nil {
		return err
	}
	err = execMany(ctx, tx, len(closed), func(b *pgx.Batch, i int) {
		b.Queue(`UPDATE path_versions SET to_seq = $4 WHERE ref_id = $1 AND path_id = $2 AND to_seq IS NULL AND from_seq <= $3`,
			refID, entries[pathKey(closed[i].path, false)].id, h, seq)
	}, func(_ int, err error) error { return internal(err, "close file interval") })
	if err != nil {
		return err
	}
	err = execMany(ctx, tx, len(opened), func(b *pgx.Batch, i int) {
		x := opened[i]
		e := entries[pathKey(x.path, false)]
		b.Queue(`INSERT INTO path_versions (ref_id, path_id, from_seq, to_seq, parent_id, name_fold, blob, mode, size)
		  VALUES ($1, $2, $3, NULL, $4, $5, $6, $7, $8)`, refID, e.id, seq, e.parentID, e.fold, x.out.blob[:], int16(x.out.mode), sizes[x.out.blob].size)
	}, func(i int, err error) error {
		if isUniqueViolation(err) {
			return withDetails(cerrf(apierr.CaseCollision, "%s collides with another name in its directory", opened[i].path), &core.CollisionDetails{Path: opened[i].path})
		}
		return internal(err, "open file interval")
	})
	if err != nil {
		return err
	}
	return s.applyDirDeltas(ctx, tx, refID, entries, dirDelta, h, seq)
}

var errCASLost = &core.Error{Code: apierr.RefMoved, Message: "cas lost"}

func outBlobs(ds []decision) []core.Hash {
	var out []core.Hash
	for _, d := range ds {
		if d.out.exists {
			out = append(out, d.out.blob)
		}
	}
	return out
}

// applyDirDeltas updates dir_versions deepest-first: a directory's
// live_children counts its live files and live subdirectories. Within one
// depth the ones that lose children go first: a directory renamed only by
// case must be closed before the new name opens (dir_versions is unique on
// the folded name).
func (s *Service) applyDirDeltas(ctx context.Context, tx q, refID int16, entries map[string]pathEntry, delta map[string]int, h, seq int64) error {
	for len(delta) > 0 {
		// Working on a directory only changes its parent, one level up, so
		// the directories of one depth are independent of each other.
		dep := -1
		for d := range delta {
			dep = max(dep, depthOf(d))
		}
		var level []string
		for d, n := range delta {
			if depthOf(d) != dep {
				continue
			}
			if d == "/" || n == 0 {
				delete(delta, d)
				continue
			}
			level = append(level, d)
		}
		slices.SortFunc(level, func(a, b string) int {
			if la, lb := delta[a] < 0, delta[b] < 0; la != lb {
				if la {
					return -1
				}
				return 1
			}
			return strings.Compare(a, b)
		})
		es := make([]pathEntry, len(level))
		ids := make([]int64, len(level))
		for i, dir := range level {
			e, ok := entries[pathKey(dir, true)]
			if !ok {
				id, err := s.dirIDOf(ctx, tx, dir)
				if err != nil {
					return err
				}
				var pid int64
				var fold string
				if err := tx.QueryRow(ctx, `SELECT parent_id, name_fold FROM paths WHERE path_id = $1`, id).Scan(&pid, &fold); err != nil {
					return internal(err, "read directory")
				}
				e = pathEntry{id: id, parentID: pid, fold: fold, dir: true}
			}
			es[i], ids[i] = e, e.id
		}
		olds, err := liveChildren(ctx, tx, refID, ids)
		if err != nil {
			return err
		}
		// close or open one interval of level[at]
		type step struct {
			at   int
			open int // live children of the interval to open, 0 = close
		}
		var steps []step
		for i, dir := range level {
			old, had := olds[ids[i]]
			n := max(old+delta[dir], 0)
			delete(delta, dir)
			if had {
				steps = append(steps, step{at: i})
			}
			if n > 0 {
				steps = append(steps, step{at: i, open: n})
			}
			wasLive, isLive := had && old > 0, n > 0
			if wasLive != isLive {
				if isLive {
					delta[parentDir(dir)]++
				} else {
					delta[parentDir(dir)]--
				}
			}
		}
		err = execMany(ctx, tx, len(steps), func(b *pgx.Batch, i int) {
			e, n := es[steps[i].at], steps[i].open
			if n == 0 {
				b.Queue(`UPDATE dir_versions SET to_seq = $3 WHERE ref_id = $1 AND dir_id = $2 AND to_seq IS NULL`, refID, e.id, seq)
				return
			}
			b.Queue(`INSERT INTO dir_versions (ref_id, dir_id, from_seq, to_seq, parent_id, name_fold, live_children)
			  VALUES ($1, $2, $3, NULL, $4, $5, $6)`, refID, e.id, seq, e.parentID, e.fold, n)
		}, func(i int, err error) error {
			if steps[i].open == 0 {
				return internal(err, "close directory interval")
			}
			if isUniqueViolation(err) {
				dir := level[steps[i].at]
				return withDetails(cerrf(apierr.CaseCollision, "directory %s collides with another name", dir), &core.CollisionDetails{Path: dir + "/"})
			}
			return internal(err, "open directory interval")
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// liveChildren reads the open interval of each directory; one without an
// open interval is absent.
func liveChildren(ctx context.Context, tx q, refID int16, ids []int64) (map[int64]int, error) {
	out := make(map[int64]int, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := tx.Query(ctx, `SELECT dir_id, live_children FROM dir_versions WHERE ref_id = $1 AND dir_id = ANY($2) AND to_seq IS NULL`, refID, ids)
	if err != nil {
		return nil, internal(err, "read directory interval")
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var n int
		if err := rows.Scan(&id, &n); err != nil {
			return nil, internal(err, "read directory interval")
		}
		out[id] = n
	}
	return out, internal(rows.Err(), "read directory interval")
}

// recompileConfigs rewrites merge_rules and retention rule sets of repos
// whose .hum/merge.yaml this merge changed (7.4 recompileRules).
func (s *Service) recompileConfigs(ctx context.Context, tx q, in mergeInput, seq int64, now time.Time) error {
	for repoID, cfg := range in.configs {
		if _, err := tx.Exec(ctx, `DELETE FROM merge_rules WHERE repo_id = $1`, repoID); err != nil {
			return internal(err, "clear merge rules")
		}
		var ret []core.RetentionRule
		if cfg != nil {
			for i, r := range cfg.MergeRules {
				var opts *string
				if o := in.options[repoID]; i < len(o) && o[i] != nil {
					v := string(o[i])
					opts = &v
				}
				if _, err := tx.Exec(ctx, `INSERT INTO merge_rules (repo_id, ord, pattern, strategy, allow_auto_merge, source_seq, options) VALUES ($1, $2, $3, $4, $5, $6, $7::jsonb)`,
					repoID, i+1, r.Pattern, int16(r.Strategy), r.AllowAutoMerge, seq, opts); err != nil {
					return internal(err, "write merge rule")
				}
			}
			ret = cfg.Retention
		}
		var r repoRow
		for _, x := range in.repos {
			if x.id == repoID {
				r = x
			}
		}
		cur, err := s.ruleSetAt(ctx, tx, r, seq-1)
		if err != nil {
			return err
		}
		if sameRetention(cur.Rules, ret) {
			continue
		}
		if _, err := tx.Exec(ctx, `INSERT INTO retention_rule_sets (repo_id, source_seq, rule_count, created_at) VALUES ($1, $2, $3, $4)`,
			repoID, seq, len(ret), now); err != nil {
			return internal(err, "write retention rule set")
		}
		for _, rr := range ret {
			var kv, kd *int
			if rr.KeepVersions > 0 {
				kv = &rr.KeepVersions
			}
			if rr.KeepDays > 0 {
				kd = &rr.KeepDays
			}
			if _, err := tx.Exec(ctx, `INSERT INTO retention_rules (repo_id, source_seq, ord, pattern, keep_versions, keep_days, export_mode)
			  VALUES ($1, $2, $3, $4, $5, $6, $7)`, repoID, seq, rr.Ord, rr.Pattern, kv, kd, int16(rr.Export)); err != nil {
				return internal(err, "write retention rule")
			}
		}
	}
	return nil
}

// ---------- rebase and resolve (7.5) ----------

func (s *Service) Rebase(ctx context.Context, c core.Caller, req core.RebaseRequest) (core.WriteChangesResult, error) {
	var res core.WriteChangesResult
	if err := denied(auth.CheckOp(scopeOf(c), auth.OpWrite)); err != nil {
		return res, err
	}
	d, err := s.loadDraft(ctx, s.pool, req.DraftID, false)
	if err != nil {
		return res, err
	}
	if ok, err := s.ownsDraft(ctx, s.pool, c, d); err != nil {
		return res, err
	} else if !ok {
		return res, cerrf(apierr.OpForbidden, "draft %s belongs to %s", d.id, d.owner)
	}
	if !live(d.state) {
		return res, closedErr(d)
	}
	if err := refuseInFlight(d); err != nil {
		return res, err
	}
	if req.ExpectedRev != d.rev {
		return res, withDetails(cerrf(apierr.RevMismatch, "draft %s is at rev %d, not %d", d.id, d.rev, req.ExpectedRev),
			&core.RevMismatchDetails{DraftID: d.id, Expected: req.ExpectedRev, Current: d.rev})
	}
	if d.stackedOn != "" {
		// 7.6: a stacked draft "rebases" by following the draft below.
		if req.To != "" && req.To != "draft/"+d.stackedOn {
			return res, cerrf(apierr.InvalidArgument, "draft %s is stacked on %s; it follows that draft and takes no other rebase target", d.id, d.stackedOn)
		}
		fr, err := s.followStack(ctx, c, d.id, req.Idem, req.ExpectedRev)
		if err != nil {
			return res, err
		}
		res = fr.result(d.id).(core.WriteChangesResult)
		if res.Active, err = s.activeChanges(ctx, s.pool, c, fr.paths, d.id); err != nil {
			return res, err
		}
		if ce := fr.conflictErr(d.id); ce != nil {
			return res, ce
		}
		return res, nil
	}
	_, head, err := s.refByName(ctx, s.pool, "main")
	if err != nil {
		return res, err
	}
	to := head.HeadSeq
	switch {
	case req.To == "" || req.To == "main":
	case strings.HasPrefix(req.To, "main@"):
		n, err := strconv.ParseInt(strings.TrimPrefix(req.To, "main@"), 10, 64)
		if err != nil || n > head.HeadSeq {
			return res, cerrf(apierr.InvalidArgument, "%q is not a version of main", req.To)
		}
		to = n
	default:
		return res, cerrf(apierr.InvalidArgument, "rebase target %q is not supported in v0.1", req.To)
	}
	if to < d.baseSeq {
		return res, cerrf(apierr.InvalidArgument, "cannot rebase main@%d back to main@%d", d.baseSeq, to)
	}
	ov, err := s.draftOverlay(ctx, s.pool, d, 0, "")
	if err != nil {
		return res, err
	}
	repos, err := s.loadRepos(ctx, s.pool)
	if err != nil {
		return res, err
	}
	rules, err := s.rulesFor(ctx, s.pool)
	if err != nil {
		return res, err
	}
	ids := make([]int64, len(ov))
	for i, o := range ov {
		ids[i] = o.pathID
	}
	cur, err := lineStates(ctx, s.pool, d.refID, to, ids)
	if err != nil {
		return res, err
	}
	// An explicit old target (main@N) is not protected; a path pruned there
	// cannot be rebased onto (G4). rebaseDraft does not list VERSION_PRUNED
	// in the contract, so this is a bad target, not a 410.
	for _, o := range ov {
		if cur[o.pathID].pruned != nil {
			oldest, err := oldestKept(ctx, s.pool, d.refID, "main", o.pathID)
			if err != nil {
				return res, err
			}
			return res, cerrf(apierr.InvalidArgument, "cannot rebase onto main@%d: %s was pruned there by retention (oldest kept %s); rebase onto main", to, o.path, oldest)
		}
	}
	var ds []decision
	for _, o := range ov {
		x, err := s.decide(ctx, ruleOf(repos, rules, o.path), decision{path: o.path, pathID: o.pathID, base: o.baseState(), cur: cur[o.pathID], mine: o.state(),
			versions: decisionVersions(d, to)})
		if err != nil {
			return res, err
		}
		ds = append(ds, x)
	}
	against := "main@" + strconv.FormatInt(to, 10)
	now := s.now()
	var conflictErr error
	err = s.inTx(ctx, func(tx pgx.Tx, st *txState) error {
		dl, err := s.loadDraft(ctx, tx, d.id, true)
		if err != nil {
			return err
		}
		if dl.rev != d.rev || !live(dl.state) {
			return withDetails(cerrf(apierr.RevMismatch, "draft %s changed during the rebase", d.id),
				&core.RevMismatchDetails{DraftID: d.id, Expected: d.rev, Current: dl.rev})
		}
		rev := d.rev + 1
		var cs []core.Conflict
		ids := map[string]int64{}
		modes := map[string]core.Mode{}
		var changed []core.DraftFile
		var paths []string
		for _, x := range ds {
			paths = append(paths, x.path)
			if x.conflict != nil {
				cf := *x.conflict
				if cf.TargetChanges, err = targetChanges(ctx, tx, d.refID, x.pathID, d.baseSeq, to); err != nil {
					return err
				}
				cs = append(cs, cf)
				ids[x.path] = x.pathID
				if x.cur.exists {
					modes[x.path] = x.cur.mode
				}
				continue
			}
			o := overlayRow{pathID: x.pathID, path: x.path, baseBlob: x.cur.blobPtr(), newBlob: x.out.blobPtr(), rev: rev}
			if x.cur.exists {
				o.baseMode = x.cur.mode
			}
			if x.out.exists {
				o.newMode = x.out.mode
			}
			if err := putDraftFile(ctx, tx, d.id, o, x.drop); err != nil {
				return err
			}
			if !x.drop {
				changed = append(changed, o.draftFile())
			}
			if x.kind == core.MergeDiff3 || x.kind == core.MergeAppend {
				res.AutoMerged = append(res.AutoMerged, core.AutoMergedFile{Path: x.path, WithSeq: to, WithRef: against, Strategy: x.strategy})
			}
		}
		// Three-way results decide archived before the transaction.
		if err := s.reviveBlobs(ctx, tx, mergedReuses(ds)); err != nil {
			return err
		}
		if err := writeConflicts(ctx, tx, d.id, rev, against, cs, ids, modes, now); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE drafts SET base_seq = $2 WHERE draft_id = $1`, d.id, to); err != nil {
			return internal(err, "move base")
		}
		d.baseSeq = to
		if err := s.addRevision(ctx, tx, d, rev, core.RevRebase, c, to, "", req.Idem, now); err != nil {
			return err
		}
		state := core.DraftOpen
		if len(cs) > 0 {
			state = core.DraftConflicted
		}
		if err := s.touchDraft(ctx, tx, d.id, rev, state, now); err != nil {
			return err
		}
		res.DraftID, res.Rev, res.State, res.Changed = d.id, rev, state, changed
		if res.Changed == nil {
			res.Changed = []core.DraftFile{}
		}
		if res.AutoMerged == nil {
			res.AutoMerged = []core.AutoMergedFile{}
		}
		if res.Active, err = s.activeChanges(ctx, tx, c, paths, d.id); err != nil {
			return err
		}
		if err := s.emit(ctx, tx, st, c, now, outboxEvent{typ: core.EventDraftRevised, refID: d.refID, draftID: d.id, paths: paths,
			payload: map[string]any{"draft_id": d.id, "rev": rev, "kind": wRevKind(core.RevRebase), "paths": nonNilStrings(paths)}}); err != nil {
			return err
		}
		var outcome any = res
		if len(cs) > 0 {
			sort.Slice(cs, func(i, j int) bool { return cs[i].Path < cs[j].Path })
			det := &core.ConflictDetails{DraftID: d.id, Rev: rev, BaseSeq: to, Against: against, Conflicts: cs}
			ce := withDetails(cerrf(apierr.MergeConflict, "%d file(s) conflict with %s", len(cs), against), det)
			ce.Next = []string{"hum conflicts " + d.id, "hum resolve " + d.id}
			conflictErr, outcome = ce, nil
			if err := s.emit(ctx, tx, st, c, now, outboxEvent{typ: core.EventDraftConflict, refID: d.refID, seq: to, draftID: d.id, paths: paths,
				payload: map[string]any{"conflict": wConflicts(*det), "next": ce.Next}}); err != nil {
				return err
			}
		}
		if state != dl.state {
			if err := s.emit(ctx, tx, st, c, now, outboxEvent{typ: core.EventDraftStateChanged, refID: d.refID, draftID: d.id, paths: paths,
				payload: draftStatePayload(d.id, dl.state, state, 0, false)}); err != nil {
				return err
			}
		}
		if err := saveIdem(ctx, tx, req.Idem, outcome, conflictErr); err != nil {
			return err
		}
		a := auditFor(c, now, "draft.rebase", "draft/"+d.id, req.Idem)
		a.Detail = map[string]any{"rev": rev, "to": against, "conflicts": len(cs)}
		_, err = appendAudit(ctx, tx, a)
		return err
	})
	if err != nil {
		return core.WriteChangesResult{}, err
	}
	if conflictErr != nil {
		return res, conflictErr
	}
	return res, nil
}

func (s *Service) Resolve(ctx context.Context, c core.Caller, req core.ResolveRequest) (core.WriteChangesResult, error) {
	var res core.WriteChangesResult
	if len(req.Resolutions) == 0 {
		return res, cerr(apierr.InvalidArgument, "no resolutions")
	}
	paths := make([]string, len(req.Resolutions))
	for i, r := range req.Resolutions {
		p, err := normPath(r.Path, false)
		if err != nil {
			return res, err
		}
		paths[i] = p
	}
	if err := needWrite(c, paths...); err != nil {
		return res, err
	}
	// Content is archived at the level of its path (13.4, 4.3 of #130).
	snap, err := s.Policy(ctx)
	if err != nil {
		return res, err
	}
	if err := s.checkWrites(c, snap, paths...); err != nil {
		return res, err
	}
	levels := make([]core.Level, len(paths))
	for i, p := range paths {
		levels[i] = snap.LevelOf(p)
	}
	inline := map[int]core.Hash{}
	for i, r := range req.Resolutions {
		if r.Take == core.TakeContent && r.Content != nil {
			h, _, err := s.putBlob(ctx, s.pool, r.Content, levels[i])
			if err != nil {
				return res, err
			}
			inline[i] = h
		}
	}
	now := s.now()
	err = s.inTx(ctx, func(tx pgx.Tx, st *txState) error {
		d, err := s.loadDraft(ctx, tx, req.DraftID, true)
		if err != nil {
			return err
		}
		if ok, err := s.ownsDraft(ctx, tx, c, d); err != nil {
			return err
		} else if !ok {
			return cerrf(apierr.OpForbidden, "draft %s belongs to %s", d.id, d.owner)
		}
		if !live(d.state) {
			return closedErr(d)
		}
		if err := refuseInFlight(d); err != nil {
			return err
		}
		if req.ExpectedRev != d.rev {
			return withDetails(cerrf(apierr.RevMismatch, "draft %s is at rev %d, not %d", d.id, d.rev, req.ExpectedRev),
				&core.RevMismatchDetails{DraftID: d.id, Expected: req.ExpectedRev, Current: d.rev})
		}
		conf, err := conflictPaths(ctx, tx, d.id)
		if err != nil {
			return err
		}
		v, err := s.openView(ctx, tx, c, "draft/"+d.id)
		if err != nil {
			return err
		}
		line, err := func() (map[int64]fileState, error) {
			var ids []int64
			for _, p := range paths {
				if cr, ok := conf[p]; ok {
					ids = append(ids, cr.pathID)
				}
			}
			return s.belowStates(ctx, tx, v, d, ids)
		}()
		if err != nil {
			return err
		}
		rev := d.rev + 1
		var changed []core.DraftFile
		// Reused content is checked once, after the loop, in one ordered
		// lock pass (reviveBlobs), and uploads are archived after it.
		var reused []reuse
		var promote []blobAt
		for i, r := range req.Resolutions {
			p := paths[i]
			cr, ok := conf[p]
			if !ok {
				return cerrf(apierr.InvalidArgument, "%s has no unresolved conflict", p)
			}
			target := cr.targetState()
			mine := fileState{}
			if o, ok := v.byPath[p]; ok {
				mine = o.state()
			}
			var nw fileState
			switch r.Take {
			case core.TakeDraft:
				nw = mine
			case core.TakeTarget:
				nw = target
			case core.TakeContent:
				mode := core.ModeFile
				if mine.exists {
					mode = mine.mode
				} else if target.exists {
					mode = target.mode
				}
				switch {
				case r.Content != nil:
					nw = fileState{exists: true, blob: inline[i], mode: mode}
					reused = append(reused, contentReuse(blobAt{inline[i], levels[i]}, r.Content))
				case r.NewBlob != nil:
					at := blobAt{*r.NewBlob, levels[i]}
					have, err := s.availableBlobs(ctx, tx, d.id, []blobAt{at})
					if err != nil {
						return err
					}
					if !have[at] {
						return withDetails(cerrf(apierr.BlobMissing, "content for %s has not been uploaded", p),
							&core.BlobMissingDetails{Missing: []core.UploadProbe{{Path: p, SHA256: *r.NewBlob}}})
					}
					promote = append(promote, at)
					reused = append(reused, reuse{at: at, uploadOf: d.id})
					nw = fileState{exists: true, blob: *r.NewBlob, mode: mode}
				case r.CopyFrom != nil:
					src, cp, err := s.copySource(ctx, tx, c, *r.CopyFrom)
					if err != nil {
						return err
					}
					cp.at.lv = levels[i]
					reused = append(reused, cp)
					if err := s.copyLevel(c, snap, p, levels[i], *r.CopyFrom); err != nil {
						return err
					}
					nw = src
				default:
					return cerrf(apierr.InvalidArgument, "take=content for %s needs content, new_blob or copy_from", p)
				}
			default:
				return cerrf(apierr.InvalidArgument, "take must be draft, target or content")
			}
			o := overlayRow{pathID: cr.pathID, path: p, baseBlob: target.blobPtr(), newBlob: nw.blobPtr(), rev: rev}
			if target.exists {
				o.baseMode = target.mode
			}
			if nw.exists {
				o.newMode = nw.mode
			}
			if err := putDraftFile(ctx, tx, d.id, o, !target.exists && !nw.exists && !line[cr.pathID].exists); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `DELETE FROM draft_conflicts WHERE draft_id = $1 AND path_id = $2`, d.id, cr.pathID); err != nil {
				return internal(err, "clear conflict")
			}
			changed = append(changed, o.draftFile())
		}
		if err := s.reviveBlobs(ctx, tx, reused); err != nil {
			return err
		}
		if err := s.promoteUploads(ctx, tx, d.id, promote); err != nil {
			return err
		}
		if err := s.addRevision(ctx, tx, d, rev, core.RevResolve, c, d.baseSeq, "", req.Idem, now); err != nil {
			return err
		}
		state := d.state
		if len(conf) == len(req.Resolutions) {
			state = core.DraftOpen
		}
		if err := s.touchDraft(ctx, tx, d.id, rev, state, now); err != nil {
			return err
		}
		res = core.WriteChangesResult{DraftID: d.id, Rev: rev, State: state, Changed: changed, AutoMerged: []core.AutoMergedFile{}}
		if res.Active, err = s.activeChanges(ctx, tx, c, paths, d.id); err != nil {
			return err
		}
		if err := s.emit(ctx, tx, st, c, now, outboxEvent{typ: core.EventDraftRevised, refID: d.refID, draftID: d.id, paths: paths,
			payload: map[string]any{"draft_id": d.id, "rev": rev, "kind": wRevKind(core.RevResolve), "paths": paths}}); err != nil {
			return err
		}
		if state != d.state {
			if err := s.emit(ctx, tx, st, c, now, outboxEvent{typ: core.EventDraftStateChanged, refID: d.refID, draftID: d.id, paths: paths,
				payload: draftStatePayload(d.id, d.state, state, 0, false)}); err != nil {
				return err
			}
		}
		if err := saveIdem(ctx, tx, req.Idem, res, nil); err != nil {
			return err
		}
		a := auditFor(c, now, "draft.resolve", "draft/"+d.id, req.Idem)
		a.Detail = map[string]any{"rev": rev, "files": len(paths)}
		_, err = appendAudit(ctx, tx, a)
		return err
	})
	return res, err
}
