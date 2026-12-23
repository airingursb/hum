package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/client"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Version is reported to MCP clients during initialize.
const Version = "0.1.0"

// session is the per-process state of one "hum mcp" (10.9): one process per
// agent session, forgotten on restart.
type session struct {
	backend Backend
	prefix  string // idempotency key prefix: this process
	calls   atomic.Int64

	mu       sync.Mutex
	lastSeen map[string]string // path -> blob this session last read or wrote
}

// Options tunes New. The zero value is fine.
type Options struct {
	// KeyPrefix names this process in idempotency keys. The default is
	// "mcp-<pid>-<ULID at start>": the ULID keeps a later process that
	// gets the same pid from replaying this one's results. Tests set it.
	KeyPrefix string
}

// concealNote and levelNote tell agents how confidentiality levels show
// in the read tools (13.4, v0.2): a path on a concealed level above the
// key's max_level is answered exactly like a missing one, and a path on
// another level above it is PATH_FORBIDDEN with need_level.
const (
	concealNote = "A path your key may not read on a concealed level behaves as if it does not exist."
	levelNote   = concealNote + " A path on another level above your key's max_level fails as PATH_FORBIDDEN " +
		"with need_level (the level needed) in details; that needs a different key, not a retry."
)

// New builds the MCP server with the hum_* tools on top of b.
func New(b Backend, opts *Options) *mcp.Server {
	s := &session{backend: b, lastSeen: map[string]string{}}
	s.prefix = fmt.Sprintf("mcp-%d-%s", os.Getpid(), client.NewULID())
	if opts != nil && opts.KeyPrefix != "" {
		s.prefix = opts.KeyPrefix
	}

	srv := mcp.NewServer(&mcp.Implementation{Name: "hum", Version: Version}, nil)
	mcp.AddTool(srv, &mcp.Tool{
		Name: "hum_read",
		Description: "Read one file from hum, optionally only some lines (lines: \"10-40,80-\"). " +
			"ref defaults to main; draft/<id> reads a draft's view. The result carries the file's blob, " +
			"its confidentiality level (a number) and hints about other drafts touching it (active_changes). " +
			levelNote,
	}, s.read)
	mcp.AddTool(srv, &mcp.Tool{
		Name: "hum_read_many",
		Description: "Read several files at one version in one call. Missing files come back with exists: false. " +
			concealNote,
	}, s.readMany)
	mcp.AddTool(srv, &mcp.Tool{
		Name: "hum_list",
		Description: "List a directory (path ends in /; one is added if missing). depth > 1 nests children. " +
			"Each entry carries its confidentiality level (a number). Pass next_cursor back as cursor for the next page. " +
			concealNote,
	}, s.list)
	mcp.AddTool(srv, &mcp.Tool{
		Name: "hum_log",
		Description: "Change history of one file, newest first. Pass next_cursor back as cursor for more. " +
			concealNote,
	}, s.log)
	mcp.AddTool(srv, &mcp.Tool{
		Name: "hum_diff",
		Description: "What changed under a prefix between two versions (from exclusive, to inclusive), e.g. main@1230 to main@1237. " +
			concealNote,
	}, s.diff)
	mcp.AddTool(srv, &mcp.Tool{
		Name: "hum_show",
		Description: "Show one changeset, e.g. main@1237: message, who made it, the files it changed. " +
			"Files your key cannot read are left out. When it can read none of them the result is only " +
			"{hidden: true, ref, seq, created_at}: a change you cannot see, with nothing more to read about it.",
	}, s.show)
	mcp.AddTool(srv, &mcp.Tool{
		Name: "hum_active",
		Description: "Which other live drafts are changing or have declared these paths. Hints only; nothing is locked. " +
			concealNote,
	}, s.active)
	mcp.AddTool(srv, &mcp.Tool{
		Name: "hum_draft_open",
		Description: "Open a draft declaring the paths (files or prefixes ending in /) it may change. " +
			"Returns draft_id for the other tools, and active_changes: other drafts on the same paths.",
	}, s.draftOpen)
	mcp.AddTool(srv, &mcp.Tool{
		Name: "hum_draft_status",
		Description: "Show a draft: {draft: state, rev, base, files}, {diff: what it changed against its base}, " +
			"{conflicts: unresolved conflicts}.",
	}, s.draftStatus)
	mcp.AddTool(srv, &mcp.Tool{
		Name: "hum_write",
		Description: "Write one text file into a draft as a new revision. Without base_blob it uses the " +
			"blob this session last read or wrote for the path; with no blob known it adds a new file. " +
			"Content over 1 MB is refused: use the hum CLI.",
	}, s.write)
	mcp.AddTool(srv, &mcp.Tool{
		Name: "hum_delete",
		Description: "Delete one file in a draft. Without base_blob it uses the blob this session last " +
			"read or wrote for the path.",
	}, s.delete)
	mcp.AddTool(srv, &mcp.Tool{
		Name: "hum_submit",
		Description: "Merge a draft into main. rev defaults to the draft's current revision. " +
			"On conflict the error's details list each conflict and next says what to run.",
	}, s.submit)
	mcp.AddTool(srv, &mcp.Tool{
		Name: "hum_sync",
		Description: "Move a draft's base to latest main (or to). Clean files are merged in; the rest fail as " +
			"MERGE_CONFLICT with each conflict in details. The new revision is kept either way.",
	}, s.sync)
	mcp.AddTool(srv, &mcp.Tool{
		Name: "hum_resolve",
		Description: "Resolve one conflicting path: take draft (keep the draft's content), target (take main's) " +
			"or content (use content).",
	}, s.resolve)
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "hum_abandon",
		Description: "Abandon a draft. It can be restored with the hum CLI for 30 days.",
	}, s.abandon)
	return srv
}

