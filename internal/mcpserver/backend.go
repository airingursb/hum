// Package mcpserver is the local MCP server behind "hum mcp" (design 9.9, 10.9).
//
// It does no work of its own: each tool calls one or a few /api/v1
// endpoints through Backend, fills in the idempotency key and remembers the
// per-session state of 10.9 (the blob hash of each file it last saw). Tools
// return humd's response bodies unchanged, and humd's 9.7 error object
// unchanged when a call fails.
package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/client"
)

// Backend is what "hum mcp" needs from humd, one method per endpoint, in the
// request and response types of internal/client (which follow
// api/openapi.yaml). HTTP talks to a real humd; Fake to an in-process one.
//
// Write methods take the idempotency key the session made for the tool call;
// a Backend must send exactly that key, on every retry too (9.6). Failures
// are returned as *Error.
type Backend interface {
	// Reads.
	ReadFile(ctx context.Context, r client.ReadFileRequest) (*client.FileResponse, error)
	BatchGetFiles(ctx context.Context, r client.BatchGetRequest) (*client.BatchGetResponse, error)
	Tree(ctx context.Context, r client.TreeRequest) (*client.TreeResponse, error)
	History(ctx context.Context, r client.HistoryRequest) (*client.HistoryResponse, error)
	Diff(ctx context.Context, r client.DiffRequest) (*client.DiffResponse, error)
	Changeset(ctx context.Context, seq int64, ref string) (*client.Changeset, error)
	ActiveChanges(ctx context.Context, paths []string, excludeDraft string) (*client.ActiveChangesResponse, error)

	// Drafts.
	OpenDraft(ctx context.Context, r client.OpenDraftRequest, idemKey string) (*client.DraftOpened, error)
	GetDraft(ctx context.Context, draftID string) (*client.Draft, error)
	DraftDiff(ctx context.Context, draftID string, r client.DraftDiffRequest) (*client.DiffResponse, error)
	DraftConflicts(ctx context.Context, draftID string) (*client.ConflictDetails, error)
	WriteChanges(ctx context.Context, draftID string, r client.ChangesRequest, idemKey string) (*client.RevisionResult, error)
	Rebase(ctx context.Context, draftID string, r client.RebaseRequest, idemKey string) (*client.RevisionResult, error)
	Resolve(ctx context.Context, draftID string, r client.ResolveRequest, idemKey string) (*client.RevisionResult, error)
	Merge(ctx context.Context, draftID string, rev int, idemKey string) (*client.MergeResponse, error)
	Abandon(ctx context.Context, draftID, reason, idemKey string) (*client.Draft, error)
}

// Error is the 9.7 error object. Backends return it so tools can hand the
// same object (code, message, next, details) back to the agent.
type Error struct {
	Code      apierr.Code    `json:"code"`
	Message   string         `json:"message"`
	Next      []string       `json:"next"`
	Details   map[string]any `json:"details"`
	RequestID string         `json:"request_id,omitempty"`
	Retryable bool           `json:"retryable"`

	// Raw is the object exactly as humd sent it; tools pass it on as is.
	// Nil for errors made up locally.
	Raw json.RawMessage `json:"-"`
}

func (e *Error) Error() string { return fmt.Sprintf("%s: %s", e.Code, e.Message) }

// object is what a tool puts under "error": humd's own bytes when there are
// any, else the fields.
func (e *Error) object() any {
	if len(e.Raw) > 0 {
		return e.Raw
	}
	o := *e
	if o.Next == nil {
		o.Next = []string{}
	}
	if o.Details == nil {
		o.Details = map[string]any{}
	}
	return o
}
