package pgcore

import (
	"context"
	"encoding/hex"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/auth"
	"github.com/airingursb/hum/internal/core"
)

const mainRefID int16 = 1

// fileState is one file in a view. A file has one of three states (8.6,
// G4): present (exists), pruned (pruned != nil: the version is inside a
// pruned_ranges row, so the file existed but its interval row was removed by
// retention), or absent (neither). A pruned file has exists = false, so code
// that only knows two states treats it as absent; every caller of lineStates
// either handles pruned or treats it as an invariant break (failIfPruned).
type fileState struct {
	exists bool
	blob   core.Hash
	mode   core.Mode
	size   int64
	pruned *prunedRow
}

// prunedRow is the pruned_ranges row covering a version, plus the hash and
// mode the file had at that version, taken from the last changeset_files row
// at or before it (changesets are never pruned, 8.6). blob is nil only if
// that row is missing, which the prune job never leaves behind.
type prunedRow struct {
	from, to   int64
	changes    int
	firstAt    time.Time
	lastAt     time.Time
	ruleSetSeq int64
	blob       *core.Hash
	mode       core.Mode
}

// asOf is the state a diff compares: a pruned file counts as present with
// the hash it had at that version.
func (f fileState) asOf() fileState {
	if f.pruned != nil && f.pruned.blob != nil {
		return fileState{exists: true, blob: *f.pruned.blob, mode: f.pruned.mode, pruned: f.pruned}
	}
	return f
}

// failIfPruned is for callers that only read versions the prune job keeps:
// the head of a line, and the base of an open draft (6.13 step 2). A pruned
// state there means the job removed a protected version.
func failIfPruned(states map[int64]fileState, where string) error {
	for id, st := range states {
		if st.pruned != nil {
			return internal(fmt.Errorf("path %d is pruned at a protected version (%s)", id, where), "read file versions")
		}
	}
	return nil
}

func (f fileState) blobPtr() *core.Hash {
	if !f.exists {
		return nil
	}
	b := f.blob
	return &b
}

func (f fileState) same(o fileState) bool {
	if !f.exists || !o.exists {
		return f.exists == o.exists
	}
	return f.blob == o.blob && f.mode == o.mode
}

var (
	refSeqRE    = regexp.MustCompile(`^(main|legacy/[a-z0-9][a-z0-9._-]{0,62})(?:@([0-9]+))?$`)
	draftSpecRE = regexp.MustCompile(`^draft/(d_[0-9A-Za-z]+)(?:@r([0-9]+))?$`)
	gitSpecRE   = regexp.MustCompile(`^git:([0-9a-f]{7,40})$`)
)

// draftRow is the drafts columns the read and write paths need.
type draftRow struct {
	id           string
	kind         core.DraftKind // drafts.kind
	refID        int16
	baseSeq      int64
	baseFrom     int16
	stackedOn    string
	stackedRev   int
	rev          int
	state        core.DraftState
	title        string
	owner        string
	keyID        string
	session      string
	runtime      string
	model        string
	ticket       string
	lastActive   time.Time
	expiresAt    time.Time
	mergedSeq    int64
	unchanged    bool
	closedAt     *time.Time
	createdAt    time.Time
	updatedAt    time.Time
	scope        []string
	conflictsCnt int
	// inFlight: a temporary draft (kind 2) whose POST /commit is still in
	// flight (commit_scope or commit_request set, D45). Only that commit
	// may write it; see refuseInFlight.
	inFlight bool
}

const draftColumns = `d.draft_id, d.kind, d.ref_id, d.base_seq, d.base_from, d.stacked_on, d.stacked_on_rev, d.rev, d.state,
	d.title, d.owner, d.key_id, d.agent_session, d.agent_runtime, d.agent_model, d.ticket, d.last_active_at,
	d.expires_at, d.merged_seq, d.merged_unchanged, d.closed_at, d.created_at, d.updated_at,
	COALESCE((SELECT array_agg(prefix ORDER BY prefix) FROM draft_scopes s WHERE s.draft_id = d.draft_id), '{}'),
	(SELECT count(*) FROM draft_conflicts x WHERE x.draft_id = d.draft_id),
	(d.kind = 2 AND (d.commit_scope IS NOT NULL OR d.commit_request IS NOT NULL))`

