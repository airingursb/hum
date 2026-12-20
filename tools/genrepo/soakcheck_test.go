package main

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"testing"
)

// goodLog is a consistent run that started at head 10: setup, four merges
// (one append), an unchanged write and an intentional conflict.
func goodLog() ([]Outcome, map[string]string) {
	outs := []Outcome{
		{Key: "k1", Kind: "setup", Draft: "d1", Expect: resMerged, Result: resMerged, Seq: 11},
		{Key: "k2", Kind: "json", Draft: "d2", Expect: resMerged, Result: resMerged, Seq: 12},
		{Key: "k3", Kind: "append", Draft: "d3", Expect: resMerged, Result: resMerged, Seq: 13, Line: "t-1", Path: "/r/log/a.md"},
		{Key: "k4", Kind: "unchanged", Draft: "d4", Expect: resUnchanged, Result: resUnchanged, Seq: 13},
		{Key: "k5", Kind: "conflict-a", Draft: "d5", Expect: resMerged, Result: resMerged, Seq: 14},
		{Key: "k6", Kind: "conflict-b", Draft: "d6", Expect: resConflict, Result: resConflict, Intentional: true, Code: "MERGE_CONFLICT"},
	}
	files := map[string]string{"/r/log/a.md": "# Log\n\n- t-1 river stone\n"}
	return outs, files
}

func status(c Check) string { return c.Status + " " + c.Detail + " " + strings.Join(c.Evidence, "; ") }

func TestChecksPassOnGoodLog(t *testing.T) {
	outs, files := goodLog()
	for _, c := range []Check{checkKeys(outs), checkSeqClaims(outs), checkContiguous(outs, 10, 14),
		checkUnchanged(outs, 10, 14), checkAppendLines(outs, files)} {
		if c.Status != Pass {
			t.Errorf("%s: %s", c.ID, status(c))
		}
	}
}

// Each mutation breaks one property; the matching check must fail. This is
// the "inject a broken outcome and watch the check catch it" test.
func TestChecksCatchInjectedFaults(t *testing.T) {
	cases := []struct {
		name    string
		breakIt func(outs []Outcome, files map[string]string) ([]Outcome, map[string]string)
		check   func(outs []Outcome, files map[string]string) Check
	}{
		{"duplicate outcome for one key", func(o []Outcome, f map[string]string) ([]Outcome, map[string]string) {
			return append(o, o[1]), f
		}, func(o []Outcome, _ map[string]string) Check { return checkKeys(o) }},
		{"key with no outcome (error after retries)", func(o []Outcome, f map[string]string) ([]Outcome, map[string]string) {
			return append(o, Outcome{Key: "k7", Expect: resMerged, Result: resError, Step: "merge", Code: "UNAVAILABLE"}), f
		}, func(o []Outcome, _ map[string]string) Check { return checkKeys(o) }},
		{"unintended conflict", func(o []Outcome, f map[string]string) ([]Outcome, map[string]string) {
			o[1].Result, o[1].Seq = resConflict, 0
			return o, f
		}, func(o []Outcome, _ map[string]string) Check { return checkKeys(o) }},
		{"intentional conflict merged instead", func(o []Outcome, f map[string]string) ([]Outcome, map[string]string) {
			o[5].Result, o[5].Seq = resMerged, 15
			return o, f
		}, func(o []Outcome, _ map[string]string) Check { return checkKeys(o) }},
		{"one version claimed twice", func(o []Outcome, f map[string]string) ([]Outcome, map[string]string) {
			o[2].Seq = 12
			return o, f
		}, func(o []Outcome, _ map[string]string) Check { return checkSeqClaims(o) }},
		{"gap in versions", func(o []Outcome, f map[string]string) ([]Outcome, map[string]string) {
			o[4].Seq = 15
			return o, f
		}, func(o []Outcome, _ map[string]string) Check { return checkContiguous(o, 10, 14) }},
		{"head moved more than the merges", func(o []Outcome, f map[string]string) ([]Outcome, map[string]string) {
			return o, f
		}, func(o []Outcome, _ map[string]string) Check { return checkContiguous(o, 10, 15) }},
		{"unchanged write made a version", func(o []Outcome, f map[string]string) ([]Outcome, map[string]string) {
			o[3].Result, o[3].Seq = resMerged, 15
			return o, f
		}, func(o []Outcome, _ map[string]string) Check { return checkUnchanged(o, 10, 15) }},
		{"real change came back unchanged", func(o []Outcome, f map[string]string) ([]Outcome, map[string]string) {
			o[1].Result = resUnchanged
			return o, f
		}, func(o []Outcome, _ map[string]string) Check { return checkUnchanged(o, 10, 14) }},
		{"appended line lost", func(o []Outcome, f map[string]string) ([]Outcome, map[string]string) {
			f["/r/log/a.md"] = "# Log\n\n"
			return o, f
		}, func(o []Outcome, f map[string]string) Check { return checkAppendLines(o, f) }},
		{"appended line doubled", func(o []Outcome, f map[string]string) ([]Outcome, map[string]string) {
			f["/r/log/a.md"] += "- t-1 river stone\n"
			return o, f
		}, func(o []Outcome, f map[string]string) Check { return checkAppendLines(o, f) }},
		{"failed append present anyway", func(o []Outcome, f map[string]string) ([]Outcome, map[string]string) {
			o = append(o, Outcome{Key: "k8", Kind: "append", Line: "t-2", Expect: resMerged, Result: resError, Step: "merge"})
			f["/r/log/a.md"] += "- t-2 river stone\n"
			return o, f
		}, func(o []Outcome, f map[string]string) Check { return checkAppendLines(o, f) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			outs, files := goodLog()
			outs, files = tc.breakIt(outs, files)
			if c := tc.check(outs, files); c.Status != Fail {
				t.Fatalf("%s: got %s", c.ID, status(c))
			} else if len(c.Evidence) == 0 {
				t.Fatalf("%s failed without evidence", c.ID)
			}
		})
	}
}

