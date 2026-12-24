package api

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/auth"
	"github.com/airingursb/hum/internal/core"
)

// wireError is the 9.7 error object. code, message, next and details are
// always present; request_id and retryable are the two optional extras (D5).
type wireError struct {
	Code      apierr.Code `json:"code"`
	Message   string      `json:"message"`
	Next      []string    `json:"next"`
	Details   any         `json:"details"`
	RequestID string      `json:"request_id,omitempty"`
	Retryable bool        `json:"retryable"`
}

type wireErrorEnvelope struct {
	Error wireError `json:"error"`
}

// errorContext fills <placeholders> in default "next" commands with values
// the HTTP layer knows (draft id from the URL, path from the details).
type errorContext struct {
	requestID string
	draftID   string
	// draftWrite marks POST /drafts/{draft_id}/changes, the one route whose
	// VERSION_PRUNED answer is "hum sync <draft>" (versionPrunedNext). Other
	// routes under /drafts/{draft_id} carry draftID but not this.
	draftWrite bool
	// commit marks POST /commit, which has no draft in its URL: the draft
	// route defaults of BASE_MISMATCH, BLOB_MISSING and REF_MOVED would name
	// a <draft> nobody can use, so commitNext replaces them.
	commit bool
	// log receives 5xx responses (logServerError); nil logs nothing.
	log *slog.Logger
	// mask hides concealed paths in what log receives (logmask.go).
	mask *logMask
}

// toCoreError turns any error into a *core.Error. Non-core errors become
// INTERNAL with a generic message; their text is never sent (13.1).
func toCoreError(err error) *core.Error {
	var ce *core.Error
	if errors.As(err, &ce) && ce != nil {
		if _, ok := apierr.Specs[ce.Code]; ok {
			return ce
		}
	}
	var d *auth.Denied
	if errors.As(err, &d) && d != nil {
		return deniedError(d)
	}
	return &core.Error{Code: apierr.Internal, Message: "internal error", Cause: err}
}

// deniedError converts an auth check failure into the core error the API
// renders (PATH_FORBIDDEN / OP_FORBIDDEN / MERGE_NOT_ALLOWED details).
func deniedError(d *auth.Denied) *core.Error {
	if d.Code == apierr.InvalidArgument {
		return &core.Error{Code: d.Code, Message: d.Message}
	}
	ops := make([]core.Op, len(d.KeyOps))
	for i, o := range d.KeyOps {
		ops[i] = core.Op(o)
	}
	return &core.Error{
		Code:    d.Code,
		Message: d.Message,
		Details: &core.PathForbiddenDetails{
			Path:     d.Path,
			Need:     core.Op(d.Need),
			KeyID:    d.KeyID,
			KeyPaths: d.KeyPaths,
			KeyOps:   ops,
		},
	}
}

// renderError builds the status and envelope for err.
func renderError(err error, ec errorContext) (int, wireErrorEnvelope) {
	ce := toCoreError(err)
	spec := apierr.Specs[ce.Code]
	next := ce.Next
	if len(next) == 0 {
		next = fillNext(spec.Next, ce, ec)
	}
	return apierr.HTTPStatus(ce.Code), wireErrorEnvelope{Error: wireError{
		Code:      ce.Code,
		Message:   ce.Message,
		Next:      nonNil(next),
		Details:   renderDetails(ce.Details),
		RequestID: ec.requestID,
		Retryable: spec.Retryable,
	}}
}

// encodeError renders err as (status, JSON body).
func encodeError(err error, ec errorContext) (int, []byte, error) {
	status, env := renderError(err, ec)
	b, mErr := json.Marshal(env)
	return status, b, mErr
}

