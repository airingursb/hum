package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/airingursb/hum/internal/client"
	"github.com/airingursb/hum/internal/core"
	"github.com/airingursb/hum/internal/core/pgcore"
)

// Checks that ask the server. Each first tries the HTTP route; where the
// route is missing (another person owns it) it falls back to PostgreSQL
// when --pg-dsn is given, and is SKIPPED otherwise, with the reason.

func (s *soakRun) checks(ctx context.Context, d *soakData) []Check {
	ctx = context.WithoutCancel(ctx) // finish checking even after Ctrl-C
	outs := d.outcomes
	checks := []Check{checkDuration(d.WriteSeconds), checkKeys(outs), checkSeqClaims(outs), s.checkReplay(ctx, outs)}

	var pool *pgxpool.Pool
	pgWhy := "no --pg-dsn given"
	if s.o.pgDSN != "" {
		p, err := pgxpool.New(ctx, s.o.pgDSN)
		if err == nil {
			err = p.Ping(ctx)
		}
		if err != nil {
			pgWhy = "--pg-dsn: " + err.Error()
			if p != nil {
				p.Close()
			}
		} else {
			pool = p
			defer pool.Close()
		}
	}
	pg := &pgChecks{pool: pool, why: pgWhy, repo: s.o.repo, dir: s.o.dir, keepVersions: s.o.keepVersions}

	checks = append(checks, pg.keys(ctx, outs))
	checks = append(checks, checkContiguous(outs, d.StartHead, d.EndHead), s.checkChangesets(ctx, pg, outs, d))
	checks = append(checks, s.checkConflicted(ctx, pg, outs, d))
	checks = append(checks, checkAppendLines(outs, d.appendContent))
	checks = append(checks, s.checkAudit(ctx, pg))
	checks = append(checks, checkUnchanged(outs, d.StartHead, d.EndHead), pg.unchanged(ctx, outs))
	checks = append(checks, pg.rules(ctx))
	return checks
}

// soakAcceptance is how long row 20 says the writers must run.
const soakAcceptance = 30 * time.Minute

// checkDuration: the writers ran for the whole of row 20's 30 minutes. A
// shorter run (a smaller --duration, or Ctrl-C) is SKIPPED, which fails the
// report unless --allow-skip.
func checkDuration(writeSeconds float64) Check {
	c := Check{ID: "20.duration", Name: "writers ran for at least 30 minutes", Via: "client", Status: Pass}
	ran := time.Duration(writeSeconds * float64(time.Second)).Truncate(time.Second)
	c.Detail = fmt.Sprintf("writers ran %s", ran)
	if writeSeconds < soakAcceptance.Seconds() {
		c.Status = Skipped
		c.Detail = fmt.Sprintf("writers ran %s; row 20 needs %s (--duration 30m)", ran, soakAcceptance)
	}
	return c
}

// checkReplay re-sends a sample of merges with their original keys: each
// must come back with Idempotent-Replayed: true and the same body.
func (s *soakRun) checkReplay(ctx context.Context, outs []Outcome) Check {
	c := Check{ID: "20.a.replay", Name: "replaying a merge key returns Idempotent-Replayed: true and the same body", Via: "http", Status: Pass}
	var pool []Outcome
	for _, o := range outs {
		if o.Result != resError && o.Draft != "" && len(o.respBytes) > 0 {
			pool = append(pool, o)
		}
	}
	// A fixed share of each result kind, then random.
	sample := pickSample(pool, s.o.replaySample)
	var bad []string
	for _, o := range sample {
		body, _ := json.Marshal(client.MergeRequest{Rev: o.Rev})
		r, err := s.k.raw(ctx, http.MethodPost, "/drafts/"+url.PathEscape(o.Draft)+"/merge", nil, body, o.Key)
		if err != nil {
			bad = append(bad, fmt.Sprintf("%s: %v", o.Key, err))
			continue
		}
		got := r.Body
		if o.Result == resConflict {
			var env struct {
				Error json.RawMessage `json:"error"`
			}
			_ = json.Unmarshal(r.Body, &env)
			got = env.Error
		}
		switch {
		case r.Header.Get("Idempotent-Replayed") != "true":
			bad = append(bad, fmt.Sprintf("%s: HTTP %d without Idempotent-Replayed: true: %s", o.Key, r.Status, snippet(r.Body)))
		case r.Status != o.Status:
			bad = append(bad, fmt.Sprintf("%s: replay status %d, first %d", o.Key, r.Status, o.Status))
		case !bytes.Equal(got, o.respBytes):
			bad = append(bad, fmt.Sprintf("%s: replay body differs: first %s, replay %s", o.Key, snippet(o.respBytes), snippet(got)))
		}
	}
	c.Detail = fmt.Sprintf("%d of %d keys replayed", len(sample), len(pool))
	if len(sample) == 0 {
		c.Status, c.Detail = Skipped, "nothing to replay (--replay-sample 0 or no merges)"
	}
	if len(bad) > 0 {
		c.Status, c.Evidence = Fail, evidence(bad, 20)
	}
	return c
}

