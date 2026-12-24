package client

import "encoding/json"

// The types below follow the schemas in api/openapi.yaml for the endpoints
// this client calls. Nullable fields are pointers. Every response type keeps
// the body exactly as received in Raw, so callers can print it unchanged
// (9.10) and unknown fields are never lost (9.8: v1 only adds).

// ActiveChange is a hint that another draft also touches a path (9.5).
type ActiveChange struct {
	Path         string  `json:"path"`
	DraftID      string  `json:"draft_id"`
	Title        *string `json:"title,omitempty"`
	Owner        string  `json:"owner"`
	AgentSession *string `json:"agent_session,omitempty"`
	Ticket       *string `json:"ticket,omitempty"`
	Rev          int     `json:"rev,omitempty"`
	State        string  `json:"state,omitempty"`
	How          string  `json:"how"`
	Scope        *string `json:"scope,omitempty"`
	LastActiveAt string  `json:"last_active_at"`
	ExpiresAt    string  `json:"expires_at"`
}

// LineSlice is one requested line range of a text file.
type LineSlice struct {
	From int    `json:"from"`
	To   int    `json:"to"`
	Text string `json:"text"`
}

// FileResult is one file as read (schema FileResult).
type FileResult struct {
	Path        string          `json:"path"`
	Exists      bool            `json:"exists"`
	Blob        string          `json:"blob,omitempty"`
	Mode        string          `json:"mode,omitempty"`
	Size        int64           `json:"size,omitempty"`
	IsText      bool            `json:"is_text,omitempty"`
	TotalLines  *int            `json:"total_lines,omitempty"`
	Content     *string         `json:"content,omitempty"`
	ContentB64  *string         `json:"content_b64,omitempty"`
	Ranges      []LineSlice     `json:"ranges,omitempty"`
	DownloadURL string          `json:"download_url,omitempty"`
	Truncated   bool            `json:"truncated,omitempty"`
	Error       string          `json:"error,omitempty"`
	Pruned      json.RawMessage `json:"pruned,omitempty"`
	// Purged is set (with Error "PURGED") when the content was
	// hard-deleted (13.9): record number and time, no content.
	Purged json.RawMessage `json:"purged,omitempty"`
	// Level is the path's current level when Exists (v0.2); nil from older
	// servers. Names come from GET /levels.
	Level *int `json:"level,omitempty"`
}

// FileResponse is the body of GET /files.
type FileResponse struct {
	FileResult
	Ref           string         `json:"ref"`
	Seq           int64          `json:"seq"`
	DraftRev      *int           `json:"draft_rev,omitempty"`
	ActiveChanges []ActiveChange `json:"active_changes,omitempty"`

	Raw json.RawMessage `json:"-"`
}

// ReadFileRequest holds the query of GET /files.
type ReadFileRequest struct {
	Path  string
	Ref   string // empty: server default (main)
	Lines string // e.g. "10-40,80-"
	Hints *bool  // nil: server default (true)
}

// BatchFile is one entry of BatchGetRequest.files.
type BatchFile struct {
	Path  string `json:"path"`
	Lines string `json:"lines,omitempty"`
}

// BatchGetRequest is the body of POST /files:batchGet.
type BatchGetRequest struct {
	Ref   string      `json:"ref,omitempty"`
	Files []BatchFile `json:"files"`
	Hints *bool       `json:"hints,omitempty"`
}

// BatchGetResponse is the body of POST /files:batchGet.
type BatchGetResponse struct {
	Ref           string         `json:"ref"`
	Seq           int64          `json:"seq"`
	DraftRev      *int           `json:"draft_rev,omitempty"`
	Files         []FileResult   `json:"files"`
	ActiveChanges []ActiveChange `json:"active_changes,omitempty"`

	Raw json.RawMessage `json:"-"`
}