// idemKey is "<process>:<call n>" (10.9), one per write tool call. Retries
// of that call inside the HTTP client reuse it; a call the agent sends
// again reaches us as a new call and gets a new key, so its protection is
// expected_rev and base_blob (9.6 point 6).
func (s *session) idemKey() string {
	return fmt.Sprintf("%s:%d", s.prefix, s.calls.Add(1))
}

func (s *session) remember(path, blob string) {
	if path == "" || blob == "" {
		return
	}
	s.mu.Lock()
	s.lastSeen[path] = blob
	s.mu.Unlock()
}

func (s *session) forget(path string) {
	s.mu.Lock()
	delete(s.lastSeen, path)
	s.mu.Unlock()
}

func (s *session) seen(path string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastSeen[path]
}

// rememberChanged records the new blob of every path a revision changed:
// it is what the draft now holds, so the next write builds on it.
func (s *session) rememberChanged(files []client.DraftFile) {
	for _, f := range files {
		switch {
		case f.Op == "delete":
			s.forget(f.Path)
		case f.NewBlob != nil:
			s.remember(f.Path, *f.NewBlob)
		}
	}
}

// currentRev reads the draft's revision when the agent gave none.
func (s *session) currentRev(ctx context.Context, draftID string, given int) (int, error) {
	if given > 0 {
		return given, nil
	}
	d, err := s.backend.GetDraft(ctx, draftID)
	if err != nil {
		return 0, err
	}
	return d.Rev, nil
}

type readIn struct {
	Path  string `json:"path" jsonschema:"file path, e.g. /hum/README.md"`
	Ref   string `json:"ref,omitempty" jsonschema:"main (default), main@N, draft/<id> or draft/<id>@rN"`
	Lines string `json:"lines,omitempty" jsonschema:"line ranges, e.g. 10-40,80-; default the whole file"`
}

func (s *session) read(ctx context.Context, _ *mcp.CallToolRequest, in readIn) (*mcp.CallToolResult, any, error) {
	f, err := s.backend.ReadFile(ctx, client.ReadFileRequest{Path: in.Path, Ref: in.Ref, Lines: in.Lines})
	if err != nil {
		return toolError(err), nil, nil
	}
	if f.Exists {
		s.remember(f.Path, f.Blob)
	}
	return nil, f.Raw, nil
}

type readManyIn struct {
	Paths []string `json:"paths" jsonschema:"file paths to read"`
	Ref   string   `json:"ref,omitempty" jsonschema:"one version for all files; default main"`
}

func (s *session) readMany(ctx context.Context, _ *mcp.CallToolRequest, in readManyIn) (*mcp.CallToolResult, any, error) {
	req := client.BatchGetRequest{Ref: in.Ref, Files: make([]client.BatchFile, len(in.Paths))}
	for i, p := range in.Paths {
		req.Files[i] = client.BatchFile{Path: p}
	}
	r, err := s.backend.BatchGetFiles(ctx, req)
	if err != nil {
		return toolError(err), nil, nil
	}
	for _, f := range r.Files {
		if f.Exists {
			s.remember(f.Path, f.Blob)
		}
	}
	return nil, r.Raw, nil
}

