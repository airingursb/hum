package core

import (
	"context"
	"io"
	"time"
)

// Repos manages repos = top-level prefixes of the namespace (6.8, DECISIONS D2).
type Repos interface {
	// CreateRepo registers /<name>/ (POST /repos, `hum repo create`). Requires
	// admin. ALREADY_EXISTS when the name or prefix is taken. Does not create a
	// directory: like git, directories exist only while they contain files.
	CreateRepo(ctx context.Context, c Caller, req CreateRepoRequest) (Repo, error)

	// ListRepos lists repos whose prefix the caller can read (GET /repos).
	ListRepos(ctx context.Context, c Caller) ([]Repo, error)
}

// RepoMode mirrors repos.mode.
type RepoMode int16

const (
	RepoNormal RepoMode = 1
	RepoFollow RepoMode = 2 // reserved: shadow run
	RepoFrozen RepoMode = 3 // reserved
)

type CreateRepoRequest struct {
	Name         string // [a-z0-9][a-z0-9._-]{0,62}; prefix becomes /<name>/
	ExportRemote string // optional git remote for exports
	// ExportMaxLevel is the highest level a git export of the repo may
	// contain; an export is refused while any exported path is above it
	// (D43). nil = deployment default.
	ExportMaxLevel *Level
	Idem           *Idempotency
}

type Repo struct {
	ID              int16
	Name            string
	Prefix          string
	Mode            RepoMode
	RemoteURL       string
	DefaultBranch   string
	ExportRemote    string
	LegacyRef       string
	CutoverSeq      int64
	LastExportedSeq int64
	LastExportedSHA *SHA1
	ExportMaxLevel  *Level
	CreatedAt       time.Time
}

// Audit reads and verifies the operation log and the changeset chains
// (13.7, 13.10; acceptance item 17).
//
// Audit hash encoding "hum-audit-v1" (DECISIONS D18). For entry n:
//
//	hash_n = sha256(prev_hash_n || text_n), prev_hash_1 = 32 zero bytes
//	text_n = "hum-audit-v1\n" +
//	         "id "        + decimal id          + "\n" +
//	         "at "        + RFC 3339 UTC, microsecond precision + "\n" +
//	         "principal " + principal           + "\n" +
//	         "key "       + key_id or "-"       + "\n" +
//	         "behalf "    + on_behalf_of or "-" + "\n" +
//	         "session "   + agent_session or "-" + "\n" +
//	         "action "    + action              + "\n" +
//	         "target "    + target              + "\n" +
//	         "result "    + decimal result      + "\n" +
//	         "error "     + error_code or "-"   + "\n" +
//	         "idem "      + idem_key or "-"     + "\n" +
//	         "detail "    + hex sha256 of the canonical JSON of detail, or "-" + "\n"
//
// Canonical JSON = keys sorted by UTF-8 bytes, no insignificant whitespace.
// Free-text fields never contain "\n" (rejected at write time), so the
// encoding is unambiguous. The changeset chain uses "hum-changeset-v1" (6.4).
type Audit interface {
	// ListAudit pages audit_log in id order (GET /audit). Admin only.
	ListAudit(ctx context.Context, c Caller, req AuditQuery) (AuditPage, error)

	// VerifyAudit recomputes the audit chain (and, unless AuditOnly, every line's
	// changeset chain) and stops at the first mismatch (POST /audit:verify,
	// `hum audit verify`). Admin only.
	VerifyAudit(ctx context.Context, c Caller, opts VerifyOptions) (VerifyReport, error)
}

// AuditResult mirrors audit_log.result.
type AuditResult int16

const (
	AuditOK     AuditResult = 1
	AuditDenied AuditResult = 2
	// AuditUnchanged: the write was accepted but every file equalled the
	// current version, so no version was produced (7.14). Still logged so
	// "who wrote when" stays visible.
	AuditUnchanged AuditResult = 3
)

type AuditQuery struct {
	After     int64 // id cursor
	Principal string
	Action    string
	Limit     int
}

