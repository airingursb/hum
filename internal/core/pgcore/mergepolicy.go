package pgcore

import (
	"context"
	"encoding/json"
	"maps"
	"slices"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
	"github.com/airingursb/hum/internal/core/policy"
)

// Merging /<repo>/.hum/policy.yaml (4.2 of #118, DECISIONS D43) and the
// write-side level checks.
//
// Precheck (outside any transaction): the policy the merge starts from is
// read with its policy_head version (pv). Every policy file the draft
// changes is parsed (PolicyParser) and, when it compiles to something other
// than the repo's current set, needs an admin key. Replacing those repos'
// policies gives the snapshot after the merge, compiled with policy.Compile;
// the draft's paths are write-checked and archived under it.
//
// Transaction (commitMerge, after UPDATE refs): policy_head must still be
// pv, else REF_MOVED and the client retries with the same idempotency key,
// so the precheck runs again on the new policy. A merge that changes a
// policy writes policy_sets / policy_rules at its seq (what readpolicy.go
// loads), one reclassify_jobs row per prefix whose level changed, moves
// policy_head to its seq, and emits policy.changed. reclassify.go runs the jobs.

// mergePolicy is the policy part of one merge.
type mergePolicy struct {
	pv      int64               // policy_head.version the precheck read
	before  core.PolicySnapshot // policy at pv
	after   core.PolicySnapshot // policy once this merge commits (= before when changes is empty)
	changes []policyChange      // by repo prefix
}

// policyChange is one repo whose compiled policy the merge changes.
type policyChange struct {
	repo     repoRow
	next     *core.HumPolicy // nil = no policy (file deleted, or nothing in it)
	prevPfx  []string        // rule prefixes of the current set
	fileSum  *core.Hash      // content of the new file; nil when deleted
	levels   []levelChange   // prefixes whose level changed, by prefix
	touched  []string        // prefixes whose level or agent condition changed, by prefix
	ruleRows int
}

// levelChange is one reclassify_jobs row to create.
type levelChange struct {
	prefix   string
	from, to core.Level
}

// preparePolicy is precheck steps 1, 2 and 5 of 4.2: the policy before and
// after this merge, the admin check, and the prefixes whose level changes.
// e is the policy the merge read at the start of its precheck.
func (s *Service) preparePolicy(ctx context.Context, c core.Caller, in *mergeInput, e *policyEntry) (mp *mergePolicy, err error) {
	mp = &mergePolicy{pv: e.version, before: e.snap, after: e.snap}
	next := maps.Clone(e.repos)
	if next == nil {
		next = map[int16]core.HumPolicy{}
	}
	for _, o := range in.overlay {
		r := repoOf(in.repos, o.path)
		if r == nil || o.path != r.prefix+core.HumPolicyFile {
			continue
		}
		if sameContent(o.baseState(), o.state()) {
			// The draft's copy is its base (Resolve take=target, say):
			// the draft does not change the file, and the merge lands
			// main's copy, whose policy is already the current one
			// (mergePolicy.lands). Compiling the draft's copy would write an
			// older policy back.
			continue
		}
		var np *core.HumPolicy
		if o.newBlob != nil {
			b, _, err := s.contentOf(ctx, s.pool, *o.newBlob)
			if err != nil {
				return nil, reclaimedAt(err, o.path, draftVersion(in.d.id, in.d.rev), draftNext(in.d.id, o.path)...)
			}
			p, err := PolicyParser{}.Parse(r.prefix, b, s.levels)
			if err != nil {
				return nil, err
			}
			if p.Default != nil || len(p.Rules) > 0 {
				np = &p
			}
		}
		var cur *core.HumPolicy
		if p, ok := e.repos[r.id]; ok {
			cur = &p
		}
		if samePolicy(cur, np) {
			continue // formatting only (13.3): no admin, nothing written
		}
		if !hasOp(c, core.OpAdmin) {
			return nil, withDetails(cerrf(apierr.OpForbidden, "changing %s needs an admin key", o.path),
				&core.PathForbiddenDetails{Path: o.path, Need: core.OpAdmin, KeyID: c.KeyID, KeyPaths: c.Paths, KeyOps: c.Ops})
		}
		ch := policyChange{repo: *r, next: np, fileSum: o.newBlob}
		if cur != nil {
			for _, rr := range cur.Rules {
				ch.prevPfx = append(ch.prevPfx, rr.Prefix)
			}
		}
		if np == nil {
			delete(next, r.id)
		} else {
			next[r.id] = *np
			ch.ruleRows = len(np.Rules)
		}
		mp.changes = append(mp.changes, ch)
	}
	if len(mp.changes) == 0 {
		return mp, nil
	}
	ids := slices.Sorted(maps.Keys(next))
	ps := make([]core.HumPolicy, 0, len(ids))
	for _, id := range ids {
		ps = append(ps, next[id])
	}
	if mp.after, err = policy.Compile(s.levels, mp.pv, ps); err != nil {
		return nil, err
	}
	slices.SortFunc(mp.changes, func(a, b policyChange) int { return cmpStr(a.repo.prefix, b.repo.prefix) })
	for i := range mp.changes {
		mp.changes[i].diff(mp.before, mp.after)
	}
	return mp, nil
}