type listIn struct {
	Path   string `json:"path" jsonschema:"directory, e.g. /hum/docs/"`
	Ref    string `json:"ref,omitempty" jsonschema:"version to list; default main"`
	Depth  int    `json:"depth,omitempty" jsonschema:"levels to list; default 1"`
	Cursor string `json:"cursor,omitempty" jsonschema:"next_cursor of the previous page"`
}

func (s *session) list(ctx context.Context, _ *mcp.CallToolRequest, in listIn) (*mcp.CallToolResult, any, error) {
	dir := in.Path
	if !strings.HasSuffix(dir, "/") {
		dir += "/"
	}
	r, err := s.backend.Tree(ctx, client.TreeRequest{Path: dir, Ref: in.Ref, Depth: in.Depth, Cursor: in.Cursor})
	if err != nil {
		return toolError(err), nil, nil
	}
	return nil, r.Raw, nil
}

type logIn struct {
	Path   string `json:"path" jsonschema:"file path"`
	Limit  int    `json:"limit,omitempty" jsonschema:"entries per page; default 100"`
	Cursor string `json:"cursor,omitempty" jsonschema:"next_cursor of the previous page"`
}

func (s *session) log(ctx context.Context, _ *mcp.CallToolRequest, in logIn) (*mcp.CallToolResult, any, error) {
	r, err := s.backend.History(ctx, client.HistoryRequest{Path: in.Path, Limit: in.Limit, Cursor: in.Cursor})
	if err != nil {
		return toolError(err), nil, nil
	}
	return nil, r.Raw, nil
}

type diffIn struct {
	From   string `json:"from" jsonschema:"older version, e.g. main@1230"`
	To     string `json:"to" jsonschema:"newer version, e.g. main@1237 or draft/<id>"`
	Prefix string `json:"prefix" jsonschema:"file or directory prefix to compare, e.g. /hum/internal/"`
}

func (s *session) diff(ctx context.Context, _ *mcp.CallToolRequest, in diffIn) (*mcp.CallToolResult, any, error) {
	r, err := s.backend.Diff(ctx, client.DiffRequest{From: in.From, To: in.To, Prefix: in.Prefix})
	if err != nil {
		return toolError(err), nil, nil
	}
	return nil, r.Raw, nil
}

type showIn struct {
	Changeset string `json:"changeset" jsonschema:"<line>@<seq>, e.g. main@1237; a bare number means main"`
}

func (s *session) show(ctx context.Context, _ *mcp.CallToolRequest, in showIn) (*mcp.CallToolResult, any, error) {
	ref, seq, ok := parseChangeset(in.Changeset)
	if !ok {
		return toolError(&Error{
			Code:    apierr.InvalidArgument,
			Message: fmt.Sprintf("changeset %q is not <line>@<seq>, e.g. main@1237", in.Changeset),
			Next:    []string{"hum show main@<seq>"},
			Details: map[string]any{"changeset": in.Changeset},
		}), nil, nil
	}
	r, err := s.backend.Changeset(ctx, seq, ref)
	if err != nil {
		return toolError(err), nil, nil
	}
	return nil, r.Raw, nil
}

// parseChangeset splits "main@1237" or "legacy/hum@12" into line and seq;
// "1237" alone has no line (humd's default, main).
func parseChangeset(v string) (ref string, seq int64, ok bool) {
	n := v
	if i := strings.LastIndexByte(v, '@'); i >= 0 {
		ref, n = v[:i], v[i+1:]
		if ref == "" {
			return "", 0, false
		}
	}
	seq, err := strconv.ParseInt(n, 10, 64)
	return ref, seq, err == nil && seq >= 1
}

type activeIn struct {
	Paths []string `json:"paths" jsonschema:"files or directory prefixes (ending in /)"`
}

func (s *session) active(ctx context.Context, _ *mcp.CallToolRequest, in activeIn) (*mcp.CallToolResult, any, error) {
	r, err := s.backend.ActiveChanges(ctx, in.Paths, "")
	if err != nil {
		return toolError(err), nil, nil
	}
	return nil, r.Raw, nil
}

type draftOpenIn struct {
	Title     string   `json:"title" jsonschema:"what this change is for"`
	Paths     []string `json:"paths" jsonschema:"files or directory prefixes (ending in /) the draft may touch"`
	Base      string   `json:"base,omitempty" jsonschema:"version to start from, e.g. main@1200; default latest main"`
	StackedOn string   `json:"stacked_on,omitempty" jsonschema:"draft id to stack this draft on"`
	Ticket    string   `json:"ticket,omitempty" jsonschema:"ticket this change belongs to"`
}

