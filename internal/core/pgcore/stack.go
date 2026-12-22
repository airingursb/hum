package pgcore

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

// Stacked drafts (7.6). A draft B stacked on A sees A's current view with
// its own changes on top. B's draft_files rows keep base_blob = what A's
// view had when B last caught up; "following" A re-runs the three-way step
// for every row whose base no longer matches A's view.

// draftView builds the view of draft d at rev (0 = current).
func (s *Service) draftView(ctx context.Context, tx q, rv core.ResolvedVersion, d draftRow, rev int) (*view, error) {
	return s.draftViewAt(ctx, tx, rv, d, rev, 1)
}

func (s *Service) draftViewAt(ctx context.Context, tx q, rv core.ResolvedVersion, d draftRow, rev, depth int) (*view, error) {
	ov, err := s.draftOverlay(ctx, tx, d, rev, "")
	if err != nil {
		return nil, err
	}
	v := &view{rv: rv, draft: &d, overlay: map[int64]overlayRow{}, byPath: map[string]overlayRow{}, own: map[string]overlayRow{}}
	for _, o := range ov {
		v.own[o.path] = o
	}
	if d.stackedOn == "" {
		for _, o := range ov {
			v.overlay[o.pathID], v.byPath[o.path] = o, o
		}
		return v, nil
	}
	if depth >= core.MaxStackDepth+1 {
		return nil, internal(fmt.Errorf("draft %s: stack deeper than %d", d.id, core.MaxStackDepth), "read stacked draft")
	}
	p, err := s.loadDraft(ctx, tx, d.stackedOn, false)
	if err != nil {
		return nil, err
	}
	prv := core.ResolvedVersion{Requested: "draft/" + p.id, Kind: core.VersionDraft, Ref: rv.Ref, RefID: p.refID, Seq: p.baseSeq, DraftID: p.id, DraftRev: p.rev}
	below, err := s.draftViewAt(ctx, tx, prv, p, 0, depth+1)
	if err != nil {
		return nil, err
	}
	v.below = below
	v.rv.RefID, v.rv.Seq = below.rv.RefID, below.rv.Seq
	for path, o := range below.byPath {
		v.byPath[path] = o
	}
	for _, o := range ov {
		v.byPath[o.path] = o
	}
	// The composite rows' bases are the line version the stack sits on, so
	// tree listings and file counts stay right.
	ids := make([]int64, 0, len(v.byPath))
	for _, o := range v.byPath {
		ids = append(ids, o.pathID)
	}
	line, err := lineStates(ctx, tx, v.rv.RefID, v.rv.Seq, ids)
	if err != nil {
		return nil, err
	}
	for path, o := range v.byPath {
		b := line[o.pathID]
		o.baseBlob, o.baseMode = b.blobPtr(), 0
		if b.exists {
			o.baseMode = b.mode
		}
		v.byPath[path], v.overlay[o.pathID] = o, o
	}
	return v, nil
}

// belowStates is what a draft's new rows are based on: the view of the
// draft below for a stacked draft, else the line at the draft's base.
// It is only called for live drafts, whose bases the prune job keeps.
func (s *Service) belowStates(ctx context.Context, tx q, v *view, d draftRow, ids []int64) (map[int64]fileState, error) {
	var out map[int64]fileState
	var err error
	if v.below != nil {
		out, err = v.below.states(ctx, tx, ids)
	} else {
		out, err = lineStates(ctx, tx, d.refID, d.baseSeq, ids)
	}
	if err != nil {
		return nil, err
	}
	return out, failIfPruned(out, "draft base")
}

// stackDepth counts the layers of d (1 = based on the line).
func (s *Service) stackDepth(ctx context.Context, tx q, d draftRow) (int, error) {
	n := 1
	for d.stackedOn != "" {
		if n > core.MaxStackDepth {
			break
		}
		p, err := s.loadDraft(ctx, tx, d.stackedOn, false)
		if err != nil {
			return 0, err
		}
		d, n = p, n+1
	}
	return n, nil
}

func stackNotReady(d, below draftRow) error {
	e := withDetails(cerrf(apierr.StackNotReady, "draft %s is stacked on %s, which is %s and not merged yet", d.id, below.id, wState(below.state)),
		&core.StackDetails{DraftID: d.id, StackedOn: below.id, Below: below.state})
	return e
}

