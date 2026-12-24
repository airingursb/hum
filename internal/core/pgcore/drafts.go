package pgcore

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/auth"
	"github.com/airingursb/hum/internal/core"
)

func needWrite(c core.Caller, paths ...string) error {
	return denied(auth.CheckPaths(scopeOf(c), auth.OpWrite, paths...))
}

func opOf(base, nw fileState) core.FileOp {
	switch {
	case !base.exists:
		return core.OpAdd
	case !nw.exists:
		return core.OpDelete
	case base.blob == nw.blob && base.mode != nw.mode:
		return core.OpChmod
	}
	return core.OpModify
}

func (o overlayRow) baseState() fileState {
	if o.baseBlob == nil {
		return fileState{}
	}
	return fileState{exists: true, blob: *o.baseBlob, mode: o.baseMode}
}

func (o overlayRow) draftFile() core.DraftFile {
	return core.DraftFile{Path: o.path, Op: opOf(o.baseState(), o.state()), BaseBlob: o.baseBlob, BaseMode: o.baseMode,
		NewBlob: o.newBlob, NewMode: o.newMode, Rev: o.rev}
}

func closedErr(d draftRow) error {
	det := &core.DraftClosedDetails{DraftID: d.id, State: d.state, MergedSeq: d.mergedSeq, Unchanged: d.unchanged}
	if (d.state == core.DraftAbandoned || d.state == core.DraftExpired) && d.closedAt != nil {
		until := d.closedAt.Add(core.DraftRestoreWindow).UTC().Format(time.RFC3339)
		det.RestoreUntil = &until
	}
	return withDetails(cerrf(apierr.DraftClosed, "draft %s is %s", d.id, wState(d.state)), det)
}

func live(st core.DraftState) bool { return st == core.DraftOpen || st == core.DraftConflicted }

// toDraft builds the API view of a draft.
func (s *Service) toDraft(ctx context.Context, tx q, d draftRow, withFiles bool) (core.Draft, error) {
	ref, err := s.refName(ctx, tx, d.refID)
	if err != nil {
		return core.Draft{}, err
	}
	out := core.Draft{ID: d.id, Kind: d.kind, Ref: ref, State: d.state, Rev: d.rev, BaseSeq: d.baseSeq, BaseFrom: core.BaseFrom(d.baseFrom),
		StackedOn: d.stackedOn, StackedOnRev: d.stackedRev, Title: d.title, Ticket: d.ticket, Owner: d.owner,
		By:    core.Provenance{Author: d.owner, KeyID: d.keyID, AgentSession: d.session, AgentRuntime: d.runtime, AgentModel: d.model, Ticket: d.ticket},
		Paths: d.scope, Conflicts: d.conflictsCnt, MergedSeq: d.mergedSeq, MergedUnchanged: d.unchanged,
		LastActiveAt: d.lastActive.UTC(), ExpiresAt: d.expiresAt.UTC(), CreatedAt: d.createdAt.UTC(), UpdatedAt: d.updatedAt.UTC()}
	if d.closedAt != nil {
		t := d.closedAt.UTC()
		out.ClosedAt = &t
	}
	if out.Paths == nil {
		out.Paths = []string{}
	}
	if withFiles {
		ov, err := s.draftOverlay(ctx, tx, d, 0, "")
		if err != nil {
			return out, err
		}
		out.Files = []core.DraftFile{}
		for _, o := range ov {
			out.Files = append(out.Files, o.draftFile())
		}
	}
	return out, nil
}

// normScope normalises declared paths (files or prefixes ending with "/").
func normScope(paths []string) ([]string, error) {
	var out []string
	for _, p := range paths {
		n := p
		if p != "/" {
			var err error
			if n, err = normPath(p, strings.HasSuffix(p, "/")); err != nil {
				return nil, err
			}
		}
		if !slices.Contains(out, n) {
			out = append(out, n)
		}
	}
	slices.Sort(out)
	return out, nil
}

// ---------- open / get / list ----------

func (s *Service) OpenDraft(ctx context.Context, c core.Caller, req core.OpenDraftRequest) (core.OpenDraftResult, error) {
	r, err := s.openDraft(ctx, c, req)
	if err != nil {
		s.auditDenied(ctx, c, "draft.create", "draft/-", req.Idem, err)
	}
	return r, err
}