func scanDraft(row scanner) (draftRow, error) {
	var d draftRow
	var stacked, title, session, runtime, model, ticket *string
	var stackedRev *int32
	var state int16
	var merged *int64
	var cnt int64
	err := row.Scan(&d.id, &d.kind, &d.refID, &d.baseSeq, &d.baseFrom, &stacked, &stackedRev, &d.rev, &state,
		&title, &d.owner, &d.keyID, &session, &runtime, &model, &ticket, &d.lastActive,
		&d.expiresAt, &merged, &d.unchanged, &d.closedAt, &d.createdAt, &d.updatedAt, &d.scope, &cnt, &d.inFlight)
	if err != nil {
		return d, err
	}
	d.stackedOn, d.title, d.session, d.runtime, d.model, d.ticket = strOr(stacked), strOr(title), strOr(session), strOr(runtime), strOr(model), strOr(ticket)
	if stackedRev != nil {
		d.stackedRev = int(*stackedRev)
	}
	if merged != nil {
		d.mergedSeq = *merged
	}
	d.state = core.DraftState(state)
	d.conflictsCnt = int(cnt)
	return d, nil
}

// loadDraft reads a draft; forUpdate locks the row.
func (s *Service) loadDraft(ctx context.Context, tx q, id string, forUpdate bool) (draftRow, error) {
	sql := `SELECT ` + draftColumns + ` FROM drafts d WHERE d.draft_id = $1`
	if forUpdate {
		sql += ` FOR UPDATE OF d`
	}
	d, err := scanDraft(tx.QueryRow(ctx, sql, id))
	if isNoRows(err) {
		return d, cerrf(apierr.NotFound, "draft %s not found", id)
	}
	if err != nil {
		return d, internal(err, "read draft")
	}
	return d, nil
}

// draftPaths returns the paths the draft changed (current overlay).
func (s *Service) draftPaths(ctx context.Context, tx q, id string) ([]string, error) {
	rows, err := tx.Query(ctx, `SELECT p.path FROM draft_files f JOIN paths p ON p.path_id = f.path_id WHERE f.draft_id = $1 ORDER BY p.path`, id)
	if err != nil {
		return nil, internal(err, "read draft files")
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return nil, internal(err, "scan draft file")
		}
		out = append(out, p)
	}
	return out, internal(rows.Err(), "read draft files")
}

// ownsDraft reports whether the draft is the caller's to read, write,
// merge, abandon or restore as its owner: the same principal, for a session
// key the same agent session (13.1), and a key whose paths cover every path
// of the draft (declared scope and changed files). Child keys keep their
// parent's principal, so the principal alone would let a narrower key see
// or act on the same person's drafts outside its paths.
func (s *Service) ownsDraft(ctx context.Context, tx q, c core.Caller, d draftRow) (bool, error) {
	ok, _, err := s.ownsDraftFiles(ctx, tx, c, d)
	return ok, err
}

// ownsDraftFiles is ownsDraft that also returns the draft's paths when it
// read them (never nil then), else nil.
func (s *Service) ownsDraftFiles(ctx context.Context, tx q, c core.Caller, d draftRow) (bool, []string, error) {
	if c.Principal != d.owner {
		return false, nil, nil
	}
	if c.Kind == core.KeySession && d.session != c.AgentSession {
		return false, nil, nil
	}
	if auth.Covers(c.Paths, "/") {
		return true, nil, nil
	}
	files, err := s.draftPaths(ctx, tx, d.id)
	if err != nil {
		return false, nil, err
	}
	if files == nil {
		files = []string{}
	}
	for _, p := range append(slices.Clone(d.scope), files...) {
		if !auth.Covers(c.Paths, p) {
			return false, files, nil
		}
	}
	return true, files, nil
}

// canSeeDraft: the owner (ownsDraft), or a key with merge on every path of
// the draft (declared scope and changed files), or an admin; and in every
// case the caller may read every one of those paths by level and agent
// condition under the current policy (D43, 4.5 of #118). A draft that fails
// the level check is "not found" like any other draft the caller cannot
// see: its title and scope would tell where restricted work goes on. Admin
// does not raise the level (Q4).
func (s *Service) canSeeDraft(ctx context.Context, tx q, c core.Caller, d draftRow) (bool, error) {
	return s.canSeeDraftAuth(ctx, tx, c, d, nil)
}

