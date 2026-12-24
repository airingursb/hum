package core

import (
	"context"
	"time"
)

// Reader serves every read (section 8). All reads take a version string and
// are authorised per path against the caller's key before any content or hash
// is returned (8.3). Reads of fixed versions (main@N, draft/d@rN, git:) are
// immutable and cacheable, except for paths under a retention rule (6.13):
// once a version is pruned, the same main@N answers VERSION_PRUNED instead of
// content (8.2, 8.6). Pruning ships in v0.2, so v0.1 never returns it, but the
// result types below already carry the pruned shapes.
//
// VERSION_PRUNED vs NOT_FOUND (8.6): when Q1 finds no interval row, look up
// pruned_ranges (ref, path, from_seq <= N < to_seq); a hit is VERSION_PRUNED
// with *VersionPrunedDetails, a miss is NOT_FOUND. If the blob is also purged,
// PURGED wins (13.11).
type Reader interface {
	// ResolveVersion parses and resolves a version string (8.1, 9.1):
	//   "main"              -> current head (always read from the primary DB)
	//   "main@1043"         -> fixed
	//   "legacy/<repo>@N"   -> fixed, imported history
	//   "draft/d_..."       -> current draft view (owner, or keys with merge on its paths)
	//   "draft/d_...@r3"    -> fixed draft revision
	//   "git:<sha>"         -> via git_map (at least 7 hex chars, must be unique)
	// "main-green", tags and release lines are rejected in v0.1 with
	// INVALID_ARGUMENT (DECISIONS D3). From the green line (v0.2, D44),
	// one per repo:
	//   "main-green/<repo>" -> main@N of that repo's pointers row (moves);
	//                          NOT_FOUND {kind: pointer, id: main-green/<repo>}
	//                          before its first move, never a fallback to main
	// Plain "main-green" names no repo, so here it is INVALID_ARGUMENT
	// {field: version}. The calls that carry a path (ReadFiles, ListTree,
	// History, Diff with a prefix, OpenDraft) accept it and resolve it as
	// "main-green/<repo>" for the repo the path lies in; paths in more than
	// one repo are INVALID_ARGUMENT. Those calls given "main-green/<repo>"
	// with a path outside that repo are INVALID_ARGUMENT too: a repo's green
	// line only vouches for, and only protects from retention, that repo's
	// paths. Tags and release lines stay
	// INVALID_ARGUMENT.
	ResolveVersion(ctx context.Context, c Caller, spec string) (ResolvedVersion, error)

	// Refs lists lines with their head (GET /refs). v0.1: main and legacy/*.
	Refs(ctx context.Context, c Caller) ([]RefInfo, error)

	// ReadFiles reads one or many files, optionally by line ranges
	// (GET /files, POST /files:batchGet, MCP hum_read / hum_read_many).
	// Files over InlineContentLimit return a DownloadURL instead of Content.
	// Paths outside the key's scope fail the whole call with PATH_FORBIDDEN;
	// paths inside scope that do not exist come back with Exists = false.
	// A path the key's paths cover but whose level or agent condition does
	// not pass: on a concealed level it is answered exactly like a path that
	// does not exist (Exists = false; GET /files 404), otherwise the whole
	// call fails with PATH_FORBIDDEN (D43).
	// A pruned version comes back with Pruned set and no content; GET /files
	// turns that into 410 VERSION_PRUNED, batchGet keeps 200 and marks the
	// item (8.6).
	ReadFiles(ctx context.Context, c Caller, req ReadFilesRequest) (ReadFilesResult, error)

	// ListTree lists a directory (GET /tree). Files from path_versions and
	// subdirectories from dir_versions, merged and sorted by UTF-8 bytes.
	// Subdirectories the caller cannot read (paths, level or agent
	// condition) are omitted, not reported, and not counted.
	// Old versions also list pruned files (pruned_ranges via pr_dir) with
	// Pruned = true and no hash or size.
	ListTree(ctx context.Context, c Caller, req ListTreeRequest) (TreePage, error)

	// History lists changes to a file, newest first (GET /history, Q4).
	// v0.1: single files on main; continues into the legacy line across the
	// import snapshot. Consecutive pruned versions are folded into one entry
	// of Kind HistoryPruned unless Expand is set (8.6); provenance of every
	// change is still there, only content is gone.
	//
	// A Path ending with "/" asks for the history of a directory: every
	// changeset on the line that touched a file below it, newest first, one
	// entry per changeset (8.1, "一个文件或目录的历史"). Files the caller
	// cannot read are left out and not counted; a changeset with none left
	// is left out. Pruned changes are not folded there (each entry is a
	// whole changeset; reads of a reclaimed version still answer
	// VERSION_PRUNED). Since and After bound the walk from below.
	History(ctx context.Context, c Caller, req HistoryRequest) (HistoryPage, error)

	// Changeset returns one changeset; files the caller cannot read are
	// omitted (GET /changesets/{seq}?ref=). When the caller can read none of
	// its files it gets a placeholder with Hidden set (13.4, D43).
	Changeset(ctx context.Context, c Caller, ref string, seq int64) (Changeset, error)

	// Diff returns per-path first-old/last-new hashes between two versions
	// under a prefix (GET /diff). Unified text diffs are rendered by the API
	// layer from the returned hashes; a side whose content was pruned is
	// marked Pruned on that entry instead of failing the call.
	Diff(ctx context.Context, c Caller, req DiffRequest) (DiffResult, error)

	// ResolveGit maps an imported or exported git commit to a changeset
	// (GET /resolve).
	ResolveGit(ctx context.Context, c Caller, repo string, gitSHA string) (GitResolution, error)

	// ActiveChanges returns other live drafts touching or declaring these paths
	// (GET /active-changes, 7.9, Q7a/Q7b). Hints only; never blocks.
	ActiveChanges(ctx context.Context, c Caller, paths []string, excludeDraft string) ([]ActiveChange, error)

	// Retention reports which retention rule applies to a path at a version
	// (default "main") and what is still readable (GET /retention,
	// `hum retention show`, 6.13). Read permission on the path is required;
	// otherwise NOT_FOUND, like a read.
	Retention(ctx context.Context, c Caller, path string, version string) (RetentionInfo, error)
}