type AuditEntry struct {
	ID           int64
	At           time.Time
	Principal    string
	KeyID        string
	OnBehalfOf   string
	AgentSession string
	Action       string
	Target       string
	Result       AuditResult
	ErrorCode    string
	IdemKey      string
	Detail       map[string]any
	PrevHash     Hash
	Hash         Hash
}

type AuditPage struct {
	Entries   []AuditEntry
	NextAfter int64 // 0 = end
}

type VerifyOptions struct {
	AuditOnly bool
	FromID    int64 // start from an already verified anchor (13.10); 0 = from 1
}

// VerifyProblem says what did not match.
type VerifyProblem string

const (
	VerifyContentChanged VerifyProblem = "content_changed" // recomputed hash != stored hash
	VerifyChainBroken    VerifyProblem = "chain_broken"    // prev_hash != previous row's hash
	VerifyGap            VerifyProblem = "gap"             // id or seq not contiguous
	VerifyHeadMismatch   VerifyProblem = "head_mismatch"   // chain head row / refs.head_hash disagree with the last row
)

type VerifyReport struct {
	OK           bool
	AuditChecked int64
	Lines        []LineVerify // one per ref unless AuditOnly
	FirstFailure *VerifyFailure
}

type LineVerify struct {
	Ref     string
	Checked int64
	OK      bool
}

type VerifyFailure struct {
	Chain   string // "audit" or a ref name
	ID      int64  // audit id or changeset seq
	At      time.Time
	Action  string // audit action, or changeset kind name
	Problem VerifyProblem
}

// Bridge is what internal/gitbridge needs from core beyond Reader (12.2,
// 12.4). Imports write straight onto lines without drafts, keeping the git
// author and time; they are idempotent through git_map.
type Bridge interface {
	// PutBlob stores content at level and registers it in blobs, computing
	// sha256, git sha1 and text detection. Content-addressed within a
	// level; no dedup across levels (13.4). From S-4 on the importer passes
	// LevelOf of the path, so restricted content never lands at a lower
	// level first; until then it always passes 1.
	PutBlob(ctx context.Context, level Level, size int64, body io.Reader) (BlobInfo, error)

	// LevelOf is the level of a path under the current policy of main.
	LevelOf(ctx context.Context, path string) (Level, error)

	// BlobInfo returns git sha1 and size for hashes, so export can build git
	// trees without reading content.
	BlobInfo(ctx context.Context, hashes []Hash) (map[Hash]BlobInfo, error)

	// EnsureLegacyRef creates legacy/<repo> if missing and links it to the
	// repo (repos.legacy_ref_id).
	EnsureLegacyRef(ctx context.Context, c Caller, repo string) (RefInfo, error)

	// AppendImported appends one imported commit to a legacy line as a
	// changeset (kind import) and records git_map relation 1 plus side commits
	// (relation 2) and raw git_commits rows, all in one transaction. If the
	// commit is already in git_map it returns the existing changeset.
	AppendImported(ctx context.Context, c Caller, req ImportedChangeset) (ChangesetRef, error)

	// SnapshotToMain writes the import snapshot on main: one changeset of kind
	// import whose content equals the legacy head under the repo prefix, mapped
	// one-to-one to the source head commit; sets repos.cutover_seq. src is
	// recorded in repos.remote_url/default_branch in the same transaction
	// (empty fields leave the stored value alone); the zero ImportSource
	// records nothing.
	SnapshotToMain(ctx context.Context, c Caller, repo string, headGitSHA SHA1, src ImportSource) (ChangesetRef, error)

	// ChangesetsSince lists main changesets after seq that touch prefix, in seq
	// order, with files, for the exporter. It does not filter retention paths:
	// the exporter asks RetentionRulesAt(repo, seq) per changeset and drops
	// files matching a rule with ExportSkip (12.11). A changeset left with no
	// exported file produces no git commit and no git_map row (DECISIONS D31).
	ChangesetsSince(ctx context.Context, ref string, afterSeq int64, prefix string, limit int) ([]Changeset, error)

	// RecordExport stores the exporter's progress in one transaction:
	// git_map relation 3, export_trees rows, repos.last_exported_*.
	RecordExport(ctx context.Context, req ExportRecord) error

	// RetentionRulesAt returns the retention rule set in force at main@seq for
	// a repo (retention_rule_sets row with the largest source_seq <= seq),
	// never the current one: export must depend on history only (12.11).
	// An empty set (no row, or rule_count 0) means export everything. At the
	// version where a rule appears the files vanish from the exported tree
	// (a delete in git), where it goes away they reappear; the commit message
	// then gets a trailer "Hum-Retention: skip <pattern>" (12.11).
	RetentionRulesAt(ctx context.Context, repo string, seq int64) (RetentionRuleSet, error)
}

