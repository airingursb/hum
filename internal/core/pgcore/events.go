package pgcore

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/airingursb/hum/internal/core"
)

// Outbox payloads are the snake_case "data" objects of api/openapi.yaml
// (ChangesetMergedData, DraftConflictData, DraftCreatedData,
// DraftRevisedData, DraftStateChangedData); internal/events copies them into
// the envelope unchanged.

func wHash(h core.Hash) string { return "sha256:" + hex.EncodeToString(h[:]) }

func wHashPtr(h *core.Hash) *string {
	if h == nil {
		return nil
	}
	s := wHash(*h)
	return &s
}

func wStr(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func wMode(m core.Mode) *string {
	n := map[core.Mode]string{core.ModeFile: "file", core.ModeExec: "exec", core.ModeSymlink: "symlink", core.ModeGitlink: "gitlink"}[m]
	return wStr(n)
}

func wOp(o core.FileOp) string {
	return map[core.FileOp]string{core.OpAdd: "add", core.OpModify: "modify", core.OpDelete: "delete", core.OpChmod: "chmod"}[o]
}

func wState(s core.DraftState) string {
	return map[core.DraftState]string{core.DraftOpen: "open", core.DraftInReview: "in_review", core.DraftMergeable: "mergeable",
		core.DraftConflicted: "conflicted", core.DraftMerged: "merged", core.DraftAbandoned: "abandoned",
		core.DraftExpired: "expired", core.DraftFolded: "folded"}[s]
}

func wStrategy(s core.Strategy) string {
	return map[core.Strategy]string{core.StrategyText: "text", core.StrategyAppend: "append", core.StrategyRegenerate: "regenerate",
		core.StrategyJSON: "json", core.StrategyAST: "ast", core.StrategyNone: "none"}[s]
}

func wConflictKind(k core.ConflictKind) string {
	return map[core.ConflictKind]string{core.ConflictBothModified: "both_modified", core.ConflictModifyDelete: "modify_delete",
		core.ConflictAddAdd: "add_add", core.ConflictBinary: "binary", core.ConflictMode: "mode", core.ConflictRegenerate: "regenerate",
		core.ConflictCaseCollision: "case_collision", core.ConflictFileDir: "file_dir", core.ConflictStackParentGone: "stack_parent_gone"}[k]
}

func wRevKind(k core.RevisionKind) string {
	return map[core.RevisionKind]string{core.RevChanges: "changes", core.RevRebase: "rebase", core.RevResolve: "resolve",
		core.RevFollowStack: "follow_stack"}[k]
}

func wTime(t time.Time) string { return t.UTC().Format(time.RFC3339) }

type wActor struct {
	Principal string            `json:"principal"`
	OnBehalf  *string           `json:"on_behalf"`
	KeyID     *string           `json:"key_id"`
	Session   *string           `json:"session"`
	Runtime   *string           `json:"runtime"`
	Model     *string           `json:"model"`
	Ticket    *string           `json:"ticket"`
	Labels    map[string]string `json:"labels,omitempty"`
}

func actorOf(c core.Caller) wActor {
	return wActor{Principal: c.Principal, KeyID: wStr(c.KeyID), Session: wStr(c.AgentSession), Runtime: wStr(c.AgentRuntime),
		Model: wStr(c.AgentModel), Ticket: wStr(c.Ticket), Labels: c.Labels}
}

type wChangesetFile struct {
	Path      string  `json:"path"`
	Op        string  `json:"op"`
	OldBlob   *string `json:"old_blob"`
	NewBlob   *string `json:"new_blob"`
	OldMode   *string `json:"old_mode"`
	NewMode   *string `json:"new_mode"`
	MergeKind string  `json:"merge_kind"`
}

func wChangesetFiles(in []core.ChangesetFile) []wChangesetFile {
	out := make([]wChangesetFile, 0, len(in))
	for _, f := range in {
		mk := map[core.MergeKind]string{core.MergeAsIs: "as_is", core.MergeDiff3: "diff3", core.MergeAppend: "append"}[f.MergeKind]
		out = append(out, wChangesetFile{Path: f.Path, Op: wOp(f.Op), OldBlob: wHashPtr(f.OldBlob), NewBlob: wHashPtr(f.NewBlob),
			OldMode: wMode(f.OldMode), NewMode: wMode(f.NewMode), MergeKind: mk})
	}
	return out
}

type wAutoMerged struct {
	Path     string `json:"path"`
	With     string `json:"with"`
	WithSeq  *int64 `json:"with_seq"`
	Strategy string `json:"strategy"`
}

func wAutoMergedList(in []core.AutoMergedFile) []wAutoMerged {
	out := make([]wAutoMerged, 0, len(in))
	for _, a := range in {
		var seq *int64
		if a.WithSeq != 0 {
			n := a.WithSeq
			seq = &n
		}
		out = append(out, wAutoMerged{Path: a.Path, With: a.WithRef, WithSeq: seq, Strategy: wStrategy(a.Strategy)})
	}
	return out
}

type wActive struct {
	Path         string  `json:"path"`
	DraftID      string  `json:"draft_id"`
	Title        *string `json:"title"`
	Owner        string  `json:"owner"`
	AgentSession *string `json:"agent_session"`
	Ticket       *string `json:"ticket"`
	Rev          int     `json:"rev"`
	State        string  `json:"state"`
	How          string  `json:"how"`
	LastActiveAt string  `json:"last_active_at"`
	ExpiresAt    string  `json:"expires_at"`
}

func wActiveList(in []core.ActiveChange) []wActive {
	out := make([]wActive, 0, len(in))
	for _, a := range in {
		out = append(out, wActive{Path: a.Path, DraftID: a.DraftID, Title: wStr(a.Title), Owner: a.Owner, AgentSession: wStr(a.AgentSession),
			Ticket: wStr(a.Ticket), Rev: a.Rev, State: wState(a.State), How: a.How, LastActiveAt: wTime(a.LastActiveAt), ExpiresAt: wTime(a.ExpiresAt)})
	}
	return out
}

type wLineRange struct {
	From int `json:"from"`
	To   int `json:"to"`
}

type wHunk struct {
	BaseLines   wLineRange `json:"base_lines"`
	TargetLines wLineRange `json:"target_lines"`
	DraftLines  wLineRange `json:"draft_lines"`
	Base        string     `json:"base,omitempty"`
	Target      string     `json:"target,omitempty"`
	Draft       string     `json:"draft,omitempty"`
	Truncated   bool       `json:"truncated,omitempty"`
}

type wTargetChange struct {
	Seq          int64   `json:"seq"`
	Author       string  `json:"author"`
	AgentSession *string `json:"agent_session"`
	DraftID      *string `json:"draft_id"`
	Ticket       *string `json:"ticket"`
}

type wConflict struct {
	Path          string          `json:"path"`
	Kind          string          `json:"kind"`
	Strategy      string          `json:"strategy,omitempty"`
	Base          *string         `json:"base"`
	Target        *string         `json:"target"`
	Draft         *string         `json:"draft"`
	TargetChanges []wTargetChange `json:"target_changes"`
	Hunks         []wHunk         `json:"hunks,omitempty"`
	OtherPath     string          `json:"other_path,omitempty"`
	Resolve       []string        `json:"resolve"`
}

type wConflictDetails struct {
	DraftID   string      `json:"draft_id"`
	Rev       int         `json:"rev"`
	BaseSeq   int64       `json:"base_seq"`
	Against   string      `json:"against"`
	Conflicts []wConflict `json:"conflicts"`
}

func wConflictOne(c core.Conflict) wConflict {
	w := wConflict{Path: c.Path, Kind: wConflictKind(c.Kind), Strategy: wStrategy(c.Strategy), Base: wHashPtr(c.Base),
		Target: wHashPtr(c.Target), Draft: wHashPtr(c.Draft), TargetChanges: []wTargetChange{}, OtherPath: c.OtherPath, Resolve: []string{}}
	for _, t := range c.TargetChanges {
		w.TargetChanges = append(w.TargetChanges, wTargetChange{Seq: t.Seq, Author: t.Author, AgentSession: wStr(t.AgentSession),
			DraftID: wStr(t.DraftID), Ticket: wStr(t.Ticket)})
	}
	for _, h := range c.Hunks {
		w.Hunks = append(w.Hunks, wHunk{BaseLines: wLineRange(h.BaseLines), TargetLines: wLineRange(h.TargetLines),
			DraftLines: wLineRange(h.DraftLines), Base: h.Base, Target: h.Target, Draft: h.Draft, Truncated: h.Truncated})
	}
	for _, t := range c.Resolve {
		w.Resolve = append(w.Resolve, string(t))
	}
	return w
}

// wConflicts is the conflict list a draft.conflict event carries (15.2):
// files, line ranges, the three content hashes and the next commands, but
// no hunk text. Events reach every key covering a path, while the text of
// an unmerged draft is only for whoever can see the draft
// (GET /drafts/{id}/conflicts checks that).
func wConflicts(d core.ConflictDetails) wConflictDetails {
	w := wConflictDetails{DraftID: d.DraftID, Rev: d.Rev, BaseSeq: d.BaseSeq, Against: d.Against, Conflicts: []wConflict{}}
	for _, c := range d.Conflicts {
		one := wConflictOne(c)
		for i := range one.Hunks {
			one.Hunks[i].Base, one.Hunks[i].Target, one.Hunks[i].Draft, one.Hunks[i].Truncated = "", "", "", false
		}
		w.Conflicts = append(w.Conflicts, one)
	}
	return w
}

// outboxEvent is one row to write.
type outboxEvent struct {
	typ     core.EventType
	refID   int16
	seq     int64
	draftID string
	paths   []string
	payload any
}

// outboxLock is the transaction-level advisory lock taken before outbox
// rows get their event_id. It is the key internal/store.AppendOutbox takes
// (the ASCII of "humoutbx"), so pgcore and the store queue on one lock.
const outboxLock int64 = 0x68756d6f75746278

// pendingEvent is an outbox row emit queued for the end of the transaction.
type pendingEvent struct {
	ev      outboxEvent
	actor   []byte
	payload []byte
	at      time.Time
}

// emit queues an outbox row; inTx writes it, with pg_notify('hum_events'),
// at the end of the same transaction (flushOutbox), and the Notifier hears
// about it after commit.
func (s *Service) emit(_ context.Context, _ pgx.Tx, st *txState, c core.Caller, at time.Time, ev outboxEvent) error {
	actor, err := json.Marshal(actorOf(c))
	if err != nil {
		return internal(err, "encode event actor")
	}
	payload, err := json.Marshal(ev.payload)
	if err != nil {
		return internal(err, "encode event payload")
	}
	st.pending = append(st.pending, pendingEvent{ev: ev, actor: actor, payload: payload, at: at})
	return nil
}

// flushOutbox writes the queued outbox rows just before commit.
//
// event_id comes from an identity column: two transactions can take ids 10
// and 11 and commit 11 first, and a reader that saw 11 would move a webhook
// or events cursor past 10 before 10 is visible and never deliver it. Like
// store.AppendOutbox, the rows are written under outboxLock, so from the
// lock on, event-writing transactions take ids and commit one at a time and
// every id below a visible one is final.
//
// The lock is taken here, as the last lock of the transaction, and not in
// emit: several transactions emit and then lock more rows (an abandon emits
// its state event before it locks the drafts stacked on it), and holding
// the outbox lock while waiting for a row that a writer holds, while that
// writer waits for the outbox lock, is a deadlock. audit_chain_head is
// always taken before it, as AppendOutbox asks.
func flushOutbox(ctx context.Context, tx pgx.Tx, st *txState) error {
	if len(st.pending) == 0 {
		return nil
	}
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, outboxLock); err != nil {
		return internal(err, "lock outbox")
	}
	for _, p := range st.pending {
		ev := p.ev
		paths := ev.paths
		if paths == nil {
			paths = []string{}
		}
		var refID *int16
		var seq *int64
		if ev.refID != 0 {
			refID = &ev.refID
		}
		if ev.seq != 0 {
			seq = &ev.seq
		}
		var id int64
		if err := tx.QueryRow(ctx, `INSERT INTO outbox (type, schema, ref_id, seq, draft_id, prefixes, paths, actor, payload, created_at)
		  VALUES ($1, 1, $2, $3, $4, $5, $6, $7::jsonb, $8::jsonb, $9) RETURNING event_id`,
			string(ev.typ), refID, seq, nullStr(ev.draftID), topPrefixes(paths), paths, string(p.actor), string(p.payload), p.at).Scan(&id); err != nil {
			return internal(err, "write outbox")
		}
		if _, err := tx.Exec(ctx, `SELECT pg_notify('hum_events', $1)`, strconv.FormatInt(id, 10)); err != nil {
			return internal(err, "notify")
		}
		st.events = append(st.events, id)
	}
	st.pending = nil
	return nil
}

func draftStatePayload(id string, from, to core.DraftState, mergedSeq int64, unchanged bool) map[string]any {
	m := map[string]any{"draft_id": id, "from": wState(from), "to": wState(to), "merged_seq": nil}
	if to == core.DraftMerged {
		m["merged_seq"] = mergedSeq
		m["unchanged"] = unchanged
	}
	return m
}