func (s *Service) openDraft(ctx context.Context, c core.Caller, req core.OpenDraftRequest) (core.OpenDraftResult, error) {
	var res core.OpenDraftResult
	if err := denied(auth.CheckOp(scopeOf(c), auth.OpWrite)); err != nil {
		return res, err
	}
	scope, err := normScope(req.Paths)
	if err != nil {
		return res, err
	}
	if err := needWrite(c, scope...); err != nil {
		return res, err
	}
	// Levels and agent conditions of the scope (4.4 CanWrite): a key may
	// not declare a draft it could not write, nor then see (canSeeDraft).
	snap, err := s.Policy(ctx)
	if err != nil {
		return res, err
	}
	if err := s.checkWrites(c, snap, scope...); err != nil {
		return res, err
	}
	if err := noNewline("title", req.Title); err != nil {
		return res, err
	}
	repos, err := s.loadRepos(ctx, s.pool)
	if err != nil {
		return res, err
	}
	if err := requireRepos(repos, scope); err != nil {
		return res, err
	}
	ticket := c.Ticket
	if ticket == "" {
		ticket = req.Ticket
	}
	now := s.now()
	id := s.ids.New("d")
	err = s.inTx(ctx, func(tx pgx.Tx, st *txState) error {
		_, head, err := s.refByName(ctx, tx, "main")
		if err != nil {
			return err
		}
		base, from := head.HeadSeq, int16(core.BaseMainHead)
		refID := mainRefID
		var stackedOn *string
		var stackedRev *int
		switch {
		case req.StackedOn != "":
			// 7.6: the base is the draft below; Base is ignored. Lock it so
			// it can't be merged or abandoned before the new draft is in;
			// otherwise the new draft would sit on a closed one for good.
			p, err := s.loadDraft(ctx, tx, req.StackedOn, true)
			if err != nil {
				return err
			}
			if ok, err := s.canSeeDraft(ctx, tx, c, p); err != nil {
				return err
			} else if !ok {
				return cerrf(apierr.NotFound, "draft %s not found", p.id)
			}
			if !live(p.state) {
				return closedErr(p)
			}
			// Nothing stacks on a temporary draft still in flight (D45): the
			// commit closes it quietly, without unstacking anything above.
			if err := refuseInFlight(p); err != nil {
				return err
			}
			n, err := s.stackDepth(ctx, tx, p)
			if err != nil {
				return err
			}
			if n+1 > core.MaxStackDepth {
				return cerrf(apierr.InvalidArgument, "draft %s already has %d layers; a stack holds at most %d", p.id, n, core.MaxStackDepth)
			}
			name, err := s.refName(ctx, tx, p.refID)
			if err != nil {
				return err
			}
			pv, err := s.draftView(ctx, tx, core.ResolvedVersion{Kind: core.VersionDraft, Ref: name, RefID: p.refID, Seq: p.baseSeq, DraftID: p.id, DraftRev: p.rev}, p, 0)
			if err != nil {
				return err
			}
			base, from, refID = pv.rv.Seq, p.baseFrom, pv.rv.RefID
			stackedOn, stackedRev = &p.id, &p.rev
		case req.Base == "" || req.Base == "main":
		case strings.HasPrefix(req.Base, "main@"):
			n, err := strconv.ParseInt(strings.TrimPrefix(req.Base, "main@"), 10, 64)
			if err != nil || n < 0 || n > head.HeadSeq {
				return cerrf(apierr.InvalidArgument, "base %q is not a version of main (head is main@%d)", req.Base, head.HeadSeq)
			}
			base, from = n, int16(core.BaseExplicit)
		default:
			return cerrf(apierr.InvalidArgument, "base %q is not supported in v0.1 (use main or main@N)", req.Base)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO drafts (draft_id, ref_id, base_seq, base_from, rev, state, title, owner, key_id,
		    agent_session, agent_runtime, agent_model, ticket, last_active_at, expires_at, created_at, updated_at, stacked_on, stacked_on_rev)
		  VALUES ($1, $13, $2, $3, 0, 1, $4, $5, $6, $7, $8, $9, $10, $11, $12, $11, $11, $14, $15)`,
			id, base, from, nullStr(req.Title), c.Principal, c.KeyID, nullStr(c.AgentSession), nullStr(c.AgentRuntime),
			nullStr(c.AgentModel), nullStr(ticket), now, now.Add(core.DraftTTL), refID, stackedOn, stackedRev); err != nil {
			return internal(err, "insert draft")
		}
		for _, p := range scope {
			if _, err := tx.Exec(ctx, `INSERT INTO draft_scopes (draft_id, prefix) VALUES ($1, $2)`, id, p); err != nil {
				return internal(err, "insert draft scope")
			}
		}
		active, err := s.activeChanges(ctx, tx, c, scope, id)
		if err != nil {
			return err
		}
		d, err := s.loadDraft(ctx, tx, id, false)
		if err != nil {
			return err
		}
		if res.Draft, err = s.toDraft(ctx, tx, d, true); err != nil {
			return err
		}
		res.Active = active
		if err := s.emit(ctx, tx, st, c, now, outboxEvent{typ: core.EventDraftCreated, refID: mainRefID, draftID: id, paths: scope,
			payload: map[string]any{"draft_id": id, "base_seq": base, "stacked_on": stackedOn, "paths": nonNilStrings(scope), "active_changes": wActiveList(active)}}); err != nil {
			return err
		}
		if err := saveIdem(ctx, tx, req.Idem, res, nil); err != nil {
			return err
		}
		a := auditFor(c, now, "draft.create", "draft/"+id, req.Idem)
		a.Detail = map[string]any{"base_seq": base, "paths": nonNilStrings(scope)}
		if stackedOn != nil {
			a.Detail["stacked_on"] = *stackedOn
		}
		_, err = appendAudit(ctx, tx, a)
		return err
	})
	return res, err
}

func nonNilStrings(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

func (s *Service) GetDraft(ctx context.Context, c core.Caller, draftID string) (core.Draft, error) {
	if err := needRead(c); err != nil {
		return core.Draft{}, err
	}
	d, err := s.visibleDraft(ctx, s.pool, c, draftID)
	if err != nil {
		return core.Draft{}, err
	}
	return s.toDraft(ctx, s.pool, d, true)
}

func (s *Service) visibleDraft(ctx context.Context, tx q, c core.Caller, id string) (draftRow, error) {
	d, err := s.loadDraft(ctx, tx, id, false)
	if err != nil {
		return d, err
	}
	ok, err := s.canSeeDraft(ctx, tx, c, d)
	if err != nil {
		return d, err
	}
	if !ok {
		return d, cerrf(apierr.NotFound, "draft %s not found", id)
	}
	return d, nil
}

// maxDraftScanBatches caps the batches of limit+1 drafts ListDrafts reads
// to fill one page past hidden drafts.
const maxDraftScanBatches = 10

func (s *Service) ListDrafts(ctx context.Context, c core.Caller, req core.ListDraftsRequest) (core.DraftPage, error) {
	var page core.DraftPage
	if err := needRead(c); err != nil {
		return page, err
	}
	owner := req.Owner
	if owner == "" {
		owner = c.Principal
	}
	states := []int16{1, 2, 3, 4}
	if len(req.States) > 0 {
		states = states[:0]
		for _, st := range req.States {
			states = append(states, int16(st))
		}
	}
	limit := clampLimit(req.Page.Limit)
	sql := `SELECT ` + draftColumns + ` FROM drafts d WHERE d.owner = $1 AND d.state = ANY($2)`
	args := []any{owner, states, limit + 1}
	// D45: without a kind, merged or abandoned temporary drafts of POST
	// /commit stay out of the list; a kind lists only that kind.
	switch req.Kind {
	case 0:
		sql += ` AND NOT (d.kind = 2 AND d.state IN (5, 6))`
	case core.DraftNormal, core.DraftCommit:
		sql += fmt.Sprintf(` AND d.kind = %d`, req.Kind)
	default:
		return page, cerrf(apierr.InvalidArgument, "unknown draft kind %d", req.Kind)
	}
	if req.Prefix != "" {
		args = append(args, likePrefix(req.Prefix))
		sql += ` AND (EXISTS (SELECT 1 FROM draft_scopes s WHERE s.draft_id = d.draft_id AND s.prefix LIKE $4)
		   OR EXISTS (SELECT 1 FROM draft_files f JOIN paths p ON p.path_id = f.path_id WHERE f.draft_id = d.draft_id AND p.path LIKE $4))`
	}
	n := len(args) + 2
	sql += fmt.Sprintf(` AND ($%d::timestamptz IS NULL OR (d.last_active_at, d.draft_id) < ($%d, $%d::text))`, n-1, n-1, n)
	sql += ` ORDER BY d.last_active_at DESC, d.draft_id DESC LIMIT $3`
	var afterAt *time.Time
	var afterID string
	if req.Page.Cursor != "" {
		raw, err := base64.RawURLEncoding.DecodeString(req.Page.Cursor)
		parts := strings.SplitN(string(raw), "|", 2)
		if err != nil || len(parts) != 2 {
			return page, cerr(apierr.InvalidArgument, "bad cursor")
		}
		us, err := strconv.ParseInt(parts[0], 10, 64)
		if err != nil {
			return page, cerr(apierr.InvalidArgument, "bad cursor")
		}
		t := time.UnixMicro(us).UTC()
		afterAt, afterID = &t, parts[1]
	}
	// Drafts the caller may not see (canSeeDraft: paths, level, agent
	// condition) are skipped while the page is filled, so a page is short
	// only at the end of the list and the page size says nothing about
	// hidden drafts. The cursor is the last draft returned; the next page
	// skips the hidden ones after it again. At most maxDraftScanBatches
	// batches are read per call, so many hidden drafts cost bounded time
	// (and their number does not show in it): past that, the page returns
	// what it has, with a cursor after the last draft read.
	ra, err := s.readAuth(ctx, c)
	if err != nil {
		return page, err
	}
	var visible []draftRow
	var scanned *draftRow
	for batch := 1; len(visible) <= limit; batch++ {
		rows, err := s.pool.Query(ctx, sql, append(args, afterAt, afterID)...)
		if err != nil {
			return page, internal(err, "list drafts")
		}
		var ds []draftRow
		for rows.Next() {
			d, err := scanDraft(rows)
			if err != nil {
				rows.Close()
				return page, internal(err, "scan draft")
			}
			ds = append(ds, d)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return page, internal(err, "list drafts")
		}
		for _, d := range ds {
			ok, err := s.canSeeDraftAuth(ctx, s.pool, c, d, &ra)
			if err != nil {
				return page, err
			}
			if ok {
				if visible = append(visible, d); len(visible) > limit {
					break
				}
			}
		}
		if len(ds) <= limit {
			break // the list is exhausted
		}
		last := ds[len(ds)-1]
		t := last.lastActive
		afterAt, afterID = &t, last.id
		if batch >= maxDraftScanBatches && len(visible) <= limit {
			scanned = &last
			break
		}
	}
	cursor := func(d draftRow) string {
		return base64.RawURLEncoding.EncodeToString([]byte(strconv.FormatInt(d.lastActive.UnixMicro(), 10) + "|" + d.id))
	}
	switch {
	case len(visible) > limit:
		visible = visible[:limit]
		page.NextCursor = cursor(visible[limit-1])
	case scanned != nil:
		page.NextCursor = cursor(*scanned)
	}
	page.Drafts = []core.Draft{}
	for _, d := range visible {
		cd, err := s.toDraft(ctx, s.pool, d, false)
		if err != nil {
			return page, err
		}
		page.Drafts = append(page.Drafts, cd)
	}
	return page, nil
}

// DraftDiff lists what a revision changed against its base or an earlier
// revision (Q6).
func (s *Service) DraftDiff(ctx context.Context, c core.Caller, req core.DraftDiffRequest) (core.DiffResult, error) {
	var res core.DiffResult
	if err := needRead(c); err != nil {
		return res, err
	}
	d, err := s.visibleDraft(ctx, s.pool, c, req.DraftID)
	if err != nil {
		return res, err
	}
	rev := req.Rev
	if rev <= 0 || rev > d.rev {
		rev = d.rev
	}
	to, err := s.openView(ctx, s.pool, c, "draft/"+d.id+"@r"+strconv.Itoa(rev))
	if err != nil {
		return res, err
	}
	var from *view
	if req.Against > 0 {
		if req.Against > rev {
			return res, cerrf(apierr.InvalidArgument, "against (%d) must not be after rev (%d)", req.Against, rev)
		}
		if from, err = s.openView(ctx, s.pool, c, "draft/"+d.id+"@r"+strconv.Itoa(req.Against)); err != nil {
			return res, err
		}
	} else if to.below != nil {
		// a stacked draft's changes are against the draft below (7.6)
		from = to.below
	} else {
		ref, err := s.refName(ctx, s.pool, d.refID)
		if err != nil {
			return res, err
		}
		from = &view{rv: core.ResolvedVersion{Requested: "base", Kind: core.VersionRefSeq, Ref: ref, RefID: d.refID, Seq: to.rv.Seq}}
	}
	res.From, res.To = from.rv, to.rv
	ra, err := s.readAuth(ctx, c)
	if err != nil {
		return res, err
	}
	res.Entries, err = s.diffViews(ctx, ra, from, to, "/")
	return res, err
}

// ---------- conflicts ----------

func (s *Service) Conflicts(ctx context.Context, c core.Caller, draftID string) (*core.ConflictDetails, error) {
	if err := needRead(c); err != nil {
		return nil, err
	}
	d, err := s.visibleDraft(ctx, s.pool, c, draftID)
	if err != nil {
		return nil, err
	}
	return s.loadConflicts(ctx, s.pool, d)
}

func (s *Service) loadConflicts(ctx context.Context, tx q, d draftRow) (*core.ConflictDetails, error) {
	det := &core.ConflictDetails{DraftID: d.id, Rev: d.rev, BaseSeq: d.baseSeq, Conflicts: []core.Conflict{}}
	rows, err := tx.Query(ctx, `SELECT p.path, x.kind, x.against, x.base_blob, x.target_blob, x.draft_blob, x.detail::text
	  FROM draft_conflicts x JOIN paths p ON p.path_id = x.path_id WHERE x.draft_id = $1 ORDER BY p.path`, d.id)
	if err != nil {
		return nil, internal(err, "read conflicts")
	}
	defer rows.Close()
	for rows.Next() {
		var cf core.Conflict
		var kind int16
		var against string
		var b, t, dr []byte
		var detail *string
		if err := rows.Scan(&cf.Path, &kind, &against, &b, &t, &dr, &detail); err != nil {
			return nil, internal(err, "scan conflict")
		}
		cf.Kind, cf.Base, cf.Target, cf.Draft = core.ConflictKind(kind), toHash(b), toHash(t), toHash(dr)
		if detail != nil {
			var cd conflictDetail
			if json.Unmarshal([]byte(*detail), &cd) == nil {
				cd.apply(&cf)
			}
		}
		det.Against = against
		det.Conflicts = append(det.Conflicts, cf)
	}
	return det, internal(rows.Err(), "read conflicts")
}

// conflictDetail is what draft_conflicts.detail keeps besides the hashes.
type conflictDetail struct {
	Strategy      core.Strategy       `json:"strategy"`
	Hunks         []core.Hunk         `json:"hunks,omitempty"`
	TargetChanges []core.TargetChange `json:"target_changes,omitempty"`
	OtherPath     string              `json:"other_path,omitempty"`
	Resolve       []core.Take         `json:"resolve"`
	TargetMode    core.Mode           `json:"target_mode,omitempty"`
}

func (cd conflictDetail) apply(c *core.Conflict) {
	c.Strategy, c.Hunks, c.TargetChanges, c.OtherPath, c.Resolve = cd.Strategy, cd.Hunks, cd.TargetChanges, cd.OtherPath, cd.Resolve
}

// writeConflicts replaces the draft's conflicts with cs.
func writeConflicts(ctx context.Context, tx q, draftID string, rev int, against string, cs []core.Conflict, ids map[string]int64, targetModes map[string]core.Mode, now time.Time) error {
	if _, err := tx.Exec(ctx, `DELETE FROM draft_conflicts WHERE draft_id = $1`, draftID); err != nil {
		return internal(err, "clear conflicts")
	}
	return insertConflicts(ctx, tx, draftID, rev, against, cs, ids, targetModes, now)
}

// insertConflicts adds conflict rows; the paths must have none yet.
func insertConflicts(ctx context.Context, tx q, draftID string, rev int, against string, cs []core.Conflict, ids map[string]int64, targetModes map[string]core.Mode, now time.Time) error {
	for _, c := range cs {
		cd := conflictDetail{Strategy: c.Strategy, Hunks: c.Hunks, TargetChanges: c.TargetChanges, OtherPath: c.OtherPath, Resolve: c.Resolve, TargetMode: targetModes[c.Path]}
		b, _ := json.Marshal(cd)
		if _, err := tx.Exec(ctx, `INSERT INTO draft_conflicts (draft_id, path_id, rev, kind, against, base_blob, target_blob, draft_blob, detail, created_at)
		  VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9::jsonb, $10)`, draftID, ids[c.Path], rev, int16(c.Kind), against,
			hashBytes(c.Base), hashBytes(c.Target), hashBytes(c.Draft), string(b), now); err != nil {
			return internal(err, "write conflict")
		}
	}
	return nil
}

// ---------- uploads ----------

func (s *Service) CheckUploads(ctx context.Context, c core.Caller, draftID string, probes []core.UploadProbe) ([]core.UploadProbeResult, error) {
	var paths []string
	for i, p := range probes {
		n, err := normPath(p.Path, false)
		if err != nil {
			return nil, err
		}
		probes[i].Path = n
		paths = append(paths, n)
	}
	if err := needWrite(c, paths...); err != nil {
		return nil, err
	}
	d, err := s.loadDraft(ctx, s.pool, draftID, false)
	if err != nil {
		return nil, err
	}
	if ok, err := s.ownsDraft(ctx, s.pool, c, d); err != nil {
		return nil, err
	} else if !ok {
		return nil, cerrf(apierr.OpForbidden, "draft %s belongs to %s", d.id, d.owner)
	}
	// Only this draft's own verified uploads count (openapi checkUploads):
	// archived content answers need: true at every level, so the answer
	// never tells whether content exists at a level the caller cannot read
	// (13.5 item 1), and needs no level of the probe's path.
	var hs []core.Hash
	for _, p := range probes {
		hs = append(hs, p.SHA256)
	}
	have, err := draftUploads(ctx, s.pool, d.id, hs)
	if err != nil {
		return nil, err
	}
	out := make([]core.UploadProbeResult, 0, len(probes))
	for _, p := range probes {
		out = append(out, core.UploadProbeResult{Path: p.Path, SHA256: p.SHA256, Need: !have[p.SHA256]})
	}
	return out, nil
}

// availableBlobs says which content a write may reference by new_blob
// (D41, design 7.3, 13.5): only this draft's own verified uploads (state 3
// or 4), the same rule at every level. Archived content never counts, at
// the path's level or any other: otherwise a write that succeeds without
// an upload would say the content exists, and new_blob could pull content
// stored at another level into the path's. Reusing content the caller can
// read is copy_from. The answer is per pair so promoteUploads archives at
// the path's level; the level does not change it.
func (s *Service) availableBlobs(ctx context.Context, tx q, draftID string, ats []blobAt) (map[blobAt]bool, error) {
	hs := make([]core.Hash, len(ats))
	for i, at := range ats {
		hs[i] = at.h
	}
	up, err := draftUploads(ctx, tx, draftID, hs)
	if err != nil {
		return nil, err
	}
	out := make(map[blobAt]bool, len(ats))
	for _, at := range ats {
		if up[at.h] {
			out[at] = true
		}
	}
	return out, nil
}

// draftUploads is the set of hashes this draft has uploaded and verified
// (state 3 or 4). It is all uploads:check counts (openapi checkUploads,
// 13.5 item 2): content archived elsewhere is never reported as present.
func draftUploads(ctx context.Context, tx q, draftID string, hs []core.Hash) (map[core.Hash]bool, error) {
	out := map[core.Hash]bool{}
	if len(hs) == 0 {
		return out, nil
	}
	raw := make([][]byte, len(hs))
	for i := range hs {
		raw[i] = append([]byte(nil), hs[i][:]...)
	}
	rows, err := tx.Query(ctx, `SELECT DISTINCT sha256 FROM uploads WHERE draft_id = $1 AND sha256 = ANY($2) AND state IN (3, 4)`, draftID, raw)
	if err != nil {
		return nil, internal(err, "read uploads")
	}
	defer rows.Close()
	for rows.Next() {
		var b []byte
		if err := rows.Scan(&b); err != nil {
			return nil, internal(err, "scan upload")
		}
		out[mustHash(b)] = true
	}
	return out, internal(rows.Err(), "read uploads")
}

func (s *Service) Upload(ctx context.Context, c core.Caller, draftID string, sum core.Hash, size int64, body io.Reader) (core.UploadResult, error) {
	var res core.UploadResult
	if err := denied(auth.CheckOp(scopeOf(c), auth.OpWrite)); err != nil {
		return res, err
	}
	if size < 0 || size > core.MaxUploadSize {
		return res, cerrf(apierr.TooLarge, "upload of %d bytes is over the %d byte limit", size, core.MaxUploadSize)
	}
	d, err := s.loadDraft(ctx, s.pool, draftID, false)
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
	// Purged content is not taken again (13.9), not even into staging.
	if err := s.checkPurged(ctx, s.pool, []core.Hash{sum}); err != nil {
		return res, err
	}
	buf, err := io.ReadAll(io.LimitReader(body, size+1))
	if err != nil {
		return res, cerr(apierr.InvalidArgument, "could not read upload body")
	}
	actual := core.Hash(sha256.Sum256(buf))
	if int64(len(buf)) != size || actual != sum {
		return res, withDetails(cerr(apierr.HashMismatch, "uploaded content does not match its sha256 or size"),
			&core.HashMismatchDetails{Declared: sum, Actual: actual, Size: int64(len(buf))})
	}
	// 9.2: the same content already verified in this draft's staging area
	// (state 3) or already attached to a write (4) is not stored again; the
	// existing upload answers, and the API says 200 instead of 201.
	var prev string
	var prevText bool
	var prevState int16
	err = s.pool.QueryRow(ctx, `SELECT upload_id, is_text, state FROM uploads WHERE draft_id = $1 AND sha256 = $2 AND state IN (3, 4)
	  ORDER BY created_at DESC LIMIT 1`, d.id, sum[:]).Scan(&prev, &prevText, &prevState)
	switch {
	case err == nil:
		return core.UploadResult{UploadID: prev, SHA256: sum, Size: size, IsText: prevText, State: prevState, AlreadyStaged: true}, nil
	case !isNoRows(err):
		return res, internal(err, "find staged upload")
	}
	snap, err := s.Policy(ctx)
	if err != nil {
		return res, err
	}
	id := s.ids.New("u")
	key := stagingKey(s.stagingLevel(snap, d.scope), d.id, id)
	if s.objects == nil {
		return res, internal(fmt.Errorf("no object store configured"), "upload")
	}
	if err := s.objects.Put(ctx, key, size, bytes.NewReader(buf)); err != nil {
		return res, &core.Error{Code: apierr.Unavailable, Message: "object storage write failed", Cause: err}
	}
	now := s.now()
	text := isText(buf)
	if _, err := s.pool.Exec(ctx, `INSERT INTO uploads (upload_id, draft_id, key_id, sha256, size, state, staging_key, git_sha1, is_text,
	    compression, stored_size, created_at, expires_at) VALUES ($1, $2, $3, $4, $5, 3, $6, $7, $8, 0, $5, $9, $10)`,
		id, d.id, c.KeyID, sum[:], size, key, gitBlobSHA1(buf), text, now, now.Add(7*24*time.Hour)); err != nil {
		return res, internal(err, "record upload")
	}
	// A purge that committed while this upload was being stored may have
	// listed the staging keys before this row was there (purge.go): look
	// again now that the row is committed, and take the upload back.
	if err := s.checkPurged(ctx, s.pool, []core.Hash{sum}); err != nil {
		_, _ = s.pool.Exec(context.WithoutCancel(ctx), `UPDATE uploads SET state = 5 WHERE upload_id = $1`, id)
		_ = s.objects.Delete(context.WithoutCancel(ctx), key)
		return res, err
	}
	return core.UploadResult{UploadID: id, SHA256: sum, Size: size, IsText: text, State: 3}, nil
}

// promoteUploads archives this draft's verified uploads at the level of the
// path each is written to (4.3 of #130), where that level does not hold the
// content yet (blobs are registered at write time; the merge archives
// again at the level current then). availableBlobs accepts only content
// with such an upload, and the object is copied from the upload's staging
// key, never from another level, so content stored only at a higher level
// cannot reach a lower level's prefix by naming its hash (13.4, 13.5). On
// a ConstantTimeArchive level an upload is copied even when the level
// holds the content already (13.5 item 5).
func (s *Service) promoteUploads(ctx context.Context, tx q, draftID string, ats []blobAt) error {
	exact, err := liveBlobsAt(ctx, tx, ats)
	if err != nil {
		return err
	}
	var items []archiveItem
	var attach [][]byte
	for _, at := range ats {
		if exact[at] {
			if d, _ := s.levelDef(at.lv); !d.ConstantTimeArchive {
				continue
			}
		}
		it, ok, err := uploadItem(ctx, tx, draftID, at)
		switch {
		case err != nil:
			return err
		case ok:
			items = append(items, it)
			attach = append(attach, append([]byte(nil), at.h[:]...))
		case exact[at]:
			// constant-time level without an upload: nothing new arrived
		default:
			return internal(fmt.Errorf("no upload of %x for level %d", at.h[:4], at.lv), "find upload")
		}
	}
	if _, err := s.ensureBlobsAt(ctx, tx, items); err != nil {
		return err
	}
	if len(attach) > 0 {
		if _, err := tx.Exec(ctx, `UPDATE uploads SET state = 4 WHERE draft_id = $1 AND sha256 = ANY($2) AND state = 3`, draftID, attach); err != nil {
			return internal(err, "attach upload")
		}
	}
	return nil
}

// uploadItem is the archive item of draftID's latest verified upload of
// at.h, copied from its staging key; ok is false when there is none.
func uploadItem(ctx context.Context, tx q, draftID string, at blobAt) (archiveItem, bool, error) {
	var key string
	var size int64
	var git []byte
	var text bool
	err := tx.QueryRow(ctx, `SELECT staging_key, size, git_sha1, is_text FROM uploads WHERE draft_id = $1 AND sha256 = $2 AND state IN (3, 4)
	  ORDER BY created_at DESC LIMIT 1`, draftID, at.h[:]).Scan(&key, &size, &git, &text)
	switch {
	case err == nil:
		return archiveItem{at: at, src: key, meta: blobMeta{size: size, isText: text, gitSHA1: git}}, true, nil
	case isNoRows(err):
		return archiveItem{}, false, nil
	}
	return archiveItem{}, false, internal(err, "find upload")
}

// ---------- write changes ----------

func (s *Service) WriteChanges(ctx context.Context, c core.Caller, req core.WriteChangesRequest) (core.WriteChangesResult, error) {
	r, err := s.writeChanges(ctx, c, req, false)
	if err != nil {
		s.auditDenied(ctx, c, "draft.changes", "draft/"+req.DraftID, req.Idem, err)
	}
	return r, err
}

type pendingFile struct {
	path    string
	newSt   fileState
	resolve bool
}

// writeChanges with quiet set is the write step of POST /commit (D45): no
// draft.revised or draft.state_changed and no audit row of its own; the
// merge that follows records "commit".
func (s *Service) writeChanges(ctx context.Context, c core.Caller, req core.WriteChangesRequest, quiet bool) (core.WriteChangesResult, error) {
	var res core.WriteChangesResult
	if len(req.Changes) == 0 {
		return res, cerr(apierr.InvalidArgument, "no changes")
	}
	paths := make([]string, len(req.Changes))
	seen := map[string]bool{}
	for i, ch := range req.Changes {
		p, err := normPath(ch.Path, false)
		if err != nil {
			return res, err
		}
		if seen[p] {
			return res, cerrf(apierr.InvalidArgument, "%s appears twice in one revision", p)
		}
		seen[p] = true
		paths[i] = p
	}
	if err := needWrite(c, paths...); err != nil {
		return res, err
	}
	repos, err := s.loadRepos(ctx, s.pool)
	if err != nil {
		return res, err
	}
	if err := requireRepos(repos, paths); err != nil {
		return res, err
	}
	// Register paths outside the transaction (append-only, like merge step 2).
	entries, err := s.ensurePaths(ctx, paths)
	if err != nil {
		return res, err
	}
	// Content is archived at the level of its path (13.4) under the policy
	// read here, outside the transaction; a merge archives again at the
	// level current then (archiveOverlay, 4.2 step 4 of #130). copy_from
	// reuses the source's hash and is archived at this path's level only by
	// that merge; until then a read of the draft falls back to the
	// source's copy (blobMetasAt).
	snap, err := s.Policy(ctx)
	if err != nil {
		return res, err
	}
	// The write decision with levels and agent conditions (4.4 CanWrite).
	if err := s.checkWrites(c, snap, paths...); err != nil {
		return res, err
	}
	levels := make([]core.Level, len(paths))
	for i, p := range paths {
		levels[i] = snap.LevelOf(p)
	}
	// Content given inline is archived before the transaction too.
	inline := map[int]core.Hash{}
	var idx []int
	var contents [][]byte
	var contentLevels []core.Level
	for i, ch := range req.Changes {
		if ch.Content != nil && (ch.Op == core.OpAdd || ch.Op == core.OpModify) {
			if int64(len(ch.Content)) > core.InlineContentLimit {
				return res, cerrf(apierr.TooLarge, "inline content for %s is over 1 MB; upload it", paths[i])
			}
			idx, contents, contentLevels = append(idx, i), append(contents, ch.Content), append(contentLevels, levels[i])
		}
	}
	if len(contents) > 0 {
		hs, err := s.putBlobs(ctx, s.pool, contents, contentLevels)
		if err != nil {
			return res, err
		}
		for k, i := range idx {
			inline[i] = hs[k]
		}
	}
	// A stacked draft catches up with the draft below first (7.6 step 1).
	fr, err := s.followIfStacked(ctx, c, req.DraftID)
	if err != nil {
		return res, err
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
		if !quiet { // the write step of the draft's own POST /commit
			if err := refuseInFlight(d); err != nil {
				return err
			}
		}
		if len(d.scope) > 0 {
			var out []string
			for _, p := range paths {
				if !auth.Covers(d.scope, p) {
					out = append(out, p)
				}
			}
			if len(out) > 0 {
				return withDetails(cerrf(apierr.OutOfDraftScope, "%s is outside the draft's declared paths", out[0]),
					&core.ScopeDetails{DraftID: d.id, Paths: out, Scope: d.scope})
			}
		}
		v, err := s.openView(ctx, tx, c, "draft/"+d.id)
		if err != nil {
			return err
		}
		ids := make([]int64, len(paths))
		for i, p := range paths {
			ids[i] = entries[pathKey(p, false)].id
		}
		cur, err := v.states(ctx, tx, ids)
		if err != nil {
			return err
		}
		// A path whose base version was pruned (G4): only a draft opened on
		// an explicit old base next to a running prune gets here, since the
		// job keeps open drafts' bases. Writing it as absent would turn into
		// an add/add conflict at merge.
		for i, p := range paths {
			if pr := cur[ids[i]].pruned; pr != nil {
				det, err := s.prunedDetails(ctx, tx, v.rv, p, ids[i], pr)
				if err != nil {
					return err
				}
				return prunedError(det, "hum sync "+d.id, "hum log "+p)
			}
		}
		// The follow this call just ran does not count against expected_rev;
		// base_blob still guards every file.
		if req.ExpectedRev != d.rev && !(fr.toRev != fr.fromRev && fr.toRev == d.rev && fr.fromRev == req.ExpectedRev) {
			return withDetails(cerrf(apierr.RevMismatch, "draft %s is at rev %d, not %d", d.id, d.rev, req.ExpectedRev),
				&core.RevMismatchDetails{DraftID: d.id, Expected: req.ExpectedRev, Current: d.rev})
		}
		conflicted, err := conflictPaths(ctx, tx, d.id)
		if err != nil {
			return err
		}
		var mism []core.BaseMismatch
		var pend []pendingFile
		var needAt []blobAt
		var missing []core.UploadProbe
		// Content the write reuses (reviveBlobs): inline content archived
		// before the transaction, uploads, copies.
		var reused []reuse
		for k, i := range idx {
			reused = append(reused, contentReuse(blobAt{inline[i], contentLevels[k]}, contents[k]))
		}
		for i, ch := range req.Changes {
			p, now := paths[i], cur[ids[i]]
			switch ch.Op {
			case core.OpAdd:
				if now.exists {
					mism = append(mism, core.BaseMismatch{Path: p, Expected: nil, Actual: now.blobPtr()})
					continue
				}
			case core.OpModify, core.OpDelete, core.OpChmod:
				if ch.BaseBlob == nil || !now.exists || *ch.BaseBlob != now.blob {
					mism = append(mism, core.BaseMismatch{Path: p, Expected: ch.BaseBlob, Actual: now.blobPtr()})
					continue
				}
			default:
				return cerrf(apierr.InvalidArgument, "unknown op for %s", p)
			}
			if _, ok := conflicted[p]; ok && !ch.Resolve {
				return cerrf(apierr.ConflictUnresolved, "%s has an unresolved conflict; resolve it first or send resolve: true", p)
			}
			nw := fileState{}
			switch ch.Op {
			case core.OpDelete:
			case core.OpChmod:
				if ch.Mode == 0 {
					return cerrf(apierr.InvalidArgument, "chmod of %s needs a mode", p)
				}
				nw = fileState{exists: true, blob: now.blob, mode: ch.Mode}
			default:
				mode := ch.Mode
				if mode == 0 {
					mode = core.ModeFile
					if now.exists {
						mode = now.mode
					}
				}
				var h core.Hash
				switch {
				case ch.Content != nil:
					h = inline[i]
				case ch.NewBlob != nil:
					h = *ch.NewBlob
					needAt = append(needAt, blobAt{h, levels[i]})
					reused = append(reused, reuse{at: blobAt{h, levels[i]}, uploadOf: d.id})
				case ch.CopyFrom != nil:
					src, cp, err := s.copySource(ctx, tx, c, *ch.CopyFrom)
					if err != nil {
						return err
					}
					cp.at.lv = levels[i]
					reused = append(reused, cp)
					if err := s.copyLevel(c, snap, p, levels[i], *ch.CopyFrom); err != nil {
						return err
					}
					h = src.blob
					if ch.Mode == 0 {
						mode = src.mode
					}
				default:
					return cerrf(apierr.InvalidArgument, "%s needs content, new_blob or copy_from", p)
				}
				nw = fileState{exists: true, blob: h, mode: mode}
			}
			pend = append(pend, pendingFile{path: p, newSt: nw, resolve: ch.Resolve})
		}
		if len(mism) > 0 {
			return withDetails(cerrf(apierr.BaseMismatch, "base_blob of %s does not match the draft", mism[0].Path), &core.BaseMismatchDetails{Paths: mism})
		}
		if len(needAt) > 0 {
			have, err := s.availableBlobs(ctx, tx, d.id, needAt)
			if err != nil {
				return err
			}
			for i, ch := range req.Changes {
				if ch.NewBlob != nil && ch.Content == nil && !have[blobAt{*ch.NewBlob, levels[i]}] {
					missing = append(missing, core.UploadProbe{Path: paths[i], SHA256: *ch.NewBlob})
				}
			}
			if len(missing) > 0 {
				return withDetails(cerrf(apierr.BlobMissing, "content for %s has not been uploaded", missing[0].Path), &core.BlobMissingDetails{Missing: missing})
			}
		}
		// Before promoteUploads: the transaction locks the blobs rows it
		// reuses before it inserts or revives any (reuse.go).
		if err := s.reviveBlobs(ctx, tx, reused); err != nil {
			return err
		}
		if len(needAt) > 0 {
			if err := s.promoteUploads(ctx, tx, d.id, needAt); err != nil {
				return err
			}
		}
		after := v.withDeletes(entries, pend, cur)
		if err := s.checkNames(ctx, tx, after, indexOverlay(after), entries, pend); err != nil {
			return err
		}
		rev := d.rev + 1
		changed, err := s.applyFiles(ctx, tx, v, d, rev, entries, pend, conflicted)
		if err != nil {
			return err
		}
		if err := s.addRevision(ctx, tx, d, rev, core.RevChanges, c, d.baseSeq, req.Message, req.Idem, now); err != nil {
			return err
		}
		state := d.state
		if d.state == core.DraftConflicted {
			var left int
			if err := tx.QueryRow(ctx, `SELECT count(*) FROM draft_conflicts WHERE draft_id = $1`, d.id).Scan(&left); err != nil {
				return internal(err, "count conflicts")
			}
			if left == 0 {
				state = core.DraftOpen
			}
		}
		if err := s.touchDraft(ctx, tx, d.id, rev, state, now); err != nil {
			return err
		}
		active, err := s.activeChanges(ctx, tx, c, paths, d.id)
		if err != nil {
			return err
		}
		res = core.WriteChangesResult{DraftID: d.id, Rev: rev, State: state, Changed: changed, Active: active, AutoMerged: fr.auto}
		if quiet {
			return saveIdem(ctx, tx, req.Idem, res, nil)
		}
		if err := s.emit(ctx, tx, st, c, now, outboxEvent{typ: core.EventDraftRevised, refID: d.refID, draftID: d.id, paths: paths,
			payload: map[string]any{"draft_id": d.id, "rev": rev, "kind": wRevKind(core.RevChanges), "paths": paths}}); err != nil {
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
		a := auditFor(c, now, "draft.changes", "draft/"+d.id, req.Idem)
		a.Detail = map[string]any{"rev": rev, "files": len(paths)}
		_, err = appendAudit(ctx, tx, a)
		return err
	})
	return res, err
}

func (s *Service) copySource(ctx context.Context, tx q, c core.Caller, src core.CopySource) (fileState, reuse, error) {
	p, err := normPath(src.Path, false)
	if err != nil {
		return fileState{}, reuse{}, err
	}
	if d := auth.CheckPaths(scopeOf(c), auth.OpRead, p); d != nil {
		return fileState{}, reuse{}, denied(d)
	}
	// The source is read like GET /files (D43, #118 4.5): on a concealed
	// level it is answered exactly like a missing path and nothing about it
	// is looked up; on another level the write fails with 403 and the
	// levels. Without this a copy would both reveal that a hidden path
	// exists and carry its content into a path the caller can read.
	ra, err := s.readAuthOn(ctx, tx, c)
	if err != nil {
		return fileState{}, reuse{}, err
	}
	if d := ra.file(p); !d.OK {
		if d.Conceal {
			return fileState{}, reuse{}, cerrf(apierr.NotFound, "copy source %s not found", p)
		}
		return fileState{}, reuse{}, ra.deny(p, d)
	}
	v, err := s.openView(ctx, tx, c, src.Version)
	if err != nil {
		return fileState{}, reuse{}, err
	}
	ids, err := s.pathIDsOf(ctx, tx, []string{p})
	if err != nil {
		return fileState{}, reuse{}, err
	}
	id, ok := ids[p]
	if !ok {
		return fileState{}, reuse{}, cerrf(apierr.NotFound, "copy source %s not found", p)
	}
	sts, err := v.states(ctx, tx, []int64{id})
	if err != nil {
		return fileState{}, reuse{}, err
	}
	if pr := sts[id].pruned; pr != nil {
		det, err := s.prunedDetails(ctx, tx, v.rv, p, id, pr)
		if err != nil {
			return fileState{}, reuse{}, err
		}
		return fileState{}, reuse{}, prunedError(det)
	}
	if !sts[id].exists {
		return fileState{}, reuse{}, cerrf(apierr.NotFound, "copy source %s not found at %s", p, src.Version)
	}
	// A closed draft's content deleted by retention (Q2): the hash alone
	// would make a version nobody can read.
	m, err := blobMetas(ctx, tx, []core.Hash{sts[id].blob})
	if err != nil {
		return fileState{}, reuse{}, err
	}
	if m[sts[id].blob].purged {
		r, err := purgeRecord(ctx, tx, sts[id].blob, false)
		if err != nil {
			return fileState{}, reuse{}, err
		}
		if r == nil {
			r = &core.PurgeRecord{Blob: sts[id].blob}
		}
		return fileState{}, reuse{}, purgedError(purgedDetails(r, p, versionName(v.rv)))
	}
	if m[sts[id].blob].reclaimed {
		return fileState{}, reuse{}, prunedError(reclaimedDetails(p, v.rv), reclaimedNext(v.rv, p)...)
	}
	// The write's reuse check (reviveBlobs): any live copy backs the
	// reference; content gone by then is the same 410.
	r := reuse{at: blobAt{h: sts[id].blob}, anyLevel: true, gone: prunedError(reclaimedDetails(p, v.rv), reclaimedNext(v.rv, p)...)}
	return sts[id], r, nil
}

func conflictPaths(ctx context.Context, tx q, draftID string) (map[string]conflictRow, error) {
	rows, err := tx.Query(ctx, `SELECT p.path, x.path_id, x.target_blob, x.against, x.detail::text FROM draft_conflicts x JOIN paths p ON p.path_id = x.path_id WHERE x.draft_id = $1`, draftID)
	if err != nil {
		return nil, internal(err, "read conflicts")
	}
	defer rows.Close()
	out := map[string]conflictRow{}
	for rows.Next() {
		var r conflictRow
		var p string
		var t []byte
		var detail *string
		if err := rows.Scan(&p, &r.pathID, &t, &r.against, &detail); err != nil {
			return nil, internal(err, "scan conflict")
		}
		r.target = toHash(t)
		if detail != nil {
			var cd conflictDetail
			if json.Unmarshal([]byte(*detail), &cd) == nil {
				r.targetMode = cd.TargetMode
			}
		}
		out[p] = r
	}
	return out, internal(rows.Err(), "read conflicts")
}

type conflictRow struct {
	pathID     int64
	target     *core.Hash
	targetMode core.Mode
	against    string
}

func (r conflictRow) targetState() fileState {
	if r.target == nil {
		return fileState{}
	}
	m := r.targetMode
	if m == 0 {
		m = core.ModeFile
	}
	return fileState{exists: true, blob: *r.target, mode: m}
}

// withDeletes is v with the batch's own deletes applied, so a name the same
// batch removes does not block the one that takes its place (a file becoming
// a directory, or the other way, or a rename that only changes case).
func (v *view) withDeletes(entries map[string]pathEntry, pend []pendingFile, cur map[int64]fileState) *view {
	c := *v
	c.overlay, c.byPath = maps.Clone(v.overlay), maps.Clone(v.byPath)
	if c.overlay == nil {
		c.overlay = map[int64]overlayRow{}
	}
	if c.byPath == nil {
		c.byPath = map[string]overlayRow{}
	}
	for _, f := range pend {
		if f.newSt.exists {
			continue
		}
		id := entries[pathKey(f.path, false)].id
		o, ok := c.byPath[f.path]
		if !ok {
			o = overlayRow{pathID: id, path: f.path, baseBlob: cur[id].blobPtr()}
		}
		o.newBlob = nil
		c.overlay[id], c.byPath[f.path] = o, o
	}
	return &c
}

// checkNames rejects writes that would put two names differing only by case
// in one directory, or a file where a directory is (and the other way).
func (s *Service) checkNames(ctx context.Context, tx q, v *view, names *overlayNames, entries map[string]pathEntry, pend []pendingFile) error {
	bad, err := s.checkEachName(ctx, tx, v, names, entries, pend)
	if err != nil {
		return err
	}
	near := indexPending(pend)
	for i, f := range pend {
		if bad[i] != nil {
			return bad[i]
		}
		if f.newSt.exists {
			if err := near.collision(pend, f); err != nil {
				return err
			}
		}
	}
	return nil
}

// checkEachName is checkNames for each file on its own, against the view
// only: the i-th result is why pend[i] cannot be there, nil if it can.
func (s *Service) checkEachName(ctx context.Context, tx q, v *view, names *overlayNames, entries map[string]pathEntry, pend []pendingFile) ([]error, error) {
	bad := make([]error, len(pend))
	var at []int // the files that will exist
	var anc []string
	seen := map[string]bool{}
	for i, f := range pend {
		if !f.newSt.exists {
			continue
		}
		at = append(at, i)
		for _, a := range ancestorDirs(f.path) {
			if !seen[a] {
				seen[a] = true
				anc = append(anc, a)
			}
		}
	}
	if len(at) == 0 {
		return bad, nil
	}
	ids, err := s.pathIDsOf(ctx, tx, anc)
	if err != nil {
		return nil, err
	}
	var aids []int64
	for _, id := range ids {
		aids = append(aids, id)
	}
	sts, err := v.states(ctx, tx, aids)
	if err != nil {
		return nil, err
	}
	// What the line has for each: the number of files below a directory of
	// that path, and the live names with the same folded name next to it.
	under := make([]int, len(at))
	others := make([][]string, len(at))
	err = sendMany(ctx, tx, 2*len(at), func(b *pgx.Batch, i int) {
		f := pend[at[i/2]]
		if i%2 == 0 {
			b.Queue(`SELECT count(*) FROM path_versions pv JOIN paths p ON p.path_id = pv.path_id
	  WHERE pv.ref_id = $1 AND p.path LIKE $2 AND pv.from_seq <= $3 AND (pv.to_seq IS NULL OR pv.to_seq > $3)`,
				v.rv.RefID, likePrefix(f.path+"/"), v.rv.Seq)
			return
		}
		e := entries[pathKey(f.path, false)]
		b.Queue(`SELECT p.path FROM path_versions pv JOIN paths p ON p.path_id = pv.path_id
		  WHERE pv.ref_id = $1 AND pv.parent_id = $2 AND pv.name_fold = $3 AND pv.path_id <> $4
		    AND pv.from_seq <= $5 AND (pv.to_seq IS NULL OR pv.to_seq > $5)
		  UNION ALL
		  SELECT p.path FROM dir_versions dv JOIN paths p ON p.path_id = dv.dir_id
		  WHERE dv.ref_id = $1 AND dv.parent_id = $2 AND dv.name_fold = $3 AND dv.live_children > 0
		    AND dv.from_seq <= $5 AND (dv.to_seq IS NULL OR dv.to_seq > $5)`, v.rv.RefID, e.parentID, e.fold, e.id, v.rv.Seq)
	}, func(br pgx.BatchResults, i int) error {
		if i%2 == 0 {
			return br.QueryRow().Scan(&under[i/2])
		}
		rows, err := br.Query()
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var p string
			if err := rows.Scan(&p); err != nil {
				return err
			}
			others[i/2] = append(others[i/2], p)
		}
		return rows.Err()
	}, func(i int, err error) error {
		if i%2 == 0 {
			return internal(err, "count files")
		}
		return internal(err, "check names")
	})
	if err != nil {
		return nil, err
	}
	for k, i := range at {
		bad[i] = nameCollision(v, names, entries, pend[i].path, ids, sts, under[k], others[k])
	}
	return bad, nil
}

func nameCollision(v *view, names *overlayNames, entries map[string]pathEntry, path string, ids map[string]int64, sts map[int64]fileState, under int, others []string) error {
	// a file at an ancestor path
	for _, p := range ancestorDirs(path) {
		id, ok := ids[p]
		if ok && (sts[id].exists || sts[id].pruned != nil) { // a pruned version was a file too
			return withDetails(cerrf(apierr.FileDirConflict, "%s is a file, so %s cannot be created below it", p, path),
				&core.CollisionDetails{Path: path, OtherPath: p})
		}
	}
	// a live directory at this path
	if under+names.delta[path] > 0 {
		return withDetails(cerrf(apierr.FileDirConflict, "%s is a directory", path), &core.CollisionDetails{Path: path, OtherPath: path + "/"})
	}
	// same folded name in the directory
	differs := func(o string) error {
		return withDetails(cerrf(apierr.CaseCollision, "%s differs from %s only by case", path, o), &core.CollisionDetails{Path: path, OtherPath: o})
	}
	for _, o := range others {
		if ov, ok := v.byPath[o]; ok && ov.newBlob == nil {
			continue // deleted in the draft
		}
		if o == strings.TrimSuffix(path, "/") {
			continue
		}
		return differs(o)
	}
	for _, p := range names.live[parentDir(path)+"/"+entries[pathKey(path, false)].fold] {
		if p != path {
			return differs(p)
		}
	}
	return nil
}

// pendingNames finds the files of one batch that are in each other's way
// without comparing every pair.
type pendingNames struct {
	siblings map[string][]int // directory + "/" + folded name -> files with that name
	below    map[string]int   // directory -> the first file below it
}

func indexPending(pend []pendingFile) *pendingNames {
	n := &pendingNames{siblings: map[string][]int{}, below: map[string]int{}}
	for i, g := range pend {
		if !g.newSt.exists {
			continue
		}
		k := parentDir(g.path) + "/" + nameFold(baseName(g.path))
		n.siblings[k] = append(n.siblings[k], i)
		for _, a := range ancestorDirs(g.path) {
			if _, ok := n.below[a]; !ok {
				n.below[a] = i
			}
		}
	}
	return n
}

// collision reports the first file of the batch f cannot stand next to.
func (n *pendingNames) collision(pend []pendingFile, f pendingFile) error {
	first, below := -1, false
	for _, i := range n.siblings[parentDir(f.path)+"/"+nameFold(baseName(f.path))] {
		if pend[i].path != f.path {
			first = i
			break
		}
	}
	if i, ok := n.below[f.path]; ok && (first < 0 || i < first) {
		first, below = i, true
	}
	if first < 0 {
		return nil
	}
	det := &core.CollisionDetails{Path: f.path, OtherPath: pend[first].path}
	if below {
		return withDetails(cerrf(apierr.FileDirConflict, "%s cannot be both a file and a directory", f.path), det)
	}
	return withDetails(cerrf(apierr.CaseCollision, "%s differs from %s only by case", f.path, pend[first].path), det)
}

// overlayNames indexes a view's overlay for checkNames, which runs once per
// written file: scanning the overlay each time is quadratic in the size of
// the change set.
type overlayNames struct {
	live  map[string][]string // directory + "/" + folded name -> live overlay files with that name
	delta map[string]int      // directory -> files the overlay adds below it, minus those it deletes
}

func indexOverlay(v *view) *overlayNames {
	n := &overlayNames{live: map[string][]string{}, delta: map[string]int{}}
	for p, o := range v.byPath {
		if o.newBlob != nil {
			k := parentDir(p) + "/" + nameFold(baseName(p))
			n.live[k] = append(n.live[k], p)
		}
		d := 0
		switch b, nw := o.baseBlob != nil, o.newBlob != nil; {
		case b && !nw:
			d = -1
		case !b && nw:
			d = 1
		default:
			continue
		}
		for _, a := range ancestorDirs(p) {
			n.delta[a] += d
		}
	}
	return n
}

// applyFiles upserts draft_files and records draft_file_revs for rev.
func (s *Service) applyFiles(ctx context.Context, tx q, v *view, d draftRow, rev int, entries map[string]pathEntry, pend []pendingFile, conflicted map[string]conflictRow) ([]core.DraftFile, error) {
	var ids []int64
	for _, f := range pend {
		ids = append(ids, entries[pathKey(f.path, false)].id)
	}
	line, err := s.belowStates(ctx, tx, v, d, ids)
	if err != nil {
		return nil, err
	}
	var out []core.DraftFile
	rows := make([]overlayRow, 0, len(pend))
	for _, f := range pend {
		id := entries[pathKey(f.path, false)].id
		base := line[id]
		if o, ok := v.own[f.path]; ok {
			base = o.baseState()
		}
		if cr, ok := conflicted[f.path]; ok && f.resolve {
			base = cr.targetState()
			if _, err := tx.Exec(ctx, `DELETE FROM draft_conflicts WHERE draft_id = $1 AND path_id = $2`, d.id, id); err != nil {
				return nil, internal(err, "clear conflict")
			}
		}
		o := overlayRow{pathID: id, path: f.path, baseBlob: base.blobPtr(), newBlob: f.newSt.blobPtr(), rev: rev}
		if base.exists {
			o.baseMode = base.mode
		}
		if f.newSt.exists {
			o.newMode = f.newSt.mode
		}
		rows = append(rows, o)
		out = append(out, o.draftFile())
	}
	return out, putDraftFiles(ctx, tx, d.id, rows, nil)
}

// putDraftFile records o in draft_file_revs and in draft_files; reverted =
// the path is back to the draft's base, so its draft_files row goes away.
func putDraftFile(ctx context.Context, tx q, draftID string, o overlayRow, reverted bool) error {
	return putDraftFiles(ctx, tx, draftID, []overlayRow{o}, []bool{reverted})
}

// putDraftFiles is putDraftFile for many files; reverted nil = none are.
func putDraftFiles(ctx context.Context, tx q, draftID string, os []overlayRow, reverted []bool) error {
	// Two statements a file: even = its revision row, odd = its current row.
	return execMany(ctx, tx, 2*len(os), func(b *pgx.Batch, i int) {
		o := os[i/2]
		var bm, nm *int16
		if o.baseBlob != nil {
			m := int16(o.baseMode)
			bm = &m
		}
		if o.newBlob != nil {
			m := int16(o.newMode)
			nm = &m
		}
		switch {
		case i%2 == 0:
			b.Queue(`INSERT INTO draft_file_revs (draft_id, rev, path_id, base_blob, base_mode, new_blob, new_mode)
	  VALUES ($1, $2, $3, $4, $5, $6, $7) ON CONFLICT (draft_id, path_id, rev) DO UPDATE
	  SET base_blob = EXCLUDED.base_blob, base_mode = EXCLUDED.base_mode, new_blob = EXCLUDED.new_blob, new_mode = EXCLUDED.new_mode`,
				draftID, o.rev, o.pathID, hashBytes(o.baseBlob), bm, hashBytes(o.newBlob), nm)
		case reverted != nil && reverted[i/2]:
			b.Queue(`DELETE FROM draft_files WHERE draft_id = $1 AND path_id = $2`, draftID, o.pathID)
		default:
			b.Queue(`INSERT INTO draft_files (draft_id, path_id, base_blob, base_mode, new_blob, new_mode, rev)
	  VALUES ($1, $2, $3, $4, $5, $6, $7) ON CONFLICT (draft_id, path_id) DO UPDATE
	  SET base_blob = EXCLUDED.base_blob, base_mode = EXCLUDED.base_mode, new_blob = EXCLUDED.new_blob, new_mode = EXCLUDED.new_mode, rev = EXCLUDED.rev`,
				draftID, o.pathID, hashBytes(o.baseBlob), bm, hashBytes(o.newBlob), nm, o.rev)
		}
	}, func(i int, err error) error {
		if i%2 == 0 {
			return internal(err, "record draft file revision")
		}
		return internal(err, "write draft file")
	})
}

func (s *Service) addRevision(ctx context.Context, tx q, d draftRow, rev int, kind core.RevisionKind, c core.Caller, baseSeq int64, msg string, idem *core.Idempotency, now time.Time) error {
	_, err := tx.Exec(ctx, `INSERT INTO draft_revisions (draft_id, rev, kind, author, key_id, agent_session, base_seq, message, idem_key, created_at)
	  VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)`, d.id, rev, int16(kind), c.Principal, nullStr(c.KeyID), nullStr(c.AgentSession),
		baseSeq, nullStr(msg), nullStr(idemKey(idem)), now)
	return internal(err, "write draft revision")
}

func (s *Service) touchDraft(ctx context.Context, tx q, id string, rev int, state core.DraftState, now time.Time) error {
	_, err := tx.Exec(ctx, `UPDATE drafts SET rev = $2, state = $3, last_active_at = $4, expires_at = $5, updated_at = $4 WHERE draft_id = $1`,
		id, rev, int16(state), now, now.Add(core.DraftTTL))
	return internal(err, "update draft")
}

// ---------- scope ----------

func (s *Service) SetScope(ctx context.Context, c core.Caller, req core.ScopeRequest) (core.ScopeResult, error) {
	var res core.ScopeResult
	add, err := normScope(req.Add)
	if err != nil {
		return res, err
	}
	rm, err := normScope(req.Remove)
	if err != nil {
		return res, err
	}
	if err := needWrite(c, add...); err != nil {
		return res, err
	}
	// Added scope is checked like OpenDraft's.
	if len(add) > 0 {
		snap, err := s.Policy(ctx)
		if err != nil {
			return res, err
		}
		if err := s.checkWrites(c, snap, add...); err != nil {
			return res, err
		}
	}
	repos, err := s.loadRepos(ctx, s.pool)
	if err != nil {
		return res, err
	}
	if err := requireRepos(repos, add); err != nil {
		return res, err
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
		next := slices.Clone(d.scope)
		for _, p := range add {
			if !slices.Contains(next, p) {
				next = append(next, p)
			}
		}
		next = slices.DeleteFunc(next, func(p string) bool { return slices.Contains(rm, p) })
		slices.Sort(next)
		files, err := s.draftPaths(ctx, tx, d.id)
		if err != nil {
			return err
		}
		if len(next) > 0 || len(d.scope) > 0 {
			for _, f := range files {
				if !auth.Covers(next, f) {
					return cerrf(apierr.InvalidArgument, "removing that path would leave %s, which the draft changed, outside its scope", f)
				}
			}
		}
		if _, err := tx.Exec(ctx, `DELETE FROM draft_scopes WHERE draft_id = $1`, d.id); err != nil {
			return internal(err, "clear scope")
		}
		for _, p := range next {
			if _, err := tx.Exec(ctx, `INSERT INTO draft_scopes (draft_id, prefix) VALUES ($1, $2)`, d.id, p); err != nil {
				return internal(err, "write scope")
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE drafts SET last_active_at = $2, expires_at = $3, updated_at = $2 WHERE draft_id = $1`, d.id, now, now.Add(core.DraftTTL)); err != nil {
			return internal(err, "touch draft")
		}
		active, err := s.activeChanges(ctx, tx, c, next, d.id)
		if err != nil {
			return err
		}
		res = core.ScopeResult{DraftID: d.id, Rev: d.rev, Paths: nonNilStrings(next), Active: active}
		if err := saveIdem(ctx, tx, req.Idem, res, nil); err != nil {
			return err
		}
		a := auditFor(c, now, "draft.scope", "draft/"+d.id, req.Idem)
		a.Detail = map[string]any{"paths": nonNilStrings(next)}
		_, err = appendAudit(ctx, tx, a)
		return err
	})
	return res, err
}