func cmpStr(a, b string) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

// diff is step 5 of 4.2: every prefix named by the old or the new rules,
// and the repo root, judged under both snapshots. The .hum/ directory is
// judged by the level of the policy file itself (D43 Q2: the policy and
// merge files are at the highest level the policy names), so that their
// history is backfilled too.
func (ch *policyChange) diff(before, after core.PolicySnapshot) {
	set := map[string]bool{ch.repo.prefix: true}
	for _, p := range ch.prevPfx {
		set[p] = true
	}
	if ch.next != nil {
		for _, r := range ch.next.Rules {
			set[r.Prefix] = true
		}
	}
	for _, p := range slices.Sorted(maps.Keys(set)) {
		from, to := before.LevelOf(p), after.LevelOf(p)
		if from != to {
			ch.levels = append(ch.levels, levelChange{prefix: p, from: from, to: to})
		}
		ba, bl := before.AgentRule(p)
		aa, al := after.AgentRule(p)
		if from != to || ba != aa || !maps.Equal(bl, al) {
			ch.touched = append(ch.touched, p)
		}
	}
	hum := ch.repo.prefix + ".hum/"
	file := ch.repo.prefix + core.HumPolicyFile
	if from, to := before.LevelOf(file), after.LevelOf(file); from != to && !set[hum] {
		ch.levels = append(ch.levels, levelChange{prefix: hum, from: from, to: to})
		ch.touched = append(ch.touched, hum)
		slices.SortFunc(ch.levels, func(a, b levelChange) int { return cmpStr(a.prefix, b.prefix) })
		slices.Sort(ch.touched)
	}
}

// samePolicy reports whether two policies compile to the same decisions'
// inputs: the same repo default and the same rules, in any order (prefixes
// are unique within a file). nil is no policy.
func samePolicy(a, b *core.HumPolicy) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	if !sameLevel(a.Default, b.Default) || len(a.Rules) != len(b.Rules) {
		return false
	}
	byPfx := make(map[string]core.PolicyRule, len(a.Rules))
	for _, r := range a.Rules {
		byPfx[r.Prefix] = r
	}
	for _, r := range b.Rules {
		o, ok := byPfx[r.Prefix]
		if !ok || !sameLevel(o.Level, r.Level) || o.AgentRead != r.AgentRead || !maps.Equal(o.AgentLabels, r.AgentLabels) {
			return false
		}
	}
	return true
}

func sameLevel(a, b *core.Level) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

// lands is the check, on every attempt of the merge loop, that the
// policy file each repo ends up with is the one preparePolicy decided on.
// A repo whose policy the merge changes must land exactly the file that
// was compiled (writePolicy writes that compile); any other repo must land
// the draft's copy (which compiled to the current policy) or main's
// (whose policy is the current one). The file's strategy is none
// (pathStrategy) and preparePolicy skips a copy equal to its base, so this
// holds; were it not to, the tables would be written from, or left behind,
// a file other than main's, so the merge is refused with REF_MOVED and its
// retry decides again.
func (mp *mergePolicy) lands(repos []repoRow, ds []decision, attempt int, h int64) error {
	for _, x := range ds {
		r := repoOf(repos, x.path)
		if r == nil || x.path != r.prefix+core.HumPolicyFile || x.conflict != nil {
			continue
		}
		ok := sameContent(x.out, x.mine) || sameContent(x.out, x.cur)
		for _, ch := range mp.changes {
			if ch.repo.id == r.id {
				var want fileState
				if ch.fileSum != nil {
					want = fileState{exists: true, blob: *ch.fileSum}
				}
				ok = sameContent(x.out, want)
			}
		}
		if !ok {
			return withDetails(cerrf(apierr.RefMoved, "%s on main changed during the merge; merge again with the same idempotency key", x.path),
				&core.RefMovedDetails{Ref: "main", Attempts: attempt, HeadSeq: h})
		}
	}
	return nil
}

