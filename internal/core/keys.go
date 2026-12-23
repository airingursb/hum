package core

import (
	"context"
	"time"
)

// Keys issues, checks and revokes access keys (13.1).
//
// Format (DECISIONS D4): plaintext "hum_" + 43 base64url chars (32 random
// bytes), shown once. The DB stores only sha256(plaintext) in
// access_keys.secret_sha256; the public id is key_id "k_" + ULID.
// Authentication is one primary-key lookup per request with no cache, so a
// revocation takes effect on the next request.
type Keys interface {
	// Authenticate resolves "Authorization: Bearer <secret>". Unknown or
	// malformed -> UNAUTHENTICATED; expired, revoked, or with a revoked
	// ancestor -> KEY_EXPIRED. Updates last_used_at at most once a minute.
	Authenticate(ctx context.Context, secret string) (Caller, error)

	// IssueKey creates a key strictly narrower than the caller's (POST /keys,
	// `hum key create`): paths are covered by the caller's paths, ops are a
	// subset, expiry no later than the caller's. Requires OpIssue. Session
	// keys require AgentSession and ExpiresIn (max 12h suggested).
	//
	// MaxLevel (D43): nil = min(caller's MaxLevel, LevelConfig.KeyDefault).
	// Above the caller's MaxLevel is 403 PATH_FORBIDDEN (need: issue,
	// need_level), except for a caller with OpAdmin, who may issue up to the
	// highest configured level; that is audited, and the admin key itself
	// still reads only up to its own MaxLevel. Above the highest configured
	// level is INVALID_ARGUMENT.
	//
	// Labels (D43): nil = inherit the caller's labels; an empty map = none.
	// Otherwise every pair must be in the caller's labels, unless the
	// caller has OpAdmin; if not, 403 OP_FORBIDDEN with need: admin.
	IssueKey(ctx context.Context, c Caller, req IssueKeyRequest) (IssuedKey, error)

	// GetKey returns a key without its secret (GET /keys/{id}; GET /whoami when
	// keyID is the caller's own). Visible to the key itself, its issuer chain
	// and admins.
	GetKey(ctx context.Context, c Caller, keyID string) (KeyInfo, error)

	// ListKeys lists keys issued by the caller (or all keys for admins), never
	// secrets (GET /keys).
	ListKeys(ctx context.Context, c Caller, req ListKeysRequest) (KeyPage, error)

	// RevokeKey revokes a key and, by cascade, every key it issued (DELETE
	// /keys/{id}). Allowed for the issuer chain and admins.
	RevokeKey(ctx context.Context, c Caller, keyID string, reason string, idem *Idempotency) (KeyInfo, error)

	// PauseWrites pauses the writes of the subject req.KeyID belongs to
	// (9.8, DECISIONS D47): WritePauseSubject of that key, so every key of
	// the same agent session is paused, including keys issued later for
	// it (15.7 per-turn keys). Internal: the access layer calls it when a
	// session's own rate limit was hit 10 times within an hour (initial
	// value); there is no route, no Caller and no permission check.
	// Person and service keys are only rate limited, never paused (9.8);
	// core does not check the kind, the access layer only calls it for
	// session keys. Nothing cascades along the issuer chain.
	//
	// While paused, Authenticate fills Caller.WritesPausedAt (with the
	// pause's reason and the key_id that tipped it) and the access
	// layer answers 429 SESSION_PAUSED to every write (routes that take an
	// Idempotency-Key, POST /keys/{key_id}/resume included), upload and
	// merge of the session's keys; reads go on. SESSION_PAUSED is decided
	// before the Idempotency-Key is reserved and is never stored as an
	// idempotency result (like RATE_LIMITED), so the same key works again
	// after a resume.
	//
	// Pausing a subject that is already paused is a no-op that returns nil
	// and writes nothing (the first pause keeps its paused_at, reason and
	// key_id). Otherwise it upserts write_pauses (a subject that was
	// resumed before is overwritten and its resumed_* columns cleared), and
	// in the same transaction appends a key.pause audit record and a
	// session.paused event, both with the system principal app:humd as
	// actor (like retention.prune, D42). The key may be revoked or expired
	// meanwhile; it is paused all the same. Unknown key: NOT_FOUND. Empty
	// Reason: INVALID_ARGUMENT.
	PauseWrites(ctx context.Context, req PauseWritesRequest) error

	// ResumeWrites lifts the write pause that covers keyID (POST
	// /keys/{key_id}/resume, `hum key resume`; D47): the pause of
	// WritePauseSubject of that key. The key may be revoked or expired; the
	// pause of its session is lifted all the same. Requires OpIssue
	// (checked by the access layer, x-hum-ops) and, like RevokeKey, a
	// caller on the key's issuer chain or with OpAdmin: a key the caller
	// may not see is NOT_FOUND. Unlike RevokeKey the key itself, and any
	// caller whose own WritePauseSubject is the paused one, gets 403
	// OP_FORBIDDEN: a paused session must not lift its own pause.
	//
	// Not paused: returns the key unchanged (WritesPausedAt nil), appends a
	// key.resume audit record with result AuditUnchanged and writes no
	// event. Paused: sets write_pauses.resumed_at and resumed_by, appends a
	// key.resume audit record (detail: subject, paused_at) and a
	// session.resumed event with the caller as actor, and stores the reply
	// under idem, all in one transaction. The result is the key as GetKey
	// returns it, WritesPausedAt now nil.
	ResumeWrites(ctx context.Context, c Caller, keyID string, idem *Idempotency) (KeyInfo, error)

	// Bootstrap creates the first admin key when access_keys is empty. Only
	// reachable from `humd bootstrap` on the server (DB access), never via
	// HTTP. Fails with ALREADY_EXISTS when any key exists.
	Bootstrap(ctx context.Context, req BootstrapRequest) (IssuedKey, error)
}

