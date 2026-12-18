package mcpserver

import (
	"context"
	"encoding/json"

	"github.com/airingursb/hum/internal/client"
)

// HTTP is the Backend for a real humd: internal/client with its errors
// turned into *Error. It is configured like the CLI (HUM_SERVER, HUM_KEY,
// HUM_KEY_FILE, ~/.hum/config.yaml; see client.LoadConfig).
//
// The client retries what is safe to retry and reuses the idempotency key
// given here on every retry, so one tool call is one key at humd.
type HTTP struct {
	C *client.Client
}

// NewHTTP returns a Backend that calls humd through c.
func NewHTTP(c *client.Client) *HTTP { return &HTTP{C: c} }

func (h *HTTP) ReadFile(ctx context.Context, r client.ReadFileRequest) (*client.FileResponse, error) {
	v, err := h.C.ReadFile(ctx, r)
	return v, toError(err)
}

func (h *HTTP) OpenDraft(ctx context.Context, r client.OpenDraftRequest, idemKey string) (*client.DraftOpened, error) {
	v, err := h.C.OpenDraft(ctx, r, idemKey)
	return v, toError(err)
}

func (h *HTTP) GetDraft(ctx context.Context, draftID string) (*client.Draft, error) {
	v, err := h.C.GetDraft(ctx, draftID)
	return v, toError(err)
}

func (h *HTTP) WriteChanges(ctx context.Context, draftID string, r client.ChangesRequest, idemKey string) (*client.RevisionResult, error) {
	v, err := h.C.WriteChanges(ctx, draftID, r, idemKey)
	return v, toError(err)
}

func (h *HTTP) Merge(ctx context.Context, draftID string, rev int, idemKey string) (*client.MergeResponse, error) {
	v, err := h.C.Merge(ctx, draftID, rev, idemKey)
	return v, toError(err)
}

func (h *HTTP) BatchGetFiles(ctx context.Context, r client.BatchGetRequest) (*client.BatchGetResponse, error) {
	v, err := h.C.BatchGetFiles(ctx, r)
	return v, toError(err)
}

func (h *HTTP) Tree(ctx context.Context, r client.TreeRequest) (*client.TreeResponse, error) {
	v, err := h.C.Tree(ctx, r)
	return v, toError(err)
}

func (h *HTTP) DraftDiff(ctx context.Context, draftID string, r client.DraftDiffRequest) (*client.DiffResponse, error) {
	v, err := h.C.DraftDiff(ctx, draftID, r)
	return v, toError(err)
}

func (h *HTTP) DraftConflicts(ctx context.Context, draftID string) (*client.ConflictDetails, error) {
	v, err := h.C.DraftConflicts(ctx, draftID)
	return v, toError(err)
}

func (h *HTTP) Abandon(ctx context.Context, draftID, reason, idemKey string) (*client.Draft, error) {
	v, err := h.C.Abandon(ctx, draftID, reason, idemKey)
	return v, toError(err)
}

func (h *HTTP) History(ctx context.Context, r client.HistoryRequest) (*client.HistoryResponse, error) {
	v, err := h.C.History(ctx, r)
	return v, toError(err)
}

func (h *HTTP) Diff(ctx context.Context, r client.DiffRequest) (*client.DiffResponse, error) {
	v, err := h.C.Diff(ctx, r)
	return v, toError(err)
}

func (h *HTTP) Changeset(ctx context.Context, seq int64, ref string) (*client.Changeset, error) {
	v, err := h.C.Changeset(ctx, seq, ref)
	return v, toError(err)
}

func (h *HTTP) ActiveChanges(ctx context.Context, paths []string, excludeDraft string) (*client.ActiveChangesResponse, error) {
	v, err := h.C.ActiveChanges(ctx, paths, excludeDraft)
	return v, toError(err)
}

func (h *HTTP) Rebase(ctx context.Context, draftID string, r client.RebaseRequest, idemKey string) (*client.RevisionResult, error) {
	v, err := h.C.Rebase(ctx, draftID, r, idemKey)
	return v, toError(err)
}

func (h *HTTP) Resolve(ctx context.Context, draftID string, r client.ResolveRequest, idemKey string) (*client.RevisionResult, error) {
	v, err := h.C.Resolve(ctx, draftID, r, idemKey)
	return v, toError(err)
}

// toError maps a *client.Error to *Error, keeping humd's object byte for
// byte in Raw. Other errors (a cancelled context, say) are returned as is;
// tools report them as INTERNAL.
func toError(err error) error {
	if err == nil {
		return nil
	}
	ce, ok := client.AsError(err)
	if !ok {
		return err
	}
	e := &Error{Code: ce.Code, Message: ce.Message, Next: ce.Next, RequestID: ce.RequestID,
		Retryable: ce.Retryable, Raw: ce.Raw}
	if len(ce.Details) > 0 {
		_ = json.Unmarshal(ce.Details, &e.Details)
	}
	return e
}