// RefKind mirrors refs.kind.
type RefKind int16

const (
	RefMain    RefKind = 1
	RefRelease RefKind = 2 // reserved
	RefLegacy  RefKind = 3
)

// VersionKind tells what a version string resolved to.
type VersionKind int

const (
	VersionRefHead  VersionKind = iota + 1 // "main": moving
	VersionRefSeq                          // "main@N", "legacy/x@N", "git:..."
	VersionDraft                           // "draft/d_x": moving with the draft rev
	VersionDraftRev                        // "draft/d_x@rN"
)

// ResolvedVersion is a version string pinned to concrete numbers. The API
// returns Seq in X-Hum-Seq and DraftRev in X-Hum-Draft-Rev.
type ResolvedVersion struct {
	Requested string // what the client asked for
	Kind      VersionKind
	Ref       string // "main", "legacy/hum"
	RefID     int16
	Seq       int64 // for drafts: the draft's base_seq
	DraftID   string
	DraftRev  int
}

type RefInfo struct {
	Name      string
	Kind      RefKind
	HeadSeq   int64
	HeadHash  Hash
	Frozen    bool
	Reason    string
	CreatedAt time.Time
}

// Mode mirrors path_versions.mode / API "mode".
type Mode int16

const (
	ModeFile    Mode = 1 // 100644
	ModeExec    Mode = 2 // 100755
	ModeSymlink Mode = 3 // 120000, content is the link target
	ModeGitlink Mode = 4 // 160000, content is the external commit id
)

// LineRange is 1-based and inclusive on both ends; To = 0 means "to end of file".
type LineRange struct {
	From int
	To   int
}

type ReadFilesRequest struct {
	Version string // version string, see ResolveVersion
	Files   []FileReadSpec
	Hints   bool // also return active-change hints for these paths (7.9)
}

type FileReadSpec struct {
	Path  string
	Lines []LineRange // empty = whole file
}

type ReadFilesResult struct {
	Version ResolvedVersion
	Files   []FileResult
	Active  []ActiveChange // when Hints was set
}

