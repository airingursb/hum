package store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/auth"
	"github.com/airingursb/hum/internal/core"
	"github.com/airingursb/hum/internal/core/policy"
	"github.com/airingursb/hum/internal/events"
)

// Event filtering for GET /events and webhook delivery: one rule for both
// (D38), now judged with internal/core/policy (13.3, 13.4; #130 S-2).

// WithPolicy gives KeyAccess the current policy and level config. Only
// KeyAccess reads it; other stores ignore it. KeyAccess has no fallback:
// without it every delivery fails with errNoPolicy and is retried, never
// sent unfiltered. humd passes its core.Service (through a LatePolicy).
func WithPolicy(p core.PolicyReader) PGOption {
	return func(o *pgOptions) { o.policy = p }
}

// WithLogger gives KeyAccess a logger for events it drops because their
// payload is not valid JSON; unset means slog.Default().
func WithLogger(l *slog.Logger) PGOption {
	return func(o *pgOptions) { o.log = l }
}

// errNoPolicy is what event filtering answers when no PolicyReader was
// injected, or a LatePolicy was never set: fail closed.
var errNoPolicy = errors.New("store: event filter has no policy reader")

// LatePolicy is a core.PolicyReader whose target is set after it is handed
// out: humd builds the event API and the webhook dispatcher before core
// (core needs them as its Notifier), then sets core here. Until Set is
// called Policy fails with errNoPolicy, so nothing is shown or delivered
// unfiltered. The zero value is ready to use.
type LatePolicy struct {
	mu sync.RWMutex
	p  core.PolicyReader
}

var _ core.PolicyReader = (*LatePolicy)(nil)

// Set points l at p. Calling it again replaces the target.
func (l *LatePolicy) Set(p core.PolicyReader) {
	l.mu.Lock()
	l.p = p
	l.mu.Unlock()
}

func (l *LatePolicy) get() core.PolicyReader {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.p
}

// Policy is the target's policy; errNoPolicy before Set.
func (l *LatePolicy) Policy(ctx context.Context) (core.PolicySnapshot, error) {
	p := l.get()
	if p == nil {
		return nil, errNoPolicy
	}
	return p.Policy(ctx)
}

// Levels is the target's config; before Set an empty one, in which no
// level is known, so every path fails closed.
func (l *LatePolicy) Levels() core.LevelConfig {
	p := l.get()
	if p == nil {
		return core.LevelConfig{}
	}
	return p.Levels()
}

// policyOrNone keeps an injected reader; nil becomes a LatePolicy that is
// never set, so every use fails closed instead of judging every path at the
// default level.
func policyOrNone(p core.PolicyReader) core.PolicyReader {
	if p == nil {
		return &LatePolicy{}
	}
	return p
}

func logOrDefault(l *slog.Logger) *slog.Logger {
	if l == nil {
		return slog.Default()
	}
	return l
}

// readerFor takes the current policy for one key. A policy that cannot be
// read is an error, never "allow": callers fail the request or retry the
// delivery.
func readerFor(ctx context.Context, p core.PolicyReader, c core.Caller, log *slog.Logger) (eventReader, error) {
	snap, err := p.Policy(ctx)
	if err != nil {
		return eventReader{}, fmt.Errorf("store: event filter policy: %w", err)
	}
	return eventReader{c: c, snap: snap, lc: p.Levels(), log: log}, nil
}

// KeyAccess is events.Access on access_keys: at delivery time it applies the
// hook key's current paths, level and agent condition (15.4 step 3) and
// pauses the hook when the key is gone, revoked or expired, or was issued
// by a key that is (the same chain check as Authenticate, via KeyCaller).
type KeyAccess struct {
	keys   *KeyCaller
	policy core.PolicyReader
	log    *slog.Logger
}

var _ events.Access = (*KeyAccess)(nil)