// canSeeDraftAuth is canSeeDraft deciding levels under ra when it is not
// nil, so a caller that already holds the policy (merge) does not read
// policy_head again; with nil it loads ra only once the paths pass.
func (s *Service) canSeeDraftAuth(ctx context.Context, tx q, c core.Caller, d draftRow, ra *readAuth) (bool, error) {
	ok, files, err := s.canSeeDraftPaths(ctx, tx, c, d)
	if err != nil || !ok {
		return false, err
	}
	if ra == nil {
		a, err := s.readAuthOn(ctx, tx, c)
		if err != nil {
			return false, err
		}
		ra = &a
	}
	if files == nil {
		if files, err = s.draftPaths(ctx, tx, d.id); err != nil {
			return false, err
		}
	}
	for _, p := range append(slices.Clone(d.scope), files...) {
		if !ra.levelOnly(p) {
			return false, nil
		}
	}
	return true, nil
}

// canSeeDraftPaths is canSeeDraft before levels: ops and key paths only.
// files is the draft's paths when it had to read them, else nil.
func (s *Service) canSeeDraftPaths(ctx context.Context, tx q, c core.Caller, d draftRow) (ok bool, files []string, err error) {
	if hasOp(c, core.OpAdmin) {
		return true, nil, nil
	}
	if ok, files, err = s.ownsDraftFiles(ctx, tx, c, d); err != nil || ok {
		return ok, files, err
	}
	if !hasOp(c, core.OpMerge) {
		return false, nil, nil
	}
	if files == nil {
		if files, err = s.draftPaths(ctx, tx, d.id); err != nil {
			return false, nil, err
		}
		if files == nil {
			files = []string{} // read, and empty: no second read
		}
	}
	all := append(slices.Clone(d.scope), files...)
	return auth.CheckPaths(scopeOf(c), auth.OpMerge, all...) == nil, files, nil
}

func (s *Service) refByName(ctx context.Context, tx q, name string) (int16, core.RefInfo, error) {
	var id, kind int16
	var info core.RefInfo
	var hash []byte
	var reason *string
	err := tx.QueryRow(ctx, `SELECT ref_id, name, kind, head_seq, head_hash, frozen, frozen_reason, created_at FROM refs WHERE name = $1`, name).
		Scan(&id, &info.Name, &kind, &info.HeadSeq, &hash, &info.Frozen, &reason, &info.CreatedAt)
	if isNoRows(err) {
		return 0, info, cerrf(apierr.NotFound, "line %s not found", name)
	}
	if err != nil {
		return 0, info, internal(err, "read ref")
	}
	info.Kind, info.HeadHash, info.Reason, info.CreatedAt = core.RefKind(kind), mustHash(hash), strOr(reason), info.CreatedAt.UTC()
	return id, info, nil
}

func (s *Service) refName(ctx context.Context, tx q, id int16) (string, error) {
	if id == mainRefID {
		return "main", nil
	}
	var n string
	if err := tx.QueryRow(ctx, `SELECT name FROM refs WHERE ref_id = $1`, id).Scan(&n); err != nil {
		return "", internal(err, "read ref name")
	}
	return n, nil
}

// ResolveVersion parses a version string (8.1, 9.1, D3).
func (s *Service) ResolveVersion(ctx context.Context, c core.Caller, spec string) (core.ResolvedVersion, error) {
	if d := auth.CheckOp(scopeOf(c), auth.OpRead); d != nil {
		return core.ResolvedVersion{}, denied(d)
	}
	rv, _, err := s.resolve(ctx, s.pool, c, spec)
	return rv, err
}

