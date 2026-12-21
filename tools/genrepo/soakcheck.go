package main

import (
	"fmt"
	"sort"
	"strings"
)

// The checks in this file look only at the outcome log and what the client
// read back; they need no server access, so tests can feed them broken logs.

// checkKeys: every merge key appears exactly once in the log and ended in
// the outcome its writer expected (a version, "unchanged", or for the
// intentional half of a conflict pair, MERGE_CONFLICT). An error after all
// retries is a key without an outcome.
func checkKeys(outs []Outcome) Check {
	c := Check{ID: "20.a.keys", Name: "every idempotency key has exactly one outcome", Via: "client"}
	seen := map[string]int{}
	var bad []string
	counts := map[string]int{}
	for _, o := range outs {
		seen[o.Key]++
		counts[o.Result]++
		switch {
		case o.Key == "":
			bad = append(bad, fmt.Sprintf("%s %s: no key", o.Writer, o.Kind))
		case o.Result == resError:
			bad = append(bad, fmt.Sprintf("%s: no outcome, %s failed: %s %s", o.Key, o.Step, o.Code, o.Error))
		case o.Result != o.Expect:
			bad = append(bad, fmt.Sprintf("%s (%s, draft %s): expected %s, got %s seq %d %s", o.Key, o.Kind, o.Draft, o.Expect, o.Result, o.Seq, o.Code))
		case o.Result == resConflict && !o.Intentional:
			bad = append(bad, fmt.Sprintf("%s: unintended conflict on %s", o.Key, o.Path))
		}
	}
	for k, n := range seen {
		if n > 1 && k != "" {
			bad = append(bad, fmt.Sprintf("%s: %d outcomes", k, n))
		}
	}
	sort.Strings(bad)
	c.Detail = fmt.Sprintf("%d keys: %d new versions, %d unchanged, %d intentional conflicts, %d errors",
		len(seen), counts[resMerged], counts[resUnchanged], counts[resConflict], counts[resError])
	c.Status = Pass
	if len(outs) == 0 {
		c.Status, c.Detail = Fail, "no outcomes logged"
	}
	if len(bad) > 0 {
		c.Status, c.Evidence = Fail, evidence(bad, 20)
		c.Detail += fmt.Sprintf("; %d problem(s)", len(bad))
	}
	return c
}

// checkSeqClaims: no version number is reported as new by two merges.
func checkSeqClaims(outs []Outcome) Check {
	c := Check{ID: "20.a.seq", Name: "no version claimed by two merges", Via: "client", Status: Pass}
	by := map[int64][]string{}
	for _, o := range outs {
		if o.Result == resMerged {
			by[o.Seq] = append(by[o.Seq], o.Key)
		}
	}
	var bad []string
	for seq, keys := range by {
		if len(keys) > 1 || seq <= 0 {
			bad = append(bad, fmt.Sprintf("seq %d: %s", seq, strings.Join(keys, ", ")))
		}
	}
	sort.Strings(bad)
	c.Detail = fmt.Sprintf("%d distinct versions from %d merges", len(by), countResult(outs, resMerged))
	if len(bad) > 0 {
		c.Status, c.Evidence = Fail, evidence(bad, 20)
	}
	return c
}

// checkContiguous: the versions this run made are exactly start+1..end,
// one per non-unchanged merge. Valid when nothing else writes to the server
// during the run.
func checkContiguous(outs []Outcome, start, end int64) Check {
	c := Check{ID: "20.b.client", Name: "versions start+1..end are exactly this run's merges", Via: "client", Status: Pass}
	got := map[int64]bool{}
	for _, o := range outs {
		if o.Result == resMerged {
			got[o.Seq] = true
		}
	}
	var bad []string
	for s := start + 1; s <= end; s++ {
		if !got[s] {
			bad = append(bad, fmt.Sprintf("seq %d: no merge of this run reported it", s))
		}
	}
	for s := range got {
		if s <= start || s > end {
			bad = append(bad, fmt.Sprintf("seq %d reported, outside %d..%d", s, start+1, end))
		}
	}
	merged := countResult(outs, resMerged)
	if int64(merged) != end-start {
		bad = append(bad, fmt.Sprintf("%d non-unchanged merges but head moved %d -> %d (%d versions)", merged, start, end, end-start))
	}
	sort.Strings(bad)
	c.Detail = fmt.Sprintf("head %d -> %d, %d merges made new versions", start, end, merged)
	if len(bad) > 0 {
		c.Status, c.Evidence = Fail, evidence(bad, 20)
	}
	return c
}

