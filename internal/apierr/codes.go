// Package apierr defines hum's wire-level error codes, their HTTP status,
// CLI exit code and retry semantics.
//
// Source of truth for the table is docs/errors.md (plan sections 7.12 and 9.7,
// reconciled in docs/DECISIONS.md). api/openapi.yaml lists the same codes in
// the ErrorCode schema. Keep the three in sync; a test in internal/api should
// assert that every Code here appears in openapi.yaml and errors.md.
//
// Rules (9.7):
//   - Codes are UPPER_SNAKE_CASE and never change meaning once shipped.
//   - v1 may add codes. Clients must treat an unknown code by its HTTP status:
//     4xx do not retry, 429 and 503 back off and retry with the same
//     Idempotency-Key.
//   - Every error carries "next": copyable commands. Placeholders in angle
//     brackets are filled by the server before sending.
package apierr

import "net/http"

// Code is a stable, upper-case error code as sent in {"error":{"code":...}}.
type Code string

// Exit codes of the hum CLI (9.10). The CLI maps every error code to one of these.
const (
	ExitOK        = 0 // success
	ExitOther     = 1 // INTERNAL and anything unclassified
	ExitUsage     = 2 // bad arguments or a request the client must change
	ExitAuth      = 3 // identity or permission; do not retry, ask a human
	ExitReread    = 4 // conflict or stale view; follow "next"
	ExitNotFound  = 5 // target does not exist or is closed
	ExitRetry     = 6 // retry the same command (same idempotency key); the CLI already retried 3 times
	ExitWaitHuman = 7 // waiting on a person or a state change; do not retry
)

// Codes shipped in v0.1.
const (
	InvalidArgument    Code = "INVALID_ARGUMENT"
	InvalidPath        Code = "INVALID_PATH"
	IdemKeyRequired    Code = "IDEM_KEY_REQUIRED"
	Unauthenticated    Code = "UNAUTHENTICATED"
	KeyExpired         Code = "KEY_EXPIRED"
	PathForbidden      Code = "PATH_FORBIDDEN"
	OpForbidden        Code = "OP_FORBIDDEN"
	MergeNotAllowed    Code = "MERGE_NOT_ALLOWED"
	NotFound           Code = "NOT_FOUND"
	AlreadyExists      Code = "ALREADY_EXISTS"
	BaseMismatch       Code = "BASE_MISMATCH"
	BaseTooOld         Code = "BASE_TOO_OLD"
	MergeConflict      Code = "MERGE_CONFLICT"
	ConflictUnresolved Code = "CONFLICT_UNRESOLVED"
	CaseCollision      Code = "CASE_COLLISION"
	FileDirConflict    Code = "FILE_DIR_CONFLICT"
	RefMoved           Code = "REF_MOVED"
	DraftClosed        Code = "DRAFT_CLOSED"
	StackNotReady      Code = "STACK_NOT_READY"
	IdemInProgress     Code = "IDEM_IN_PROGRESS"
	RevMismatch        Code = "REV_MISMATCH"
	TooLarge           Code = "TOO_LARGE"
	IdemKeyReused      Code = "IDEM_KEY_REUSED"
	BlobMissing        Code = "BLOB_MISSING"
	HashMismatch       Code = "HASH_MISMATCH"
	NotText            Code = "NOT_TEXT"
	OutOfDraftScope    Code = "OUT_OF_DRAFT_SCOPE"
	Frozen             Code = "FROZEN"
	RateLimited        Code = "RATE_LIMITED"
	Internal           Code = "INTERNAL"
	Unavailable        Code = "UNAVAILABLE"

	// SecretNotReplayable: a create whose reply carries a secret shown once
	// (POST /keys, POST /webhooks) already succeeded under this
	// Idempotency-Key. The stored reply has no secret, so a replay answers
	// this, with the id of what the first request created, instead of the
	// 201 (D40). Added after the first v0.1 list.
	SecretNotReplayable Code = "SECRET_NOT_REPLAYABLE"
)

