package store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
// KeyAccess reads it; other stores ignore it. Without it KeyAccess judges
// with no policy file (every path at core.DefaultLevelConfig().Default),
// which is what a deployment without policies has; humd passes its
// core.Service so policy files take effect.
func WithPolicy(p core.PolicyReader) PGOption {
	return func(o *pgOptions) { o.policy = p }
}

// noPolicy is the PolicyReader used when none is injected: no policy file,
// the built-in level config.
type noPolicy struct{}

var (
	noPolicyOnce sync.Once
	noPolicySnap core.PolicySnapshot
	errNoPolicy  error
)

func (noPolicy) Policy(context.Context) (core.PolicySnapshot, error) {
	noPolicyOnce.Do(func() { noPolicySnap, errNoPolicy = policy.Compile(core.DefaultLevelConfig(), 0, nil) })
	return noPolicySnap, errNoPolicy
}

func (noPolicy) Levels() core.LevelConfig { return core.DefaultLevelConfig() }

func policyOrDefault(p core.PolicyReader) core.PolicyReader {
	if p == nil {
		return noPolicy{}
	}
	return p
}

// readerFor takes the current policy for one key. A policy that cannot be
// read is an error, never "allow": callers fail the request or retry the
// delivery.
func readerFor(ctx context.Context, p core.PolicyReader, c core.Caller) (eventReader, error) {
	snap, err := p.Policy(ctx)
	if err != nil {
		return eventReader{}, fmt.Errorf("store: event filter policy: %w", err)
	}
	return eventReader{c: c, snap: snap, lc: p.Levels()}, nil
}

// KeyAccess is events.Access on access_keys: at delivery time it applies the
// hook key's current paths, level and agent condition (15.4 step 3) and
// pauses the hook when the key is gone, revoked or expired, or was issued
// by a key that is (the same chain check as Authenticate, via KeyCaller).
type KeyAccess struct {
	keys   *KeyCaller
	policy core.PolicyReader
}

var _ events.Access = (*KeyAccess)(nil)

// NewKeyAccess returns the access check. Pass WithPolicy to judge levels and
// agent conditions with the live policy.
func NewKeyAccess(pool Querier, opts ...PGOption) *KeyAccess {
	o := newPGOptions(opts)
	return &KeyAccess{keys: &KeyCaller{pool: pool, o: o}, policy: policyOrDefault(o.policy)}
}

// Visible: see events.Access. The key and the policy are read on every
// event, so a revocation, a lowered max_level or a policy change applies
// from the next event on.
func (k *KeyAccess) Visible(ctx context.Context, h events.Webhook, ev events.OutboxEvent) (events.OutboxEvent, bool, error) {
	c, err := k.keys.Caller(ctx, h.KeyID)
	var ce *core.Error
	if errors.As(err, &ce) && (ce.Code == apierr.Unauthenticated || ce.Code == apierr.KeyExpired) {
		return ev, false, events.ErrKeyInactive
	}
	if err != nil {
		return ev, false, fmt.Errorf("store: webhook key: %w", err)
	}
	r, err := readerFor(ctx, k.policy, c)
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
}

