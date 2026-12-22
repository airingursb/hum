package api

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"unicode/utf8"

	"github.com/airingursb/hum/internal/core"
)

// Limits from openapi (initial values, D26). Text limits are maxLength:
// characters (code points), not bytes.
const (
	MaxDraftPaths   = 200
	MaxTitleLen     = 200
	MaxChanges      = 1000
	MaxMessageLen   = 10000
	MaxReasonLen    = 500
	MaxResolutions  = 1000
	MaxKeyNameLen   = 200
	MinKeyExpiresIn = 60 // seconds
)

// wireAs asserts the result type core returned, so a core bug becomes a
// clean INTERNAL instead of a panic.
func wireAs[T any](f func(T) any) func(any) (any, error) {
	return func(res any) (any, error) {
		v, ok := res.(T)
		if !ok {
			return nil, fmt.Errorf("api: core returned %T, want %T", res, *new(T))
		}
		return f(v), nil
	}
}

type openDraftReq struct {
	Title     *string  `json:"title"`
	Paths     []string `json:"paths"`
	Base      string   `json:"base"`
	StackedOn *string  `json:"stacked_on"`
	Ticket    string   `json:"ticket"`
}

func (rc *reqCtx) openDraft() (writeOp, error) {
	var req openDraftReq
	if err := rc.decodeBody(&req); err != nil {
		return writeOp{}, err
	}
	if req.Title == nil {
		return writeOp{}, badArg("title is required")
	}
	if utf8.RuneCountInString(*req.Title) > MaxTitleLen {
		return writeOp{}, badArg("title is longer than 200 characters")
	}
	if len(req.Paths) == 0 {
		return writeOp{}, badArg("paths must declare at least one file or directory prefix")
	}
	if len(req.Paths) > MaxDraftPaths {
		return writeOp{}, badArg("at most 200 declared paths")
	}
	in := core.OpenDraftRequest{Title: *req.Title, Paths: req.Paths, Base: req.Base, Ticket: req.Ticket}
	if req.StackedOn != nil {
		in.StackedOn = *req.StackedOn
	}
	return writeOp{
		status: http.StatusCreated,
		run: func(ctx context.Context, idem *core.Idempotency) (any, error) {
			in.Idem = idem
			return rc.s.core.OpenDraft(ctx, rc.caller, in)
		},
		wire: wireAs(func(r core.OpenDraftResult) any { return toDraftOpened(r) }),
	}, nil
}

func (rc *reqCtx) getDraft() (int, any, error) {
	d, err := rc.s.core.GetDraft(rc.r.Context(), rc.caller, rc.r.PathValue("draft_id"))
	if err != nil {
		return 0, nil, err
	}
	rc.w.Header().Set("X-Hum-Draft-Rev", strconv.Itoa(d.Rev))
	return http.StatusOK, toDraft(d, true), nil
}

type changeReq struct {
	Path       *string       `json:"path"`
	Op         *string       `json:"op"`
	BaseBlob   *string       `json:"base_blob"`
	Mode       string        `json:"mode"`
	ContentB64 *string       `json:"content_b64"`
	NewBlob    *string       `json:"new_blob"`
	CopyFrom   *wireCopyFrom `json:"copy_from"`
	Resolve    bool          `json:"resolve"`
}

type changesReq struct {
	ExpectedRev *int        `json:"expected_rev"`
	Message     string      `json:"message"`
	Changes     []changeReq `json:"changes"`
}