// followResult is what one follow did.
type followResult struct {
	stacked   bool
	fromRev   int
	toRev     int
	state     core.DraftState
	changed   []core.DraftFile
	auto      []core.AutoMergedFile
	paths     []string
	conflicts *core.ConflictDetails // set when the draft has conflicts afterwards
}

// followStack brings stacked draft id up to date with the draft below it
// (7.6 "跟上底下的草稿", steps 2-4), in its own transaction. Rows whose
// base still matches the view below are left alone; a conflict whose target
// is still what the draft below has is not recomputed. A follow_stack
// revision is written only when a row changed. An explicit rebase passes
// expectRev >= 0 and its idempotency key, and its outcome and audit row are
// saved here; a follow before a write passes -1.
//
// Lock order. followStack locks only the stacked draft (B) FOR UPDATE; the
// draft below (A) and its view are read without a lock, so a follow never
// waits on A's row while holding B's. The transactions that lock both lock
// A first: a merge of A updates A and then the drafts stacked on it
// (unstackMerged), an abandon or expiry locks A and then them
// (unstackChildren, ExpireDrafts). The global locks come after every draft
// row: audit_chain_head (appendAudit), then the outbox lock, taken at
// commit (flushOutbox). So the order everywhere is refs, the draft below,
// the drafts stacked on it, audit_chain_head, outbox; the
// TestStackLockOrder tests run the pairs concurrently.
func (s *Service) followStack(ctx context.Context, c core.Caller, id string, idem *core.Idempotency, expectRev int) (followResult, error) {
	explicit := expectRev >= 0
	var fr followResult
	now := s.now()
	err := s.inTx(ctx, func(tx pgx.Tx, st *txState) error {
		d, err := s.loadDraft(ctx, tx, id, true)
		if err != nil {
			return err
		}
		fr = followResult{fromRev: d.rev, toRev: d.rev, state: d.state, changed: []core.DraftFile{}, auto: []core.AutoMergedFile{}}
		if explicit && d.rev != expectRev {
			return withDetails(cerrf(apierr.RevMismatch, "draft %s is at rev %d, not %d", d.id, d.rev, expectRev),
				&core.RevMismatchDetails{DraftID: d.id, Expected: expectRev, Current: d.rev})
		}
		if d.stackedOn == "" || !live(d.state) {
			return nil
		}
		if ok, err := s.ownsDraft(ctx, tx, c, d); err != nil || !ok {
			return err
		}
		fr.stacked = true
		name, err := s.refName(ctx, tx, d.refID)
		if err != nil {
			return err
		}
		v, err := s.draftView(ctx, tx, core.ResolvedVersion{Kind: core.VersionDraft, Ref: name, RefID: d.refID, Seq: d.baseSeq, DraftID: d.id, DraftRev: d.rev}, d, 0)
		if err != nil {
			return err
		}
		below := v.below
		p := *below.draft
		var ids []int64
		for _, o := range v.own {
			ids = append(ids, o.pathID)
		}
		cur, err := below.states(ctx, tx, ids)
		if err == nil {
			err = failIfPruned(cur, "draft below")
		}
		if err != nil {
			return err
		}
		conf, err := conflictPaths(ctx, tx, d.id)
		if err != nil {
			return err
		}
		repos, err := s.loadRepos(ctx, tx)
		if err != nil {
			return err
		}
		rules, err := s.rulesFor(ctx, tx)
		if err != nil {
			return err
		}
		var own []overlayRow
		for _, o := range v.own {
			own = append(own, o)
		}
		sort.Slice(own, func(i, j int) bool { return own[i].path < own[j].path })
		against := "draft/" + p.id + "@r" + strconv.Itoa(p.rev)
		rev := d.rev + 1
		var cs []core.Conflict
		var clear []int64
		cids, modes := map[string]int64{}, map[string]core.Mode{}
		var rows []overlayRow
		var drops []bool
		var decided []decision
		for _, o := range own {
			now := cur[o.pathID]
			if now.same(o.baseState()) {
				continue
			}
			if cr, ok := conf[o.path]; ok && cr.targetState().same(now) {
				continue
			}
			x, err := s.decide(ctx, pathStrategy(repos, rules, o.path), decision{path: o.path, pathID: o.pathID, base: o.baseState(), cur: now, mine: o.state(),
				versions: [3]string{draftVersion(d.stackedOn, d.stackedRev), against, draftVersion(d.id, d.rev)}})
			if err != nil {
				return err
			}
			decided = append(decided, x)
			clear = append(clear, o.pathID)
			fr.paths = append(fr.paths, o.path)
			if x.conflict != nil {
				cs = append(cs, *x.conflict)
				cids[o.path] = o.pathID
				if now.exists {
					modes[o.path] = now.mode
				}
				continue
			}
			n := overlayRow{pathID: o.pathID, path: o.path, baseBlob: now.blobPtr(), newBlob: x.out.blobPtr(), rev: rev}
			if now.exists {
				n.baseMode = now.mode
			}
			if x.out.exists {
				n.newMode = x.out.mode
			}
			rows, drops = append(rows, n), append(drops, x.drop)
			if !x.drop {
				fr.changed = append(fr.changed, n.draftFile())
			}
			if x.kind == core.MergeDiff3 || x.kind == core.MergeAppend {
				fr.auto = append(fr.auto, core.AutoMergedFile{Path: o.path, WithRef: against, Strategy: x.strategy})
			}
		}
		if len(rows) == 0 {
			rev = d.rev
		}
		// Three-way results decide archived (on the pool, while this holds
		// the stacked draft's row: no holder of a blobs row lock waits on a
		// draft row it does not already hold, so that cannot deadlock).
		if err := s.reviveBlobs(ctx, tx, mergedReuses(decided)); err != nil {
			return err
		}
		for i, n := range rows {
			if err := putDraftFile(ctx, tx, d.id, n, drops[i]); err != nil {
				return err
			}
		}
		if len(clear) > 0 {
			if _, err := tx.Exec(ctx, `DELETE FROM draft_conflicts WHERE draft_id = $1 AND path_id = ANY($2)`, d.id, clear); err != nil {
				return internal(err, "clear conflicts")
			}
		}
		if err := insertConflicts(ctx, tx, d.id, rev, against, cs, cids, modes, now); err != nil {
			return err
		}
		var left int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM draft_conflicts WHERE draft_id = $1`, d.id).Scan(&left); err != nil {
			return internal(err, "count conflicts")
		}
		state := core.DraftOpen
		if left > 0 {
			state = core.DraftConflicted
		}
		if rev != d.rev {
			if err := s.addRevision(ctx, tx, d, rev, core.RevFollowStack, c, below.rv.Seq, "", idem, now); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE drafts SET rev = $2, state = $3, stacked_on_rev = $4, base_seq = $5, ref_id = $6, updated_at = $7 WHERE draft_id = $1`,
			d.id, rev, int16(state), p.rev, below.rv.Seq, below.rv.RefID, now); err != nil {
			return internal(err, "follow draft below")
		}
		if explicit || rev != d.rev || len(cs) > 0 {
			if _, err := tx.Exec(ctx, `UPDATE drafts SET last_active_at = $2, expires_at = $3 WHERE draft_id = $1`, d.id, now, now.Add(core.DraftTTL)); err != nil {
				return internal(err, "touch draft")
			}
		}
		fr.toRev, fr.state = rev, state
		if left > 0 {
			if fr.conflicts, err = s.loadConflicts(ctx, tx, draftRow{id: d.id, rev: rev, baseSeq: below.rv.Seq}); err != nil {
				return err
			}
		}
		if rev != d.rev {
			if err := s.emit(ctx, tx, st, c, now, outboxEvent{typ: core.EventDraftRevised, refID: d.refID, draftID: d.id, paths: fr.paths,
				payload: map[string]any{"draft_id": d.id, "rev": rev, "kind": wRevKind(core.RevFollowStack), "paths": nonNilStrings(fr.paths)}}); err != nil {
				return err
			}
		}
		if len(cs) > 0 {
			next := []string{"hum conflicts " + d.id, "hum resolve " + d.id}
			if err := s.emit(ctx, tx, st, c, now, outboxEvent{typ: core.EventDraftConflict, refID: d.refID, seq: below.rv.Seq, draftID: d.id, paths: fr.paths,
				payload: map[string]any{"conflict": wConflicts(*fr.conflicts), "next": next}}); err != nil {
				return err
			}
		}
		if state != d.state {
			if err := s.emit(ctx, tx, st, c, now, outboxEvent{typ: core.EventDraftStateChanged, refID: d.refID, draftID: d.id, paths: fr.paths,
				payload: draftStatePayload(d.id, d.state, state, 0, false)}); err != nil {
				return err
			}
		}
		if explicit {
			outcome, cerrv := fr.result(d.id), fr.conflictErr(d.id)
			if cerrv != nil {
				outcome = nil
			}
			if err := saveIdem(ctx, tx, idem, outcome, cerrv); err != nil {
				return err
			}
		}
		if explicit || rev != d.rev || len(cs) > 0 {
			a := auditFor(c, now, "draft.follow", "draft/"+d.id, idem)
			if explicit {
				a.Action = "draft.rebase"
			}
			a.Detail = map[string]any{"rev": rev, "to": against, "conflicts": len(cs)}
			if _, err := appendAudit(ctx, tx, a); err != nil {
				return err
			}
		}
		return nil
	})
	return fr, err
}