func (s *session) draftOpen(ctx context.Context, _ *mcp.CallToolRequest, in draftOpenIn) (*mcp.CallToolResult, any, error) {
	req := client.OpenDraftRequest{Title: in.Title, Paths: in.Paths, Base: in.Base, Ticket: in.Ticket}
	if in.StackedOn != "" {
		req.StackedOn = &in.StackedOn
	}
	d, err := s.backend.OpenDraft(ctx, req, s.idemKey())
	if err != nil {
		return toolError(err), nil, nil
	}
	return nil, d.Raw, nil
}

type draftIn struct {
	Draft string `json:"draft" jsonschema:"draft id"`
}

// draftStatus is GET /drafts/{id}, /diff and /conflicts in one object.
func (s *session) draftStatus(ctx context.Context, _ *mcp.CallToolRequest, in draftIn) (*mcp.CallToolResult, any, error) {
	d, err := s.backend.GetDraft(ctx, in.Draft)
	if err != nil {
		return toolError(err), nil, nil
	}
	diff, err := s.backend.DraftDiff(ctx, in.Draft, client.DraftDiffRequest{})
	if err != nil {
		return toolError(err), nil, nil
	}
	conflicts, err := s.backend.DraftConflicts(ctx, in.Draft)
	if err != nil {
		return toolError(err), nil, nil
	}
	return nil, map[string]json.RawMessage{"draft": d.Raw, "diff": diff.Raw, "conflicts": conflicts.Raw}, nil
}

type writeIn struct {
	Draft    string `json:"draft" jsonschema:"draft id from hum_draft_open"`
	Path     string `json:"path" jsonschema:"file path inside the draft's paths"`
	Content  string `json:"content" jsonschema:"the whole new content of the file"`
	BaseBlob string `json:"base_blob,omitempty" jsonschema:"blob the edit is based on; default the one this session last read or wrote"`
}

func (s *session) write(ctx context.Context, _ *mcp.CallToolRequest, in writeIn) (*mcp.CallToolResult, any, error) {
	if len(in.Content) > client.InlineContentLimit {
		return toolError(tooLarge(in.Draft, in.Path, len(in.Content))), nil, nil
	}
	base := in.BaseBlob
	if base == "" {
		base = s.seen(in.Path)
	}
	change := client.Change{Path: in.Path, Op: "add", ContentB64: client.InlineContent([]byte(in.Content))}
	if base != "" {
		change.Op, change.BaseBlob = "modify", &base
	}
	return s.change(ctx, in.Draft, change)
}

type deleteIn struct {
	Draft    string `json:"draft" jsonschema:"draft id"`
	Path     string `json:"path" jsonschema:"file to delete"`
	BaseBlob string `json:"base_blob,omitempty" jsonschema:"blob being deleted; default the one this session last read or wrote"`
}

func (s *session) delete(ctx context.Context, _ *mcp.CallToolRequest, in deleteIn) (*mcp.CallToolResult, any, error) {
	base := in.BaseBlob
	if base == "" {
		base = s.seen(in.Path)
	}
	change := client.Change{Path: in.Path, Op: "delete"}
	if base != "" {
		change.BaseBlob = &base
	}
	return s.change(ctx, in.Draft, change)
}

// change writes one change as a new revision on top of the draft's current
// one.
func (s *session) change(ctx context.Context, draftID string, c client.Change) (*mcp.CallToolResult, any, error) {
	rev, err := s.currentRev(ctx, draftID, 0)
	if err != nil {
		return toolError(err), nil, nil
	}
	r, err := s.backend.WriteChanges(ctx, draftID, client.ChangesRequest{ExpectedRev: rev, Changes: []client.Change{c}}, s.idemKey())
	if err != nil {
		return toolError(err), nil, nil
	}
	s.rememberChanged(r.Changed)
	return nil, r.Raw, nil
}

// tooLarge is the TOO_LARGE of 9.7 for content hum mcp will not inline
// (9.9: over 1 MB, use the CLI).
func tooLarge(draftID, path string, size int) *Error {
	return &Error{
		Code:    apierr.TooLarge,
		Message: fmt.Sprintf("content of %s is %d bytes; hum mcp sends at most %d, use the hum CLI", path, size, client.InlineContentLimit),
		Next:    []string{fmt.Sprintf("hum write %s --draft %s --from <file>", path, draftID)},
		Details: map[string]any{"limit": client.InlineContentLimit, "actual": size, "path": path},
	}
}

