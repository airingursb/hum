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
	LastUsedAt    *time.Time
	CreatedAt     time.Time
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