func (fr followResult) result(id string) any {
	return core.WriteChangesResult{DraftID: id, Rev: fr.toRev, State: fr.state, Changed: fr.changed, AutoMerged: fr.auto}
}

func (fr followResult) conflictErr(id string) error {
	if fr.conflicts == nil {
		return nil
	}
	ce := withDetails(cerrf(apierr.MergeConflict, "%d file(s) conflict with %s", len(fr.conflicts.Conflicts), fr.conflicts.Against), fr.conflicts)
	ce.Next = []string{"hum conflicts " + id, "hum resolve " + id}
	return ce
}

// unstackMerged runs in the merge transaction of draft below (7.6): drafts
// stacked on it are now based on main@seq.
func unstackMerged(ctx context.Context, tx q, below string, seq int64, now time.Time) error {
	_, err := tx.Exec(ctx, `UPDATE drafts SET stacked_on = NULL, stacked_on_rev = NULL, base_seq = $2, updated_at = $3
	  WHERE stacked_on = $1 AND state IN (1, 4)`, below, seq, now)
	return internal(err, "unstack drafts")
}

// unstackChildren detaches the live drafts stacked on below, which was
// abandoned or expired. The caller holds below's row; the stacked rows are
// locked here in draft_id order, before this transaction's audit row
// (ExpireDrafts locks them earlier, before its own audit rows).
func (s *Service) unstackChildren(ctx context.Context, tx pgx.Tx, st *txState, c core.Caller, below draftRow, now time.Time) error {
	rows, err := tx.Query(ctx, `SELECT draft_id FROM drafts WHERE stacked_on = $1 AND state IN (1, 4) ORDER BY draft_id FOR UPDATE`, below.id)
	if err != nil {
		return internal(err, "find stacked drafts")
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return internal(err, "scan stacked draft")
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return internal(err, "find stacked drafts")
	}
	for _, id := range ids {
		d, err := s.loadDraft(ctx, tx, id, false)
		if err != nil {
			return err
		}
		if err := s.unstackGone(ctx, tx, st, c, d, below, now); err != nil {
			return err
		}
	}
	return nil
}

