package pgcore

import (
	"context"
	"time"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

// Placeholders for the multipart upload methods added to core.Drafts by the
// #85 contract (DECISIONS D46), so the package builds before the
// implementation lands. The calls answer UNAVAILABLE, the background jobs
// find nothing to do, and no staging key is live beyond what the single
// PUT writes (those are never multipart, so the Reaper has nothing of
// theirs to abort). Replace this file with the real implementation.

func errMultipartNotYet() error {
	return cerr(apierr.Unavailable, "multipart uploads are not implemented yet")
}

// StartUpload is not implemented yet.
func (s *Service) StartUpload(context.Context, core.Caller, core.StartUploadRequest) (core.UploadStatus, error) {
	return core.UploadStatus{}, errMultipartNotYet()
}

// SignUploadParts is not implemented yet.
func (s *Service) SignUploadParts(context.Context, core.Caller, core.SignUploadPartsRequest) ([]core.SignedPart, error) {
	return nil, errMultipartNotYet()
}

// CompleteUpload is not implemented yet.
func (s *Service) CompleteUpload(context.Context, core.Caller, string, string, *core.Idempotency) (core.UploadStatus, error) {
	return core.UploadStatus{}, errMultipartNotYet()
}

// GetUpload is not implemented yet.
func (s *Service) GetUpload(context.Context, core.Caller, string, string) (core.UploadStatus, error) {
	return core.UploadStatus{}, errMultipartNotYet()
}

// AbortUpload is not implemented yet.
func (s *Service) AbortUpload(context.Context, core.Caller, string, string, *core.Idempotency) error {
	return errMultipartNotYet()
}

// VerifyUploads: nothing is ever in state 2 before StartUpload exists.
func (s *Service) VerifyUploads(context.Context, time.Time, int) (bool, error) {
	return true, nil
}

// ExpireUploads: nothing to void before StartUpload exists.
func (s *Service) ExpireUploads(context.Context, time.Time) (int, error) {
	return 0, nil
}

// StagingKeyLive is not implemented yet. It answers true so that a Reaper
// wired before the implementation keeps everything rather than deleting
// staged content of open drafts.
func (s *Service) StagingKeyLive(context.Context, string) (bool, error) {
	return true, nil
}