func TestChecksSkipWhenNothingRan(t *testing.T) {
	outs := []Outcome{{Key: "k1", Expect: resMerged, Result: resMerged, Seq: 1}}
	if c := checkUnchanged(outs, 0, 1); c.Status != Skipped {
		t.Fatalf("no unchanged writes: %s", status(c))
	}
	if c := checkAppendLines(outs, nil); c.Status != Skipped {
		t.Fatalf("no appends: %s", status(c))
	}
	if c := checkKeys(nil); c.Status != Fail {
		t.Fatalf("empty log must fail: %s", status(c))
	}
}

func TestEvidenceIsCapped(t *testing.T) {
	var items []string
	for i := 0; i < 30; i++ {
		items = append(items, fmt.Sprint(i))
	}
	got := evidence(items, 20)
	if len(got) != 21 || got[20] != "... and 10 more" {
		t.Fatalf("evidence = %v", got)
	}
}

func TestPickSampleCoversEachResult(t *testing.T) {
	outs, _ := goodLog()
	s := pickSample(outs, 3)
	seen := map[string]bool{}
	for _, o := range s {
		seen[o.Result] = true
	}
	if len(s) != 3 || !seen[resMerged] || !seen[resUnchanged] || !seen[resConflict] {
		t.Fatalf("sample %v", s)
	}
	if len(pickSample(outs, 100)) != len(outs) || pickSample(outs, 0) != nil {
		t.Fatal("bounds")
	}
}

// A rerun on the same repo finds the drafts an earlier run left conflicted;
// only this run's drafts decide the verdict.
func TestConflictedVerdictIgnoresEarlierRuns(t *testing.T) {
	intentional := map[string]bool{"d_a": true}
	ours := map[string]bool{"d_a": true, "d_b": true}
	c := conflictedVerdict(Check{Status: Pass}, []string{"d_old1", "d_a", "d_old2"}, intentional, ours)
	if c.Status != Pass {
		t.Fatalf("earlier runs' drafts failed the check: %+v", c)
	}
	if want := "1 conflicted drafts, 1 intentional; 2 more left by earlier runs on this repo, not counted"; c.Detail != want {
		t.Fatalf("detail %q, want %q", c.Detail, want)
	}
	c = conflictedVerdict(Check{Status: Pass}, []string{"d_a", "d_b"}, intentional, ours)
	if c.Status != Fail || len(c.Evidence) != 1 || !strings.HasPrefix(c.Evidence[0], "d_b:") {
		t.Fatalf("this run's unintended conflict passed: %+v", c)
	}
	c = conflictedVerdict(Check{Status: Pass}, []string{"d_x"}, intentional, nil)
	if c.Status != Fail {
		t.Fatalf("with ours=nil every found draft counts: %+v", c)
	}
}

func TestCheckDuration(t *testing.T) {
	if c := checkDuration(30 * 60); c.Status != Pass {
		t.Fatalf("30m: %+v", c)
	}
	if c := checkDuration(29*60 + 59); c.Status != Skipped || !strings.Contains(c.Detail, "29m59s") {
		t.Fatalf("29m59s: %+v", c)
	}
	if c := checkDuration(4); c.Status != Skipped {
		t.Fatalf("4s: %+v", c)
	}
	if c := checkDuration(soakAcceptance.Seconds() - 0.1); c.Status != Skipped {
		t.Fatalf("just below 30m must not round up to a pass: %+v", c)
	}
}

func TestSoakAcceptanceFlags(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"short", []string{"--acceptance", "--duration", "30s"}, "--acceptance requires"},
		{"just below minimum", []string{"--acceptance", "--duration", "29m59.999999999s"}, "--acceptance requires"},
		{"allow skip", []string{"--acceptance", "--allow-skip"}, "--acceptance requires"},
		// Missing --repo stops these valid flag combinations before any
		// connection or files are created; acceptance must allow them.
		{"minimum", []string{"--acceptance", "--duration", "30m"}, "--repo is required"},
		{"longer", []string{"--acceptance", "--duration", "31m"}, "--repo is required"},
		{"default", []string{"--acceptance"}, "--repo is required"},
		{"quick run", []string{"--duration", "30s", "--allow-skip"}, "--repo is required"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			code := runSoak(context.Background(), tc.args, func(string) string { return "" }, &stdout, &stderr)
			if code != 2 || !strings.Contains(stderr.String(), tc.want) {
				t.Fatalf("exit %d, stderr %q; want exit 2 with %q", code, stderr.String(), tc.want)
			}
		})
	}
	var stdout, stderr bytes.Buffer
	if code := runSoak(context.Background(), []string{"-h"}, func(string) string { return "" }, &stdout, &stderr); code != 2 ||
		!strings.Contains(stderr.String(), "-acceptance") || !strings.Contains(stderr.String(), "default 30m0s") {
		t.Fatalf("help does not document acceptance and the default: exit %d, %s", code, &stderr)
	}
}