// resolve returns the resolved version and, for draft versions, the draft.
func (s *Service) resolve(ctx context.Context, tx q, c core.Caller, spec string) (core.ResolvedVersion, *draftRow, error) {
	rv := core.ResolvedVersion{Requested: spec}
	if spec == "" {
		spec = "main"
	}
	switch {
	case spec == "main-green" || strings.HasPrefix(spec, "tag:") || strings.HasPrefix(spec, "release/") || strings.HasPrefix(spec, "tags/"):
		return rv, nil, cerrf(apierr.InvalidArgument, "version %q is not supported in v0.1 (use main, main@N, draft/<id> or git:<sha>)", spec)
	case refSeqRE.MatchString(spec):
		m := refSeqRE.FindStringSubmatch(spec)
		id, info, err := s.refByName(ctx, tx, m[1])
		if err != nil {
			return rv, nil, err
		}
		rv.Ref, rv.RefID = info.Name, id
		if m[2] == "" {
			rv.Kind, rv.Seq = core.VersionRefHead, info.HeadSeq
			return rv, nil, nil
		}
		n, err := strconv.ParseInt(m[2], 10, 64)
		if err != nil || n > info.HeadSeq {
			return rv, nil, cerrf(apierr.NotFound, "version %s does not exist (head is %s@%d)", spec, info.Name, info.HeadSeq)
		}
		rv.Kind, rv.Seq = core.VersionRefSeq, n
		return rv, nil, nil
	case draftSpecRE.MatchString(spec):
		m := draftSpecRE.FindStringSubmatch(spec)
		d, err := s.loadDraft(ctx, tx, m[1], false)
		if err != nil {
			return rv, nil, err
		}
		ok, err := s.canSeeDraft(ctx, tx, c, d)
		if err != nil {
			return rv, nil, err
		}
		if !ok {
			return rv, nil, cerrf(apierr.NotFound, "draft %s not found", d.id)
		}
		name, err := s.refName(ctx, tx, d.refID)
		if err != nil {
			return rv, nil, err
		}
		rv.Ref, rv.RefID, rv.DraftID = name, d.refID, d.id
		if m[2] == "" {
			rv.Kind, rv.Seq, rv.DraftRev = core.VersionDraft, d.baseSeq, d.rev
			return rv, &d, nil
		}
		r, _ := strconv.Atoi(m[2])
		if r > d.rev {
			return rv, nil, cerrf(apierr.NotFound, "draft %s has no revision %d (current %d)", d.id, r, d.rev)
		}
		seq, err := s.baseSeqAtRev(ctx, tx, d, r)
		if err != nil {
			return rv, nil, err
		}
		rv.Kind, rv.Seq, rv.DraftRev = core.VersionDraftRev, seq, r
		return rv, &d, nil
	case gitSpecRE.MatchString(spec):
		prefix := gitSpecRE.FindStringSubmatch(spec)[1]
		lo, hi := gitRange(prefix)
		rows, err := tx.Query(ctx, `SELECT ref_id, seq FROM git_map WHERE git_sha >= $1 AND git_sha <= $2 LIMIT 2`, lo, hi)
		if err != nil {
			return rv, nil, internal(err, "resolve git sha")
		}
		var found [][2]int64
		for rows.Next() {
			var r int16
			var seq int64
			if err := rows.Scan(&r, &seq); err != nil {
				rows.Close()
				return rv, nil, internal(err, "scan git map")
			}
			found = append(found, [2]int64{int64(r), seq})
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return rv, nil, internal(err, "resolve git sha")
		}
		if len(found) == 0 {
			return rv, nil, cerrf(apierr.NotFound, "git commit %s is not known", prefix)
		}
		if len(found) > 1 {
			return rv, nil, cerrf(apierr.InvalidArgument, "git prefix %s is ambiguous; give more characters", prefix)
		}
		name, err := s.refName(ctx, tx, int16(found[0][0]))
		if err != nil {
			return rv, nil, err
		}
		rv.Kind, rv.Ref, rv.RefID, rv.Seq = core.VersionRefSeq, name, int16(found[0][0]), found[0][1]
		return rv, nil, nil
	}
	return rv, nil, cerrf(apierr.InvalidArgument, "cannot parse version %q", spec)
}

// gitRange turns a hex prefix into the [lo, hi] byte range of 20-byte shas.
func gitRange(prefix string) ([]byte, []byte) {
	lo := prefix + strings.Repeat("0", 40-len(prefix))
	hi := prefix + strings.Repeat("f", 40-len(prefix))
	if len(prefix)%2 == 1 {
		lo = prefix + strings.Repeat("0", 40-len(prefix))
	}
	a, _ := hex.DecodeString(lo)
	b, _ := hex.DecodeString(hi)
	return a, b
}