// Codes defined now because the shapes they report are fixed in v0.1, but
// first sent by a later version.
const (
	// VersionPruned: the requested version of a path under a retention rule
	// was reclaimed by the prune job (6.13, 8.6). Sent from v0.2, when the
	// prune job ships; details are core.VersionPrunedDetails. In batch reads it
	// marks single items instead of failing the request.
	VersionPruned Code = "VERSION_PRUNED"

	// Purged: the content was hard-deleted by an admin (13.9, POST
	// /admin/purge); only its record is left. Details are
	// core.PurgedDetails (time and record number). Also the answer to a
	// write, merge, import or upload of content that was purged: it is not
	// stored again. In batch reads it marks single items.
	Purged Code = "PURGED"

	// ContentInUse: POST /admin/purge of content still at the head of
	// main. Change or delete those files on main first (13.9), so main
	// never reads a hole; details list the paths.
	ContentInUse Code = "CONTENT_IN_USE"
)

// Codes reserved for later versions. They are listed so names do not get
// reused with another meaning; v0.1 servers never send them.
const (
	ReviewRequired  Code = "REVIEW_REQUIRED"   // section 14
	ChecksRequired  Code = "CHECKS_REQUIRED"   // 7.10, 14.8
	SecretBlocked   Code = "SECRET_BLOCKED"    // 13.8
	MountReadOnly   Code = "MOUNT_READ_ONLY"   // 12.3 shadow run
	SessionPaused   Code = "SESSION_PAUSED"    // 9.8
	ChildDraftsOpen Code = "CHILD_DRAFTS_OPEN" // 7.6 child drafts
	UseFold         Code = "USE_FOLD"          // 7.6 child drafts
)

// Spec describes how a code behaves on the wire and in the CLI.
type Spec struct {
	HTTP      int      // HTTP status sent with the error
	Exit      int      // hum CLI exit code (9.10)
	Retryable bool     // may be retried as-is with the same Idempotency-Key
	V01       bool     // sent by v0.1 servers
	Next      []string // default "next" commands; <placeholders> are filled by the server
}