// TreeEntry is one directory entry; Children is set when depth > 1.
type TreeEntry struct {
	Name     string      `json:"name"`
	Type     string      `json:"type"`
	Mode     string      `json:"mode,omitempty"`
	Blob     string      `json:"blob,omitempty"`
	Size     int64       `json:"size,omitempty"`
	Children []TreeEntry `json:"children,omitempty"`
	Pruned   bool        `json:"pruned,omitempty"`
	Level    *int        `json:"level,omitempty"` // current level (v0.2); nil from older servers
}

// TreeRequest holds the query of GET /tree.
type TreeRequest struct {
	Path   string // directory, ending with "/"
	Ref    string
	Depth  int // 0: server default (1)
	Cursor string
	Limit  int // 0: server default (100)
}

// TreeResponse is the body of GET /tree.
type TreeResponse struct {
	Ref        string      `json:"ref"`
	Seq        int64       `json:"seq"`
	DraftRev   *int        `json:"draft_rev,omitempty"`
	Path       string      `json:"path"`
	Entries    []TreeEntry `json:"entries"`
	NextCursor *string     `json:"next_cursor"`

	Raw json.RawMessage `json:"-"`
}

// OpenDraftRequest is the body of POST /drafts.
type OpenDraftRequest struct {
	Title     string   `json:"title"`
	Paths     []string `json:"paths"`
	Base      string   `json:"base,omitempty"`
	StackedOn *string  `json:"stacked_on,omitempty"`
	Ticket    string   `json:"ticket,omitempty"`
}

// DraftBase is the pinned base of a draft.
type DraftBase struct {
	Ref          string  `json:"ref"`
	Seq          int64   `json:"seq"`
	Requested    string  `json:"requested"`
	StackedOn    *string `json:"stacked_on,omitempty"`
	StackedOnRev *int    `json:"stacked_on_rev,omitempty"`
}

// DraftOpened is the body of a 201 from POST /drafts.
type DraftOpened struct {
	DraftID       string         `json:"draft_id"`
	State         string         `json:"state"`
	Rev           int            `json:"rev"`
	Base          DraftBase      `json:"base"`
	Paths         []string       `json:"paths"`
	ExpiresAt     string         `json:"expires_at"`
	ActiveChanges []ActiveChange `json:"active_changes"`

	Raw json.RawMessage `json:"-"`
}

// DraftFile is one changed file of a draft or revision.
type DraftFile struct {
	Path     string  `json:"path"`
	Op       string  `json:"op"`
	BaseBlob *string `json:"base_blob,omitempty"`
	NewBlob  *string `json:"new_blob,omitempty"`
	Mode     string  `json:"mode,omitempty"`
	Rev      int     `json:"rev"`
}

// Draft is the body of GET /drafts/{id} and POST /drafts/{id}/abandon.
type Draft struct {
	DraftID         string          `json:"draft_id"`
	Kind            string          `json:"kind,omitempty"` // "draft" or "commit" (D45)
	Ref             string          `json:"ref"`
	State           string          `json:"state"`
	Rev             int             `json:"rev"`
	Base            DraftBase       `json:"base"`
	Title           *string         `json:"title"`
	Ticket          *string         `json:"ticket,omitempty"`
	Owner           string          `json:"owner"`
	By              json.RawMessage `json:"by,omitempty"`
	Paths           []string        `json:"paths"`
	Files           []DraftFile     `json:"files,omitempty"`
	Conflicts       int             `json:"conflicts"`
	MergedSeq       *int64          `json:"merged_seq,omitempty"`
	MergedUnchanged bool            `json:"merged_unchanged,omitempty"`
	LastActiveAt    string          `json:"last_active_at,omitempty"`
	ExpiresAt       string          `json:"expires_at"`
	ClosedAt        *string         `json:"closed_at,omitempty"`
	RestoreUntil    *string         `json:"restore_until,omitempty"`
	CreatedAt       string          `json:"created_at"`
	UpdatedAt       string          `json:"updated_at"`

	Raw json.RawMessage `json:"-"`
}

// CopyFrom names a file at a version to copy content from.
type CopyFrom struct {
	Path    string `json:"path"`
	Version string `json:"version"`
}

