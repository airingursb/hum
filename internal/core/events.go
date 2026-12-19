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

	// EventRetentionPruned is reserved for the v0.2 prune job (6.13): one per
	// batch with prefixes, version range and counts; instances drop cached old
	// versions of those paths.
	EventRetentionPruned EventType = "retention.pruned"

	// EventPolicyChanged is written in the merge transaction that changes a
	// compiled .hum/policy.yaml (13.2, v0.2). Instances reload their policy
	// snapshot early on it; correctness does not depend on it (D43).
	EventPolicyChanged EventType = "policy.changed"
	// EventReclassifyDone is written when a backfill job after a level
	// change finishes (13.4, v0.2).
	EventReclassifyDone EventType = "reclassify.done"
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
