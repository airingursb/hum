package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

// Multipart upload endpoints (7.3 step 2, #85, DECISIONS D46):
//
//	POST   /drafts/{draft_id}/uploads:start             write, Idempotency-Key  core.StartUpload (201, or 200 when staged)
//	POST   /drafts/{draft_id}/uploads/{upload}/sign     read-only POST, no key  core.SignUploadParts
//	POST   /drafts/{draft_id}/uploads/{upload}/complete write, Idempotency-Key  core.CompleteUpload (202)
//	GET    /drafts/{draft_id}/uploads/{upload}                                  core.GetUpload
//	DELETE /drafts/{draft_id}/uploads/{upload}          write, Idempotency-Key  core.AbortUpload (204)
//
// This layer checks the request's shape (sizes, part numbers, ids) before
// core or the idempotency store is reached; write permission on the path,
// the draft's owner and state, the upload's state and its part plan are
// core's. Rate-limit costs are in the route table (server.go).

// MaxSignParts is the most part numbers one sign call takes (openapi
// UploadSignRequest maxItems).
const MaxSignParts = 100

// maxPartNumber is the largest part number S3 knows (openapi part_count).
const maxPartNumber = 10000

// uploadIDRE is the UploadId pattern of api/openapi.yaml.
var uploadIDRE = regexp.MustCompile(`^u_[0-9A-HJKMNP-TV-Z]{26}$`)

// argError is INVALID_ARGUMENT naming the field at fault.
func argError(field, msg string) error {
	return &core.Error{Code: apierr.InvalidArgument, Message: msg, Details: map[string]any{"field": field}}
}

// uploadIDParam returns the {upload} path segment of the multipart calls,
// which must be an upload id; on the PUT that shares the path it is a
// content hash.
func (rc *reqCtx) uploadIDParam() (string, error) {
	id := rc.r.PathValue("upload")
	if !uploadIDRE.MatchString(id) {
		return "", argError("upload", fmt.Sprintf("%q is not an upload id (u_...); only PUT takes a content hash here", id))
	}
	return id, nil
}

type startUploadReq struct {
	Path   string  `json:"path"`
	SHA256 *string `json:"sha256"`
	Size   *int64  `json:"size"`
}

func (rc *reqCtx) startUpload() (writeOp, error) {
	var req startUploadReq
	if err := rc.decodeBody(&req); err != nil {
		return writeOp{}, err
	}
	if req.Path == "" {
		return writeOp{}, argError("path", "path is required")
	}
	if req.SHA256 == nil {
		return writeOp{}, argError("sha256", "sha256 is required")
	}
	h, err := parseHash(*req.SHA256)
	if err != nil {
		return writeOp{}, argError("sha256", "sha256: "+err.Error())
	}
	if req.Size == nil || *req.Size < 0 {
		return writeOp{}, argError("size", "size is required (bytes)")
	}
	draftID := rc.r.PathValue("draft_id")
	size := *req.Size
	switch {
	case size <= core.MaxUploadSize:
		return writeOp{}, &core.Error{Code: apierr.InvalidArgument,
			Message: fmt.Sprintf("multipart uploads are for files over 100 MB (%d bytes); send this one with PUT", int64(core.MaxUploadSize)),
			Next:    []string{"PUT /api/v1/drafts/" + draftID + "/uploads/" + hashStr(h)},
			Details: map[string]any{"field": "size"}}
	case size > core.MaxMultipartSize:
		return writeOp{}, &core.Error{Code: apierr.TooLarge, Message: "a multipart upload is at most 2 GiB",
			Details: map[string]any{"limit": core.MaxMultipartSize, "actual": size}}
	}
	return writeOp{
		statusOf: func(res any) int {
			// 9.2: 200 when this draft already had the content verified.
			if u, ok := res.(core.UploadStatus); ok && u.AlreadyStaged {
				return http.StatusOK
			}
			return http.StatusCreated
		},
		run: func(ctx context.Context, idem *core.Idempotency) (any, error) {
			return rc.s.core.StartUpload(ctx, rc.caller, core.StartUploadRequest{DraftID: draftID, Path: req.Path, SHA256: h, Size: size, Idem: idem})
		},
		wire: wireAs(func(u core.UploadStatus) any { return toUploadStatus(u) }),
	}, nil
}