// unstackGone detaches draft d from below, which is no longer live (7.6):
// d is based on the main head; files both changed become stack_parent_gone
// conflicts; files only below changed go back to main's content. A draft
// below that merged only moves d's base.
func (s *Service) unstackGone(ctx context.Context, tx pgx.Tx, st *txState, c core.Caller, d, below draftRow, now time.Time) error {
	if below.state == core.DraftMerged {
		return unstackMerged(ctx, tx, below.id, below.mergedSeq, now)
	}
	name, err := s.refName(ctx, tx, below.refID)
	if err != nil {
		return err
	}
	bv, err := s.draftView(ctx, tx, core.ResolvedVersion{Kind: core.VersionDraft, Ref: name, RefID: below.refID, Seq: below.baseSeq, DraftID: below.id, DraftRev: below.rev}, below, 0)
	if err != nil {
		return err
	}
	var head int64
	if err := tx.QueryRow(ctx, `SELECT head_seq FROM refs WHERE ref_id = $1`, d.refID).Scan(&head); err != nil {
		return internal(err, "read head")
	}
	own, err := s.draftOverlay(ctx, tx, d, 0, "")
	if err != nil {
		return err
	}
	mine := map[string]bool{}
	var ids []int64
	for _, o := range own {
		mine[o.path] = true
		ids = append(ids, o.pathID)
	}
	var reverted []string
	for p, o := range bv.byPath {
		if !o.state().same(o.baseState()) && !mine[p] {
			reverted = append(reverted, p)
		}
	}
	sort.Strings(reverted)
	target, err := lineStates(ctx, tx, d.refID, head, ids)
	if err == nil {
		err = failIfPruned(target, "line head")
	}
	if err != nil {
		return err
	}
	var cs []core.Conflict
	cids, modes := map[string]int64{}, map[string]core.Mode{}
	var repos []repoRow
	var rules map[int16][]core.MergeRule
	for _, o := range own {
		b, ok := bv.byPath[o.path]
		if !ok || b.state().same(b.baseState()) {
			continue
		}
		if repos == nil {
			if repos, err = s.loadRepos(ctx, tx); err != nil {
				return err
			}
			if rules, err = s.rulesFor(ctx, tx); err != nil {
				return err
			}
		}
		t := target[o.pathID]
		cs = append(cs, core.Conflict{Path: o.path, Kind: core.ConflictStackParentGone, Strategy: pathStrategy(repos, rules, o.path),
			Base: o.baseBlob, Target: t.blobPtr(), Draft: o.newBlob, Resolve: allTakes()})
		cids[o.path] = o.pathID
		if t.exists {
			modes[o.path] = t.mode
		}
	}
	against := name + "@" + strconv.FormatInt(head, 10)
	if err := writeConflicts(ctx, tx, d.id, d.rev, against, cs, cids, modes, now); err != nil {
		return err
	}
	state := core.DraftOpen
	if len(cs) > 0 {
		state = core.DraftConflicted
	}
	if _, err := tx.Exec(ctx, `UPDATE drafts SET stacked_on = NULL, stacked_on_rev = NULL, base_seq = $2, base_from = $3, state = $4, updated_at = $5
	  WHERE draft_id = $1`, d.id, head, int16(core.BaseMainHead), int16(state), now); err != nil {
		return internal(err, "unstack draft")
	}
	var paths []string
	for _, x := range cs {
		paths = append(paths, x.Path)
	}
	if len(cs) > 0 {
		det := core.ConflictDetails{DraftID: d.id, Rev: d.rev, BaseSeq: head, Against: against, Conflicts: cs}
		if err := s.emit(ctx, tx, st, c, now, outboxEvent{typ: core.EventDraftConflict, refID: d.refID, seq: head, draftID: d.id, paths: paths,
			payload: map[string]any{"conflict": wConflicts(det), "next": []string{"hum conflicts " + d.id, "hum resolve " + d.id}}}); err != nil {
			return err
		}
	}
	if state != d.state {
		if err := s.emit(ctx, tx, st, c, now, outboxEvent{typ: core.EventDraftStateChanged, refID: d.refID, draftID: d.id, paths: paths,
			payload: draftStatePayload(d.id, d.state, state, 0, false)}); err != nil {
			return err
		}
	}
	a := auditFor(c, now, "draft.unstack", "draft/"+d.id, nil)
	a.Detail = map[string]any{"stacked_on": below.id, "below_state": wState(below.state), "base_seq": head,
		"conflicts": len(cs), "reverted": nonNilStrings(reverted)}
	_, err = appendAudit(ctx, tx, a)
	return err
}