// FileResult is one file. Blob is always the hash of the whole file so an
// agent that read only some lines can still use it as base_blob for a write.
type FileResult struct {
	Path        string
	Exists      bool
	Blob        Hash
	Mode        Mode
	Size        int64
	IsText      bool
	TotalLines  int    // text files only
	Content     []byte // whole file when no Lines and Size <= InlineContentLimit
	Ranges      []LineSlice
	DownloadURL string // whole file larger than InlineContentLimit; valid DownloadURLLifetime
	Truncated   bool   // a requested range ran past the end of the file
	// Level is the current level of the path (13.4), for client caches and
	// snapshot packs. Set when Exists.
	Level Level
	// Pruned is set when the requested version of this file was reclaimed by
	// retention (v0.2+). Exists stays true; Content, Ranges and Blob are empty.
	Pruned *VersionPrunedDetails
	// Purged is set when the content of this file at the requested version
	// was hard-deleted (13.9). Exists stays true; Content, Ranges, Blob and
	// DownloadURL are empty. GET /files answers 410 PURGED. It wins over
	// Pruned when both apply (13.11).
	Purged *PurgedDetails
}

type LineSlice struct {
	From int
	To   int // actual last line returned
	Text string
}

type EntryType string

const (
	EntryFile    EntryType = "file"
	EntryDir     EntryType = "dir"
	EntrySymlink EntryType = "symlink"
	EntryGitlink EntryType = "gitlink"
)

type ListTreeRequest struct {
	Version string
	Path    string // directory, ends with "/"
	Depth   int    // default 1, max MaxTreeDepth
	Page    Page
	// Recursive lists every file at any depth below Path as one flat list,
	// sorted by the UTF-8 bytes of the full path, with names relative to
	// Path ("a/b.md"); no directory entries, Depth is ignored. Line
	// versions only (not drafts).
	Recursive bool
	// LastChange sets TreeEntry.LastChange on every file entry and fills
	// TreePage.Changes. Line versions only (not drafts).
	LastChange bool
	// GitSHA1 sets TreeEntry.GitSHA1 on every file and symlink entry (not
	// gitlinks, not pruned files): the git blob id of the content, read from
	// blobs.git_sha1, so a client can build git trees without reading
	// content. Any version.
	GitSHA1 bool
}

type TreeEntry struct {
	Name     string
	Type     EntryType
	Mode     Mode // files only
	Blob     Hash // files only
	Size     int64
	Children []TreeEntry // when Depth > 1
	Pruned   bool        // file existed at this version but its content was reclaimed (v0.2+)
	Level    Level       // current level of the file or directory (13.4)
	// LastChange is the newest changeset at or before the listed version
	// that changed this file (content or mode), when ListTreeRequest.
	// LastChange was set. Files only; nil for directories and for pruned
	// files.
	LastChange *LastChange
	// GitSHA1 is the git blob id of the content when ListTreeRequest.GitSHA1
	// was set; nil for directories, gitlinks and pruned files.
	GitSHA1 *SHA1
}

// LastChange points a tree entry at the changeset that last changed it;
// the changeset itself is in TreePage.Changes.
type LastChange struct {
	Seq       int64
	CreatedAt time.Time
}

// ChangeInfo is one changeset named by a LastChange: who, when, why.
type ChangeInfo struct {
	Seq       int64
	Message   string
	DraftID   string
	DraftRev  int
	By        Provenance
	CreatedAt time.Time
}

type TreePage struct {
	Version    ResolvedVersion
	Path       string
	Entries    []TreeEntry
	NextCursor string // pins the version, so page 2 reads the same version
	// Changes lists, once each and newest first, the changesets the
	// entries' LastChange point at (only with ListTreeRequest.LastChange).
	Changes []ChangeInfo
}

type HistoryRequest struct {
	Version string // default "main"
	Path    string // a file, or a directory ending with "/" (see Reader.History)
	Expand  bool   // list pruned changes one by one instead of folding them (8.6)
	Page    Page
	// Directory history only:
	Since      time.Time // zero = no bound; else only changesets created at or after it
	After      string    // "" = no bound; else a version on the same line: only changesets after it
	Files      bool      // list the changed files below the directory on each entry
	FilesLimit int       // at most this many files per entry (default 100, max MaxPageLimit)
}

// HistoryKind tells a normal change from a folded run of pruned versions.
type HistoryKind string

const (
	HistoryChange HistoryKind = "change"
	HistoryPruned HistoryKind = "pruned" // v0.2+: Pruned is set, per-change fields are empty
)