// ---------- abandon / restore / expire ----------

func (s *Service) Abandon(ctx context.Context, c core.Caller, draftID string, idem *core.Idempotency) (core.Draft, error) {
	return s.setState(ctx, c, draftID, idem, "draft.abandon", func(tx q, d draftRow) (core.DraftState, error) {
		if hasOp(c, core.OpAdmin) {
			// admins may abandon or restore anyone's draft
		} else if ok, err := s.ownsDraft(ctx, tx, c, d); err != nil {
			return 0, err
		} else if !ok {
			return 0, cerrf(apierr.OpForbidden, "draft %s belongs to %s", d.id, d.owner)
		}
		if err := refuseInFlight(d); err != nil {
			return 0, err
		}
		if !live(d.state) {
			return 0, closedErr(d)
		}
		return core.DraftAbandoned, nil
	})
}

func (s *Service) Restore(ctx context.Context, c core.Caller, draftID string, idem *core.Idempotency) (core.Draft, error) {
	return s.setState(ctx, c, draftID, idem, "draft.restore", func(tx q, d draftRow) (core.DraftState, error) {
		if hasOp(c, core.OpAdmin) {
			// admins may abandon or restore anyone's draft
		} else if ok, err := s.ownsDraft(ctx, tx, c, d); err != nil {
			return 0, err
		} else if !ok {
			return 0, cerrf(apierr.OpForbidden, "draft %s belongs to %s", d.id, d.owner)
		}
		if err := refuseInFlight(d); err != nil {
			return 0, err
		}
		if (d.state != core.DraftAbandoned && d.state != core.DraftExpired) || d.closedAt == nil || s.now().After(d.closedAt.Add(core.DraftRestoreWindow)) {
			return 0, closedErr(d)
		}
		return core.DraftOpen, nil
	})
}