// NewKeyAccess returns the access check. Pass WithPolicy: without it every
// Visible call fails (the dispatcher retries) instead of guessing levels.
func NewKeyAccess(pool Querier, opts ...PGOption) *KeyAccess {
	o := newPGOptions(opts)
	return &KeyAccess{keys: &KeyCaller{pool: pool, o: o}, policy: policyOrNone(o.policy), log: logOrDefault(o.log)}
}

// Visible: see events.Access. The key and the policy are read on every
// event, so a revocation, a lowered max_level or a policy change applies
// from the next event on. Any error other than ErrKeyInactive (database,
// policy) makes the dispatcher retry the event, not skip it.
func (k *KeyAccess) Visible(ctx context.Context, h events.Webhook, ev events.OutboxEvent) (events.OutboxEvent, bool, error) {
	c, err := k.keys.Caller(ctx, h.KeyID)
	var ce *core.Error
	if errors.As(err, &ce) && (ce.Code == apierr.Unauthenticated || ce.Code == apierr.KeyExpired) {
		return ev, false, events.ErrKeyInactive
	}
	if err != nil {
		return ev, false, fmt.Errorf("store: webhook key: %w", err)
	}
	r, err := readerFor(ctx, k.policy, c, k.log)
	if err != nil {
		return ev, false, err
	}
	out, ok := visibleTo(r, ev)
	return out, ok, nil
}

// eventReader is what the filter knows about the receiving key.
type eventReader struct {
	c    core.Caller
	snap core.PolicySnapshot
	lc   core.LevelConfig
	log  *slog.Logger
}

// canRead is policy.CanRead for a file, policy.CanReadDir for a directory
// ("/a/": readable itself, or something below it is). A level the config
// does not know fails closed, whatever the key's max_level.
func (r eventReader) canRead(p string) bool {
	if strings.HasSuffix(p, "/") {
		return r.ok(policy.CanReadDir(r.c, r.snap, r.lc, p))
	}
	return r.canReadExact(p)
}

// canReadExact is policy.CanRead on p itself, directory or not: a key that
// reads only /a/b/ cannot read /a/.
func (r eventReader) canReadExact(p string) bool {
	return r.ok(policy.CanRead(r.c, r.snap, r.lc, p))
}

// canReadSubtree reports whether the key can read everything at and below
// directory p, which is what a "declared" active_changes hint needs: its
// path is the directory that was asked about, and the other draft's scope
// (with its title, owner and session) may be anywhere below it (#173).
//
// It asks only core.PolicySnapshot, which answers for one path, so it is
// conservative (an exact check is #218):
//
//   - policy.CanRead must allow p itself. Its paths check is a prefix
//     check, so it covers the whole subtree.
//   - The key's max_level must reach the highest level the repo's policy
//     names: LevelOf of /<repo>/.hum/policy.yaml (D43 Q2), never below any
//     rule's level in that repo. For "/" (no repo) it is the highest level
//     in the config.
//   - Session keys are refused, even where no agent_read rule sits below
//     p. The rules below p can be listed (policy.LevelsUnder, as
//     CanReadDir does for session keys); until #218 does that here, a
//     session key gets no declared hint.
//
// A path without trailing "/" names a file; then canReadExact decides.
func (r eventReader) canReadSubtree(p string) bool {
	if !r.canReadExact(p) {
		return false
	}
	if !strings.HasSuffix(p, "/") {
		return true
	}
	if r.c.Kind == core.KeySession {
		return false
	}
	ceiling := topLevel(r.lc)
	if repo, _, _ := strings.Cut(strings.TrimPrefix(p, "/"), "/"); repo != "" {
		ceiling = r.snap.LevelOf("/" + repo + "/" + core.HumPolicyFile)
	}
	return knownLevel(r.lc, ceiling) && ceiling <= r.c.MaxLevel
}

// topLevel is the highest level in lc (lc.Default when it has none).
func topLevel(lc core.LevelConfig) core.Level {
	top := lc.Default
	for _, d := range lc.Levels {
		top = max(top, d.ID)
	}
	return top
}

