package api

import (
	"encoding/hex"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/airingursb/hum/internal/core"
)

// This file maps core types to the JSON shapes of api/openapi.yaml
// (components/schemas). Field names are snake_case; optional values that are
// nullable in the schema are pointers so they render as null.

// ---------- scalars ----------

func hashStr(h core.Hash) string { return "sha256:" + hex.EncodeToString(h[:]) }

func hashPtr(h *core.Hash) *string {
	if h == nil {
		return nil
	}
	s := hashStr(*h)
	return &s
}

// hashOmit renders a hash, or nil (omitted) for the zero hash.
func hashOmit(h core.Hash) *string {
	if h == (core.Hash{}) {
		return nil
	}
	return hashPtr(&h)
}

func parseHash(s string) (core.Hash, error) {
	var h core.Hash
	rest, ok := strings.CutPrefix(s, "sha256:")
	if !ok || len(rest) != 64 || strings.ToLower(rest) != rest {
		return h, fmt.Errorf("%q is not sha256:<64 lowercase hex>", s)
	}
	if _, err := hex.Decode(h[:], []byte(rest)); err != nil {
		return h, fmt.Errorf("%q is not sha256:<64 lowercase hex>", s)
	}
	return h, nil
}

func timeStr(t time.Time) string { return t.UTC().Format(time.RFC3339) }

func timePtr(t *time.Time) *string {
	if t == nil || t.IsZero() {
		return nil
	}
	s := timeStr(*t)
	return &s
}

func timeOmit(t time.Time) *string {
	if t.IsZero() {
		return nil
	}
	return timePtr(&t)
}