type submitIn struct {
	Draft string `json:"draft" jsonschema:"draft id"`
	Rev   int    `json:"rev,omitempty" jsonschema:"draft revision you checked; default the current one"`
}

func (s *session) submit(ctx context.Context, _ *mcp.CallToolRequest, in submitIn) (*mcp.CallToolResult, any, error) {
	rev, err := s.currentRev(ctx, in.Draft, in.Rev)
	if err != nil {
		return toolError(err), nil, nil
	}
	r, err := s.backend.Merge(ctx, in.Draft, rev, s.idemKey())
	if err != nil {
		return toolError(err), nil, nil
	}
	return nil, r.Raw, nil
}

type syncIn struct {
	Draft string `json:"draft" jsonschema:"draft id"`
	To    string `json:"to,omitempty" jsonschema:"main (default) or main@N"`
}

func (s *session) sync(ctx context.Context, _ *mcp.CallToolRequest, in syncIn) (*mcp.CallToolResult, any, error) {
	rev, err := s.currentRev(ctx, in.Draft, 0)
	if err != nil {
		return toolError(err), nil, nil
	}
	r, err := s.backend.Rebase(ctx, in.Draft, client.RebaseRequest{ExpectedRev: rev, To: in.To}, s.idemKey())
	if err != nil {
		return toolError(err), nil, nil
	}
	s.rememberChanged(r.Changed)
	return nil, r.Raw, nil
}

type resolveIn struct {
	Draft   string  `json:"draft" jsonschema:"draft id"`
	Path    string  `json:"path" jsonschema:"conflicting file"`
	Take    string  `json:"take" jsonschema:"draft, target or content"`
	Content *string `json:"content,omitempty" jsonschema:"the resolved file, with take content"`
}

func (s *session) resolve(ctx context.Context, _ *mcp.CallToolRequest, in resolveIn) (*mcp.CallToolResult, any, error) {
	res := client.Resolution{Path: in.Path, Take: in.Take}
	switch {
	case in.Take == "content" && in.Content == nil:
		return toolError(&Error{
			Code:    apierr.InvalidArgument,
			Message: "take content needs content: the whole resolved file",
			Next:    []string{"hum conflicts " + in.Draft},
			Details: map[string]any{"path": in.Path, "take": in.Take},
		}), nil, nil
	case in.Content != nil && len(*in.Content) > client.InlineContentLimit:
		return toolError(tooLarge(in.Draft, in.Path, len(*in.Content))), nil, nil
	case in.Content != nil:
		res.ContentB64 = client.InlineContent([]byte(*in.Content))
	}
	rev, err := s.currentRev(ctx, in.Draft, 0)
	if err != nil {
		return toolError(err), nil, nil
	}
	r, err := s.backend.Resolve(ctx, in.Draft, client.ResolveRequest{ExpectedRev: rev, Resolutions: []client.Resolution{res}}, s.idemKey())
	if err != nil {
		return toolError(err), nil, nil
	}
	s.rememberChanged(r.Changed)
	return nil, r.Raw, nil
}

type abandonIn struct {
	Draft  string `json:"draft" jsonschema:"draft id"`
	Reason string `json:"reason,omitempty" jsonschema:"why, for the record"`
}

func (s *session) abandon(ctx context.Context, _ *mcp.CallToolRequest, in abandonIn) (*mcp.CallToolResult, any, error) {
	d, err := s.backend.Abandon(ctx, in.Draft, in.Reason, s.idemKey())
	if err != nil {
		return toolError(err), nil, nil
	}
	return nil, d.Raw, nil
}

// toolError turns a backend error into a tool result with IsError set, so the
// agent sees the 9.7 object (and its "next" commands) instead of a protocol
// error. The object is humd's, byte for byte, when humd sent one, and is
// also the structuredContent. Handlers return it with a nil output: the SDK
// writes any non-nil output into structuredContent, so a zero value there
// would replace the error with an empty success.
func toolError(err error) *mcp.CallToolResult {
	var e *Error
	if !errors.As(err, &e) {
		e = &Error{Code: apierr.Internal, Message: err.Error()}
	}
	body, _ := json.Marshal(map[string]any{"error": e.object()})
	return &mcp.CallToolResult{
		IsError:           true,
		Content:           []mcp.Content{&mcp.TextContent{Text: string(body)}},
		StructuredContent: json.RawMessage(body),
	}
}
