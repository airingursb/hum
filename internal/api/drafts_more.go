package api

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/airingursb/hum/internal/core"
)

// Draft endpoints beyond the core loop: list, diff, conflicts, scope and
// restore (9.2). Who may see or change a draft is core's (Drafts comments).

func parseDraftState(s string) (core.DraftState, error) {
	for st := core.DraftOpen; st <= core.DraftFolded; st++ {
		if draftStateStr(st) == s {
			return st, nil
		}
	}
	return 0, fmt.Errorf("state %q is not a draft state", s)
}

// draftKindStr is openapi DraftKind; 0 (a draft core did not label) is
// "draft".
func draftKindStr(k core.DraftKind) string {
	if k == core.DraftCommit {
		return "commit"
	}
	return "draft"
}

func parseDraftKind(s string) (core.DraftKind, error) {
	switch s {
	case "draft":
		return core.DraftNormal, nil
	case "commit":
		return core.DraftCommit, nil
	}
	return 0, fmt.Errorf("kind %q is not a draft kind (draft, commit)", s)
}

// prefixParam checks an optional PathOrPrefix query parameter.
func prefixParam(name, v string) error {
	if v != "" && !strings.HasPrefix(v, "/") {
		return badArg("query parameter " + name + " must be an absolute path starting with /")
	}
	return nil
}

func (rc *reqCtx) listDrafts() (int, any, error) {
	q := rc.r.URL.Query()
	var states []core.DraftState
	if raw := q.Get("state"); raw != "" {
		for _, s := range strings.Split(raw, ",") {
			st, err := parseDraftState(s)
			if err != nil {
				return 0, nil, badArg(err.Error())
			}
			states = append(states, st)
		}
	}
	prefix := q.Get("prefix")
	if err := prefixParam("prefix", prefix); err != nil {
		return 0, nil, err
	}
	var kind core.DraftKind
	if raw := q.Get("kind"); raw != "" {
		k, err := parseDraftKind(raw)
		if err != nil {
			return 0, nil, badArg(err.Error())
		}
		kind = k
	}
	page, err := pageParams(q)
	if err != nil {
		return 0, nil, err
	}
	res, err := rc.s.core.ListDrafts(rc.r.Context(), rc.caller, core.ListDraftsRequest{Owner: q.Get("owner"), States: states, Prefix: prefix, Kind: kind, Page: page})
	if err != nil {
		return 0, nil, err
	}
	out := wireDraftList{Drafts: make([]wireDraft, 0, len(res.Drafts)), NextCursor: cursor(res.NextCursor)}
	for _, d := range res.Drafts {
		out.Drafts = append(out.Drafts, toDraft(d, false))
	}
	return http.StatusOK, out, nil
}

type wireDraftList struct {
	Drafts     []wireDraft `json:"drafts"`
	NextCursor *string     `json:"next_cursor"`
}

// diffFormat checks the DiffFormat parameter and reports whether unified
// text diffs were asked for.
func diffFormat(q url.Values) (unified bool, err error) {
	switch q.Get("format") {
	case "", "files":
		return false, nil
	case "unified":
		return true, nil
	}
	return false, badArg("format must be files or unified")
}

// diffReply turns a core diff into the wire shape, with unified text diffs
// when asked for.
func (rc *reqCtx) diffReply(res core.DiffResult, unified bool) (int, any, error) {
	out := toDiff(res)
	if !unified {
		return http.StatusOK, out, nil
	}
	u, err := addUnified(rc.r.Context(), rc.s.core, rc.caller, res)
	if err != nil {
		return 0, nil, err
	}
	for i := range out.Entries {
		out.Entries[i].Unified = u[out.Entries[i].Path]
	}
	return http.StatusOK, out, nil
}