func strPtr(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func intPtr(n int) *int {
	if n == 0 {
		return nil
	}
	return &n
}

func int64Ptr(n int64) *int64 {
	if n == 0 {
		return nil
	}
	return &n
}

func nonNil[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}

func cursor(c string) *string { return strPtr(c) }

// ---------- enums ----------

func modeStr(m core.Mode) string {
	switch m {
	case core.ModeFile:
		return "file"
	case core.ModeExec:
		return "exec"
	case core.ModeSymlink:
		return "symlink"
	case core.ModeGitlink:
		return "gitlink"
	}
	return ""
}

func modeOmit(m core.Mode) *string { return strPtr(modeStr(m)) }

func parseMode(s string) (core.Mode, error) {
	switch s {
	case "":
		return 0, nil
	case "file":
		return core.ModeFile, nil
	case "exec":
		return core.ModeExec, nil
	case "symlink":
		return core.ModeSymlink, nil
	case "gitlink":
		return core.ModeGitlink, nil
	}
	return 0, fmt.Errorf("mode %q is not one of file, exec, symlink, gitlink", s)
}

func fileOpStr(o core.FileOp) string {
	switch o {
	case core.OpAdd:
		return "add"
	case core.OpModify:
		return "modify"
	case core.OpDelete:
		return "delete"
	case core.OpChmod:
		return "chmod"
	}
	return ""
}

func parseFileOp(s string) (core.FileOp, error) {
	switch s {
	case "add":
		return core.OpAdd, nil
	case "modify":
		return core.OpModify, nil
	case "delete":
		return core.OpDelete, nil
	case "chmod":
		return core.OpChmod, nil
	}
	return 0, fmt.Errorf("op %q is not one of add, modify, delete, chmod", s)
}

func draftStateStr(s core.DraftState) string {
	switch s {
	case core.DraftOpen:
		return "open"
	case core.DraftInReview:
		return "in_review"
	case core.DraftMergeable:
		return "mergeable"
	case core.DraftConflicted:
		return "conflicted"
	case core.DraftMerged:
		return "merged"
	case core.DraftAbandoned:
		return "abandoned"
	case core.DraftExpired:
		return "expired"
	case core.DraftFolded:
		return "folded"
	}
	return ""
}

func strategyStr(s core.Strategy) string {
	switch s {
	case core.StrategyText:
		return "text"
	case core.StrategyAppend:
		return "append"
	case core.StrategyRegenerate:
		return "regenerate"
	case core.StrategyJSON:
		return "json"
	case core.StrategyAST:
		return "ast"
	case core.StrategyNone:
		return "none"
	}
	return ""
}

func conflictKindStr(k core.ConflictKind) string {
	switch k {
	case core.ConflictBothModified:
		return "both_modified"
	case core.ConflictModifyDelete:
		return "modify_delete"
	case core.ConflictAddAdd:
		return "add_add"
	case core.ConflictBinary:
		return "binary"
	case core.ConflictMode:
		return "mode"
	case core.ConflictRegenerate:
		return "regenerate"
	case core.ConflictCaseCollision:
		return "case_collision"
	case core.ConflictFileDir:
		return "file_dir"
	case core.ConflictStackParentGone:
		return "stack_parent_gone"
	}
	return ""
}

func takeOK(t string) bool {
	switch core.Take(t) {
	case core.TakeDraft, core.TakeTarget, core.TakeContent:
		return true
	}
	return false
}

func keyKindStr(k core.KeyKind) string {
	switch k {
	case core.KeyPerson:
		return "person"
	case core.KeyService:
		return "service"
	case core.KeySession:
		return "session"
	case core.KeyBuild:
		return "build"
	}
	return ""
}

func parseKeyKind(s string) (core.KeyKind, error) {
	switch s {
	case "person":
		return core.KeyPerson, nil
	case "service":
		return core.KeyService, nil
	case "session":
		return core.KeySession, nil
	case "build":
		return core.KeyBuild, nil
	}
	return 0, fmt.Errorf("kind %q is not one of person, service, session, build", s)
}

func actorKindStr(k core.ActorKind) string {
	switch k {
	case core.ActorHuman:
		return "human"
	case core.ActorAgent:
		return "agent"
	case core.ActorService:
		return "service"
	case core.ActorImport:
		return "import"
	}
	return ""
}

func refKindStr(k core.RefKind) string {
	switch k {
	case core.RefMain:
		return "main"
	case core.RefRelease:
		return "release"
	case core.RefLegacy:
		return "legacy"
	}
	return ""
}

func opsStr(ops []core.Op) []string {
	out := make([]string, len(ops))
	for i, o := range ops {
		out[i] = string(o)
	}
	return out
}

// ---------- versions ----------

// versionRef is the "ref" field of read responses: the line name, or
// draft/<id> for draft views (assumed; see the report).
func versionRef(v core.ResolvedVersion) string {
	if v.DraftID != "" {
		return "draft/" + v.DraftID
	}
	return v.Ref
}

// versionPinned renders a resolved version as a fixed version string:
// main@1230, legacy/hum@88, draft/d_x@r2.
func versionPinned(v core.ResolvedVersion) string {
	if v.DraftID != "" {
		return fmt.Sprintf("draft/%s@r%d", v.DraftID, v.DraftRev)
	}
	return fmt.Sprintf("%s@%d", v.Ref, v.Seq)
}

func draftRevPtr(v core.ResolvedVersion) *int {
	if v.Kind == core.VersionDraft || v.Kind == core.VersionDraftRev {
		r := v.DraftRev
		return &r
	}
	return nil
}

// ---------- shared objects ----------

type wireProvenance struct {
	Author       string            `json:"author"`
	AuthorName   string            `json:"author_name,omitempty"`
	AuthorEmail  string            `json:"author_email,omitempty"`
	OnBehalfOf   *string           `json:"on_behalf_of"`
	ActorKind    string            `json:"actor_kind,omitempty"`
	KeyID        *string           `json:"key_id"`
	AgentSession *string           `json:"agent_session"`
	AgentRuntime *string           `json:"agent_runtime"`
	AgentModel   *string           `json:"agent_model"`
	Ticket       *string           `json:"ticket"`
	Labels       map[string]string `json:"labels,omitempty"`
}

func toProvenance(p core.Provenance) wireProvenance {
	return wireProvenance{
		Author:       p.Author,
		AuthorName:   p.AuthorName,
		AuthorEmail:  p.AuthorEmail,
		OnBehalfOf:   strPtr(p.OnBehalfOf),
		ActorKind:    actorKindStr(p.ActorKind),
		KeyID:        strPtr(p.KeyID),
		AgentSession: strPtr(p.AgentSession),
		AgentRuntime: strPtr(p.AgentRuntime),
		AgentModel:   strPtr(p.AgentModel),
		Ticket:       strPtr(p.Ticket),
		Labels:       p.Labels,
	}
}

type wireActiveChange struct {
	Path         string  `json:"path"`
	DraftID      string  `json:"draft_id"`
	Title        *string `json:"title"`
	Owner        string  `json:"owner"`
	AgentSession *string `json:"agent_session"`
	Ticket       *string `json:"ticket"`
	Rev          int     `json:"rev"`
	State        string  `json:"state,omitempty"`
	How          string  `json:"how"`
	Scope        *string `json:"scope,omitempty"`
	LastActiveAt string  `json:"last_active_at"`
	ExpiresAt    string  `json:"expires_at"`
}

func toActive(in []core.ActiveChange) []wireActiveChange {
	out := make([]wireActiveChange, 0, len(in))
	for _, a := range in {
		out = append(out, wireActiveChange{
			Path:         a.Path,
			DraftID:      a.DraftID,
			Title:        strPtr(a.Title),
			Owner:        a.Owner,
			AgentSession: strPtr(a.AgentSession),
			Ticket:       strPtr(a.Ticket),
			Rev:          a.Rev,
			State:        draftStateStr(a.State),
			How:          a.How,
			Scope:        strPtr(a.Scope),
			LastActiveAt: timeStr(a.LastActiveAt),
			ExpiresAt:    timeStr(a.ExpiresAt),
		})
	}
	return out
}

type wireLineRange struct {
	From int `json:"from"`
	To   int `json:"to"`
}

type wireLineSlice struct {
	From int    `json:"from"`
	To   int    `json:"to"`
	Text string `json:"text"`
}

// ---------- reads ----------

type wireRef struct {
	Name         string  `json:"name"`
	Kind         string  `json:"kind"`
	HeadSeq      int64   `json:"head_seq"`
	HeadHash     string  `json:"head_hash"`
	Frozen       bool    `json:"frozen"`
	FrozenReason *string `json:"frozen_reason"`
	CreatedAt    *string `json:"created_at,omitempty"`
}

type wireRefList struct {
	Refs []wireRef `json:"refs"`
}

func toRefList(in []core.RefInfo) wireRefList {
	out := wireRefList{Refs: make([]wireRef, 0, len(in))}
	for _, r := range in {
		out.Refs = append(out.Refs, wireRef{
			Name:         r.Name,
			Kind:         refKindStr(r.Kind),
			HeadSeq:      r.HeadSeq,
			HeadHash:     hashStr(r.HeadHash),
			Frozen:       r.Frozen,
			FrozenReason: strPtr(r.Reason),
			CreatedAt:    timeOmit(r.CreatedAt),
		})
	}
	return out
}

type wireTreeEntry struct {
	Name     string          `json:"name"`
	Type     string          `json:"type"`
	Mode     *string         `json:"mode,omitempty"`
	Blob     *string         `json:"blob,omitempty"`
	Size     *int64          `json:"size,omitempty"`
	Children []wireTreeEntry `json:"children,omitempty"`
	Pruned   bool            `json:"pruned,omitempty"`
	// Level is sent for every entry: 0 is a real level (public).
	Level      int             `json:"level"`
	LastChange *wireLastChange `json:"last_change,omitempty"`
	// GitSHA1 is sent with git_sha1=true, files and symlinks only.
	GitSHA1 *string `json:"git_sha1,omitempty"`
}

type wireLastChange struct {
	Seq       int64  `json:"seq"`
	CreatedAt string `json:"created_at"`
}

// wireChangeInfo is openapi TreeChange: a changeset a tree entry's
// last_change points at.
type wireChangeInfo struct {
	Seq       int64          `json:"seq"`
	Message   string         `json:"message"`
	DraftID   *string        `json:"draft_id"`
	DraftRev  *int           `json:"draft_rev"`
	By        wireProvenance `json:"by"`
	CreatedAt string         `json:"created_at"`
}

// toChangeInfos renders TreePage.Changes; nil (field left out) unless the
// request asked for last_change, so a client can tell an older server that
// ignored the parameter from a page with no files.
func toChangeInfos(in []core.ChangeInfo, asked bool) *[]wireChangeInfo {
	if !asked {
		return nil
	}
	out := make([]wireChangeInfo, 0, len(in))
	for _, c := range in {
		out = append(out, wireChangeInfo{Seq: c.Seq, Message: c.Message, DraftID: strPtr(c.DraftID), DraftRev: intPtr(c.DraftRev),
			By: toProvenance(c.By), CreatedAt: timeStr(c.CreatedAt)})
	}
	return &out
}

func toTreeEntries(in []core.TreeEntry) []wireTreeEntry {
	out := make([]wireTreeEntry, 0, len(in))
	for _, e := range in {
		w := wireTreeEntry{Name: e.Name, Type: string(e.Type), Pruned: e.Pruned, Level: int(e.Level)}
		if e.Type != core.EntryDir {
			w.Mode = modeOmit(e.Mode)
			if !e.Pruned {
				w.Blob = hashOmit(e.Blob)
				size := e.Size
				w.Size = &size
			}
		}
		if len(e.Children) > 0 {
			w.Children = toTreeEntries(e.Children)
		}
		if e.LastChange != nil {
			w.LastChange = &wireLastChange{Seq: e.LastChange.Seq, CreatedAt: timeStr(e.LastChange.CreatedAt)}
		}
		if e.GitSHA1 != nil {
			id := hex.EncodeToString(e.GitSHA1[:])
			w.GitSHA1 = &id
		}
		out = append(out, w)
	}
	return out
}

type wireTree struct {
	Ref        string          `json:"ref"`
	Seq        int64           `json:"seq"`
	DraftRev   *int            `json:"draft_rev"`
	Path       string          `json:"path"`
	Entries    []wireTreeEntry `json:"entries"`
	NextCursor *string         `json:"next_cursor"`
	// Changes is a pointer so that an asked-for empty list is sent as []
	// and an unasked one is left out.
	Changes *[]wireChangeInfo `json:"changes,omitempty"`
}

type wireFileResult struct {
	Path        string                `json:"path"`
	Exists      bool                  `json:"exists"`
	Blob        *string               `json:"blob,omitempty"`
	Mode        *string               `json:"mode,omitempty"`
	Size        *int64                `json:"size,omitempty"`
	IsText      *bool                 `json:"is_text,omitempty"`
	TotalLines  *int                  `json:"total_lines,omitempty"`
	Content     *string               `json:"content,omitempty"`
	ContentB64  []byte                `json:"content_b64,omitempty"`
	Ranges      []wireLineSlice       `json:"ranges,omitempty"`
	DownloadURL string                `json:"download_url,omitempty"`
	Truncated   bool                  `json:"truncated,omitempty"`
	Error       string                `json:"error,omitempty"`
	Pruned      *wireVersionPrunedDet `json:"pruned,omitempty"`
	Purged      *wirePurgedDet        `json:"purged,omitempty"`
	// Level is set when Exists (also when pruned); a missing or concealed
	// file has none, so the two stay indistinguishable.
	Level *int `json:"level,omitempty"`
}

func toFileResult(f core.FileResult, withLines bool) wireFileResult {
	w := wireFileResult{Path: f.Path, Exists: f.Exists}
	if !f.Exists {
		return w
	}
	level := int(f.Level)
	w.Level = &level
	if f.Purged != nil {
		w.Error = "PURGED"
		p := toPurgedDet(*f.Purged)
		w.Purged = &p
		return w
	}
	if f.Pruned != nil {
		w.Error = "VERSION_PRUNED"
		p := toVersionPruned(*f.Pruned)
		w.Pruned = &p
		return w
	}
	w.Blob = hashOmit(f.Blob)
	w.Mode = modeOmit(f.Mode)
	size := f.Size
	w.Size = &size
	isText := f.IsText
	w.IsText = &isText
	if f.IsText {
		tl := f.TotalLines
		w.TotalLines = &tl
	}
	switch {
	case withLines:
		w.Ranges = make([]wireLineSlice, 0, len(f.Ranges))
		for _, r := range f.Ranges {
			w.Ranges = append(w.Ranges, wireLineSlice{From: r.From, To: r.To, Text: r.Text})
		}
	case f.DownloadURL != "":
		w.DownloadURL = f.DownloadURL
	case f.IsText && utf8.Valid(f.Content):
		c := string(f.Content)
		w.Content = &c
	default:
		// Binary content is base64 (encoding/json encodes []byte as std
		// base64). So is text that is not valid UTF-8 (is_text only means no
		// NUL near the start): a JSON string would replace its bad bytes, and
		// the reader would get content that does not match blob.
		w.ContentB64 = f.Content
		if w.ContentB64 == nil {
			w.ContentB64 = []byte{}
		}
	}
	w.Truncated = f.Truncated
	return w
}

type wireFileResponse struct {
	Ref      string `json:"ref"`
	Seq      int64  `json:"seq"`
	DraftRev *int   `json:"draft_rev"`
	wireFileResult
	ActiveChanges []wireActiveChange `json:"active_changes,omitempty"`
}

type wireBatchGetResponse struct {
	Ref           string             `json:"ref"`
	Seq           int64              `json:"seq"`
	DraftRev      *int               `json:"draft_rev"`
	Files         []wireFileResult   `json:"files"`
	ActiveChanges []wireActiveChange `json:"active_changes,omitempty"`
}

type wirePrunedRange struct {
	From    string  `json:"from"`
	To      string  `json:"to"`
	Changes int     `json:"changes"`
	FirstAt *string `json:"first_at,omitempty"`
	LastAt  *string `json:"last_at,omitempty"`
}

type wireHistoryEntry struct {
	Kind      string           `json:"kind"`
	Pruned    *wirePrunedRange `json:"pruned,omitempty"`
	Ref       string           `json:"ref"`
	Seq       *int64           `json:"seq,omitempty"`
	Op        string           `json:"op,omitempty"`
	OldBlob   *string          `json:"old_blob,omitempty"`
	NewBlob   *string          `json:"new_blob,omitempty"`
	Message   *string          `json:"message,omitempty"`
	DraftID   *string          `json:"draft_id,omitempty"`
	DraftRev  *int             `json:"draft_rev,omitempty"`
	By        *wireProvenance  `json:"by,omitempty"`
	CreatedAt *string          `json:"created_at,omitempty"`
	// Directory history only.
	FileCount      *int                `json:"file_count,omitempty"`
	Files          []wireChangesetFile `json:"files,omitempty"`
	FilesTruncated bool                `json:"files_truncated,omitempty"`
}

type wireHistory struct {
	Path       string             `json:"path"`
	Entries    []wireHistoryEntry `json:"entries"`
	NextCursor *string            `json:"next_cursor"`
}

func toHistory(path string, p core.HistoryPage) wireHistory {
	dir := strings.HasSuffix(path, "/")
	out := wireHistory{Path: path, Entries: make([]wireHistoryEntry, 0, len(p.Entries)), NextCursor: cursor(p.NextCursor)}
	for _, e := range p.Entries {
		kind := string(e.Kind)
		if kind == "" {
			kind = string(core.HistoryChange)
		}
		w := wireHistoryEntry{Kind: kind, Ref: e.Ref}
		if e.Kind == core.HistoryPruned {
			if e.Pruned != nil {
				pr := toPrunedRange(*e.Pruned)
				w.Pruned = &pr
			}
			out.Entries = append(out.Entries, w)
			continue
		}
		seq := e.Seq
		w.Seq = &seq
		w.Op = fileOpStr(e.Op)
		w.OldBlob = hashPtr(e.OldBlob)
		w.NewBlob = hashPtr(e.NewBlob)
		msg := e.Message
		w.Message = &msg
		w.DraftID = strPtr(e.DraftID)
		w.DraftRev = intPtr(e.DraftRev)
		by := toProvenance(e.By)
		w.By = &by
		w.CreatedAt = timeOmit(e.CreatedAt)
		if dir {
			n := e.FileCount
			w.FileCount = &n
			if e.Files != nil {
				w.Files = toChangesetFiles(e.Files)
			}
			w.FilesTruncated = e.FilesTruncated
		}
		out.Entries = append(out.Entries, w)
	}
	return out
}

type wireDiffEntry struct {
	Path    string  `json:"path"`
	Op      string  `json:"op"`
	OldBlob *string `json:"old_blob"`
	NewBlob *string `json:"new_blob"`
	OldMode *string `json:"old_mode"`
	NewMode *string `json:"new_mode"`
	Unified string  `json:"unified,omitempty"`
	Pruned  bool    `json:"pruned,omitempty"`
	Purged  bool    `json:"purged,omitempty"`
}

type wireDiff struct {
	From    string          `json:"from"`
	To      string          `json:"to"`
	Entries []wireDiffEntry `json:"entries"`
}

func toDiff(d core.DiffResult) wireDiff {
	out := wireDiff{From: versionPinned(d.From), To: versionPinned(d.To), Entries: make([]wireDiffEntry, 0, len(d.Entries))}
	for _, e := range d.Entries {
		out.Entries = append(out.Entries, wireDiffEntry{
			Path:    e.Path,
			Op:      fileOpStr(e.Op),
			OldBlob: hashPtr(e.OldBlob),
			NewBlob: hashPtr(e.NewBlob),
			OldMode: modeOmit(e.OldMode),
			NewMode: modeOmit(e.NewMode),
			Pruned:  e.Pruned,
			Purged:  e.Purged,
		})
	}
	return out
}

type wireActiveChanges struct {
	Items []wireActiveChange `json:"items"`
}

// ---------- drafts ----------

type wireDraftBase struct {
	Ref          string  `json:"ref"`
	Seq          int64   `json:"seq"`
	Requested    string  `json:"requested"`
	StackedOn    *string `json:"stacked_on"`
	StackedOnRev *int    `json:"stacked_on_rev"`
}

func toDraftBase(d core.Draft) wireDraftBase {
	req := d.Requested
	if req == "" {
		req = "main" // 9.4: base.requested is "main" when the client sent none
	}
	b := wireDraftBase{Ref: d.Ref, Seq: d.BaseSeq, Requested: req, StackedOn: strPtr(d.StackedOn)}
	if d.StackedOn != "" {
		r := d.StackedOnRev
		b.StackedOnRev = &r
	}
	return b
}

type wireDraftOpened struct {
	DraftID       string             `json:"draft_id"`
	State         string             `json:"state"`
	Rev           int                `json:"rev"`
	Base          wireDraftBase      `json:"base"`
	Paths         []string           `json:"paths"`
	ExpiresAt     string             `json:"expires_at"`
	ActiveChanges []wireActiveChange `json:"active_changes"`
}

func toDraftOpened(r core.OpenDraftResult) wireDraftOpened {
	d := r.Draft
	return wireDraftOpened{
		DraftID:       d.ID,
		State:         draftStateStr(d.State),
		Rev:           d.Rev,
		Base:          toDraftBase(d),
		Paths:         nonNil(d.Paths),
		ExpiresAt:     timeStr(d.ExpiresAt),
		ActiveChanges: toActive(r.Active),
	}
}

type wireDraftFile struct {
	Path     string  `json:"path"`
	Op       string  `json:"op"`
	BaseBlob *string `json:"base_blob"`
	NewBlob  *string `json:"new_blob"`
	Mode     *string `json:"mode,omitempty"`
	Rev      int     `json:"rev"`
}

func toDraftFiles(in []core.DraftFile) []wireDraftFile {
	out := make([]wireDraftFile, 0, len(in))
	for _, f := range in {
		out = append(out, wireDraftFile{
			Path:     f.Path,
			Op:       fileOpStr(f.Op),
			BaseBlob: hashPtr(f.BaseBlob),
			NewBlob:  hashPtr(f.NewBlob),
			Mode:     modeOmit(f.NewMode),
			Rev:      f.Rev,
		})
	}
	return out
}

type wireDraft struct {
	DraftID         string           `json:"draft_id"`
	Kind            string           `json:"kind"`
	Ref             string           `json:"ref"`
	State           string           `json:"state"`
	Rev             int              `json:"rev"`
	Base            wireDraftBase    `json:"base"`
	Title           *string          `json:"title"`
	Ticket          *string          `json:"ticket"`
	Owner           string           `json:"owner"`
	By              wireProvenance   `json:"by"`
	Paths           []string         `json:"paths"`
	Files           *[]wireDraftFile `json:"files,omitempty"` // omitted in lists
	Conflicts       int              `json:"conflicts"`
	MergedSeq       *int64           `json:"merged_seq"`
	MergedUnchanged bool             `json:"merged_unchanged"`
	LastActiveAt    *string          `json:"last_active_at,omitempty"`
	ExpiresAt       string           `json:"expires_at"`
	ClosedAt        *string          `json:"closed_at"`
	RestoreUntil    *string          `json:"restore_until"`
	CreatedAt       string           `json:"created_at"`
	UpdatedAt       string           `json:"updated_at"`
}

func toDraft(d core.Draft, withFiles bool) wireDraft {
	w := wireDraft{
		DraftID:         d.ID,
		Kind:            draftKindStr(d.Kind),
		Ref:             d.Ref,
		State:           draftStateStr(d.State),
		Rev:             d.Rev,
		Base:            toDraftBase(d),
		Title:           strPtr(d.Title),
		Ticket:          strPtr(d.Ticket),
		Owner:           d.Owner,
		By:              toProvenance(d.By),
		Paths:           nonNil(d.Paths),
		Conflicts:       d.Conflicts,
		MergedSeq:       int64Ptr(d.MergedSeq),
		MergedUnchanged: d.MergedUnchanged,
		LastActiveAt:    timeOmit(d.LastActiveAt),
		ExpiresAt:       timeStr(d.ExpiresAt),
		ClosedAt:        timePtr(d.ClosedAt),
		CreatedAt:       timeStr(d.CreatedAt),
		UpdatedAt:       timeStr(d.UpdatedAt),
	}
	if withFiles {
		files := toDraftFiles(d.Files)
		w.Files = &files
	}
	// restore_until is not in core.Draft; derived from closed_at + the
	// restore window for abandoned/expired drafts (assumed per 7.1, D26).
	if (d.State == core.DraftAbandoned || d.State == core.DraftExpired) && d.ClosedAt != nil {
		ru := d.ClosedAt.Add(core.DraftRestoreWindow)
		w.RestoreUntil = timePtr(&ru)
	}
	return w
}

type wireAutoMerged struct {
	Path     string `json:"path"`
	With     string `json:"with"`
	WithSeq  *int64 `json:"with_seq"`
	Strategy string `json:"strategy"`
}

func toAutoMerged(in []core.AutoMergedFile) []wireAutoMerged {
	out := make([]wireAutoMerged, 0, len(in))
	for _, a := range in {
		out = append(out, wireAutoMerged{Path: a.Path, With: a.WithRef, WithSeq: int64Ptr(a.WithSeq), Strategy: strategyStr(a.Strategy)})
	}
	return out
}

type wireRevisionResult struct {
	DraftID       string             `json:"draft_id"`
	Rev           int                `json:"rev"`
	State         string             `json:"state"`
	Changed       []wireDraftFile    `json:"changed"`
	AutoMerged    []wireAutoMerged   `json:"auto_merged"`
	ActiveChanges []wireActiveChange `json:"active_changes"`
	// base_seq is in the schema but core.WriteChangesResult has no BaseSeq;
	// omitted until core adds it (see the report).
}

func toRevision(r core.WriteChangesResult) wireRevisionResult {
	return wireRevisionResult{
		DraftID:       r.DraftID,
		Rev:           r.Rev,
		State:         draftStateStr(r.State),
		Changed:       toDraftFiles(r.Changed),
		AutoMerged:    toAutoMerged(r.AutoMerged),
		ActiveChanges: toActive(r.Active),
	}
}

type wireMerge struct {
	Merged        bool             `json:"merged"`
	Unchanged     bool             `json:"unchanged"`
	Ref           string           `json:"ref"`
	Seq           int64            `json:"seq"`
	ChangesetHash *string          `json:"changeset_hash"`
	AutoMerged    []wireAutoMerged `json:"auto_merged"`
	Dropped       []string         `json:"dropped"`
	Attempts      int              `json:"attempts"`
}

func toMerge(m core.MergeResult) wireMerge {
	w := wireMerge{
		Merged:     true,
		Unchanged:  m.Unchanged,
		Ref:        m.Ref,
		Seq:        m.Seq,
		AutoMerged: toAutoMerged(m.AutoMerged),
		Dropped:    nonNil(m.Dropped),
		Attempts:   m.Attempts,
	}
	if !m.Unchanged {
		w.ChangesetHash = hashPtr(&m.ChangesetHash)
	}
	return w
}

// ---------- keys ----------

type wireKey struct {
	KeyID         string            `json:"key_id"`
	Name          *string           `json:"name"`
	Kind          string            `json:"kind"`
	Principal     string            `json:"principal"`
	AuthorName    string            `json:"author_name,omitempty"`
	AuthorEmail   string            `json:"author_email,omitempty"`
	Paths         []string          `json:"paths"`
	Ops           []string          `json:"ops"`
	CanMerge      bool              `json:"can_merge"`
	ParentKeyID   *string           `json:"parent_key_id"`
	IssuedBy      string            `json:"issued_by,omitempty"`
	AgentSession  *string           `json:"agent_session"`
	AgentRuntime  *string           `json:"agent_runtime"`
	AgentModel    *string           `json:"agent_model"`
	Ticket        *string           `json:"ticket"`
	Labels        map[string]string `json:"labels,omitempty"`
	MaxLevel      int               `json:"max_level"`
	ExpiresAt     *string           `json:"expires_at"`
	RevokedAt     *string           `json:"revoked_at"`
	RevokedReason *string           `json:"revoked_reason"`
	LastUsedAt    *string           `json:"last_used_at"`
	CreatedAt     string            `json:"created_at"`
}

func toKey(k core.KeyInfo) wireKey {
	ops := opsStr(k.Ops)
	canMerge := false
	for _, o := range k.Ops {
		if o == core.OpMerge {
			canMerge = true
		}
	}
	return wireKey{
		KeyID:         k.KeyID,
		Name:          strPtr(k.Name),
		Kind:          keyKindStr(k.Kind),
		Principal:     k.Principal,
		AuthorName:    k.AuthorName,
		AuthorEmail:   k.AuthorEmail,
		Paths:         nonNil(k.Paths),
		Ops:           ops,
		CanMerge:      canMerge,
		ParentKeyID:   strPtr(k.ParentKeyID),
		IssuedBy:      k.IssuedBy,
		AgentSession:  strPtr(k.AgentSession),
		AgentRuntime:  strPtr(k.AgentRuntime),
		AgentModel:    strPtr(k.AgentModel),
		Ticket:        strPtr(k.Ticket),
		Labels:        k.Labels,
		MaxLevel:      int(k.MaxLevel),
		ExpiresAt:     timePtr(k.ExpiresAt),
		RevokedAt:     timePtr(k.RevokedAt),
		RevokedReason: strPtr(k.RevokedReason),
		LastUsedAt:    timePtr(k.LastUsedAt),
		CreatedAt:     timeStr(k.CreatedAt),
	}
}

type wireKeyIssued struct {
	Key    wireKey `json:"key"`
	Secret string  `json:"secret"`
}

type wireKeyList struct {
	Keys       []wireKey `json:"keys"`
	NextCursor *string   `json:"next_cursor"`
}

func toKeyList(p core.KeyPage) wireKeyList {
	out := wireKeyList{Keys: make([]wireKey, 0, len(p.Keys)), NextCursor: cursor(p.NextCursor)}
	for _, k := range p.Keys {
		out.Keys = append(out.Keys, toKey(k))
	}
	return out
}