// Change is one path of a ChangesRequest. For add/modify give exactly one of
// ContentB64 (<= 1 MB decoded), NewBlob or CopyFrom; BaseBlob is required
// for modify/delete/chmod.
type Change struct {
	Path       string    `json:"path"`
	Op         string    `json:"op"`
	BaseBlob   *string   `json:"base_blob,omitempty"`
	Mode       string    `json:"mode,omitempty"`
	ContentB64 *string   `json:"content_b64,omitempty"`
	NewBlob    string    `json:"new_blob,omitempty"`
	CopyFrom   *CopyFrom `json:"copy_from,omitempty"`
	Resolve    bool      `json:"resolve,omitempty"`
}

// ChangesRequest is the body of POST /drafts/{id}/changes.
type ChangesRequest struct {
	ExpectedRev int      `json:"expected_rev"`
	Message     string   `json:"message,omitempty"`
	Changes     []Change `json:"changes"`
}

// AutoMerged lists a file merged three-way with another side.
type AutoMerged struct {
	Path     string `json:"path"`
	With     string `json:"with"`
	WithSeq  *int64 `json:"with_seq,omitempty"`
	Strategy string `json:"strategy"`
}

// RevisionResult is the body of POST /drafts/{id}/changes.
type RevisionResult struct {
	DraftID       string         `json:"draft_id"`
	Rev           int            `json:"rev"`
	State         string         `json:"state"`
	BaseSeq       int64          `json:"base_seq,omitempty"`
	Changed       []DraftFile    `json:"changed"`
	AutoMerged    []AutoMerged   `json:"auto_merged,omitempty"`
	ActiveChanges []ActiveChange `json:"active_changes,omitempty"`

	Raw json.RawMessage `json:"-"`
}

// MergeRequest is the body of POST /drafts/{id}/merge.
type MergeRequest struct {
	Rev int `json:"rev"`
}

// MergeResponse is the body of a 200 from POST /drafts/{id}/merge.
type MergeResponse struct {
	Merged        bool         `json:"merged"`
	Unchanged     bool         `json:"unchanged"`
	Ref           string       `json:"ref"`
	Seq           int64        `json:"seq"`
	ChangesetHash *string      `json:"changeset_hash"`
	AutoMerged    []AutoMerged `json:"auto_merged"`
	Dropped       []string     `json:"dropped,omitempty"`
	Attempts      int          `json:"attempts"`

	Raw json.RawMessage `json:"-"`
}

// ReasonRequest is the optional body of POST /drafts/{id}/abandon.
type ReasonRequest struct {
	Reason string `json:"reason,omitempty"`
}

// Key is the body of GET /whoami (schema Key, never the secret).
type Key struct {
	KeyID        string   `json:"key_id"`
	Name         *string  `json:"name,omitempty"`
	Kind         string   `json:"kind"`
	Principal    string   `json:"principal"`
	Paths        []string `json:"paths"`
	Ops          []string `json:"ops"`
	CanMerge     bool     `json:"can_merge,omitempty"`
	AgentSession *string  `json:"agent_session,omitempty"`
	Ticket       *string  `json:"ticket,omitempty"`
	ExpiresAt    *string  `json:"expires_at,omitempty"`
	RevokedAt    *string  `json:"revoked_at,omitempty"`
	CreatedAt    string   `json:"created_at"`
	// MaxLevel is the highest level the key may read or write (v0.2); nil
	// from older servers.
	MaxLevel *int `json:"max_level,omitempty"`
	// Labels are the key's labels (13.3); nil when it has none.
	Labels map[string]string `json:"labels,omitempty"`

	Raw json.RawMessage `json:"-"`
}