type IssueKeyRequest struct {
	Name         string
	Kind         KeyKind
	Principal    string // defaults to the caller's principal; another principal needs admin
	AuthorName   string // defaults to the caller's
	AuthorEmail  string
	Paths        []string
	Ops          []Op
	ExpiresIn    time.Duration // 0 = no expiry (not allowed for session keys)
	AgentSession string
	AgentRuntime string
	AgentModel   string
	Ticket       string
	Labels       map[string]string
	MaxLevel     *Level // nil = default, see IssueKey
	Idem         *Idempotency
}

// PauseWritesRequest is one pause decided by the access layer (9.8, D47).
type PauseWritesRequest struct {
	KeyID  string // the key whose request tipped the session over
	Reason string // short machine word; v0.2 sends only "rate_limited"
	// Class is the rate class of the last limit: read_files, write, merge
	// or upload_bytes (9.8). Count is how many limits of the session's own
	// bucket fell within the window (an hour). Both go into the key.pause
	// audit record and the session.paused event only.
	Class string
	Count int
}

// WritePauseSubject is the write_pauses.subject a key's writes are paused
// under (9.8, D47): "session:<principal>/<agent_session>" for a session
// key that carries an agent session, so a new key for the same session is
// covered too; otherwise "key:<key_id>". It equals the access layer's
// pause subject (internal/api PauseSubject) written as a string.
func WritePauseSubject(kind KeyKind, keyID, principal, agentSession string) string {
	if kind == KeySession && agentSession != "" {
		return "session:" + principal + "/" + agentSession
	}
	return "key:" + keyID
}

type IssuedKey struct {
	Info   KeyInfo
	Secret string // plaintext, returned exactly once
}

type KeyInfo struct {
	KeyID         string
	Name          string
	Kind          KeyKind
	Principal     string
	AuthorName    string
	AuthorEmail   string
	Paths         []string
	Ops           []Op
	ParentKeyID   string
	IssuedBy      string
	AgentSession  string
	AgentRuntime  string
	AgentModel    string
	Ticket        string
	Labels        map[string]string
	MaxLevel      Level
	ExpiresAt     *time.Time
	RevokedAt     *time.Time
	RevokedReason string
	// WritesPausedAt is when the write pause that covers this key began
	// (WritePauseSubject of the key, D47); nil when its writes are not
	// paused. WritesPausedReason is the pause's reason, "" when not paused.
	WritesPausedAt     *time.Time
	WritesPausedReason string
	LastUsedAt         *time.Time
	CreatedAt          time.Time
}

type ListKeysRequest struct {
	Principal      string
	IncludeRevoked bool
	Page           Page
}

type KeyPage struct {
	Keys       []KeyInfo
	NextCursor string
}

type BootstrapRequest struct {
	Principal   string // e.g. user:airing
	AuthorName  string
	AuthorEmail string
	Name        string
}
