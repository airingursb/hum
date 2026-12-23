package api

import (
	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

// Multipart upload endpoints (7.3 step 2, #85, DECISIONS D46):
//
//	POST   /drafts/{draft_id}/uploads:start            write, Idempotency-Key  core.StartUpload
//	POST   /drafts/{draft_id}/uploads/{upload}/sign    read-only POST, no key  core.SignUploadParts
//	POST   /drafts/{draft_id}/uploads/{upload}/complete write, Idempotency-Key core.CompleteUpload (202)
//	GET    /drafts/{draft_id}/uploads/{upload}                                 core.GetUpload
//	DELETE /drafts/{draft_id}/uploads/{upload}         write, Idempotency-Key  core.AbortUpload (204)
//
// The contract registers the routes so they match api/openapi.yaml; the
// handlers answer 503 UNAVAILABLE after authentication and the ops check
// until the access layer implements them (rate limit: :start should cost
// the declared size in upload_bytes, like the PUT).

func errMultipartOff() error {
	return &core.Error{Code: apierr.Unavailable, Message: "multipart uploads are not implemented yet"}
}

func (rc *reqCtx) multipartOff() (int, any, error) { return 0, nil, errMultipartOff() }

func (rc *reqCtx) multipartWriteOff() (writeOp, error) { return writeOp{}, errMultipartOff() }