// Provenance says who made a change; it always comes from the key (13.1).
type Provenance struct {
	Author       string            `json:"author"`
	AuthorName   string            `json:"author_name,omitempty"`
	AuthorEmail  string            `json:"author_email,omitempty"`
	OnBehalfOf   *string           `json:"on_behalf_of,omitempty"`
	ActorKind    string            `json:"actor_kind,omitempty"`
	KeyID        *string           `json:"key_id,omitempty"`
	AgentSession *string           `json:"agent_session,omitempty"`
	AgentRuntime *string           `json:"agent_runtime,omitempty"`
	AgentModel   *string           `json:"agent_model,omitempty"`
	Ticket       *string           `json:"ticket,omitempty"`
	Labels       map[string]string `json:"labels,omitempty"`
}

// HistoryRequest holds the query of GET /history.
type HistoryRequest struct {
	Path   string
	Ref    string
	Expand bool
	Cursor string
	Limit  int // 0: server default (100)
}

// HistoryEntry is one entry of a file's history. Kind "change" carries seq,
// op, blobs, message, by and created_at; kind "pruned" (v0.2) only Pruned.
type HistoryEntry struct {
	Kind      string          `json:"kind"`
	Pruned    json.RawMessage `json:"pruned,omitempty"`
	Ref       string          `json:"ref"`
	Seq       int64           `json:"seq,omitempty"`
	Op        string          `json:"op,omitempty"`
	OldBlob   *string         `json:"old_blob,omitempty"`
	NewBlob   *string         `json:"new_blob,omitempty"`
	Message   string          `json:"message,omitempty"`
	DraftID   *string         `json:"draft_id,omitempty"`
	DraftRev  *int            `json:"draft_rev,omitempty"`
	By        *Provenance     `json:"by,omitempty"`
	CreatedAt string          `json:"created_at,omitempty"`
}

// HistoryResponse is the body of GET /history.
type HistoryResponse struct {
	Path       string         `json:"path"`
	Entries    []HistoryEntry `json:"entries"`
	NextCursor *string        `json:"next_cursor"`

	Raw json.RawMessage `json:"-"`
}

// DiffRequest holds the query of GET /diff.
type DiffRequest struct {
	From   string
	To     string
	Prefix string
	Format string // "files" (server default) or "unified"
}

// DiffEntry is the net change of one path (schema DiffEntry).
type DiffEntry struct {
	Path    string  `json:"path"`
	Op      string  `json:"op"`
	OldBlob *string `json:"old_blob,omitempty"`
	NewBlob *string `json:"new_blob,omitempty"`
	OldMode *string `json:"old_mode,omitempty"`
	NewMode *string `json:"new_mode,omitempty"`
	Unified string  `json:"unified,omitempty"`
	Pruned  bool    `json:"pruned,omitempty"`
	Purged  bool    `json:"purged,omitempty"`
}

// DiffResponse is the body of GET /diff and GET /drafts/{id}/diff.
type DiffResponse struct {
	From    string      `json:"from"`
	To      string      `json:"to"`
	Entries []DiffEntry `json:"entries"`

	Raw json.RawMessage `json:"-"`
}

// ChangesetFile is one file of a changeset.
type ChangesetFile struct {
	Path      string  `json:"path"`
	Op        string  `json:"op"`
	OldBlob   *string `json:"old_blob,omitempty"`
	NewBlob   *string `json:"new_blob,omitempty"`
	OldMode   *string `json:"old_mode,omitempty"`
	NewMode   *string `json:"new_mode,omitempty"`
	MergeKind string  `json:"merge_kind,omitempty"`
}

// Changeset is the body of GET /changesets/{seq}. With Hidden set (the key
// can read none of its files, v0.2) it is a HiddenChangeset: only Ref, Seq
// and CreatedAt are filled.
type Changeset struct {
	Hidden          bool            `json:"hidden,omitempty"`
	Ref             string          `json:"ref"`
	Seq             int64           `json:"seq"`
	Hash            string          `json:"hash"`
	ParentHash      string          `json:"parent_hash"`
	Kind            string          `json:"kind"`
	Message         string          `json:"message"`
	By              Provenance      `json:"by"`
	DraftID         *string         `json:"draft_id,omitempty"`
	DraftRev        *int            `json:"draft_rev,omitempty"`
	AutoMergedFiles int             `json:"auto_merged_files,omitempty"`
	FileCount       int             `json:"file_count"`
	Files           []ChangesetFile `json:"files"`
	GitCommits      []string        `json:"git_commits,omitempty"`
	CreatedAt       string          `json:"created_at"`

	Raw json.RawMessage `json:"-"`
}