// pickSample takes up to n outcomes, making sure each result kind that
// exists is represented.
func pickSample(pool []Outcome, n int) []Outcome {
	if n <= 0 || len(pool) == 0 {
		return nil
	}
	if n >= len(pool) {
		return pool
	}
	chosen := map[int]bool{}
	var out []Outcome
	for _, res := range []string{resMerged, resUnchanged, resConflict} {
		for i, o := range pool {
			if o.Result == res && !chosen[i] {
				chosen[i] = true
				out = append(out, o)
				break
			}
		}
	}
	for len(out) < n {
		i := randInt(len(pool))
		if !chosen[i] {
			chosen[i] = true
			out = append(out, pool[i])
		}
	}
	return out
}

func snippet(b []byte) string {
	if len(b) > 300 {
		return string(b[:300]) + "..."
	}
	return string(b)
}

// checkChangesets: main's versions are contiguous 1..head on the server, and
// the changesets of this run's window are exactly this run's merges.
func (s *soakRun) checkChangesets(ctx context.Context, pg *pgChecks, outs []Outcome, d *soakData) Check {
	c := Check{ID: "20.b.server", Name: "main versions contiguous 1..head; window changesets match the merges", Status: Pass}
	if d.EndHead > 0 {
		r, err := s.k.raw(ctx, http.MethodGet, "/changesets/"+strconv.FormatInt(d.EndHead, 10), nil, nil, "")
		switch {
		case err != nil:
			c.Status, c.Via, c.Detail = Fail, "http", "GET /changesets: "+err.Error()
			return c
		case !routeMissing(r):
			return s.changesetsHTTP(ctx, c, outs, d)
		}
	}
	return pg.changesets(ctx, c, outs, d.StartHead, d.EndHead, "GET /changesets/{seq} is not served")
}

// changesetsHTTP walks 1..end with GET /changesets/{seq}.
func (s *soakRun) changesetsHTTP(ctx context.Context, c Check, outs []Outcome, d *soakData) Check {
	c.Via = "http"
	want := mergedDrafts(outs)
	var mu sync.Mutex
	var bad []string
	seqs := make(chan int64)
	var wg sync.WaitGroup
	for w := 0; w < 8; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for seq := range seqs {
				cs, err := s.k.c.Changeset(ctx, seq, "")
				mu.Lock()
				switch {
				case err != nil:
					bad = append(bad, fmt.Sprintf("seq %d: %v", seq, err))
				case cs.Seq != seq:
					bad = append(bad, fmt.Sprintf("seq %d: answered seq %d", seq, cs.Seq))
				case seq > d.StartHead:
					draft := ""
					if cs.DraftID != nil {
						draft = *cs.DraftID
					}
					if want[draft] != seq {
						bad = append(bad, fmt.Sprintf("seq %d: draft %q, this run merged it at %d", seq, draft, want[draft]))
					}
				}
				mu.Unlock()
			}
		}()
	}
	for seq := int64(1); seq <= d.EndHead; seq++ {
		seqs <- seq
	}
	close(seqs)
	wg.Wait()
	c.Detail = fmt.Sprintf("read changesets 1..%d", d.EndHead)
	if len(bad) > 0 {
		sort.Strings(bad)
		c.Status, c.Evidence = Fail, evidence(bad, 20)
	}
	return c
}

