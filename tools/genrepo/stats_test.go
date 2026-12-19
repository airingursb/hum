package main

import (
	"bytes"
	"math"
	"strings"
	"testing"
	"time"
)

func msd(v ...int) []time.Duration {
	out := make([]time.Duration, len(v))
	for i, x := range v {
		out[i] = time.Duration(x) * time.Millisecond
	}
	return out
}

func TestPercentileNearestRank(t *testing.T) {
	var s []time.Duration
	for i := 1; i <= 100; i++ {
		s = append(s, time.Duration(i)*time.Millisecond)
	}
	for _, c := range []struct {
		p    float64
		want int
	}{{50, 50}, {90, 90}, {99, 99}, {100, 100}, {1, 1}, {0.1, 1}} {
		if got := Percentile(s, c.p); got != time.Duration(c.want)*time.Millisecond {
			t.Errorf("p%v of 1..100 = %v, want %dms", c.p, got, c.want)
		}
	}
	// 300 samples: p99 is the 297th, i.e. the 4th largest.
	s = s[:0]
	for i := 1; i <= 300; i++ {
		s = append(s, time.Duration(i)*time.Millisecond)
	}
	if got := Percentile(s, 99); got != 297*time.Millisecond {
		t.Errorf("p99 of 1..300 = %v, want 297ms", got)
	}
	// Small samples round up: p99 of 10 is the largest, p50 the 5th.
	ten := msd(1, 2, 3, 4, 5, 6, 7, 8, 9, 10)
	if Percentile(ten, 99) != 10*time.Millisecond || Percentile(ten, 50) != 5*time.Millisecond {
		t.Errorf("p99/p50 of 1..10 = %v/%v", Percentile(ten, 99), Percentile(ten, 50))
	}
	if Percentile(msd(7), 50) != 7*time.Millisecond {
		t.Error("single sample")
	}
}

func TestSummarize(t *testing.T) {
	s := Summarize(msd(40, 10, 30, 20)) // unsorted on purpose
	want := Summary{Count: 4, MeanMS: 25, P50MS: 20, P90MS: 40, P99MS: 40, MaxMS: 40}
	if s != want {
		t.Fatalf("Summarize = %+v, want %+v", s, want)
	}
	if (Summarize(nil) != Summary{}) {
		t.Fatal("empty input")
	}
	in := msd(3, 1, 2)
	Summarize(in)
	if in[0] != 3*time.Millisecond {
		t.Fatal("Summarize sorted its input in place")
	}
	if got := Summarize([]time.Duration{1500 * time.Microsecond}).P50MS; got != 1.5 {
		t.Fatalf("sub-millisecond precision lost: %v", got)
	}
}

func TestRatio(t *testing.T) {
	if r := Ratio(30, 20); r != 1.5 {
		t.Fatalf("Ratio(30,20) = %v", r)
	}
	if r := Ratio(5, 0); !math.IsInf(r, 1) {
		t.Fatalf("missing baseline must not pass: %v", r)
	}
	if r := Ratio(0, 0); r != 0 {
		t.Fatalf("Ratio(0,0) = %v", r)
	}
}

func TestFlatChecksThreshold(t *testing.T) {
	d := &flatData{Threshold: 1.5,
		Small:         sizeResult{Subdirs: 300, FullListCount: 300, FullListMS: 30, FullListPerEntryMS: 0.1, Write: Summary{Count: 1, P99MS: 10}, ListFirstPage: Summary{Count: 1, P99MS: 4}},
		Large:         sizeResult{Subdirs: 3000, FullListCount: 3000, FullListMS: 450, FullListPerEntryMS: 0.15, Write: Summary{Count: 1, P99MS: 15}, ListFirstPage: Summary{Count: 1, P99MS: 6.1}},
		FullListRatio: 1.5,
	}
	d.WriteRatio = Ratio(15, 10)
	d.ListRatio = Ratio(6.1, 4)
	got := map[string]string{}
	for _, c := range flatChecks(d) {
		got[c.ID] = c.Status
	}
	if got["19.write"] != Pass || got["19.list"] != Fail || got["19.list.full"] != Pass || got["19.errors"] != Pass || got["19.count"] != Pass {
		t.Fatalf("statuses %v: write ratio 1.5 is at the threshold (pass), list 1.525 is over (fail)", got)
	}
	d.Large.FailedWrites = 1
	d.Large.FullListCount = 2999
	for _, c := range flatChecks(d) {
		if (c.ID == "19.errors" || c.ID == "19.count") && c.Status != Fail {
			t.Fatalf("%s should fail: %+v", c.ID, c)
		}
	}
}