func fillNext(defaults []string, ce *core.Error, ec errorContext) []string {
	if len(defaults) == 0 {
		return nil
	}
	if ec.commit {
		if n, ok := commitNext[ce.Code]; ok {
			defaults = n
		}
	}
	repl := []string{}
	draft := ec.draftID
	path := ""
	switch d := ce.Details.(type) {
	case *core.BaseMismatchDetails:
		if len(d.Paths) > 0 {
			path = d.Paths[0].Path
		}
	case *core.PathForbiddenDetails:
		path = d.Path
	case *core.InvalidPathDetails:
		path = d.Path
	case *core.DraftClosedDetails:
		if draft == "" {
			draft = d.DraftID
		}
	case *core.RevMismatchDetails:
		if draft == "" {
			draft = d.DraftID
		}
	case *core.ConflictDetails:
		if draft == "" {
			draft = d.DraftID
		}
	case *core.VersionPrunedDetails:
		path = d.Path
		if d.OldestKept != "" {
			repl = append(repl, "<oldest_kept>", d.OldestKept)
		}
		defaults = versionPrunedNext(defaults, d, ec)
		if draft == "" {
			draft = draftOfVersion(d.Version)
		}
	case *core.CollisionDetails:
		path = d.Path
	case *core.PurgedDetails:
		path = d.Path
	case *core.ContentInUseDetails:
		if len(d.Paths) > 0 {
			path = d.Paths[0]
		}
	}
	if draft != "" {
		repl = append(repl, "<draft>", draft)
	}
	if path != "" {
		repl = append(repl, "<path>", path)
	}
	if len(repl) == 0 {
		return defaults
	}
	r := strings.NewReplacer(repl...)
	out := make([]string, len(defaults))
	for i, s := range defaults {
		out[i] = r.Replace(s)
	}
	return out
}

// commitNext is next for errors of POST /commit that the core leaves without
// one (docs/errors.md, POST /commit). The temporary draft is abandoned on
// BASE_MISMATCH and BLOB_MISSING and still in flight on REF_MOVED, so none
// of them points at a draft.
var commitNext = map[apierr.Code][]string{
	apierr.BaseMismatch: {"hum cat <path>", "hum commit ...  # read again, then send with a new idempotency key"},
	apierr.BlobMissing:  {"hum draft new ...  # POST /commit takes no uploads: open a draft, hum write, then hum submit"},
	apierr.RefMoved:     {"hum commit ...  # same idempotency key"},
}

// VERSION_PRUNED next commands outside a read on main (D42, docs/errors.md),
// chosen by what the request was, not by whether the URL names a draft:
//   - POST /drafts/{id}/changes (ec.draftWrite): the draft's base view has
//     the path pruned, either a path the write touches or a copy source, so
//     the way on is to move the draft's base with "hum sync <draft>". No
//     other route under /drafts/{id} (diff, conflicts, scope, rebase,
//     resolve, ...) gets this.
//   - no oldest_kept and the version is a draft revision: content of a closed
//     draft's revision, nothing kept to read instead, so point at the draft
//     and the path's history.
//   - no oldest_kept otherwise: only the path's history.
//   - anything else (a read on main) keeps the defaults
//     ("hum cat <path> --ref <oldest_kept>", "hum log <path>").
var (
	prunedDraftWriteNext = []string{"hum sync <draft>"}
	prunedRevisionNext   = []string{"hum draft show <draft>", "hum log <path>"}
	prunedNoKeptNext     = []string{"hum log <path>"}
)

func versionPrunedNext(defaults []string, d *core.VersionPrunedDetails, ec errorContext) []string {
	switch {
	case ec.draftWrite:
		return prunedDraftWriteNext
	case d.OldestKept == "" && draftOfVersion(d.Version) != "":
		return prunedRevisionNext
	case d.OldestKept == "":
		// No version to read instead: leave out "hum cat --ref <oldest_kept>".
		return prunedNoKeptNext
	}
	return defaults
}

// draftOfVersion returns the draft id of a version "draft/d_...[@rN]", or "".
func draftOfVersion(v string) string {
	id, ok := strings.CutPrefix(v, "draft/")
	if !ok {
		return ""
	}
	id, _, _ = strings.Cut(id, "@")
	return id
}

// ---------- details ----------

type wirePathForbiddenDet struct {
	Path     string   `json:"path,omitempty"`
	Need     string   `json:"need,omitempty"`
	KeyID    string   `json:"key_id,omitempty"`
	KeyPaths []string `json:"key_paths"`
	KeyOps   []string `json:"key_ops"`
	// v0.2 (D43): only when a level without conceal was the reason; core
	// leaves both nil otherwise, and then they are omitted.
	NeedLevel *int `json:"need_level,omitempty"`
	PathLevel *int `json:"path_level,omitempty"`
}