type BlobInfo struct {
	SHA256  Hash
	GitSHA1 SHA1
	Size    int64
	IsText  bool
}

type ChangesetRef struct {
	Ref  string
	Seq  int64
	Hash Hash
}

// ImportSource says where an import came from, so export can push back to
// the branch that was imported (12.2 step 7, 12.4). Zero fields mean "do
// not change": an empty RemoteURL or SourceBranch leaves repos.remote_url or
// repos.default_branch as it is.
type ImportSource struct {
	RemoteURL    string // normalized remote address the history was fetched from
	SourceBranch string // branch imported, without refs/heads/
}

// ImportedChangeset is one first-parent commit with its diff to the first
// parent, as computed by gitbridge (git diff-tree -r --no-renames).
type ImportedChangeset struct {
	Repo        string
	GitSHA      SHA1
	TreeSHA     SHA1
	Parents     []SHA1
	SideCommits []SHA1 // commits brought in by this merge commit (relation 2)
	// SideCommitMeta optionally carries the raw metadata of SideCommits so
	// they get git_commits rows too (12.2 step 3). Entries whose GitSHA is not
	// in SideCommits are rejected; side commits without an entry get only
	// their git_map row.
	SideCommitMeta []GitCommitMeta

	AuthorName     string
	AuthorEmail    string
	AuthorTime     time.Time
	AuthorTZ       int16 // minutes
	CommitterName  string
	CommitterEmail string
	CommitterTime  time.Time
	CommitterTZ    int16
	RawMessage     []byte
	ExtraHeaders   []byte

	Files []ImportedFile
}

// GitCommitMeta is the raw metadata of one git commit, stored byte-exact in
// git_commits so the commit can be rebuilt with the same sha (12.2).
type GitCommitMeta struct {
	GitSHA         SHA1
	TreeSHA        SHA1
	Parents        []SHA1
	AuthorName     string
	AuthorEmail    string
	AuthorTime     time.Time
	AuthorTZ       int16 // minutes
	CommitterName  string
	CommitterEmail string
	CommitterTime  time.Time
	CommitterTZ    int16
	RawMessage     []byte
	ExtraHeaders   []byte
}

type ImportedFile struct {
	Path string // absolute, under the repo prefix
	Op   FileOp
	Blob *Hash // nil for delete; must already be stored via PutBlob
	Mode Mode
}

type ExportRecord struct {
	Repo         string
	Seq          int64
	CommitSHA    SHA1
	RootTreeSHA  SHA1
	ChangedTrees map[string]SHA1 // directory path -> tree sha1
	TreeEntries  map[string]int
	Pushed       bool
	// SkippedThrough is the last changeset seq examined, including trailing
	// changesets that touched only ExportSkip paths and produced no commit;
	// repos.last_exported_seq is set to it so they are not re-examined.
	SkippedThrough int64
	// RuleVersion is the export rule version the commit was built with
	// (12.4); 0 means 1. The first record freezes it in
	// repos.export_rule_version; a different version later is refused.
	RuleVersion int16
}

// ExportRecord conventions (pgcore, 12.13): ChangedTrees keys are directory
// paths ending with "/" ("/<repo>/" is the root tree); a zero sha, or a
// TreeEntries value of 0, removes the directory's export_trees row (the
// directory no longer exists). A zero CommitSHA records progress only: the
// changesets through SkippedThrough produced no commit.