// canRead is policy.CanRead for a file, policy.CanReadDir for a directory
// ("/a/": readable itself, or something below it is). A level the config
// does not know fails closed, whatever the key's max_level.
func (r eventReader) canRead(p string) bool {
	var d core.Decision
	if strings.HasSuffix(p, "/") {
		d = policy.CanReadDir(r.c, r.snap, r.lc, p)
	} else {
		d = policy.CanRead(r.c, r.snap, r.lc, p)
	}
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
//   - The event's subject is, for policy.changed, data.changed_prefixes;
//     for reclassify.done, data.prefix; for retention.pruned, the paths in
//     data.files. Other types, or when those are empty: outbox.paths, or
//     outbox.prefixes when paths is empty.
//   - An event with no subject at all (a draft expiring) names no path; as
//     in D38 only keys covering "/" see it.
//   - No subject readable: the event is not shown at all.
//   - Otherwise outbox.paths keeps the readable entries; outbox.prefixes,
//     and every directory in data, keeps the readable ones that still have
//     a kept path at or below them, so a prefix does not tell that
//     something unreadable under it changed. In data every array element
//     that is an absolute path, or an object whose "path" is one, is
//     dropped when it is not kept, and an unreadable "other_path" field is
//     removed. Counts and other scalars are left as they are (retention.pruned
//     counts stay the batch's).
//   - When nothing was dropped from data the payload is passed on byte for
//     byte.
//
// There is no "covers / sees everything" shortcut any more: a key covering
// "/" can still be below a path's level or fail its agent condition.
func visibleTo(r eventReader, ev events.OutboxEvent) (events.OutboxEvent, bool) {
	var data any
	if len(ev.Payload) > 0 {
		dec := json.NewDecoder(bytes.NewReader(ev.Payload))
		dec.UseNumber()
		if dec.Decode(&data) != nil {
			return ev, false // cannot see what it names: fail closed
		}
	}
	touched := subjectPaths(ev.Type, data)
	if len(touched) == 0 {
		touched = ev.Paths
	}
	if len(touched) == 0 {
		touched = ev.Prefixes
	}
	if len(touched) == 0 {
		return ev, auth.Covers(r.c.Paths, "/")
	}
	memo := map[string]bool{}
	can := func(p string) bool {
		ok, seen := memo[p]
		if !seen {
			ok = r.canRead(p)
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
		if !strings.HasSuffix(p, "/") {
			return true
		}
		for _, k := range kept {
			if strings.HasPrefix(k, p) {
				return true
			}
		}
		return false
	}
	ev.Paths = filterKept(ev.Paths, can)
	ev.Prefixes = filterKept(ev.Prefixes, keep)
	if data != nil {
		if out, changed := redact(data, keep, can); changed {
			b, err := json.Marshal(out)
			if err != nil {
				return ev, false // cannot redact: do not send it
			}
			ev.Payload = b
		}
	}
	return ev, true
}

// subjectPaths is what the new v0.2 event types are about, from their data
// (openapi PolicyChangedData, ReclassifyDoneData; 6.13 for retention.pruned).
func subjectPaths(t core.EventType, data any) []string {
	m, _ := data.(map[string]any)
	if m == nil {
		return nil
	}
	var out []string
	switch t {
	case core.EventPolicyChanged:
		arr, _ := m["changed_prefixes"].([]any)
		for _, e := range arr {
			if p, ok := elemPath(e); ok {
				out = append(out, p)
			}
		}
	case core.EventReclassifyDone:
		if p, ok := elemPath(m["prefix"]); ok {
			out = append(out, p)
		}
	case core.EventRetentionPruned:
		arr, _ := m["files"].([]any)
		for _, e := range arr {
			if p, ok := elemPath(e); ok {
				out = append(out, p)
			}
		}
	}
	return out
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

// redact drops what the key may not see from a decoded data object; see
// visibleTo. changed reports whether anything was dropped.
func redact(v any, keep, can func(string) bool) (any, bool) {
	switch x := v.(type) {
	case map[string]any:
		changed := false
		for k, e := range x {
			if k == "other_path" {
				if p, ok := e.(string); ok && strings.HasPrefix(p, "/") && !can(p) {
					delete(x, k)
					changed = true
					continue
				}
			}
			var c bool
			x[k], c = redact(e, keep, can)
			changed = changed || c
		}
		return x, changed
	case []any:
		changed := false
		out := make([]any, 0, len(x))
		for _, e := range x {
			if p, ok := elemPath(e); ok && !keep(p) {
				changed = true
				continue
			}
			r, c := redact(e, keep, can)
			changed = changed || c
			out = append(out, r)
		}
		return out, changed
	}
	return v, false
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