type wireInvalidPathDet struct {
	Path   string `json:"path"`
	Reason string `json:"reason"`
}

type wireBaseMismatch struct {
	Path     string  `json:"path"`
	Expected *string `json:"expected"`
	Actual   *string `json:"actual"`
}

type wireBaseMismatchDet struct {
	Paths []wireBaseMismatch `json:"paths"`
}

type wireRevMismatchDet struct {
	DraftID  string `json:"draft_id"`
	Expected int    `json:"expected"`
	Current  int    `json:"current"`
}

type wireUploadProbe struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
}

type wireBlobMissingDet struct {
	Missing []wireUploadProbe `json:"missing"`
}

type wireHashMismatchDet struct {
	Expected string `json:"expected"`
	Actual   string `json:"actual"`
	Size     int64  `json:"size"`
}

type wireScopeDet struct {
	DraftID string   `json:"draft_id"`
	Paths   []string `json:"paths"`
	Scope   []string `json:"scope"`
}

type wireCollisionDet struct {
	Path      string `json:"path"`
	OtherPath string `json:"other_path"`
}

type wireDraftClosedDet struct {
	DraftID      string  `json:"draft_id"`
	State        string  `json:"state"`
	MergedSeq    *int64  `json:"merged_seq"`
	Unchanged    bool    `json:"unchanged"`
	RestoreUntil *string `json:"restore_until"`
}

type wireStackDet struct {
	DraftID   string `json:"draft_id"`
	StackedOn string `json:"stacked_on"`
	Below     string `json:"below"`
}

type wireRefMovedDet struct {
	Ref      string `json:"ref"`
	Attempts int    `json:"attempts"`
	HeadSeq  int64  `json:"head_seq"`
}

type wireRetentionRuleRef struct {
	Repo         string `json:"repo"`
	Pattern      string `json:"pattern"`
	KeepVersions *int   `json:"keep_versions"`
	KeepDays     *int   `json:"keep_days"`
}

// wireVersionPrunedDet is openapi VersionPrunedDetails. Only path and
// version are required: content read through a closed draft's revision or a
// draft diff has no pruned range, and then pruned, oldest_kept and rule are
// left out rather than sent empty (D42).
type wireVersionPrunedDet struct {
	Path       string                `json:"path"`
	Version    string                `json:"version"`
	Pruned     *wirePrunedRange      `json:"pruned,omitempty"`
	OldestKept string                `json:"oldest_kept,omitempty"`
	Rule       *wireRetentionRuleRef `json:"rule,omitempty"`
}

type wireConfigInvalidDet struct {
	File   string `json:"file"`
	Line   int    `json:"line"`
	Field  string `json:"field,omitempty"`
	Reason string `json:"reason"`
}

type wireHunk struct {
	BaseLines   wireLineRange `json:"base_lines"`
	TargetLines wireLineRange `json:"target_lines"`
	DraftLines  wireLineRange `json:"draft_lines"`
	Base        string        `json:"base,omitempty"`
	Target      string        `json:"target,omitempty"`
	Draft       string        `json:"draft,omitempty"`
	Truncated   bool          `json:"truncated"`
}

type wireTargetChange struct {
	Seq          int64   `json:"seq"`
	Author       string  `json:"author"`
	AgentSession *string `json:"agent_session"`
	DraftID      *string `json:"draft_id"`
	Ticket       *string `json:"ticket"`
}

type wireConflict struct {
	Path          string             `json:"path"`
	Kind          string             `json:"kind"`
	Strategy      string             `json:"strategy,omitempty"`
	Base          *string            `json:"base"`
	Target        *string            `json:"target"`
	Draft         *string            `json:"draft"`
	TargetChanges []wireTargetChange `json:"target_changes"`
	Hunks         []wireHunk         `json:"hunks,omitempty"`
	OtherPath     string             `json:"other_path,omitempty"`
	Command       string             `json:"command,omitempty"`
	Resolve       []string           `json:"resolve"`
}

type wireConflictDet struct {
	DraftID string `json:"draft_id"`
	Rev     int    `json:"rev"`
	BaseSeq int64  `json:"base_seq"`
	Against string `json:"against"`
	// DraftState is set only by POST /commit (D45).
	DraftState string         `json:"draft_state,omitempty"`
	Conflicts  []wireConflict `json:"conflicts"`
}