// ActiveChangesResponse is the body of GET /active-changes.
type ActiveChangesResponse struct {
	Items []ActiveChange `json:"items"`

	Raw json.RawMessage `json:"-"`
}

// DraftDiffRequest holds the query of GET /drafts/{id}/diff.
type DraftDiffRequest struct {
	Rev     int    // 0: the current revision
	Against string // "base" (server default) or "rN"
	Format  string // "files" (server default) or "unified"
}

// LineRange is an inclusive range of lines.
type LineRange struct {
	From int `json:"from"`
	To   int `json:"to"`
}

// Hunk is one conflicting region of a text file.
type Hunk struct {
	BaseLines   LineRange `json:"base_lines"`
	TargetLines LineRange `json:"target_lines"`
	DraftLines  LineRange `json:"draft_lines"`
	Base        string    `json:"base,omitempty"`
	Target      string    `json:"target,omitempty"`
	Draft       string    `json:"draft,omitempty"`
	Truncated   bool      `json:"truncated,omitempty"`
}

// TargetChange is a change on the target side that a conflict ran into.
type TargetChange struct {
	Seq          int64   `json:"seq"`
	Author       string  `json:"author"`
	AgentSession *string `json:"agent_session,omitempty"`
	DraftID      *string `json:"draft_id,omitempty"`
	Ticket       *string `json:"ticket,omitempty"`
}

// Conflict is one unresolved path (7.5). Sides are base, target and draft.
type Conflict struct {
	Path          string         `json:"path"`
	Kind          string         `json:"kind"`
	Strategy      string         `json:"strategy,omitempty"`
	Base          *string        `json:"base,omitempty"`
	Target        *string        `json:"target,omitempty"`
	Draft         *string        `json:"draft,omitempty"`
	TargetChanges []TargetChange `json:"target_changes,omitempty"`
	Hunks         []Hunk         `json:"hunks,omitempty"`
	OtherPath     string         `json:"other_path,omitempty"`
	Command       string         `json:"command,omitempty"`
	Resolve       []string       `json:"resolve"`
}

// ConflictDetails is the body of GET /drafts/{id}/conflicts and the
// details of MERGE_CONFLICT.
type ConflictDetails struct {
	DraftID string `json:"draft_id"`
	Rev     int    `json:"rev"`
	BaseSeq int64  `json:"base_seq,omitempty"`
	Against string `json:"against"`
	// DraftState is set only by POST /commit: conflicted or abandoned.
	DraftState string     `json:"draft_state,omitempty"`
	Conflicts  []Conflict `json:"conflicts"`

	Raw json.RawMessage `json:"-"`
}

// RebaseRequest is the body of POST /drafts/{id}/rebase.
type RebaseRequest struct {
	ExpectedRev int    `json:"expected_rev"`
	To          string `json:"to,omitempty"` // "main" (server default) or "main@N"
}

// Resolution settles one conflicting path; Take is draft, target or
// content. For content give one of ContentB64, NewBlob or CopyFrom.
type Resolution struct {
	Path       string    `json:"path"`
	Take       string    `json:"take"`
	ContentB64 *string   `json:"content_b64,omitempty"`
	NewBlob    string    `json:"new_blob,omitempty"`
	CopyFrom   *CopyFrom `json:"copy_from,omitempty"`
}

// ResolveRequest is the body of POST /drafts/{id}/resolve.
type ResolveRequest struct {
	ExpectedRev int          `json:"expected_rev"`
	Resolutions []Resolution `json:"resolutions"`
}