func (rc *reqCtx) writeChanges() (writeOp, error) {
	// VERSION_PRUNED here (a touched path or a copy source pruned from the
	// draft's base view) answers "hum sync <draft>" (versionPrunedNext).
	rc.ec.draftWrite = true
	var req changesReq
	if err := rc.decodeBody(&req); err != nil {
		return writeOp{}, err
	}
	if req.ExpectedRev == nil || *req.ExpectedRev < 0 {
		return writeOp{}, badArg("expected_rev is required (0 or more)")
	}
	if utf8.RuneCountInString(req.Message) > MaxMessageLen {
		return writeOp{}, badArg("message is longer than 10000 characters")
	}
	if len(req.Changes) == 0 {
		return writeOp{}, badArg("changes must hold at least one change")
	}
	if len(req.Changes) > MaxChanges {
		return writeOp{}, tooLarge("at most 1000 changes per write", MaxChanges, int64(len(req.Changes)))
	}
	changes := make([]core.Change, 0, len(req.Changes))
	for i, c := range req.Changes {
		ch, err := toChange(fmt.Sprintf("changes[%d]", i), c)
		if err != nil {
			return writeOp{}, err
		}
		changes = append(changes, ch)
	}
	in := core.WriteChangesRequest{DraftID: rc.r.PathValue("draft_id"), ExpectedRev: *req.ExpectedRev, Message: req.Message, Changes: changes}
	return writeOp{
		run: func(ctx context.Context, idem *core.Idempotency) (any, error) {
			in.Idem = idem
			return rc.s.core.WriteChanges(ctx, rc.caller, in)
		},
		wire: wireAs(func(r core.WriteChangesResult) any { return toRevision(r) }),
	}, nil
}

// toChange checks the wire shape of one change (9.4, D13): op known;
// add/modify carry exactly one of content_b64, new_blob, copy_from;
// delete/chmod carry none. Path rules, base_blob and scope are core's.
func toChange(field string, c changeReq) (core.Change, error) {
	if c.Path == nil || *c.Path == "" {
		return core.Change{}, badArg(field + ".path is required")
	}
	if c.Op == nil {
		return core.Change{}, badArg(field + ".op is required")
	}
	op, err := parseFileOp(*c.Op)
	if err != nil {
		return core.Change{}, badArg(field + "." + err.Error())
	}
	mode, err := parseMode(c.Mode)
	if err != nil {
		return core.Change{}, badArg(field + "." + err.Error())
	}
	sources := 0
	for _, set := range []bool{c.ContentB64 != nil, c.NewBlob != nil, c.CopyFrom != nil} {
		if set {
			sources++
		}
	}
	switch op {
	case core.OpAdd, core.OpModify:
		if sources != 1 {
			return core.Change{}, badArg(field + ": add and modify need exactly one of content_b64, new_blob, copy_from")
		}
	default:
		if sources != 0 {
			return core.Change{}, badArg(field + ": delete and chmod take no content")
		}
	}
	ch := core.Change{Path: *c.Path, Op: op, Mode: mode, Resolve: c.Resolve}
	if ch.BaseBlob, err = optHash(field+".base_blob", c.BaseBlob); err != nil {
		return core.Change{}, err
	}
	if ch.Content, err = decodeContent(field+".content_b64", c.ContentB64); err != nil {
		return core.Change{}, err
	}
	if ch.NewBlob, err = optHash(field+".new_blob", c.NewBlob); err != nil {
		return core.Change{}, err
	}
	if ch.CopyFrom, err = toCopySource(field+".copy_from", c.CopyFrom); err != nil {
		return core.Change{}, err
	}
	return ch, nil
}

type rebaseReq struct {
	ExpectedRev *int   `json:"expected_rev"`
	To          string `json:"to"`
}

func (rc *reqCtx) rebaseDraft() (writeOp, error) {
	var req rebaseReq
	if err := rc.decodeBody(&req); err != nil {
		return writeOp{}, err
	}
	if req.ExpectedRev == nil || *req.ExpectedRev < 0 {
		return writeOp{}, badArg("expected_rev is required (0 or more)")
	}
	in := core.RebaseRequest{DraftID: rc.r.PathValue("draft_id"), ExpectedRev: *req.ExpectedRev, To: req.To}
	return writeOp{
		run: func(ctx context.Context, idem *core.Idempotency) (any, error) {
			in.Idem = idem
			return rc.s.core.Rebase(ctx, rc.caller, in)
		},
		wire: wireAs(func(r core.WriteChangesResult) any { return toRevision(r) }),
	}, nil
}

type resolutionReq struct {
	Path       *string       `json:"path"`
	Take       *string       `json:"take"`
	ContentB64 *string       `json:"content_b64"`
	NewBlob    *string       `json:"new_blob"`
	CopyFrom   *wireCopyFrom `json:"copy_from"`
}

type resolveReq struct {
	ExpectedRev *int            `json:"expected_rev"`
	Resolutions []resolutionReq `json:"resolutions"`
}

