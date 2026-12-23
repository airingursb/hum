// Package core is hum's server core: reads, drafts, writes, merges, keys and
// the audit chain. It is the only package that changes repository state.
//
// Callers:
//   - internal/api (HTTP, peer 1) authenticates the request with
//     Keys.Authenticate, reserves the idempotency placeholder, then calls core.
//   - internal/gitbridge (peer 2) calls core directly in-process, without HTTP,
//     for imports (Bridge) and exports (Reader + Bridge).
//   - cmd/humd wires core to internal/store (PG + object storage).
//
// This file set only declares interfaces, types and errors; implementations
// live in this package later (Airing). Section numbers refer to the hum plan.
//
// Conventions:
//   - Every method takes context.Context first and, when acting for someone,
//     the authenticated Caller second. Provenance (principal, session, model,
//     ticket, labels) always comes from Caller, never from request fields (13.1).
//   - Paths are absolute and NFC-normalised by core; directory prefixes end
//     with "/" (9.1, 10.4).
//   - Errors are *Error values carrying an apierr.Code (errors.go). Merge and
//     rebase conflicts are *Error with Code MERGE_CONFLICT and Details of type
//     *ConflictDetails.
package core

import "time"

// Service is the full surface of core. humd constructs one implementation and
// hands it (or the narrower interfaces below) to internal/api and gitbridge.
type Service interface {
	Reader
	Drafts
	Merger
	Keys
	Repos
	Audit
	Bridge
	PolicyReader
	Reclassifier
}

// Hash is a raw sha256 (32 bytes). The API renders it as "sha256:<64 hex>".
type Hash [32]byte

// SHA1 is a raw git object id (20 bytes).
type SHA1 [20]byte

// Op is an operation a key may perform (13.1). Values are stored as text in
// access_keys.ops.
type Op string

const (
	OpRead   Op = "read"    // read files, trees, history, drafts the caller owns
	OpWrite  Op = "write"   // open drafts, upload, write changes, rebase, resolve, abandon
	OpMerge  Op = "merge"   // merge drafts into a line (replaces can_merge of 6.9)
	OpAdmin  Op = "admin"   // repos, imports, exports, audit, webhooks
	OpIssue  Op = "issue"   // issue and revoke keys narrower than one's own
	OpReview Op = "review"  // reserved: section 14
	OpAttest Op = "attest"  // v0.2: report verification evidence (14.6, D44)
	OpActFor Op = "act_for" // reserved: write on behalf of another principal
)

// KeyKind mirrors access_keys.kind.
type KeyKind int16

const (
	KeyPerson  KeyKind = 1
	KeyService KeyKind = 2
	KeySession KeyKind = 3
	KeyBuild   KeyKind = 4 // reserved
)

// ActorKind mirrors changesets.actor_kind.
type ActorKind int16

const (
	ActorHuman   ActorKind = 1
	ActorAgent   ActorKind = 2
	ActorService ActorKind = 3
	ActorImport  ActorKind = 4
)

// Caller is an authenticated key. It is produced only by Keys.Authenticate
// (or by Keys.Bootstrap for the first admin key) and is immutable.
type Caller struct {
	KeyID       string // k_...
	Principal   string // user:<name> | app:<name>
	AuthorName  string // snapshot for changesets and git export (12.4)
	AuthorEmail string
	Kind        KeyKind
	ActorKind   ActorKind // derived: session keys -> agent, service -> service, person -> human

	// Paths are the key's path prefixes ("/" = everything). A prefix ending
	// with "/" covers a directory; otherwise it is a single file.
	Paths []string
	Ops   []Op

	AgentSession string
	AgentRuntime string // claude-code | codex | ...
	AgentModel   string
	Ticket       string
	Labels       map[string]string
	ExpiresAt    *time.Time

	// MaxLevel is access_keys.max_level: the highest confidentiality level
	// the key may read or write (13.4). OpAdmin does not raise it (D43).
	MaxLevel Level

	// WritesPausedAt is set while the key's writes are paused (9.8, D47):
	// the start of the write_pauses row of WritePauseSubject of this key
	// that has no resumed_at. Authenticate reads it in the same round trip
	// as the key. The access layer then answers 429 SESSION_PAUSED to
	// writes, uploads and merges; reads go on. WritesPausedReason is that
	// row's reason ("" when not paused). WritesPausedKeyID is that row's
	// key_id: the key whose request tipped the session over, which may be
	// an earlier key of the same session, not this one. The access layer
	// sends it as key_id in SESSION_PAUSED details (SessionPausedDetails);
	// Authenticate reads it from the same write_pauses row.
	WritesPausedAt     *time.Time
	WritesPausedReason string
	WritesPausedKeyID  string
}

// Idempotency ties one write to the placeholder row that internal/api reserved
// in idempotency_keys (7.7). Core writes the final result in the same
// transaction as the business change, so "applied but not recorded" cannot
// happen.
//
// The git bridge passes nil: imports are made idempotent by git_map instead.
type Idempotency struct {
	// Key is the client's Idempotency-Key, recorded in draft_revisions.idem_key
	// and audit_log.idem_key.
	Key string
	// ScopeHash is idempotency_keys.scope_hash of the reserved placeholder.
	ScopeHash []byte
	// Encode renders the reply to store for (result, err): what the HTTP
	// layer sends, except that for creates whose reply carries a secret
	// shown once (POST /keys, POST /webhooks) it leaves the secret out and a
	// replay answers SECRET_NOT_REPLAYABLE (D40). Core calls it inside the
	// transaction and stores (status, body) when the outcome is final (2xx
	// or a deterministic 4xx). Not stored: REF_MOVED, IDEM_IN_PROGRESS,
	// RATE_LIMITED, SESSION_PAUSED, 5xx. The last two are decided by the
	// access layer before the key is reserved, so core does not see them.
	Encode func(result any, err error) (status int, body []byte, encErr error)
}

// Page is cursor pagination shared by list calls (9.8). Cursors are opaque.
type Page struct {
	Cursor string
	Limit  int // default 100, max 1000 (initial values)
}

// Initial values that several sections fixed as "initial" (design doc lead). Kept in
// one place so the HTTP layer, docs and tests agree.
const (
	DraftTTL            = 14 * 24 * time.Hour // 7.1: expiry after last write
	DraftRestoreWindow  = 30 * 24 * time.Hour // 7.1: abandoned/expired drafts restorable
	ActiveHintTTL       = 2 * time.Hour       // 7.9
	IdempotencyTTL      = 14 * 24 * time.Hour // DECISIONS D1
	IdempotencyLease    = 60 * time.Second    // 6.7 locked_until
	MaxStackDepth       = 4                   // 7.6
	MergeCASAttempts    = 5                   // 7.4 step 10
	InlineContentLimit  = 1 << 20             // 1 MB: content_b64 and inline read bodies
	MaxUploadSize       = 100 << 20           // v0.1 single PUT limit (no multipart)
	DefaultPageLimit    = 100
	MaxPageLimit        = 1000
	MaxTreeDepth        = 8 // 9.3
	DownloadURLLifetime = 5 * time.Minute
)

// Clock lets tests pin time; changeset created_at enters the chain hash.
type Clock interface {
	Now() time.Time
}