// mergedDrafts maps draft id -> new version for merges that made one.
func mergedDrafts(outs []Outcome) map[string]int64 {
	m := map[string]int64{}
	for _, o := range outs {
		if o.Result == resMerged {
			m[o.Draft] = o.Seq
		}
	}
	return m
}

// opened is the set of drafts this run opened, from its outcomes.
func opened(outs []Outcome) map[string]bool {
	m := map[string]bool{}
	for _, o := range outs {
		if o.Draft != "" {
			m[o.Draft] = true
		}
	}
	return m
}

// checkConflicted: no draft is left conflicted except the intentional ones.
func (s *soakRun) checkConflicted(ctx context.Context, pg *pgChecks, outs []Outcome, d *soakData) Check {
	c := Check{ID: "20.c", Name: "no draft left conflicted except the intentional ones", Status: Pass}
	intentional := map[string]bool{}
	for _, id := range d.Intentional {
		intentional[id] = true
	}
	q := url.Values{"state": {"conflicted"}, "prefix": {"/" + s.o.repo + "/"}, "limit": {"1000"}}
	r, err := s.k.raw(ctx, http.MethodGet, "/drafts", q, nil, "")
	if err != nil {
		c.Status, c.Via, c.Detail = Fail, "http", "GET /drafts: "+err.Error()
		return c
	}
	if !routeMissing(r) {
		c.Via = "http"
		var found []string
		for {
			if r.Status != http.StatusOK {
				c.Status, c.Detail = Fail, fmt.Sprintf("GET /drafts: HTTP %d %s", r.Status, snippet(r.Body))
				return c
			}
			var page struct {
				Drafts []struct {
					DraftID string `json:"draft_id"`
					State   string `json:"state"`
				} `json:"drafts"`
				NextCursor *string `json:"next_cursor"`
			}
			if err := json.Unmarshal(r.Body, &page); err != nil {
				c.Status, c.Detail = Fail, "GET /drafts: "+err.Error()
				return c
			}
			for _, dr := range page.Drafts {
				found = append(found, dr.DraftID)
			}
			if page.NextCursor == nil || *page.NextCursor == "" {
				break
			}
			q.Set("cursor", *page.NextCursor)
			if r, err = s.k.raw(ctx, http.MethodGet, "/drafts", q, nil, ""); err != nil {
				c.Status, c.Detail = Fail, "GET /drafts: "+err.Error()
				return c
			}
		}
		return conflictedVerdict(c, found, intentional, opened(outs))
	}
	if pg.pool != nil {
		c.Via = "pg"
		ids, err := pg.conflictedDrafts(ctx)
		if err != nil {
			c.Status, c.Detail = Fail, err.Error()
			return c
		}
		return conflictedVerdict(c, ids, intentional, opened(outs))
	}
	// Neither the route nor PG: ask about each draft this run opened.
	c.Via = "http"
	var found []string
	var mu sync.Mutex
	drafts := make(chan string)
	var wg sync.WaitGroup
	var errs []string
	for w := 0; w < 8; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for id := range drafts {
				dr, err := s.k.c.GetDraft(ctx, id)
				mu.Lock()
				if err != nil {
					errs = append(errs, fmt.Sprintf("%s: %v", id, err))
				} else if dr.State == "conflicted" {
					found = append(found, id)
				}
				mu.Unlock()
			}
		}()
	}
	for _, o := range outs {
		if o.Draft != "" {
			drafts <- o.Draft
		}
	}
	close(drafts)
	wg.Wait()
	c = conflictedVerdict(c, found, intentional, nil)
	c.Detail += " (GET /drafts?state= is not served and no --pg-dsn: only drafts this run opened were checked, one by one)"
	if len(errs) > 0 {
		c.Status, c.Evidence = Fail, evidence(append(c.Evidence, errs...), 20)
	}
	return c
}

