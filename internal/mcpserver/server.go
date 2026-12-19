package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sync"
	"sync/atomic"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/client"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Version is reported to MCP clients during initialize.
const Version = "0.1.0-spike"

// session is the per-process state of one "hum mcp" (10.9): one process per
// agent session, forgotten on restart.
type session struct {
	backend Backend
	prefix  string // idempotency key prefix: this process
	calls   atomic.Int64

	mu       sync.Mutex
	lastRead map[string]string // path -> blob last read in this session
}

// Options tunes New. The zero value is fine.
type Options struct {
	// KeyPrefix names this process in idempotency keys. The default is
	// "mcp-<pid>-<ULID at start>": the ULID keeps a later process that
	// gets the same pid from replaying this one's results. Tests set it.
	KeyPrefix string
}

// New builds the MCP server with the spike's tools on top of b.
func New(b Backend, opts *Options) *mcp.Server {
	s := &session{backend: b, lastRead: map[string]string{}}
	s.prefix = fmt.Sprintf("mcp-%d-%s", os.Getpid(), client.NewULID())
	if opts != nil && opts.KeyPrefix != "" {
		s.prefix = opts.KeyPrefix
	}

	srv := mcp.NewServer(&mcp.Implementation{Name: "hum", Version: Version}, nil)
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "hum_read",
		Description: "Read one file from hum. ref defaults to main.",
	}, s.read)
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "hum_draft_open",
		Description: "Open a draft for the given paths. Returns the draft id to pass to hum_write and hum_submit.",
	}, s.draftOpen)
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "hum_write",
		Description: "Write one file in a draft. Without base_blob it uses the blob this session last read for the path.",
	}, s.write)
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "hum_submit",
		Description: "Merge a draft into its target. On conflict the error carries structured details.",
	}, s.submit)
	return srv
}

// idemKey is "<process>:<call n>" (10.9), one per write tool call. Retries
// of that call inside the backend reuse it; a call the agent sends again
// reaches us as a new tools/call and gets a new key, so its protection is
// expected_rev and base_blob (9.6 point 6).
func (s *session) idemKey() string {
	return fmt.Sprintf("%s:%d", s.prefix, s.calls.Add(1))
}

type readIn struct {
	Path string `json:"path" jsonschema:"file path, e.g. /hum/README.md"`
	Ref  string `json:"ref,omitempty" jsonschema:"branch, draft or version; default main"`
}

func (s *session) read(ctx context.Context, _ *mcp.CallToolRequest, in readIn) (*mcp.CallToolResult, any, error) {
	f, err := s.backend.ReadFile(ctx, ReadRequest{Path: in.Path, Ref: in.Ref})
	if err != nil {
		return toolError(err), nil, nil
	}
	s.mu.Lock()
	s.lastRead[f.Path] = f.Blob
	s.mu.Unlock()
	return nil, f, nil
}

type draftOpenIn struct {
	Title string   `json:"title" jsonschema:"what this change is for"`
	Paths []string `json:"paths" jsonschema:"paths or directory prefixes the draft may touch"`
	Base  string   `json:"base,omitempty" jsonschema:"version to start from; default latest main"`
}

func (s *session) draftOpen(ctx context.Context, _ *mcp.CallToolRequest, in draftOpenIn) (*mcp.CallToolResult, any, error) {
	d, err := s.backend.OpenDraft(ctx, OpenDraftRequest{
		Title: in.Title, Paths: in.Paths, Base: in.Base, IdempotencyKey: s.idemKey(),
	})
	if err != nil {
		return toolError(err), nil, nil
	}
	return nil, d, nil
}

type writeIn struct {
	Draft    string `json:"draft"`
	Path     string `json:"path"`
	Content  string `json:"content"`
	BaseBlob string `json:"base_blob,omitempty" jsonschema:"blob the edit is based on; default the one this session last read"`
}

// maxWrite is the 1 MB cap from 9.9; bigger files go through the CLI.
const maxWrite = 1 << 20

func (s *session) write(ctx context.Context, _ *mcp.CallToolRequest, in writeIn) (*mcp.CallToolResult, any, error) {
	if len(in.Content) > maxWrite {
		return toolError(&Error{
			Code:    apierr.TooLarge,
			Message: fmt.Sprintf("content is %d bytes, hum_write takes at most 1 MB", len(in.Content)),
			Next:    []string{"hum write <path> --from <file>"},
			Details: map[string]any{"path": in.Path, "size": len(in.Content)},
		}), nil, nil
	}
	base := in.BaseBlob
	if base == "" {
		s.mu.Lock()
		base = s.lastRead[in.Path]
		s.mu.Unlock()
	}
	r, err := s.backend.WriteFile(ctx, WriteRequest{
		Draft: in.Draft, Path: in.Path, Content: in.Content, BaseBlob: base, IdempotencyKey: s.idemKey(),
	})
	if err != nil {
		return toolError(err), nil, nil
	}
	return nil, r, nil
}

type submitIn struct {
	Draft string `json:"draft"`
	Rev   int64  `json:"rev,omitempty" jsonschema:"draft revision you reviewed; default current"`
}

func (s *session) submit(ctx context.Context, _ *mcp.CallToolRequest, in submitIn) (*mcp.CallToolResult, any, error) {
	r, err := s.backend.Submit(ctx, SubmitRequest{Draft: in.Draft, Rev: in.Rev, IdempotencyKey: s.idemKey()})
	if err != nil {
		return toolError(err), nil, nil
	}
	return nil, r, nil
}

// toolError turns a backend error into a tool result with IsError set, so the
// agent sees the 9.7 object (and its "next" commands) instead of a protocol
// error. The same object is the structuredContent, so a client that prefers
// structuredContent sees the error too. Handlers return it with a nil
// output: the SDK writes any non-nil output into structuredContent, so a
// zero File there would replace the error with an empty file.
func toolError(err error) *mcp.CallToolResult {
	var e *Error
	if !errors.As(err, &e) {
		e = &Error{Code: apierr.Internal, Message: err.Error(), Next: []string{}, Details: map[string]any{}}
	}
	body, _ := json.Marshal(map[string]any{"error": e})
	return &mcp.CallToolResult{
		IsError:           true,
		Content:           []mcp.Content{&mcp.TextContent{Text: string(body)}},
		StructuredContent: json.RawMessage(body),
	}
}