func (s *Service) setState(ctx context.Context, c core.Caller, draftID string, idem *core.Idempotency, action string, next func(q, draftRow) (core.DraftState, error)) (core.Draft, error) {
	var out core.Draft
	if err := denied(auth.CheckOp(scopeOf(c), auth.OpWrite)); err != nil {
		return out, err
	}
	now := s.now()
	err := s.inTx(ctx, func(tx pgx.Tx, st *txState) error {
		d, err := s.loadDraft(ctx, tx, draftID, true)
		if err != nil {
			return err
		}
		if ok, err := s.canSeeDraft(ctx, tx, c, d); err != nil {
			return err
		} else if !ok {
			return cerrf(apierr.NotFound, "draft %s not found", draftID)
		}
		to, err := next(tx, d)
		if err != nil {
			return err
		}
		var closed *time.Time
		if to != core.DraftOpen {
			closed = &now
		}
		// A draft still in flight in a POST /commit is refused above
		// (refuseInFlight); clearing the key's link here too keeps a draft
		// changed by hand from ever being found by the key again (D45).
		if _, err := tx.Exec(ctx, `UPDATE drafts SET state = $2, closed_at = $3, last_active_at = $4, expires_at = $5, updated_at = $4,
		    commit_scope = NULL, commit_request = NULL WHERE draft_id = $1`,
			d.id, int16(to), closed, now, now.Add(core.DraftTTL)); err != nil {
			return internal(err, "update draft state")
		}
		paths, err := s.draftPaths(ctx, tx, d.id)
		if err != nil {
			return err
		}
		if err := s.emit(ctx, tx, st, c, now, outboxEvent{typ: core.EventDraftStateChanged, refID: d.refID, draftID: d.id, paths: paths,
			payload: draftStatePayload(d.id, d.state, to, 0, false)}); err != nil {
			return err
		}
		if err := s.afterStateChange(ctx, tx, st, c, d, to, now); err != nil {
			return err
		}
		nd, err := s.loadDraft(ctx, tx, d.id, false)
		if err != nil {
			return err
		}
		if out, err = s.toDraft(ctx, tx, nd, true); err != nil {
			return err
		}
		if err := saveIdem(ctx, tx, idem, out, nil); err != nil {
			return err
		}
		a := auditFor(c, now, action, "draft/"+d.id, idem)
		a.Detail = map[string]any{"from": wState(d.state), "to": wState(to)}
		_, err = appendAudit(ctx, tx, a)
		return err
	})
	return out, err
}