// policyMoved is step 6 of 4.2: inside the merge transaction, after the
// CAS on refs, policy_head must still be what the precheck read. Policy
// changes only in merges, which pass the same CAS first, so a merge that
// changed it has committed by now and this read sees it.
func policyMoved(ctx context.Context, tx q, pv int64) (bool, error) {
	var v int64
	if err := tx.QueryRow(ctx, `SELECT version FROM policy_head WHERE one`).Scan(&v); err != nil {
		return false, internal(err, "read policy head")
	}
	return v != pv, nil
}

// writePolicy is steps 7 and 8 of 4.2, in the merge transaction at seq.
func (s *Service) writePolicy(ctx context.Context, tx pgx.Tx, st *txState, c core.Caller, mp *mergePolicy, seq int64, now time.Time) error {
	if mp == nil || len(mp.changes) == 0 {
		return nil
	}
	for _, ch := range mp.changes {
		var dl *int16
		var sum []byte
		if ch.next != nil && ch.next.Default != nil {
			v := int16(*ch.next.Default)
			dl = &v
		}
		if ch.fileSum != nil {
			sum = ch.fileSum[:]
		}
		if _, err := tx.Exec(ctx, `INSERT INTO policy_sets (repo_id, source_seq, default_level, rule_count, file_sha256, created_at)
		  VALUES ($1, $2, $3, $4, $5, $6)`, ch.repo.id, seq, dl, ch.ruleRows, sum, now); err != nil {
			return internal(err, "write policy set")
		}
		if ch.next != nil {
			for i, r := range ch.next.Rules {
				var l *int16
				if r.Level != nil {
					v := int16(*r.Level)
					l = &v
				}
				var labels []byte
				if len(r.AgentLabels) > 0 {
					b, err := json.Marshal(r.AgentLabels)
					if err != nil {
						return internal(err, "encode agent labels")
					}
					labels = b
				}
				if _, err := tx.Exec(ctx, `INSERT INTO policy_rules (repo_id, source_seq, ord, prefix, level, agent_read, agent_labels)
				  VALUES ($1, $2, $3, $4, $5, $6, $7::jsonb)`, ch.repo.id, seq, i, r.Prefix, l, int16(r.AgentRead), labels); err != nil {
					return internal(err, "write policy rule")
				}
			}
		}
		for _, lc := range ch.levels {
			if _, err := tx.Exec(ctx, `UPDATE reclassify_jobs SET state = 4, finished_at = $2 WHERE prefix = $1 AND state IN (1, 2)`,
				lc.prefix, now); err != nil {
				return internal(err, "supersede reclassify jobs")
			}
			if _, err := tx.Exec(ctx, `INSERT INTO reclassify_jobs (job_id, prefix, from_level, to_level, source_seq, state, created_at)
			  VALUES ($1, $2, $3, $4, $5, 1, $6)`, s.ids.New("j"), lc.prefix, int16(lc.from), int16(lc.to), seq, now); err != nil {
				return internal(err, "create reclassify job")
			}
		}
		prefixes := append([]string{}, ch.touched...)
		if err := s.emit(ctx, tx, st, c, now, outboxEvent{typ: core.EventPolicyChanged, refID: mainRefID, seq: seq, paths: prefixes,
			payload: map[string]any{"repo": ch.repo.name, "source_seq": seq, "changed_prefixes": prefixes}}); err != nil {
			return err
		}
		// No prefix names in the audit detail (like retention.prune, 13.11).
		a := auditFor(c, now, "policy.change", ch.repo.prefix+core.HumPolicyFile, nil)
		a.Detail = map[string]any{"repo": ch.repo.name, "source_seq": seq, "changed_prefixes": len(ch.touched),
			"reclassify_jobs": len(ch.levels), "removed": ch.next == nil, "main": "main@" + strconv.FormatInt(seq, 10)}
		if _, err := appendAudit(ctx, tx, a); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(ctx, `UPDATE policy_head SET version = $1, updated_at = $2 WHERE one`, seq, now); err != nil {
		return internal(err, "move policy head")
	}
	return nil
}