// checkUnchanged: every write whose content equalled the draft's view came
// back unchanged with a version number that already existed, and none of
// them was reported as a new version.
func checkUnchanged(outs []Outcome, start, end int64) Check {
	c := Check{ID: "20.f.client", Name: "content-equal writes return unchanged: true and make no version", Via: "client", Status: Pass}
	n := 0
	var bad []string
	for _, o := range outs {
		if o.Expect != resUnchanged {
			if o.Result == resUnchanged {
				bad = append(bad, fmt.Sprintf("%s (%s): a real change came back unchanged at seq %d", o.Key, o.Kind, o.Seq))
			}
			continue
		}
		n++
		switch {
		case o.Result == resMerged:
			bad = append(bad, fmt.Sprintf("%s: made version %d", o.Key, o.Seq))
		case o.Result != resUnchanged:
			bad = append(bad, fmt.Sprintf("%s: %s %s %s", o.Key, o.Result, o.Code, o.Error))
		case o.Seq < start || o.Seq > end:
			bad = append(bad, fmt.Sprintf("%s: unchanged at seq %d, outside %d..%d", o.Key, o.Seq, start, end))
		}
	}
	c.Detail = fmt.Sprintf("%d content-equal writes", n)
	if n == 0 {
		c.Status, c.Detail = Skipped, "no content-equal writes ran (--unchanged-writers 0)"
	}
	if len(bad) > 0 {
		c.Status, c.Evidence = Fail, evidence(bad, 20)
	}
	return c
}

// checkAppendLines: every appended token whose merge made a version is in
// the append files exactly once; tokens of failed appends are absent.
func checkAppendLines(outs []Outcome, content map[string]string) Check {
	c := Check{ID: "20.d", Name: "every appended line is present exactly once", Via: "client", Status: Pass}
	count := map[string]int{}
	for _, txt := range content {
		for _, line := range strings.Split(txt, "\n") {
			if f := strings.Fields(line); len(f) >= 2 && f[0] == "-" {
				count[f[1]]++
			}
		}
	}
	var bad []string
	n := 0
	logged := map[string]bool{}
	for _, o := range outs {
		if o.Kind != "append" || o.Line == "" {
			continue
		}
		logged[o.Line] = true
		got := count[o.Line]
		switch o.Result {
		case resMerged:
			n++
			if got != 1 {
				bad = append(bad, fmt.Sprintf("%s (seq %d, %s): present %d times", o.Line, o.Seq, o.Path, got))
			}
		case resError:
			if got != 0 {
				bad = append(bad, fmt.Sprintf("%s: append failed (%s %s) but present %d times", o.Line, o.Step, o.Code, got))
			}
		default:
			bad = append(bad, fmt.Sprintf("%s: append came back %s", o.Line, o.Result))
		}
	}
	for tok, k := range count {
		if !logged[tok] {
			bad = append(bad, fmt.Sprintf("%s: present %d times but never logged", tok, k))
		}
	}
	sort.Strings(bad)
	c.Detail = fmt.Sprintf("%d appended lines checked in %d files", n, len(content))
	if n == 0 {
		c.Status, c.Detail = Skipped, "no appends merged (--appenders 0?)"
	}
	if len(bad) > 0 {
		c.Status, c.Evidence = Fail, evidence(bad, 20)
	}
	return c
}

func countResult(outs []Outcome, r string) int {
	n := 0
	for _, o := range outs {
		if o.Result == r {
			n++
		}
	}
	return n
}