// followIfStacked runs followStack for a stacked draft and nothing else.
func (s *Service) followIfStacked(ctx context.Context, c core.Caller, id string) (followResult, error) {
	d, err := s.loadDraft(ctx, s.pool, id, false)
	if err != nil || d.stackedOn == "" || !live(d.state) {
		return followResult{}, nil // the write reports these itself
	}
	if ok, err := s.ownsDraft(ctx, s.pool, c, d); err != nil || !ok {
		return followResult{}, nil
	}
	return s.followStack(ctx, c, id, nil, -1)
}

// afterStateChange keeps stacks consistent when draft d moves to state to:
// drafts stacked on an abandoned draft are detached; a restored draft whose
// draft below has closed meanwhile is detached too.
func (s *Service) afterStateChange(ctx context.Context, tx pgx.Tx, st *txState, c core.Caller, d draftRow, to core.DraftState, now time.Time) error {
	switch {
	case to == core.DraftAbandoned:
		d.state = to
		return s.unstackChildren(ctx, tx, st, c, d, now)
	case to == core.DraftOpen && d.stackedOn != "":
		below, err := s.loadDraft(ctx, tx, d.stackedOn, false)
		if err != nil || live(below.state) {
			return err
		}
		nd, err := s.loadDraft(ctx, tx, d.id, false)
		if err != nil {
			return err
		}
		if below.state == core.DraftMerged {
			_, err := tx.Exec(ctx, `UPDATE drafts SET stacked_on = NULL, stacked_on_rev = NULL, base_seq = $2, updated_at = $3 WHERE draft_id = $1`,
				d.id, below.mergedSeq, now)
			return internal(err, "unstack draft")
		}
		return s.unstackGone(ctx, tx, st, c, nd, below, now)
	}
	return nil
}
