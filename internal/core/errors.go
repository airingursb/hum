package core

import (
	"time"

	"github.com/airingursb/hum/internal/apierr"
)

// Error is the only error type core returns for expected failures. The HTTP
// layer renders it as {"error":{"code","message","next","details",...}} with
// the status from apierr.HTTPStatus(Code). Any other error is INTERNAL.
//
// Next holds copyable commands with placeholders already filled (draft id,
// path, rev). When Next is empty the HTTP layer falls back to
// apierr.Specs[Code].Next.
type Error struct {
	Code    apierr.Code
	Message string
	Next    []string
	Details any   // one of the *Details types below, or nil
	Cause   error // internal cause, never sent to clients
}

func (e *Error) Error() string { return string(e.Code) + ": " + e.Message }

func (e *Error) Unwrap() error { return e.Cause }

// Details payloads. The JSON shapes are defined in api/openapi.yaml
// (components/schemas/*Details); field names there are snake_case.

// PathForbiddenDetails: PATH_FORBIDDEN, OP_FORBIDDEN, MERGE_NOT_ALLOWED.
//
// NeedLevel and PathLevel are set only when a level check failed on a level
// without Conceal (D43): PathLevel is the level of Path, NeedLevel the
// max_level the key would need (for reads and writes the same as
// PathLevel; when issuing a key, the max_level asked for, and PathLevel is
// nil). A concealed level is answered NOT_FOUND without details on reads,
// and PATH_FORBIDDEN without the two level fields on writes. Need stays an
// Op.
type PathForbiddenDetails struct {
	Path      string
	Need      Op
	KeyID     string
	KeyPaths  []string
	KeyOps    []Op
	NeedLevel *Level
	PathLevel *Level
}

// InvalidPathDetails: INVALID_PATH.
type InvalidPathDetails struct {
	Path   string
	Reason string // dotdot | control_char | too_long | segment_too_long | reserved | not_nfc_safe | outside_repo | empty_segment | backslash
}

// BaseMismatchDetails: BASE_MISMATCH (one entry per failing path).
type BaseMismatchDetails struct {
	Paths []BaseMismatch
}

type BaseMismatch struct {
	Path     string
	Expected *Hash // what the client sent as base_blob
	Actual   *Hash // current content in the draft view; nil = absent
}

// RevMismatchDetails: REV_MISMATCH.
type RevMismatchDetails struct {
	DraftID  string
	Expected int
	Current  int
}

// BlobMissingDetails: BLOB_MISSING. A write or resolve that names content
// not uploaded to the draft lists it in Missing. CompleteUpload with parts
// the backend does not hold sets UploadID and MissingParts instead (D46).
type BlobMissingDetails struct {
	Missing      []UploadProbe
	UploadID     string
	MissingParts []int
}

// UploadStateDetails: INVALID_ARGUMENT when a multipart call does not fit
// the upload's state (signing or completing an upload that is no longer
// receiving or is past expires_at, aborting an attached one; D46).
type UploadStateDetails struct {
	UploadID   string
	State      int16
	VoidReason UploadVoidReason
	ExpiresAt  time.Time
}

// HashMismatchDetails: HASH_MISMATCH.
type HashMismatchDetails struct {
	Declared Hash
	Actual   Hash
	Size     int64
}

// ScopeDetails: OUT_OF_DRAFT_SCOPE.
type ScopeDetails struct {
	DraftID string
	Paths   []string // offending paths
	Scope   []string // declared scope
}

// CollisionDetails: CASE_COLLISION and FILE_DIR_CONFLICT raised while writing
// into a draft (at merge time these come back as Conflicts inside
// *ConflictDetails instead).
type CollisionDetails struct {
	Path      string
	OtherPath string
}

// DraftClosedDetails: DRAFT_CLOSED.
type DraftClosedDetails struct {
	DraftID      string
	State        DraftState
	MergedSeq    int64
	Unchanged    bool    // merged without a new version (7.14)
	RestoreUntil *string // RFC 3339; nil when not restorable
}

// StackDetails: STACK_NOT_READY.
type StackDetails struct {
	DraftID   string
	StackedOn string
	Below     DraftState
}

// RefMovedDetails: REF_MOVED.
type RefMovedDetails struct {
	Ref      string
	Attempts int
	HeadSeq  int64
}

// VersionPrunedDetails is the details object of VERSION_PRUNED (8.6) and the
// per-item mark in batch reads. Sent from v0.2. Path and Version are always
// set. Content read through a closed draft's revision or a draft diff has no
// pruned_ranges row (D42): Pruned, OldestKept and Rule are then zero and are
// left out of the JSON.
type VersionPrunedDetails struct {
	Path       string
	Version    string      // as requested, resolved: "main@1200", "draft/d_...@r3"
	Pruned     PrunedRange // zero when there is no pruned_ranges row
	OldestKept string      // oldest version still readable for this path; "" when unknown
	Rule       RetentionRuleRef
}

// ConfigInvalidDetails is the details object of INVALID_ARGUMENT when a merge carries
// a broken .hum/merge.yaml (6.13) or .hum/policy.yaml (13.2): which file,
// line and field.
type ConfigInvalidDetails struct {
	File   string // "/kb/.hum/merge.yaml", "/kb/.hum/policy.yaml"
	Line   int
	Field  string // "retention[1].keep_versions"
	Reason string // "missing_keep", "below_minimum", "bad_pattern", "unknown_field", ...
}