func toPrunedRange(p core.PrunedRange) wirePrunedRange {
	return wirePrunedRange{From: p.From, To: p.To, Changes: p.Changes, FirstAt: timeOmit(p.FirstAt), LastAt: timeOmit(p.LastAt)}
}

func toVersionPruned(d core.VersionPrunedDetails) wireVersionPrunedDet {
	w := wireVersionPrunedDet{Path: d.Path, Version: d.Version, OldestKept: d.OldestKept}
	if d.Pruned != (core.PrunedRange{}) {
		p := toPrunedRange(d.Pruned)
		w.Pruned = &p
	}
	if d.Rule != (core.RetentionRuleRef{}) {
		w.Rule = &wireRetentionRuleRef{Repo: d.Rule.Repo, Pattern: d.Rule.Pattern, KeepVersions: intPtr(d.Rule.KeepVersions), KeepDays: intPtr(d.Rule.KeepDays)}
	}
	return w
}

func toConflictDetails(d core.ConflictDetails) wireConflictDet {
	w := wireConflictDet{DraftID: d.DraftID, Rev: d.Rev, BaseSeq: d.BaseSeq, Against: d.Against, Conflicts: make([]wireConflict, 0, len(d.Conflicts))}
	if d.DraftState != 0 {
		w.DraftState = draftStateStr(d.DraftState)
	}
	for _, c := range d.Conflicts {
		wc := wireConflict{
			Path:          c.Path,
			Kind:          conflictKindStr(c.Kind),
			Strategy:      strategyStr(c.Strategy),
			Base:          hashPtr(c.Base),
			Target:        hashPtr(c.Target),
			Draft:         hashPtr(c.Draft),
			TargetChanges: make([]wireTargetChange, 0, len(c.TargetChanges)),
			OtherPath:     c.OtherPath,
			Command:       c.Command,
			Resolve:       make([]string, 0, len(c.Resolve)),
		}
		for _, tc := range c.TargetChanges {
			wc.TargetChanges = append(wc.TargetChanges, wireTargetChange{
				Seq: tc.Seq, Author: tc.Author, AgentSession: strPtr(tc.AgentSession), DraftID: strPtr(tc.DraftID), Ticket: strPtr(tc.Ticket),
			})
		}
		for _, h := range c.Hunks {
			wc.Hunks = append(wc.Hunks, wireHunk{
				BaseLines:   wireLineRange(h.BaseLines),
				TargetLines: wireLineRange(h.TargetLines),
				DraftLines:  wireLineRange(h.DraftLines),
				Base:        h.Base, Target: h.Target, Draft: h.Draft, Truncated: h.Truncated,
			})
		}
		for _, t := range c.Resolve {
			wc.Resolve = append(wc.Resolve, string(t))
		}
		w.Conflicts = append(w.Conflicts, wc)
	}
	return w
}