// Provenance is who made a change, always taken from the key (13.1).
type Provenance struct {
	Author       string // principal
	AuthorName   string
	AuthorEmail  string
	OnBehalfOf   string
	ActorKind    ActorKind
	KeyID        string
	AgentSession string
	AgentRuntime string
	AgentModel   string
	Ticket       string
	Labels       map[string]string
}

type HistoryEntry struct {
	Kind      HistoryKind
	Pruned    *PrunedRange // Kind == HistoryPruned
	Ref       string
	Seq       int64
	Op        FileOp
	OldBlob   *Hash
	NewBlob   *Hash
	Message   string
	DraftID   string
	DraftRev  int
	By        Provenance
	CreatedAt time.Time
	// Directory history only: how many readable files below the directory
	// the changeset touched, and (with HistoryRequest.Files) those files
	// sorted by path, at most FilesLimit of them.
	FileCount      int
	Files          []ChangesetFile
	FilesTruncated bool
}

type HistoryPage struct {
	Entries    []HistoryEntry
	NextCursor string
}

// FileOp mirrors changeset_files.op; the API names are add/modify/delete/chmod.
type FileOp int16

const (
	OpAdd    FileOp = 1
	OpModify FileOp = 2
	OpDelete FileOp = 3
	OpChmod  FileOp = 4
)

// MergeKind mirrors changeset_files.merge_kind.
type MergeKind int16

const (
	MergeAsIs   MergeKind = 0
	MergeDiff3  MergeKind = 1
	MergeAppend MergeKind = 2
)

// ChangesetKind mirrors changesets.kind.
type ChangesetKind int16

const (
	ChangesetNormal ChangesetKind = 1
	ChangesetRevert ChangesetKind = 2 // reserved
	ChangesetImport ChangesetKind = 3
)

// Changeset is one changeset. With Hidden set (the caller can read none of
// its files, 13.4) only Ref, Seq and CreatedAt are filled; the API sends it
// as HiddenChangeset.
type Changeset struct {
	Hidden          bool
	Ref             string
	Seq             int64
	Hash            Hash
	ParentHash      Hash
	Kind            ChangesetKind
	Message         string
	By              Provenance
	DraftID         string
	DraftRev        int
	AutoMergedFiles int
	FileCount       int
	Files           []ChangesetFile // only paths the caller may read
	// GitCommits are the git commits git_map ties to this changeset (import:
	// the commit itself and side commits it merged; export: the commit
	// generated for it), in no set order. Empty when there are none,
	// including a changeset that export skipped (DECISIONS D31).
	GitCommits []SHA1
	CreatedAt  time.Time
}

type ChangesetFile struct {
	Path      string
	Op        FileOp
	OldBlob   *Hash
	NewBlob   *Hash
	OldMode   Mode
	NewMode   Mode
	MergeKind MergeKind
}

type DiffRequest struct {
	From   string // version string
	To     string
	Prefix string
}

type DiffEntry struct {
	Path    string
	Op      FileOp // net op between From and To
	OldBlob *Hash
	NewBlob *Hash
	OldMode Mode
	NewMode Mode
	Pruned  bool // one side's content was reclaimed; no line diff (v0.2+)
	Purged  bool // one side's content was hard-deleted (13.9); no line diff
}

type DiffResult struct {
	From    ResolvedVersion
	To      ResolvedVersion
	Entries []DiffEntry
}

// GitRelation mirrors git_map.relation.
type GitRelation int16

const (
	GitOneToOne  GitRelation = 1
	GitSideMerge GitRelation = 2
	GitExported  GitRelation = 3
)

type GitResolution struct {
	Repo     string
	GitSHA   SHA1
	Ref      string
	Seq      int64
	Relation GitRelation
}

// ActiveChange is one hint (7.9): another draft modified or declared a path.
type ActiveChange struct {
	Path         string
	DraftID      string
	Title        string
	Owner        string
	AgentSession string
	Ticket       string
	Rev          int
	State        DraftState
	How          string // "modified" | "declared"
	Scope        string // declared prefix when How == "declared"
	LastActiveAt time.Time
	ExpiresAt    time.Time // LastActiveAt + ActiveHintTTL
}