type signPartsReq struct {
	Parts []int `json:"parts"`
}

func (rc *reqCtx) signUploadParts() (int, any, error) {
	id, err := rc.uploadIDParam()
	if err != nil {
		return 0, nil, err
	}
	var req signPartsReq
	if err := rc.decodeBody(&req); err != nil {
		return 0, nil, err
	}
	switch {
	case len(req.Parts) == 0:
		return 0, nil, argError("parts", "parts must list at least one part number")
	case len(req.Parts) > MaxSignParts:
		return 0, nil, argError("parts", fmt.Sprintf("at most %d parts per sign call", MaxSignParts))
	}
	seen := make(map[int]bool, len(req.Parts))
	for _, n := range req.Parts {
		if n < 1 || n > maxPartNumber {
			return 0, nil, argError("parts", fmt.Sprintf("part %d is out of range 1..%d", n, maxPartNumber))
		}
		if seen[n] {
			return 0, nil, argError("parts", fmt.Sprintf("part %d is listed twice", n))
		}
		seen[n] = true
	}
	signed, err := rc.s.core.SignUploadParts(rc.r.Context(), rc.caller, core.SignUploadPartsRequest{
		DraftID: rc.r.PathValue("draft_id"), UploadID: id, Parts: slices.Clone(req.Parts)})
	if err != nil {
		return 0, nil, err
	}
	out := wireSignedParts{Parts: make([]wireSignedPart, 0, len(signed))}
	for _, p := range signed {
		out.Parts = append(out.Parts, toSignedPart(p))
	}
	return http.StatusOK, out, nil
}

func (rc *reqCtx) completeUpload() (writeOp, error) {
	id, err := rc.uploadIDParam()
	if err != nil {
		return writeOp{}, err
	}
	// The body is an empty object (openapi UploadCompleteRequest); no body
	// at all is taken as one. Anything else is refused.
	if len(rc.body) > 0 {
		var obj map[string]json.RawMessage
		if err := unmarshal(rc.body, &obj); err != nil {
			return writeOp{}, err
		}
		if obj == nil {
			return writeOp{}, badArg("request body must be a JSON object")
		}
	}
	draftID := rc.r.PathValue("draft_id")
	return writeOp{
		status: http.StatusAccepted,
		run: func(ctx context.Context, idem *core.Idempotency) (any, error) {
			return rc.s.core.CompleteUpload(ctx, rc.caller, draftID, id, idem)
		},
		wire: wireAs(func(u core.UploadStatus) any { return toUploadStatus(u) }),
	}, nil
}

func (rc *reqCtx) getUpload() (int, any, error) {
	id, err := rc.uploadIDParam()
	if err != nil {
		return 0, nil, err
	}
	u, err := rc.s.core.GetUpload(rc.r.Context(), rc.caller, rc.r.PathValue("draft_id"), id)
	if err != nil {
		return 0, nil, err
	}
	return http.StatusOK, toUploadStatus(u), nil
}

func (rc *reqCtx) abortUpload() (writeOp, error) {
	id, err := rc.uploadIDParam()
	if err != nil {
		return writeOp{}, err
	}
	draftID := rc.r.PathValue("draft_id")
	return writeOp{
		status: http.StatusNoContent,
		run: func(ctx context.Context, idem *core.Idempotency) (any, error) {
			return nil, rc.s.core.AbortUpload(ctx, rc.caller, draftID, id, idem)
		},
	}, nil
}

// ---------- wire shapes ----------