// renderDetails maps core's *Details values to their snake_case JSON shapes
// (openapi components/schemas/*Details). nil becomes {} (9.7: details is
// always present). A value of an unknown type is not sent: it could carry
// internal field names or data.
func renderDetails(d any) any {
	switch v := d.(type) {
	case nil:
		return struct{}{}
	case *core.PathForbiddenDetails:
		return wirePathForbiddenDet{Path: v.Path, Need: string(v.Need), KeyID: v.KeyID, KeyPaths: nonNil(v.KeyPaths), KeyOps: opsStr(v.KeyOps),
			NeedLevel: levelPtr(v.NeedLevel), PathLevel: levelPtr(v.PathLevel)}
	case *core.InvalidPathDetails:
		return wireInvalidPathDet{Path: v.Path, Reason: v.Reason}
	case *core.BaseMismatchDetails:
		w := wireBaseMismatchDet{Paths: make([]wireBaseMismatch, 0, len(v.Paths))}
		for _, p := range v.Paths {
			w.Paths = append(w.Paths, wireBaseMismatch{Path: p.Path, Expected: hashPtr(p.Expected), Actual: hashPtr(p.Actual)})
		}
		return w
	case *core.RevMismatchDetails:
		return wireRevMismatchDet{DraftID: v.DraftID, Expected: v.Expected, Current: v.Current}
	case *core.BlobMissingDetails:
		w := wireBlobMissingDet{Missing: make([]wireUploadProbe, 0, len(v.Missing))}
		for _, m := range v.Missing {
			w.Missing = append(w.Missing, wireUploadProbe{Path: m.Path, SHA256: hashStr(m.SHA256), Size: m.Size})
		}
		return w
	case *core.HashMismatchDetails:
		return wireHashMismatchDet{Expected: hashStr(v.Declared), Actual: hashStr(v.Actual), Size: v.Size}
	case *core.ScopeDetails:
		return wireScopeDet{DraftID: v.DraftID, Paths: nonNil(v.Paths), Scope: nonNil(v.Scope)}
	case *core.CollisionDetails:
		return wireCollisionDet{Path: v.Path, OtherPath: v.OtherPath}
	case *core.DraftClosedDetails:
		return wireDraftClosedDet{DraftID: v.DraftID, State: draftStateStr(v.State), MergedSeq: int64Ptr(v.MergedSeq), Unchanged: v.Unchanged, RestoreUntil: v.RestoreUntil}
	case *core.StackDetails:
		return wireStackDet{DraftID: v.DraftID, StackedOn: v.StackedOn, Below: draftStateStr(v.Below)}
	case *core.RefMovedDetails:
		return wireRefMovedDet{Ref: v.Ref, Attempts: v.Attempts, HeadSeq: v.HeadSeq}
	case *core.VersionPrunedDetails:
		return toVersionPruned(*v)
	case *core.PurgedDetails:
		return toPurgedDet(*v)
	case *core.ContentInUseDetails:
		return wireContentInUseDet{Blob: hashStr(v.Blob), Paths: nonNil(v.Paths), Truncated: v.Truncated}
	case *core.ConfigInvalidDetails:
		return wireConfigInvalidDet{File: v.File, Line: v.Line, Field: v.Field, Reason: v.Reason}
	case *core.ConflictDetails:
		return toConflictDetails(*v)
	case map[string]any:
		return v // HTTP-layer details built here (e.g. TOO_LARGE limit/actual)
	}
	return struct{}{}
}

// logServerError logs a 5xx at error level with the request id and the
// internal cause (core.Error.Cause), which is never sent to the client
// (13.1), so the server log has something to go on. Concealed paths in the
// message and cause are logged as hashes (13.4, logmask.go).
func logServerError(ec errorContext, status int, err error) {
	if status < 500 || ec.log == nil || err == nil {
		return
	}
	ce := toCoreError(err)
	mask := ec.mask.masker()
	args := []any{"request_id", ec.requestID, "status", status, "code", string(ce.Code), "message", mask(ce.Message)}
	if ce.Cause != nil {
		args = append(args, "cause", mask(ce.Cause.Error()))
	}
	ec.log.Error("request failed", args...)
}

// writeError writes err as the 9.7 envelope; 5xx are logged.
func writeError(w http.ResponseWriter, err error, ec errorContext) {
	status, body, mErr := encodeError(err, ec)
	if mErr != nil {
		err = &core.Error{Code: apierr.Internal, Message: "internal error", Cause: mErr}
		status, body, _ = encodeError(err, ec)
	}
	logServerError(ec, status, err)
	if ce := toCoreError(err); ce.Code == apierr.IdemInProgress || ce.Code == apierr.RateLimited || ce.Code == apierr.Unavailable {
		if w.Header().Get("Retry-After") == "" {
			w.Header().Set("Retry-After", "1")
		}
	}
	writeJSONBytes(w, status, body)
}

func writeJSONBytes(w http.ResponseWriter, status int, body []byte) {
	if status == http.StatusNoContent {
		w.WriteHeader(status)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

func writeJSON(w http.ResponseWriter, status int, v any, ec errorContext) {
	b, err := json.Marshal(v)
	if err != nil {
		writeError(w, err, ec)
		return
	}
	writeJSONBytes(w, status, b)
}

// badArg is a shortcut for INVALID_ARGUMENT.
func badArg(msg string) error { return &core.Error{Code: apierr.InvalidArgument, Message: msg} }
