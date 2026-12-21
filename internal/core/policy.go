package core

import (
	"context"
	"time"
)

// Confidentiality levels and per-directory policies (13.2-13.5, DECISIONS
// D43). This file declares types and interfaces only. Compiling policies
// and the read and write decisions live in internal/core/policy (pure
// functions, Compile/CanRead/CanReadDir/CanWrite); pgcore, the event
// filter in internal/store and the verify job all call that package, so
// there is one decision.

// Level is a confidentiality level id: the value stored in blobs.level,
// access_keys.max_level, policy_rules.level and repos.export_max_level.
// Larger is stricter. Ids come from the deployment level config and never
// change once used; names are for display only and can change. The API
// sends ids as integers; clients map them to names with GET /levels.
type Level int16

// LevelDef is one level of the deployment config (HUM_LEVELS_FILE, 13.4).
type LevelDef struct {
	ID   Level
	Name string
	// Conceal: a caller whose key covers the path but whose level or agent
	// condition does not pass gets "does not exist" (404 NOT_FOUND, not
	// listed, exists:false in batch reads) instead of 403.
	Conceal bool
	// ConstantTimeArchive: archiving content at this level copies the
	// object even when the level already holds it, so new and known
	// content take the same time (13.5 item 5). Not exposed by GET /levels.
	ConstantTimeArchive bool
}

// LevelConfig is the deployment level config, injected into the core at
// startup. Storage settings per level stay in cmd/humd and internal/store.
type LevelConfig struct {
	Levels []LevelDef // ordered by ID
	// Default is the level of a path no policy names.
	Default Level
	// KeyDefault is max_level of a new key that does not ask for one,
	// capped by the issuing key's own level.
	KeyDefault Level
}

// DefaultLevelConfig is used when no HUM_LEVELS_FILE is given: 0 public,
// 1 internal, 2 restricted (concealed, constant-time archive); paths and
// new keys default to internal. It matches what v0.1 wrote (blobs.level = 1,
// access_keys.max_level = 1).
func DefaultLevelConfig() LevelConfig {
	return LevelConfig{
		Levels: []LevelDef{
			{ID: 0, Name: "public"},
			{ID: 1, Name: "internal"},
			{ID: 2, Name: "restricted", Conceal: true, ConstantTimeArchive: true},
		},
		Default:    1,
		KeyDefault: 1,
	}
}

// AgentRead mirrors policy_rules.agent_read and agent_read: in policy.yaml
// (13.2). It applies to session keys only (13.3 step 5).
//
// AgentInherit is a rule without agent_read: it takes the condition of the
// next shorter prefix that has one, and AgentAllow when none has. It is
// stored as 0 so that reloading policy_rules keeps "not written" apart from
// an explicit allow; otherwise a child prefix that only sets a level would
// lift its parent's deny. PolicySnapshot.AgentRule never returns it.
type AgentRead int16

const (
	AgentInherit AgentRead = 0 // agent_read not written: inherit from the parent prefix
	AgentAllow   AgentRead = 1 // agent_read: allow
	AgentLabels  AgentRead = 2 // agent_read: labels; the key's labels must contain AgentLabels
	AgentDeny    AgentRead = 3 // agent_read: deny
)

// HumPolicyFile is the repo-relative path of the policy file (13.2), next
// to HumConfigFile. Changing what it compiles to needs OpAdmin.
const HumPolicyFile = ".hum/policy.yaml"

// PolicyRule is one compiled rule (one row of policy_rules).
type PolicyRule struct {
	Prefix      string            // absolute, ends with "/"; no wildcards in v0.2
	Level       *Level            // nil = inherit from the next shorter prefix
	AgentRead   AgentRead         // AgentInherit = not written
	AgentLabels map[string]string // AgentRead == AgentLabels
}

// HumPolicy is a parsed /<repo>/.hum/policy.yaml.
type HumPolicy struct {
	Repo    string
	Default *Level // classification: at the top; nil = LevelConfig.Default
	Rules   []PolicyRule
}

// HumPolicyParser parses /<repo>/.hum/policy.yaml. Unknown level names, a
// child prefix with a lower level than its parent, agent_read: labels
// without labels, and relative or non-directory prefixes are
// INVALID_ARGUMENT with *ConfigInvalidDetails, like HumConfigParser.
type HumPolicyParser interface {
	Parse(repo string, data []byte, lc LevelConfig) (HumPolicy, error)
}