// Specs is the full table. docs/errors.md is generated from / checked against it.
var Specs = map[Code]Spec{
	InvalidArgument:    {http.StatusBadRequest, ExitUsage, false, true, []string{"hum <command> --help"}},
	InvalidPath:        {http.StatusBadRequest, ExitUsage, false, true, []string{"hum help paths"}},
	IdemKeyRequired:    {http.StatusBadRequest, ExitUsage, false, true, []string{"hum <command>  # the CLI sets Idempotency-Key itself"}},
	Unauthenticated:    {http.StatusUnauthorized, ExitAuth, false, true, []string{"export HUM_KEY=<key>", "hum auth set --key-file <file>"}},
	KeyExpired:         {http.StatusUnauthorized, ExitAuth, false, true, []string{"hum key create --paths <prefix> --ops <ops>  # run by the issuer"}},
	PathForbidden:      {http.StatusForbidden, ExitAuth, false, true, []string{"hum key show"}},
	OpForbidden:        {http.StatusForbidden, ExitAuth, false, true, []string{"hum key show"}},
	MergeNotAllowed:    {http.StatusForbidden, ExitAuth, false, true, []string{"hum submit <draft> --rev <rev>  # run by someone whose key has merge"}},
	NotFound:           {http.StatusNotFound, ExitNotFound, false, true, []string{"hum ls <parent>", "hum draft list"}},
	AlreadyExists:      {http.StatusConflict, ExitNotFound, false, true, []string{"hum repo list"}},
	BaseMismatch:       {http.StatusConflict, ExitReread, false, true, []string{"hum cat <path> --ref draft/<draft>", "hum sync <draft>"}},
	BaseTooOld:         {http.StatusConflict, ExitReread, false, true, []string{"hum sync <draft>", "hum submit <draft>"}},
	MergeConflict:      {http.StatusConflict, ExitReread, false, true, []string{"hum conflicts <draft>", "hum sync <draft>", "hum resolve <draft> <path> --take draft|target|file"}},
	ConflictUnresolved: {http.StatusConflict, ExitReread, false, true, []string{"hum conflicts <draft>", "hum resolve <draft> <path> --take draft|target|file"}},
	CaseCollision:      {http.StatusConflict, ExitReread, false, true, []string{"hum conflicts <draft>", "hum resolve <draft> <path> --take target"}},
	FileDirConflict:    {http.StatusConflict, ExitReread, false, true, []string{"hum conflicts <draft>", "hum resolve <draft> <path> --take target"}},
	RefMoved:           {http.StatusConflict, ExitRetry, true, true, []string{"hum submit <draft>  # same idempotency key"}},
	DraftClosed:        {http.StatusConflict, ExitNotFound, false, true, []string{"hum draft show <draft>", "hum draft restore <draft>", "hum draft new <title> --paths <prefix>"}},
	StackNotReady:      {http.StatusConflict, ExitWaitHuman, false, true, []string{"hum draft show <below>", "hum submit <below>"}},
	IdemInProgress:     {http.StatusConflict, ExitRetry, true, true, []string{"retry the same command after Retry-After seconds"}},
	RevMismatch:        {http.StatusPreconditionFailed, ExitReread, false, true, []string{"hum draft show <draft>"}},
	TooLarge:           {http.StatusRequestEntityTooLarge, ExitUsage, false, true, []string{"split the change into smaller writes"}},
	IdemKeyReused:      {http.StatusUnprocessableEntity, ExitUsage, false, true, []string{"use a new Idempotency-Key  # client bug, please report"}},
	BlobMissing:        {http.StatusUnprocessableEntity, ExitReread, false, true, []string{"hum write <path> --draft <draft>  # uploads missing content"}},
	HashMismatch:       {http.StatusUnprocessableEntity, ExitRetry, true, true, []string{"hum write <path> --draft <draft>  # re-upload"}},
	NotText:            {http.StatusUnprocessableEntity, ExitUsage, false, true, []string{"hum cat <path>  # without --lines"}},
	OutOfDraftScope:    {http.StatusUnprocessableEntity, ExitAuth, false, true, []string{"hum draft scope <draft> --add <path>"}},
	Frozen:             {http.StatusLocked, ExitWaitHuman, false, true, []string{"hum refs"}},
	RateLimited:        {http.StatusTooManyRequests, ExitRetry, true, true, []string{"retry the same command after Retry-After seconds"}},
	Internal:           {http.StatusInternalServerError, ExitOther, true, true, []string{"report the request_id; writes may be retried once with the same idempotency key"}},
	Unavailable:        {http.StatusServiceUnavailable, ExitRetry, true, true, []string{"retry the same command with backoff"}},

	SecretNotReplayable: {http.StatusConflict, ExitUsage, false, true, []string{"hum key revoke <key_id>  # or hum webhook rm <webhook_id>; then create it again"}},

	VersionPruned: {http.StatusGone, ExitNotFound, false, false, []string{"hum cat <path> --ref <oldest_kept>", "hum log <path>"}},
	Purged:        {http.StatusGone, ExitNotFound, false, false, []string{"hum log <path>", "hum audit list --action blob.purge"}},
	ContentInUse:  {http.StatusConflict, ExitReread, false, false, []string{"hum rm <path>  # or hum write <path> with new content, then purge again"}},

	ReviewRequired:  {http.StatusConflict, ExitWaitHuman, false, false, []string{"hum review status <draft>"}},
	ChecksRequired:  {http.StatusConflict, ExitWaitHuman, false, false, []string{"hum review status <draft>"}},
	SecretBlocked:   {http.StatusConflict, ExitReread, false, false, []string{"hum write <path> --draft <draft>  # after removing the secret"}},
	MountReadOnly:   {http.StatusLocked, ExitWaitHuman, false, false, []string{"keep writing on the source git platform until cutover"}},
	SessionPaused:   {http.StatusTooManyRequests, ExitWaitHuman, false, false, []string{"hum key resume <key>  # run by the key owner"}},
	ChildDraftsOpen: {http.StatusConflict, ExitWaitHuman, false, false, []string{"hum draft list --parent <draft>"}},
	UseFold:         {http.StatusConflict, ExitUsage, false, false, []string{"hum fold <draft>"}},
}

// HTTPStatus returns the HTTP status for a code; unknown codes map to 500.
func HTTPStatus(c Code) int {
	if s, ok := Specs[c]; ok {
		return s.HTTP
	}
	return http.StatusInternalServerError
}

// ExitCode returns the hum CLI exit code for a code. Unknown codes are mapped
// by HTTP status class as clients must do for codes added after their release:
// 429/503 -> ExitRetry, other 4xx -> ExitUsage, everything else -> ExitOther.
func ExitCode(c Code, httpStatus int) int {
	if s, ok := Specs[c]; ok {
		return s.Exit
	}
	switch {
	case httpStatus == http.StatusTooManyRequests || httpStatus == http.StatusServiceUnavailable:
		return ExitRetry
	case httpStatus >= 400 && httpStatus < 500:
		return ExitUsage
	default:
		return ExitOther
	}
}