func (r eventReader) ok(d core.Decision) bool {
	return d.OK && knownLevel(r.lc, d.PathLevel)
}

func knownLevel(lc core.LevelConfig, l core.Level) bool {
	for _, d := range lc.Levels {
		if d.ID == l {
			return true
		}
	}
	return false
}

// visibleTo applies a key's read rights to an event (9.x GET /events: only
// events on paths the key can read; 15.3: paths it can't read are left
// out). It is the D38 rule with "the key's paths cover it" replaced by
// policy.CanRead / CanReadDir, so level and agent condition count too, and
// a path the key cannot read never appears, concealed level or not.
//
//   - A payload that is not valid JSON is not delivered (a warning with the
//     event id is logged): the filter cannot see what it names.
//   - The event's subject is, for policy.changed, data.changed_prefixes;
//     for reclassify.done, data.prefix; for retention.pruned, the paths in
//     data.files. These three types never fall back to outbox.paths or
//     outbox.prefixes: no subject in data, no delivery. Other types:
//     outbox.paths, or outbox.prefixes when paths is empty.
//   - The subject directories of policy.changed and reclassify.done must be
//     readable themselves (policy.CanRead): a key that reads only
//     /kb/conf/pub/ does not hear that /kb/conf/ changed level. Directories
//     elsewhere (ancestors in a file list, outbox.prefixes) use CanReadDir.
//   - An event with no subject at all (a draft expiring) names no path; as
//     in D38 only keys covering "/" see it.
//   - No subject readable: the event is not shown at all.
//   - Otherwise outbox.paths keeps the readable entries; outbox.prefixes,
//     and every directory in data, keeps the readable ones that still have
//     a kept path at or below them, so a prefix does not tell that
//     something unreadable under it changed. In data every array element
//     that is an absolute path, or an object whose "path" is one, is
//     dropped when it is not kept, and an unreadable "other_path" field is
//     removed.
//   - "active_changes" entries (draft.created; hints about other drafts)
//     are stricter and go whole when not kept. A "modified" entry stays
//     when the key can read its "path" itself (policy.CanRead). Any other
//     entry ("declared") names the directory asked about, not the other
//     draft's scope, which may lie anywhere below it, so it stays only when
//     the key can read that whole subtree (eventReader.canReadSubtree);
//     the directory rule above would leak other drafts' titles (#173). An
//     "active_changes" value that is neither an array nor null is removed.
//   - When anything was dropped, values that would count what was dropped
//     go too (scrubCounts): retention.pruned keeps only repo, prefixes
//     and files; changeset.merged gets files_truncated false.
//   - When nothing was dropped the payload is passed on byte for byte.
//
// There is no "covers / sees everything" shortcut any more: a key covering
// "/" can still be below a path's level or fail its agent condition.
func visibleTo(r eventReader, ev events.OutboxEvent) (events.OutboxEvent, bool) {
	var data any
	if len(ev.Payload) > 0 {
		if err := decodeJSON(ev.Payload, &data); err != nil {
			logOrDefault(r.log).Warn("event payload is not valid JSON; not delivered",
				"event", ev.EventID, "type", string(ev.Type), "key", r.c.KeyID, "err", err)
			return ev, false // cannot see what it names: fail closed
		}
	}
	subjects, fromData := subjectPaths(ev.Type, data)
	touched := subjects
	if fromData {
		if len(subjects) == 0 {
			return ev, false
		}
	} else {
		touched = ev.Paths
		if len(touched) == 0 {
			touched = ev.Prefixes
		}
	}
	if len(touched) == 0 {
		return ev, auth.Covers(r.c.Paths, "/")
	}
	exact := map[string]bool{}
	if ev.Type == core.EventPolicyChanged || ev.Type == core.EventReclassifyDone {
		for _, p := range subjects {
			exact[p] = true
		}
	}
	memo := map[string]bool{}
	can := func(p string) bool {
		ok, seen := memo[p]
		if !seen {
			if exact[p] {
				ok = r.canReadExact(p)
			} else {
				ok = r.canRead(p)
			}
			memo[p] = ok
		}
		return ok
	}
	var kept []string
	for _, p := range touched {
		if can(p) {
			kept = append(kept, p)
		}
	}
	if len(kept) == 0 {
		return ev, false
	}
	for _, p := range ev.Paths {
		if can(p) {
			kept = append(kept, p)
		}
	}
	keep := func(p string) bool {
		if !can(p) {
			return false
		}
		if !strings.HasSuffix(p, "/") || exact[p] {
			return true
		}
		for _, k := range kept {
			if strings.HasPrefix(k, p) {
				return true
			}
		}
		return false
	}
	hintMemo := map[string]bool{}
	hint := func(how, p string) bool {
		k := how + "\x00" + p
		ok, seen := hintMemo[k]
		if !seen {
			if how == "modified" {
				ok = r.canReadExact(p)
			} else {
				ok = r.canReadSubtree(p)
			}
			hintMemo[k] = ok
		}
		return ok
	}
	np, nx := len(ev.Paths), len(ev.Prefixes)
	ev.Paths = filterKept(ev.Paths, can)
	ev.Prefixes = filterKept(ev.Prefixes, keep)
	dropped := len(ev.Paths) != np || len(ev.Prefixes) != nx
	if data != nil {
		out, changed := redact(data, redactRules{keep: keep, can: can, hint: hint})
		dropped = dropped || changed
		if dropped && scrubCounts(ev.Type, out) {
			changed = true
		}
		if changed {
			b, err := json.Marshal(out)
			if err != nil {
				return ev, false // cannot redact: do not send it
			}
			ev.Payload = b
		}
	}
	return ev, true
}