// wireUploadStatus is the openapi Upload schema as the multipart calls
// send it; the PUT keeps its five fields (wireUpload).
type wireUploadStatus struct {
	UploadID   string     `json:"upload_id"`
	SHA256     string     `json:"sha256"`
	Size       int64      `json:"size"`
	IsText     *bool      `json:"is_text,omitempty"` // known from verified on
	State      string     `json:"state"`
	PartSize   int64      `json:"part_size,omitempty"`
	PartCount  int        `json:"part_count,omitempty"`
	ExpiresAt  *string    `json:"expires_at,omitempty"`
	VerifiedAt *string    `json:"verified_at,omitempty"`
	VoidReason string     `json:"void_reason,omitempty"`
	Error      *wireError `json:"error,omitempty"`
}

func toUploadStatus(u core.UploadStatus) wireUploadStatus {
	w := wireUploadStatus{
		UploadID:   u.UploadID,
		SHA256:     hashStr(u.SHA256),
		Size:       u.Size,
		State:      uploadStateStr(u.State),
		PartSize:   u.PartSize,
		PartCount:  u.PartCount,
		ExpiresAt:  timeOmit(u.ExpiresAt),
		VerifiedAt: timePtr(u.VerifiedAt),
	}
	switch u.State {
	case core.UploadVerified, core.UploadAttached, 0:
		t := u.IsText
		w.IsText = &t
	case core.UploadVoid:
		w.VoidReason = string(u.VoidReason)
		w.Error = voidError(u)
	}
	return w
}

// voidError is the error object of an upload whose read-back did not match
// what uploads:start declared (Upload.error, code HASH_MISMATCH); nil for
// the other void reasons. Core keeps only the reason, not the hash or the
// length it read back, so details carry the declared hash and size.
func voidError(u core.UploadStatus) *wireError {
	var what string
	switch u.VoidReason {
	case core.VoidHashMismatch:
		what = "its SHA-256 is not the one declared"
	case core.VoidTooShort:
		what = "it is shorter than the size declared"
	case core.VoidTooLong:
		what = "it is longer than the size declared"
	default:
		return nil
	}
	spec := apierr.Specs[apierr.HashMismatch]
	return &wireError{
		Code:      apierr.HashMismatch,
		Message:   "the uploaded content was read back and " + what + "; upload it again",
		Next:      nonNil(spec.Next),
		Details:   map[string]any{"expected": hashStr(u.SHA256), "size": u.Size},
		Retryable: spec.Retryable,
	}
}

type wireSignedPart struct {
	Part      int               `json:"part"`
	Method    string            `json:"method"`
	URL       string            `json:"url"`
	Headers   map[string]string `json:"headers"`
	ExpiresAt string            `json:"expires_at"`
}

type wireSignedParts struct {
	Parts []wireSignedPart `json:"parts"`
}

// toSignedPart renders a signed part URL. Headers have one value each on
// the wire; a header core gives twice is joined with ", " as HTTP allows.
func toSignedPart(p core.SignedPart) wireSignedPart {
	h := make(map[string]string, len(p.Header))
	for k, vs := range p.Header {
		h[k] = strings.Join(vs, ", ")
	}
	method := p.Method
	if method == "" {
		method = http.MethodPut
	}
	return wireSignedPart{Part: p.PartNumber, Method: method, URL: p.URL, Headers: h, ExpiresAt: timeStr(p.Expires)}
}

// ---------- error details ----------

type wireUploadStateDet struct {
	UploadID   string  `json:"upload_id"`
	State      string  `json:"state"`
	VoidReason string  `json:"void_reason,omitempty"`
	ExpiresAt  *string `json:"expires_at,omitempty"`
}

func toUploadStateDet(d core.UploadStateDetails) wireUploadStateDet {
	var reason string
	if d.State == core.UploadVoid {
		reason = string(d.VoidReason)
	}
	return wireUploadStateDet{UploadID: d.UploadID, State: uploadStateStr(d.State), VoidReason: reason, ExpiresAt: timeOmit(d.ExpiresAt)}
}

// missingState names the state of an unverified upload in a BLOB_MISSING
// entry (MissingContent.state is receiving or received only).
func missingState(s int16) string {
	switch s {
	case core.UploadReceiving, core.UploadReceived:
		return uploadStateStr(s)
	}
	return ""
}