// systemCaller is the actor of background jobs (audit, events).
var systemCaller = core.Caller{Principal: "app:humd", ActorKind: core.ActorService}

// ExpireDrafts closes drafts past their expiry. Drafts another transaction
// holds (a write, merge, abandon or stacking on top) are skipped, not waited
// for: waiting on them while holding other expired rows could deadlock, and
// the next run picks them up.
func (s *Service) ExpireDrafts(ctx context.Context, now time.Time) (int, error) {
	now = now.UTC().Truncate(time.Microsecond)
	n := 0
	err := s.inTx(ctx, func(tx pgx.Tx, st *txState) error {
		// quiet: a temporary draft of POST /commit still in flight was never
		// announced (D45), so its expiry sends no draft.state_changed either.
		rows, err := tx.Query(ctx, `WITH x AS (SELECT draft_id, state, (kind = 2 AND commit_request IS NOT NULL) AS quiet
		    FROM drafts WHERE state IN (1, 4) AND expires_at < $1 ORDER BY draft_id FOR UPDATE SKIP LOCKED)
		  UPDATE drafts d SET state = 7, closed_at = $1, updated_at = $1, commit_scope = NULL, commit_request = NULL FROM x
		  WHERE d.draft_id = x.draft_id RETURNING d.draft_id, d.ref_id, x.state, x.quiet`, now)
		if err != nil {
			return internal(err, "expire drafts")
		}
		type ex struct {
			id    string
			refID int16
			from  core.DraftState
			quiet bool
		}
		var done []ex
		for rows.Next() {
			var e ex
			var state int16
			if err := rows.Scan(&e.id, &e.refID, &state, &e.quiet); err != nil {
				rows.Close()
				return internal(err, "scan expired draft")
			}
			e.from = core.DraftState(state)
			done = append(done, e)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return internal(err, "expire drafts")
		}
		// Lock order (see followStack): every draft stacked on an expired one
		// is locked here, before the first audit row takes audit_chain_head.
		// A write or follow on a stacked draft holds its row and then waits
		// for the chain head; taking the head first and the stacked rows
		// later (in unstackChildren) deadlocked against it.
		ids := make([]string, len(done))
		for i, e := range done {
			ids[i] = e.id
		}
		if len(ids) > 0 {
			if _, err := tx.Exec(ctx, `SELECT 1 FROM drafts WHERE stacked_on = ANY($1) AND state IN (1, 4) ORDER BY draft_id FOR UPDATE`, ids); err != nil {
				return internal(err, "lock stacked drafts")
			}
		}
		for _, e := range done {
			if !e.quiet {
				if err := s.emit(ctx, tx, st, systemCaller, now, outboxEvent{typ: core.EventDraftStateChanged, refID: e.refID, draftID: e.id,
					payload: draftStatePayload(e.id, e.from, core.DraftExpired, 0, false)}); err != nil {
					return err
				}
			}
			a := auditFor(systemCaller, now, "draft.expire", "draft/"+e.id, nil)
			if _, err := appendAudit(ctx, tx, a); err != nil {
				return err
			}
		}
		for _, e := range done {
			d, err := s.loadDraft(ctx, tx, e.id, false)
			if err != nil {
				return err
			}
			if err := s.unstackChildren(ctx, tx, st, systemCaller, d, now); err != nil {
				return err
			}
		}
		n = len(done)
		return nil
	})
	return n, err
}