// decodeJSON decodes exactly one JSON value, keeping numbers as written.
func decodeJSON(b []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	if err := dec.Decode(v); err != nil {
		return err
	}
	if _, err := dec.Token(); err != io.EOF {
		return errors.New("trailing data after the JSON value")
	}
	return nil
}

// subjectPaths is what the v0.2 event types are about, from their data
// (openapi PolicyChangedData, ReclassifyDoneData; 6.13 for retention.pruned,
// which has no data schema on this branch yet). fromData reports that t is
// one of them, so the caller does not fall back to the outbox columns.
func subjectPaths(t core.EventType, data any) (out []string, fromData bool) {
	var field string
	switch t {
	case core.EventPolicyChanged:
		field = "changed_prefixes"
	case core.EventReclassifyDone:
		field = "prefix"
	case core.EventRetentionPruned:
		field = "files"
	default:
		return nil, false
	}
	m, _ := data.(map[string]any)
	if m == nil {
		return nil, true
	}
	switch v := m[field].(type) {
	case []any:
		for _, e := range v {
			if p, ok := elemPath(e); ok {
				out = append(out, p)
			}
		}
	default:
		if p, ok := elemPath(v); ok {
			out = append(out, p)
		}
	}
	return out, true
}

// prunedKeep is the retention.pruned fields that survive scrubCounts: the
// repository and the (already filtered) prefixes and files. Named, not
// typed, so a new field is dropped until someone decides it is safe.
var prunedKeep = map[string]bool{"repo": true, "prefixes": true, "files": true}