func (rc *reqCtx) resolveConflicts() (writeOp, error) {
	var req resolveReq
	if err := rc.decodeBody(&req); err != nil {
		return writeOp{}, err
	}
	if req.ExpectedRev == nil || *req.ExpectedRev < 0 {
		return writeOp{}, badArg("expected_rev is required (0 or more)")
	}
	if len(req.Resolutions) == 0 {
		return writeOp{}, badArg("resolutions must hold at least one entry")
	}
	if len(req.Resolutions) > MaxResolutions {
		return writeOp{}, tooLarge("at most 1000 resolutions per call", MaxResolutions, int64(len(req.Resolutions)))
	}
	res := make([]core.Resolution, 0, len(req.Resolutions))
	for i, r := range req.Resolutions {
		field := fmt.Sprintf("resolutions[%d]", i)
		if r.Path == nil || *r.Path == "" {
			return writeOp{}, badArg(field + ".path is required")
		}
		if r.Take == nil || !takeOK(*r.Take) {
			return writeOp{}, badArg(field + ".take must be draft, target or content")
		}
		sources := 0
		for _, set := range []bool{r.ContentB64 != nil, r.NewBlob != nil, r.CopyFrom != nil} {
			if set {
				sources++
			}
		}
		take := core.Take(*r.Take)
		if take == core.TakeContent && sources != 1 {
			return writeOp{}, badArg(field + ": take=content needs exactly one of content_b64, new_blob, copy_from")
		}
		if take != core.TakeContent && sources != 0 {
			return writeOp{}, badArg(field + ": content is only taken with take=content")
		}
		out := core.Resolution{Path: *r.Path, Take: take}
		var err error
		if out.Content, err = decodeContent(field+".content_b64", r.ContentB64); err != nil {
			return writeOp{}, err
		}
		if out.NewBlob, err = optHash(field+".new_blob", r.NewBlob); err != nil {
			return writeOp{}, err
		}
		if out.CopyFrom, err = toCopySource(field+".copy_from", r.CopyFrom); err != nil {
			return writeOp{}, err
		}
		res = append(res, out)
	}
	in := core.ResolveRequest{DraftID: rc.r.PathValue("draft_id"), ExpectedRev: *req.ExpectedRev, Resolutions: res}
	return writeOp{
		run: func(ctx context.Context, idem *core.Idempotency) (any, error) {
			in.Idem = idem
			return rc.s.core.Resolve(ctx, rc.caller, in)
		},
		wire: wireAs(func(r core.WriteChangesResult) any { return toRevision(r) }),
	}, nil
}

type mergeReq struct {
	Rev *int `json:"rev"`
}

func (rc *reqCtx) mergeDraft() (writeOp, error) {
	var req mergeReq
	if err := rc.decodeBody(&req); err != nil {
		return writeOp{}, err
	}
	if req.Rev == nil || *req.Rev < 1 {
		return writeOp{}, badArg("rev is required (1 or more): the draft's current revision")
	}
	in := core.MergeRequest{DraftID: rc.r.PathValue("draft_id"), Rev: *req.Rev}
	return writeOp{
		run: func(ctx context.Context, idem *core.Idempotency) (any, error) {
			in.Idem = idem
			return rc.s.core.Merge(ctx, rc.caller, in)
		},
		wire: wireAs(func(r core.MergeResult) any { return toMerge(r) }),
	}, nil
}

type reasonReq struct {
	Reason string `json:"reason"`
}

func (rc *reqCtx) abandonDraft() (writeOp, error) {
	var req reasonReq
	if len(rc.body) > 0 {
		if err := unmarshal(rc.body, &req); err != nil {
			return writeOp{}, err
		}
	}
	if utf8.RuneCountInString(req.Reason) > MaxReasonLen {
		return writeOp{}, badArg("reason is longer than 500 characters")
	}
	id := rc.r.PathValue("draft_id")
	return writeOp{
		run: func(ctx context.Context, idem *core.Idempotency) (any, error) {
			// TODO(core): Drafts.Abandon takes no reason although openapi
			// accepts one (ReasonRequest); it is validated and then dropped.
			return rc.s.core.Abandon(ctx, rc.caller, id, idem)
		},
		wire: wireAs(func(d core.Draft) any { return toDraft(d, true) }),
	}, nil
}