// PolicySnapshot is the current policy of every repo compiled into a prefix
// tree (internal/core/policy.Compile). Read-only and safe to share between
// goroutines.
type PolicySnapshot interface {
	// LevelOf is the level of a path: the longest matching rule with a
	// level, else the repo default, else LevelConfig.Default.
	//
	// Exception (D43 Q2): the level of /<repo>/.hum/policy.yaml and
	// /<repo>/.hum/merge.yaml is the highest level that appears in the
	// repo's current policy file (its classification and every rule's),
	// and never below what the rules above give. Both files name restricted
	// directories (policy prefixes, retention patterns), so a key below that
	// level must not read them, or a low-level key learns where the
	// restricted directories are.
	LevelOf(path string) Level
	// AgentRule is the agent condition of the longest matching rule whose
	// AgentRead is not AgentInherit, else AgentAllow.
	AgentRule(path string) (AgentRead, map[string]string)
	// Version is policy_head.version the snapshot was compiled at.
	Version() int64
}

// DenyReason says which check of a decision failed (13.3, 4.4 of the #130
// proposal as amended in DECISIONS D43).
type DenyReason int8

const (
	DenyNone  DenyReason = iota // allowed
	DenyPaths                   // the key's paths do not cover the path: always 403
	DenyLevel                   // path level above the key's MaxLevel
	DenyAgent                   // session key fails the agent condition (deny, or labels missing)
)

// Decision is the result of policy.CanRead / CanReadDir / CanWrite.
//
// Mapping to the API: Reason DenyPaths is always 403 PATH_FORBIDDEN, so a
// key cannot probe for concealed directory names outside its paths. Reason
// DenyLevel or DenyAgent on a level with Conceal is "does not exist" for
// reads (404 NOT_FOUND without details, exists:false in batch reads, left
// out of listings). Otherwise it is 403 PATH_FORBIDDEN, and only DenyLevel
// on a level without Conceal puts NeedLevel and PathLevel in the details:
// DenyAgent never carries them (the key's level is enough, so the levels
// would not tell the caller what to change). Writes never conceal: 403,
// and on a concealed level the details carry no level (D43).
type Decision struct {
	OK        bool
	Reason    DenyReason
	Conceal   bool  // answer "does not exist" (reads only)
	Need      Op    // OpRead or OpWrite, for PathForbiddenDetails.Need
	PathLevel Level // LevelOf(path)
}

// PolicyReader gives the current policy. Every request reads
// policy_head.version once (it can ride on the Authenticate query) and
// reloads the snapshot when it changed, so no instance decides on an old
// policy after the merge that changed it committed (13.3, D43). The
// policy.changed event only lets instances reload early.
type PolicyReader interface {
	Policy(ctx context.Context) (PolicySnapshot, error)
	// Levels returns the deployment level config (GET /levels sends ID,
	// Name and Conceal of each level, Default and KeyDefault).
	Levels() LevelConfig
}

// Reclassifier runs and reports the backfill after a level change (13.4:
// copy history and drafts under the prefix to the new level).
type Reclassifier interface {
	// ReclassifyStep does one batch of the oldest open job under the
	// reclassify lease, at most budget blobs. done = no open job left.
	// Called by the humd background loop.
	ReclassifyStep(ctx context.Context, now time.Time, budget int) (done bool, err error)
	// ListReclassify lists jobs, newest first (GET /admin/reclassifications).
	// Requires OpAdmin.
	ListReclassify(ctx context.Context, c Caller, req ListReclassifyRequest) (ReclassifyPage, error)
}

// ReclassifyState mirrors reclassify_jobs.state.
type ReclassifyState int16

const (
	ReclassifyPending    ReclassifyState = 1
	ReclassifyRunning    ReclassifyState = 2
	ReclassifyDone       ReclassifyState = 3
	ReclassifySuperseded ReclassifyState = 4 // a newer job on the same prefix replaced it
	ReclassifyFailed     ReclassifyState = 5
)

// ReclassifyJob is one row of reclassify_jobs.
type ReclassifyJob struct {
	JobID      string
	Prefix     string
	From       Level
	To         Level
	SourceSeq  int64 // main seq of the policy change
	State      ReclassifyState
	Copied     int64
	Skipped    int64 // already at To, reclaimed or purged
	LastError  string
	CreatedAt  time.Time
	FinishedAt *time.Time
}

type ListReclassifyRequest struct {
	Prefix string          // only jobs whose prefix starts with this; "" = all
	State  ReclassifyState // 0 = any
	Page   Page
}

type ReclassifyPage struct {
	Jobs       []ReclassifyJob
	NextCursor string
}