// baseSeqAtRev is the draft's base at revision r.
func (s *Service) baseSeqAtRev(ctx context.Context, tx q, d draftRow, r int) (int64, error) {
	if r == d.rev {
		return d.baseSeq, nil
	}
	var seq int64
	err := tx.QueryRow(ctx, `SELECT base_seq FROM draft_revisions WHERE draft_id = $1 AND rev <= $2 ORDER BY rev DESC LIMIT 1`, d.id, r).Scan(&seq)
	if isNoRows(err) {
		err = tx.QueryRow(ctx, `SELECT base_seq FROM draft_revisions WHERE draft_id = $1 ORDER BY rev LIMIT 1`, d.id).Scan(&seq)
		if isNoRows(err) {
			return d.baseSeq, nil
		}
	}
	if err != nil {
		return 0, internal(err, "read draft revision")
	}
	return seq, nil
}

// lineStates is Q1 batched: the state of files at refID@seq.
func lineStates(ctx context.Context, tx q, refID int16, seq int64, ids []int64) (map[int64]fileState, error) {
	out := make(map[int64]fileState, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := tx.Query(ctx, `SELECT path_id, blob, mode, size FROM path_versions
	 WHERE ref_id = $1 AND path_id = ANY($2) AND from_seq <= $3 AND (to_seq IS NULL OR to_seq > $3)`, refID, ids, seq)
	if err != nil {
		return nil, internal(err, "read file versions")
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var blob []byte
		var mode int16
		var f fileState
		if err := rows.Scan(&id, &blob, &mode, &f.size); err != nil {
			return nil, internal(err, "scan file version")
		}
		f.exists, f.blob, f.mode = true, mustHash(blob), core.Mode(mode)
		out[id] = f
	}
	if err := rows.Err(); err != nil {
		return nil, internal(err, "read file versions")
	}
	rows.Close()
	var rest []int64
	for _, id := range ids {
		if _, ok := out[id]; !ok {
			rest = append(rest, id)
		}
	}
	if len(rest) == 0 {
		return out, nil
	}
	pr, err := prunedAt(ctx, tx, refID, seq, rest)
	if err != nil {
		return nil, err
	}
	for id, r := range pr {
		out[id] = fileState{pruned: r}
	}
	return out, nil
}

// prunedAt is the second lookup of 8.6: for files with no interval row at
// refID@seq, the pruned_ranges row covering seq (a primary key range probe)
// and the hash the file had then.
func prunedAt(ctx context.Context, tx q, refID int16, seq int64, ids []int64) (map[int64]*prunedRow, error) {
	out := map[int64]*prunedRow{}
	rows, err := tx.Query(ctx, `SELECT pr.path_id, pr.from_seq, pr.to_seq, pr.change_count, pr.first_at, pr.last_at, pr.rule_set_seq, cf.new_blob, cf.new_mode
	  FROM pruned_ranges pr
	  LEFT JOIN LATERAL (SELECT f.new_blob, f.new_mode FROM changeset_files f
	     WHERE f.path_id = pr.path_id AND f.ref_id = pr.ref_id AND f.seq <= $3 ORDER BY f.seq DESC LIMIT 1) cf ON true
	 WHERE pr.ref_id = $1 AND pr.path_id = ANY($2) AND pr.from_seq <= $3 AND pr.to_seq > $3`, refID, ids, seq)
	if err != nil {
		return nil, internal(err, "read pruned ranges")
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var r prunedRow
		var blob []byte
		var mode *int16
		if err := rows.Scan(&id, &r.from, &r.to, &r.changes, &r.firstAt, &r.lastAt, &r.ruleSetSeq, &blob, &mode); err != nil {
			return nil, internal(err, "scan pruned range")
		}
		r.firstAt, r.lastAt, r.blob = r.firstAt.UTC(), r.lastAt.UTC(), toHash(blob)
		if mode != nil {
			r.mode = core.Mode(*mode)
		}
		out[id] = &r
	}
	return out, internal(rows.Err(), "read pruned ranges")
}

// overlayRow is a draft's change to one path at some revision.
type overlayRow struct {
	pathID   int64
	path     string
	baseBlob *core.Hash
	baseMode core.Mode
	newBlob  *core.Hash
	newMode  core.Mode
	rev      int
}

// draftOverlay returns the draft's changes: current (rev <= 0 or == d.rev)
// from draft_files, older revisions from draft_file_revs.
func (s *Service) draftOverlay(ctx context.Context, tx q, d draftRow, rev int, prefix string) ([]overlayRow, error) {
	var sql string
	args := []any{d.id}
	if rev <= 0 || rev >= d.rev {
		sql = `SELECT f.path_id, p.path, f.base_blob, f.base_mode, f.new_blob, f.new_mode, f.rev
		  FROM draft_files f JOIN paths p ON p.path_id = f.path_id WHERE f.draft_id = $1`
	} else {
		sql = `SELECT DISTINCT ON (f.path_id) f.path_id, p.path, f.base_blob, f.base_mode, f.new_blob, f.new_mode, f.rev
		  FROM draft_file_revs f JOIN paths p ON p.path_id = f.path_id WHERE f.draft_id = $1 AND f.rev <= $2`
		args = append(args, rev)
	}
	if prefix != "" && prefix != "/" {
		sql += ` AND p.path LIKE $` + strconv.Itoa(len(args)+1)
		args = append(args, likePrefix(prefix))
	}
	if rev > 0 && rev < d.rev {
		sql += ` ORDER BY f.path_id, f.rev DESC`
	}
	rows, err := tx.Query(ctx, sql, args...)
	if err != nil {
		return nil, internal(err, "read draft overlay")
	}
	defer rows.Close()
	var out []overlayRow
	for rows.Next() {
		var o overlayRow
		var bb, nb []byte
		var bm, nm *int16
		if err := rows.Scan(&o.pathID, &o.path, &bb, &bm, &nb, &nm, &o.rev); err != nil {
			return nil, internal(err, "scan draft overlay")
		}
		o.baseBlob, o.newBlob = toHash(bb), toHash(nb)
		if bm != nil {
			o.baseMode = core.Mode(*bm)
		}
		if nm != nil {
			o.newMode = core.Mode(*nm)
		}
		out = append(out, o)
	}
	slices.SortFunc(out, func(a, b overlayRow) int { return strings.Compare(a.path, b.path) })
	return out, internal(rows.Err(), "read draft overlay")
}

func likePrefix(p string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(p) + "%"
}

// view is a resolved version ready for lookups.
type view struct {
	rv      core.ResolvedVersion
	draft   *draftRow
	overlay map[int64]overlayRow // draft versions only; a stacked draft's includes the drafts below
	byPath  map[string]overlayRow
	own     map[string]overlayRow // the draft's own rows (draft versions only)
	below   *view                 // stacked drafts: the current view of the draft below
}

func (s *Service) openView(ctx context.Context, tx q, c core.Caller, spec string) (*view, error) {
	rv, d, err := s.resolve(ctx, tx, c, spec)
	if err != nil {
		return nil, err
	}
	if d == nil {
		return &view{rv: rv}, nil
	}
	rev := 0
	if rv.Kind == core.VersionDraftRev {
		rev = rv.DraftRev
	}
	return s.draftView(ctx, tx, rv, *d, rev)
}

// states returns file states for path ids in the view.
func (v *view) states(ctx context.Context, tx q, ids []int64) (map[int64]fileState, error) {
	out, err := lineStates(ctx, tx, v.rv.RefID, v.rv.Seq, ids)
	if err != nil {
		return nil, err
	}
	for _, id := range ids {
		if o, ok := v.overlay[id]; ok {
			out[id] = o.state()
		}
	}
	return out, nil
}

func (o overlayRow) state() fileState {
	if o.newBlob == nil {
		return fileState{}
	}
	return fileState{exists: true, blob: *o.newBlob, mode: o.newMode}
}

// versionName renders a resolved version as a fixed version string.
func versionName(rv core.ResolvedVersion) string {
	switch rv.Kind {
	case core.VersionDraft, core.VersionDraftRev:
		return "draft/" + rv.DraftID + "@r" + strconv.Itoa(rv.DraftRev)
	}
	return rv.Ref + "@" + strconv.FormatInt(rv.Seq, 10)
}