// scrubCounts removes from data, after something was dropped for this key,
// the values from which the dropped part could be inferred. It reports
// whether it changed data.
//
//   - retention.pruned (6.13: prefixes, version range, counts; no data
//     schema in openapi yet): only the fields in prunedKeep stay (repo,
//     prefixes, files, themselves already filtered); every other top-level
//     field goes, whatever its type (counts, a version range as numbers, an
//     array of versions or a "3-10" string, ...). They describe the whole
//     batch, not the part this key may see.
//   - changeset.merged: files_truncated is required by openapi, so it is
//     recomputed from what is left: at most EventFilesLimit files remain,
//     hence false. A reader that needs the full list asks
//     GET /changesets/{seq}, which filters by the key itself.
func scrubCounts(t core.EventType, data any) bool {
	m, _ := data.(map[string]any)
	if m == nil {
		return false
	}
	changed := false
	switch t {
	case core.EventRetentionPruned:
		for k := range m {
			if !prunedKeep[k] {
				delete(m, k)
				changed = true
			}
		}
	case core.EventChangesetMerged:
		if v, ok := m["files_truncated"]; ok && v != false {
			m["files_truncated"] = false
			changed = true
		}
	}
	return changed
}

func filterKept(in []string, keep func(string) bool) []string {
	if in == nil {
		return nil
	}
	out := make([]string, 0, len(in))
	for _, p := range in {
		if keep(p) {
			out = append(out, p)
		}
	}
	return out
}

// redactRules are the read checks redact applies.
//
//   - keep: an array element naming this path stays (a file the key can
//     read, or a directory with a kept path at or below it).
//   - can: an "other_path" field naming this path stays.
//   - hint: an "active_changes" entry (7.9) with this "how" and path
//     stays. "modified" names the file another draft changed: policy.CanRead
//     on it. Anything else ("declared") names the directory that was asked
//     about ("/r/"), not the other draft's scope, so "something below /r/
//     is readable", or even "/r/ itself is", would hand a key the title,
//     owner and session of a draft working in a part of /r/ it cannot read
//     (#173): the whole subtree must be readable. An entry without an
//     absolute path is dropped too.
type redactRules struct {
	keep, can func(string) bool
	hint      func(how, path string) bool
}

// redact drops what the key may not see from a decoded data object; see
// visibleTo. changed reports whether anything was dropped.
func redact(v any, rr redactRules) (any, bool) {
	switch x := v.(type) {
	case map[string]any:
		changed := false
		for k, e := range x {
			if k == "other_path" {
				if p, ok := e.(string); ok && strings.HasPrefix(p, "/") && !rr.can(p) {
					delete(x, k)
					changed = true
					continue
				}
			}
			if k == "active_changes" {
				switch list := e.(type) {
				case []any:
					var c bool
					x[k], c = redactHints(list, rr.hint)
					changed = changed || c
				case nil:
				default:
					// Not the 7.9 shape: the filter cannot tell which
					// entries are hints, so none go out.
					delete(x, k)
					changed = true
				}
				continue
			}
			var c bool
			x[k], c = redact(e, rr)
			changed = changed || c
		}
		return x, changed
	case []any:
		changed := false
		out := make([]any, 0, len(x))
		for _, e := range x {
			if p, ok := elemPath(e); ok && !rr.keep(p) {
				changed = true
				continue
			}
			r, c := redact(e, rr)
			changed = changed || c
			out = append(out, r)
		}
		return out, changed
	}
	return v, false
}

// redactHints keeps the active_changes entries the key may see
// (redactRules.hint). Dropped entries go whole, title, owner and session
// included. changed reports whether any entry was dropped.
func redactHints(list []any, hint func(how, path string) bool) ([]any, bool) {
	out := make([]any, 0, len(list))
	for _, e := range list {
		m, _ := e.(map[string]any)
		how, _ := m["how"].(string)
		if p, ok := elemPath(m); ok && m != nil && hint(how, p) {
			out = append(out, e)
		}
	}
	return out, len(out) != len(list)
}

// elemPath is the absolute path an array element stands for, if any.
func elemPath(e any) (string, bool) {
	switch x := e.(type) {
	case string:
		return x, strings.HasPrefix(x, "/")
	case map[string]any:
		if p, ok := x["path"].(string); ok && strings.HasPrefix(p, "/") {
			return p, true
		}
	}
	return "", false
}
