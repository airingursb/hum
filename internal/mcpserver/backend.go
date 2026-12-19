// Package mcpserver is the local MCP server behind "hum mcp" (design 9.9, 10.9).
//
// It does no work of its own: each tool calls humd through Backend, fills in
// the idempotency key and remembers per-session state (the blob hash of each
// file it last read). This is a spike for open question 23 row 6: it checks
// that the official Go SDK can carry the read -> open draft -> write -> submit
// loop. Request and result shapes are placeholders until api/openapi.yaml is
// fixed; the HTTP Backend comes after that.
package mcpserver

import (
	"context"
	"fmt"

	"github.com/airingursb/hum/internal/apierr"
)

// Backend is what "hum mcp" needs from humd. The real implementation will be
// the HTTP client for /api/v1; tests and "hum mcp --fake" use Fake.
type Backend interface {
	ReadFile(ctx context.Context, req ReadRequest) (File, error)
	OpenDraft(ctx context.Context, req OpenDraftRequest) (Draft, error)
	WriteFile(ctx context.Context, req WriteRequest) (WriteResult, error)
	Submit(ctx context.Context, req SubmitRequest) (SubmitResult, error)
}

// ReadRequest maps to GET /files.
type ReadRequest struct {
	Path string
	Ref  string // empty means main
}

// File is one file as read at a version.
type File struct {
	Path    string `json:"path"`
	Ref     string `json:"ref"`
	Blob    string `json:"blob"`
	Content string `json:"content"`
}

// OpenDraftRequest maps to POST /drafts.
type OpenDraftRequest struct {
	Title          string
	Paths          []string
	Base           string
	IdempotencyKey string
}

// Draft is an open draft.
type Draft struct {
	ID    string   `json:"draft"`
	Base  string   `json:"base"`
	Paths []string `json:"paths"`
	Rev   int64    `json:"rev"`
}

// WriteRequest maps to POST /drafts/{id}/changes with one change.
type WriteRequest struct {
	Draft          string
	Path           string
	Content        string
	BaseBlob       string
	IdempotencyKey string
}

// WriteResult is the draft state after a write.
type WriteResult struct {
	Draft     string `json:"draft"`
	Rev       int64  `json:"rev"`
	Blob      string `json:"blob"`
	Unchanged bool   `json:"unchanged,omitempty"`
}

// SubmitRequest maps to POST /drafts/{id}/merge.
type SubmitRequest struct {
	Draft          string
	Rev            int64 // 0 means current
	IdempotencyKey string
}

// SubmitResult is a successful merge.
type SubmitResult struct {
	Draft     string `json:"draft"`
	Changeset string `json:"changeset"` // e.g. main@1237
}

// Error is the 9.7 error object. Backends return it so tools can hand the
// same shape (code, message, next, details) back to the agent.
type Error struct {
	Code    apierr.Code    `json:"code"`
	Message string         `json:"message"`
	Next    []string       `json:"next"`
	Details map[string]any `json:"details"`
}

func (e *Error) Error() string { return fmt.Sprintf("%s: %s", e.Code, e.Message) }
