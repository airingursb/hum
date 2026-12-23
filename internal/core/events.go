package core

import "time"

// Events are produced by core inside business transactions (outbox, 6.7,
// 15.1) and delivered by internal/events (webhooks, GET /events). Core only
// defines the types it writes; delivery, signing and filtering live in
// internal/events.

// EventType names are frozen once shipped (15.2).
type EventType string

const (
	EventChangesetMerged EventType = "changeset.merged" // v0.1, required
	EventDraftConflict   EventType = "draft.conflict"   // v0.1, required
	EventDraftCreated    EventType = "draft.created"    // v0.1 (suggested in 15.2)
	EventDraftRevised    EventType = "draft.revised"    // v0.1 (suggested in 15.2)
	// EventDraftStateChanged is sent on every draft state change, including a
	// merge that produced no new version (7.14), abandon, expire and restore.
	EventDraftStateChanged EventType = "draft.state_changed" // v0.1

	// EventRetentionPruned is sent by the v0.2 prune job (6.13, D42): one per
	// PruneBatch that deleted rows (PruneReport.Rows > 0), none for a batch
	// that deleted nothing; data RetentionPrunedData. There is no key: the
	// actor is the system principal app:humd with the other fields empty.
	// Caches drop old versions of the listed paths.
	EventRetentionPruned EventType = "retention.pruned" // v0.2

	// EventPolicyChanged is written in the merge transaction that changes a
	// compiled .hum/policy.yaml (13.2, v0.2). Instances reload their policy
	// snapshot early on it; correctness does not depend on it (D43).
	EventPolicyChanged EventType = "policy.changed"
	// EventReclassifyDone is written when a backfill job after a level
	// change finishes (13.4, v0.2).
	EventReclassifyDone EventType = "reclassify.done"

	// EventAttestationAdded is written with every new attestations row
	// (14.6, v0.2, D44); data AttestationAddedData.
	EventAttestationAdded EventType = "attestation.added"
	// EventRefGreenAdvanced is written when the green-advance job moves
	// main-green (7.10, 14.7, v0.2, D44); data RefGreenAdvancedData. 6.7 and
	// 7.10 called it pointer.moved; the 15.2 name is used.
	EventRefGreenAdvanced EventType = "ref.green_advanced"
	// EventSessionPaused is written by Keys.PauseWrites in the transaction
	// that pauses an agent session's writes (9.8, D47); data
	// SessionPausedData. There is no caller: the actor is the system
	// principal app:humd with the other fields empty. Which keys receive it
	// is pending (D47): it names no path, so D38 path filtering does not
	// decide it.
	EventSessionPaused EventType = "session.paused" // v0.2
	// EventSessionResumed is written by Keys.ResumeWrites when it lifts a
	// pause (not when the key was not paused); data SessionResumedData; the
	// actor is the resuming key. Same recipients as session.paused.
	EventSessionResumed EventType = "session.resumed" // v0.2
)

// EventActor is the "actor" object of every event, taken from the key.
type EventActor struct {
	Principal  string
	OnBehalfOf string
	KeyID      string
	Session    string
	Runtime    string
	Model      string
	Ticket     string
	Labels     map[string]string
}

// Event is one outbox row as delivered (15.3). Data is one of the *Data types.
type Event struct {
	ID     int64
	Type   EventType
	Schema int16 // payload schema version, starts at 1
	At     time.Time
	Actor  EventActor
	Data   any
}

// EventFilesLimit caps files listed in an event; beyond it FilesTruncated is
// set and subscribers fetch GET /changesets/{seq}. Initial value.
const EventFilesLimit = 200

type ChangesetMergedData struct {
	Ref            string
	Seq            int64
	Hash           Hash
	Kind           ChangesetKind
	DraftID        string
	DraftRev       int
	Prefixes       []string
	Files          []ChangesetFile
	FilesTruncated bool
	AutoMerged     []AutoMergedFile
}

type DraftConflictData struct {
	Conflict ConflictDetails
	Next     []string
}

type DraftCreatedData struct {
	DraftID string
	BaseSeq int64
	Paths   []string
	Active  []ActiveChange
}

type DraftStateChangedData struct {
	DraftID   string
	From      DraftState
	To        DraftState
	MergedSeq int64 // when To is merged
	Unchanged bool  // merged without a new version (7.14)
}

// PolicyChangedData: policy.changed. Filtered per prefix like every event
// (D38): a subscriber only sees prefixes it may read now, and no event when
// it may read none of them.
type PolicyChangedData struct {
	Repo            string
	SourceSeq       int64
	ChangedPrefixes []string // prefixes whose effective level or agent condition changed
}

// ReclassifyDoneData: reclassify.done. Filtered by Prefix (D38).
type ReclassifyDoneData struct {
	JobID  string
	Prefix string
	To     Level
}

type DraftRevisedData struct {
	DraftID string
	Rev     int
	Kind    RevisionKind
	Paths   []string
}

// RetentionPrunedData is the data of retention.pruned: one prune batch of one
// repo (D42). No contents. Counts are for the whole batch; delivery filtering
// (D38) removes Files entries the key cannot read but leaves the counts.
type RetentionPrunedData struct {
	Repo         string // "/kb/"
	RuleSetSeq   int64  // rule set at the head of main that set the limits
	PathCount    int    // paths with pruned versions in this batch
	VersionCount int    // path_versions rows pruned
	Bytes        int64  // size of the pruned rows' content
	FromSeq      int64  // smallest from_seq of the pruned rows
	ToSeq        int64  // largest to_seq of the pruned rows (exclusive)
	// Files lists the pruned paths, sorted, at most EventFilesLimit; beyond
	// that FilesTruncated is set.
	Files          []string
	FilesTruncated bool
}

// SessionPausedData is the data of session.paused (D47).
type SessionPausedData struct {
	KeyID        string // the key whose request tipped the session over
	AgentSession string // "" for a session key without a session
	Principal    string
	Class        string // rate class of the last limit (PauseWritesRequest.Class)
	Count        int    // limits within the window (PauseWritesRequest.Count)
	Reason       string
}

// SessionResumedData is the data of session.resumed (D47).
type SessionResumedData struct {
	KeyID        string // the key named in the resume call
	AgentSession string // "" for a session key without a session
	Principal    string
	PausedAt     time.Time // when the lifted pause began
}