func TestFlatFullListingScaling(t *testing.T) {
	for _, tc := range []struct {
		name                   string
		smallCount, largeCount int
		smallMS, largeMS       float64
		want                   string
	}{
		{"linear growth", 300, 3000, 30, 300, Pass},
		{"at threshold", 300, 3000, 30, 450, Pass},
		{"slow full listing despite stable first page", 300, 3000, 30, 480, Fail},
		{"missing small entries", 0, 3000, 30, 300, Fail},
		{"missing large entries", 300, 0, 30, 300, Fail},
		{"missing small timing", 300, 3000, 0, 300, Fail},
		{"missing large timing", 300, 3000, 30, 0, Fail},
		{"both timings missing", 300, 3000, 0, 0, Fail},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := fullListingData(tc.smallCount, tc.largeCount, tc.smallMS, tc.largeMS)
			var full Check
			checks := flatChecks(d)
			for _, c := range checks {
				switch c.ID {
				case "19.list.full":
					full = c
				case "19.list":
					if c.Status != Pass {
						t.Fatalf("stable first-page latency must pass: %+v", c)
					}
				}
			}
			if full.Status != tc.want {
				t.Fatalf("full-list check: %+v, want %s", full, tc.want)
			}
			r := &Report{Checks: checks}
			r.Finish()
			if r.Pass != (tc.want == Pass) {
				t.Fatalf("report pass %v, full-list check %s", r.Pass, tc.want)
			}
		})
	}
}

func fullListingData(smallCount, largeCount int, smallMS, largeMS float64) *flatData {
	d := &flatData{Threshold: 1.5, WriteRatio: 1, ListRatio: 1,
		Small: sizeResult{Subdirs: 300, FullListCount: smallCount, FullListPages: 1, FullListMS: smallMS,
			Write: Summary{Count: 1, P99MS: 10}, ListFirstPage: Summary{Count: 1, P99MS: 4}},
		Large: sizeResult{Subdirs: 3000, FullListCount: largeCount, FullListPages: 3, FullListMS: largeMS,
			Write: Summary{Count: 1, P99MS: 10}, ListFirstPage: Summary{Count: 1, P99MS: 4}},
	}
	if smallCount > 0 {
		d.Small.FullListPerEntryMS = smallMS / float64(smallCount)
	}
	if largeCount > 0 {
		d.Large.FullListPerEntryMS = largeMS / float64(largeCount)
	}
	d.FullListRatio = Ratio(d.Large.FullListPerEntryMS, d.Small.FullListPerEntryMS)
	return d
}

func TestPrintFlatFullListing(t *testing.T) {
	d := fullListingData(300, 3000, 30, 480)
	r := &Report{Checks: flatChecks(d)}
	r.Finish()
	var out bytes.Buffer
	printFlat(&out, r, d)
	for _, want := range []string{
		"# genrepo flat (acceptance row 19): FAIL\n",
		"| subdirs | full-list entries | pages | total ms | ms/entry |",
		"| 300 | 300 | 1 | 30.00 | 0.100000 |",
		"| 3000 | 3000 | 3 | 480.00 | 0.160000 |",
		"Full-list time per entry ratio large/small: 1.60 (threshold 1.50)",
		"| 19.list |", "| 19.list.full |",
	} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("summary missing %q:\n%s", want, &out)
		}
	}
}

func TestReportFinish(t *testing.T) {
	r := &Report{Checks: []Check{{Status: Pass}, {ID: "20.a.server", Status: Skipped}}}
	r.Finish()
	if r.Pass {
		t.Fatal("pass + skipped must not pass without --allow-skip")
	}
	if len(r.Skipped) != 1 || r.Skipped[0] != "20.a.server" || !strings.Contains(r.headline(), "20.a.server") {
		t.Fatalf("skipped %v, headline %q", r.Skipped, r.headline())
	}
	r = &Report{AllowSkip: true, Checks: []Check{{Status: Pass}, {ID: "20.a.server", Status: Skipped}}}
	r.Finish()
	if !r.Pass {
		t.Fatal("pass + skipped should pass with --allow-skip")
	}
	if h := r.headline(); !strings.HasPrefix(h, "PASS with 1 skipped") || !strings.Contains(h, "20.a.server") {
		t.Fatalf("headline %q", h)
	}
	r = &Report{AllowSkip: true, Checks: []Check{{Status: Skipped}}}
	r.Finish()
	if r.Pass {
		t.Fatal("only skipped checks must not pass")
	}
	r = &Report{Checks: []Check{{Status: Pass}, {Status: Fail}}}
	r.Finish()
	if r.Pass {
		t.Fatal("a failure must fail the report")
	}
}
