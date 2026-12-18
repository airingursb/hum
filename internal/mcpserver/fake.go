package mcpserver

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"sync"

	"github.com/airingursb/hum/internal/apierr"
)

// Fake is an in-memory Backend for tests and "hum mcp --fake". It keeps one
// main line and applies drafts by checking each written file's base blob
// against main, which is enough to exercise the MCP loop. It is not the merge
// engine.
type Fake struct {
	mu     sync.Mutex
	seq    int64
	main   map[string]string // path -> content
	drafts map[string]*fakeDraft
	nextID int
}

type fakeDraft struct {
	Draft
	open   bool
	writes map[string]fakeWrite // path -> pending write
}

type fakeWrite struct {
	content string
	base    string
}

// NewFake returns a Fake whose main holds files (path -> content).
func NewFake(files map[string]string) *Fake {
	f := &Fake{seq: 1, main: map[string]string{}, drafts: map[string]*fakeDraft{}}
	for p, c := range files {
		f.main[p] = c
	}
	return f
}

// Main returns the content of path on main, for tests.
func (f *Fake) Main(path string) (string, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	c, ok := f.main[path]
	return c, ok
}

func blobOf(content string) string {
	sum := sha256.Sum256([]byte(content))
	return "sha256:" + hex.EncodeToString(sum[:])
}

func notFound(what string) *Error {
	return &Error{Code: apierr.NotFound, Message: what + " not found", Next: []string{}, Details: map[string]any{}}
}

func (f *Fake) ReadFile(_ context.Context, req ReadRequest) (File, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if req.Ref != "" && req.Ref != "main" {
		return File{}, notFound("ref " + req.Ref)
	}
	c, ok := f.main[req.Path]
	if !ok {
		return File{}, notFound(req.Path)
	}
	return File{Path: req.Path, Ref: fmt.Sprintf("main@%d", f.seq), Blob: blobOf(c), Content: c}, nil
}

func (f *Fake) OpenDraft(_ context.Context, req OpenDraftRequest) (Draft, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nextID++
	d := &fakeDraft{
		Draft:  Draft{ID: fmt.Sprintf("d_%d", f.nextID), Base: fmt.Sprintf("main@%d", f.seq), Paths: req.Paths, Rev: 1},
		open:   true,
		writes: map[string]fakeWrite{},
	}
	f.drafts[d.ID] = d
	return d.Draft, nil
}

func inScope(scope []string, path string) bool {
	for _, p := range scope {
		if path == p || (strings.HasSuffix(p, "/") && strings.HasPrefix(path, p)) {
			return true
		}
	}
	return false
}

func (f *Fake) WriteFile(_ context.Context, req WriteRequest) (WriteResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	d, ok := f.drafts[req.Draft]
	if !ok {
		return WriteResult{}, notFound("draft " + req.Draft)
	}
	if !d.open {
		return WriteResult{}, &Error{Code: apierr.DraftClosed, Message: "draft is closed", Next: []string{}, Details: map[string]any{"draft": d.ID}}
	}
	if !inScope(d.Paths, req.Path) {
		return WriteResult{}, &Error{
			Code: apierr.OutOfDraftScope, Message: req.Path + " is outside the draft's paths",
			Next:    []string{"hum draft scope " + d.ID + " --add " + req.Path},
			Details: map[string]any{"path": req.Path, "draft_paths": d.Paths},
		}
	}
	blob := blobOf(req.Content)
	if prev, ok := d.writes[req.Path]; ok && prev.content == req.Content {
		return WriteResult{Draft: d.ID, Rev: d.Rev, Blob: blob, Unchanged: true}, nil
	}
	d.writes[req.Path] = fakeWrite{content: req.Content, base: req.BaseBlob}
	d.Rev++
	return WriteResult{Draft: d.ID, Rev: d.Rev, Blob: blob}, nil
}

func (f *Fake) Submit(_ context.Context, req SubmitRequest) (SubmitResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	d, ok := f.drafts[req.Draft]
	if !ok {
		return SubmitResult{}, notFound("draft " + req.Draft)
	}
	if !d.open {
		return SubmitResult{}, &Error{Code: apierr.DraftClosed, Message: "draft is closed", Next: []string{}, Details: map[string]any{"draft": d.ID}}
	}
	var conflicts []string
	for p, w := range d.writes {
		cur, exists := f.main[p]
		switch {
		case !exists && w.base == "":
		case exists && w.base == blobOf(cur):
		default:
			conflicts = append(conflicts, p)
		}
	}
	if len(conflicts) > 0 {
		return SubmitResult{}, &Error{
			Code: apierr.MergeConflict, Message: fmt.Sprintf("%d file(s) changed on main since your base", len(conflicts)),
			Next:    []string{"hum sync " + d.ID},
			Details: map[string]any{"draft": d.ID, "paths": conflicts},
		}
	}
	for p, w := range d.writes {
		f.main[p] = w.content
	}
	f.seq++
	d.open = false
	return SubmitResult{Draft: d.ID, Changeset: fmt.Sprintf("main@%d", f.seq)}, nil
}