func (rc *reqCtx) draftDiff() (int, any, error) {
	q := rc.r.URL.Query()
	rev, err := intParam(q, "rev", 0, 1, 1<<31-1)
	if err != nil {
		return 0, nil, err
	}
	against := 0
	switch a := q.Get("against"); {
	case a == "" || a == "base":
	case strings.HasPrefix(a, "r"):
		n, err := strconv.Atoi(a[1:])
		if err != nil || n < 1 || strconv.Itoa(n) != a[1:] {
			return 0, nil, badArg("against must be base or rN with N >= 1")
		}
		against = n
	default:
		return 0, nil, badArg("against must be base or rN with N >= 1")
	}
	if rev != 0 && against >= rev {
		return 0, nil, badArg("against must be an earlier revision than rev")
	}
	unified, err := diffFormat(q)
	if err != nil {
		return 0, nil, err
	}
	res, err := rc.s.core.DraftDiff(rc.r.Context(), rc.caller, core.DraftDiffRequest{DraftID: rc.r.PathValue("draft_id"), Rev: rev, Against: against})
	if err != nil {
		return 0, nil, err
	}
	return rc.diffReply(res, unified)
}

func (rc *reqCtx) draftConflicts() (int, any, error) {
	id := rc.r.PathValue("draft_id")
	d, err := rc.s.core.Conflicts(rc.r.Context(), rc.caller, id)
	if err != nil {
		return 0, nil, err
	}
	if d == nil {
		// No conflicts: the same object with an empty list (openapi).
		d = &core.ConflictDetails{DraftID: id}
	}
	return http.StatusOK, toConflictDetails(*d), nil
}

func (rc *reqCtx) restoreDraft() (writeOp, error) {
	id := rc.r.PathValue("draft_id")
	return writeOp{
		run: func(ctx context.Context, idem *core.Idempotency) (any, error) {
			return rc.s.core.Restore(ctx, rc.caller, id, idem)
		},
		wire: wireAs(func(d core.Draft) any { return toDraft(d, true) }),
	}, nil
}

type scopeReq struct {
	ExpectedRev *int     `json:"expected_rev"`
	Add         []string `json:"add"`
	Remove      []string `json:"remove"`
}

func (rc *reqCtx) changeDraftScope() (writeOp, error) {
	var req scopeReq
	if err := rc.decodeBody(&req); err != nil {
		return writeOp{}, err
	}
	if req.ExpectedRev == nil || *req.ExpectedRev < 0 {
		return writeOp{}, badArg("expected_rev is required (0 or more)")
	}
	if len(req.Add)+len(req.Remove) == 0 {
		return writeOp{}, badArg("add or remove must list at least one path")
	}
	for _, f := range []struct {
		field string
		list  []string
	}{{"add", req.Add}, {"remove", req.Remove}} {
		field, list := f.field, f.list
		if len(list) > MaxDraftPaths {
			return writeOp{}, badArg(fmt.Sprintf("at most %d paths in %s", MaxDraftPaths, field))
		}
		for i, p := range list {
			if !strings.HasPrefix(p, "/") {
				return writeOp{}, badArg(fmt.Sprintf("%s[%d] must be an absolute path starting with /", field, i))
			}
		}
	}
	in := core.ScopeRequest{DraftID: rc.r.PathValue("draft_id"), ExpectedRev: *req.ExpectedRev, Add: req.Add, Remove: req.Remove}
	return writeOp{
		run: func(ctx context.Context, idem *core.Idempotency) (any, error) {
			in.Idem = idem
			return rc.s.core.SetScope(ctx, rc.caller, in)
		},
		wire: wireAs(func(r core.ScopeResult) any {
			return wireScope{DraftID: r.DraftID, Rev: r.Rev, Paths: nonNil(r.Paths), ActiveChanges: toActive(r.Active)}
		}),
	}, nil
}

type wireScope struct {
	DraftID       string             `json:"draft_id"`
	Rev           int                `json:"rev"`
	Paths         []string           `json:"paths"`
	ActiveChanges []wireActiveChange `json:"active_changes"`
}