// conflictedVerdict judges the conflicted drafts found. ours is the set of
// drafts this run opened; nil means all of found are ours. A draft some
// earlier run left on the same repo is counted in the detail, not failed:
// that run already reported it.
func conflictedVerdict(c Check, found []string, intentional, ours map[string]bool) Check {
	var bad []string
	seen := map[string]bool{}
	earlier := 0
	for _, id := range found {
		if ours != nil && !ours[id] {
			earlier++
			continue
		}
		seen[id] = true
		if !intentional[id] {
			bad = append(bad, id+": conflicted, not an intentional conflict")
		}
	}
	missing := 0
	for id := range intentional {
		if !seen[id] {
			missing++
		}
	}
	c.Detail = fmt.Sprintf("%d conflicted drafts, %d intentional", len(seen), len(intentional))
	if earlier > 0 {
		c.Detail += fmt.Sprintf("; %d more left by earlier runs on this repo, not counted", earlier)
	}
	if missing > 0 {
		c.Detail += fmt.Sprintf(" (%d intentional ones are no longer conflicted: expired or resolved)", missing)
	}
	if len(bad) > 0 {
		sort.Strings(bad)
		c.Status, c.Evidence = Fail, evidence(bad, 20)
	}
	return c
}

// checkAudit: the audit chain (and changeset chains) verify.
func (s *soakRun) checkAudit(ctx context.Context, pg *pgChecks) Check {
	c := Check{ID: "20.e", Name: "audit chain verifies", Status: Pass}
	r, err := s.k.raw(ctx, http.MethodPost, "/audit:verify", nil, []byte("{}"), "")
	if err != nil {
		c.Status, c.Via, c.Detail = Fail, "http", "POST /audit:verify: "+err.Error()
		return c
	}
	if !routeMissing(r) {
		c.Via = "http"
		var rep struct {
			OK           bool            `json:"ok"`
			AuditChecked int64           `json:"audit_checked"`
			FirstFailure json.RawMessage `json:"first_failure"`
		}
		if r.Status != http.StatusOK || json.Unmarshal(r.Body, &rep) != nil {
			c.Status, c.Detail = Fail, fmt.Sprintf("POST /audit:verify: HTTP %d %s", r.Status, snippet(r.Body))
			return c
		}
		c.Detail = fmt.Sprintf("%d audit entries checked", rep.AuditChecked)
		if !rep.OK {
			c.Status, c.Evidence = Fail, []string{string(rep.FirstFailure)}
		}
		return c
	}
	if pg.pool == nil {
		c.Status, c.Via, c.Detail = Skipped, "http", "POST /audit:verify is not served and "+pg.why
		return c
	}
	c.Via = "pg"
	svc, err := pgcore.New(pgcore.Config{Pool: pg.pool})
	if err == nil {
		var caller core.Caller
		if caller, err = svc.Authenticate(ctx, s.k.key); err == nil {
			var rep core.VerifyReport
			if rep, err = svc.VerifyAudit(ctx, caller, core.VerifyOptions{}); err == nil {
				c.Detail = fmt.Sprintf("POST /audit:verify is not served; core.VerifyAudit over --pg-dsn: %d audit entries", rep.AuditChecked)
				for _, l := range rep.Lines {
					c.Detail += fmt.Sprintf(", line %s %d changesets", l.Ref, l.Checked)
				}
				if !rep.OK {
					f := rep.FirstFailure
					c.Status = Fail
					if f != nil {
						c.Evidence = []string{fmt.Sprintf("%s #%d %s: %s", f.Chain, f.ID, f.Action, f.Problem)}
					}
				}
				return c
			}
		}
	}
	c.Status, c.Detail = Fail, "core.VerifyAudit: "+err.Error()
	return c
}
