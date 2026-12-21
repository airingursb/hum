package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"time"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/client"
)

// Acceptance row 19: a directory with many flat subdirectories must not get
// slower. Measure "write one file and merge" and "list the big directory"
// with --small subdirectories, grow to --large, measure again, and compare
// p99. Also compare the time per entry of a full paged listing, so a fixed
// first page cannot hide a slowdown while walking the entire directory.
//
// The full-list ratio is only judged when both median totals reach
// --full-list-min-ms: below that a few milliseconds of fixed cost and jitter
// decide the ratio, so 19.list.full is SKIPPED with the reason instead. A
// skipped check fails the report unless --allow-skip, and --acceptance
// forbids --allow-skip and requires the real sizes, so an acceptance run
// passes 19.list.full only by measuring it.

// Row 19 acceptance sizes; --acceptance refuses smaller runs.
const (
	flatAcceptanceSmall = 300
	flatAcceptanceLarge = 3000
)

type flatOpts struct {
	commonOpts
	small, large, filesPerDir int
	batch, batchesPerDraft    int
	samples, warmup           int
	listLimit, fullPageLimit  int
	fullRuns                  int
	fullMinMS                 float64
	threshold                 float64
	acceptance                bool
}

// sizeResult is one measured size.
type sizeResult struct {
	Subdirs            int     `json:"subdirs"`
	SeededFiles        int     `json:"seeded_files"`
	SeedSeconds        float64 `json:"seed_seconds"`
	SeedMerges         int     `json:"seed_merges"`
	SeedWriteSec       float64 `json:"seed_write_seconds"`
	SeedMergeSec       float64 `json:"seed_merge_seconds"`
	Write              Summary `json:"write_one_file_and_merge"`
	ListFirstPage      Summary `json:"list_first_page"`
	FirstPageSize      int     `json:"first_page_entries"`
	FullListMS         float64 `json:"full_list_ms"`
	FullListPages      int     `json:"full_list_pages"`
	FullListCount      int     `json:"full_list_entries"`
	FullListPerEntryMS float64 `json:"full_list_ms_per_entry"`
	WriteRetries       int     `json:"write_retries"`
	FailedWrites       int     `json:"failed_writes"`
	FailedLists        int     `json:"failed_lists"`
	UnchangedWrite     int     `json:"unexpected_unchanged_writes"`
}

type flatData struct {
	Small         sizeResult `json:"small"`
	Large         sizeResult `json:"large"`
	WriteRatio    float64    `json:"write_p99_ratio"`
	ListRatio     float64    `json:"list_first_page_p99_ratio"`
	FullListRatio float64    `json:"full_list_per_entry_ratio"`
	FullListMinMS float64    `json:"full_list_min_ms"`
	Threshold     float64    `json:"threshold"`
	Failures      []string   `json:"failures,omitempty"`
}

func runFlat(ctx context.Context, args []string, getenv func(string) string, stdout, stderr io.Writer) int {
	var o flatOpts
	fs := flag.NewFlagSet("genrepo flat", flag.ContinueOnError)
	fs.SetOutput(stderr)
	o.register(fs, "flat")
	fs.IntVar(&o.small, "small", 300, "subdirectories at the first measurement")
	fs.IntVar(&o.large, "large", 3000, "subdirectories at the second measurement")
	fs.IntVar(&o.filesPerDir, "files-per-dir", 3, "small files seeded into each subdirectory")
	fs.IntVar(&o.batch, "batch", 500, "changes per write while seeding (server limit 1000)")
	fs.IntVar(&o.batchesPerDraft, "batches-per-draft", 4, "writes per seeding draft before it is merged")
	fs.IntVar(&o.samples, "samples", 300, "measured runs of each operation at each size")
	fs.IntVar(&o.warmup, "warmup", 20, "unmeasured runs of each operation before sampling")
	fs.IntVar(&o.listLimit, "list-limit", 0, "page size of the measured listing (0 = server default)")
	fs.IntVar(&o.fullPageLimit, "full-page-limit", 1000, "page size of the full listing measured for time per entry")
	fs.IntVar(&o.fullRuns, "full-list-runs", 5, "timed full listings at each size after one warm-up; the median total is used")
	fs.Float64Var(&o.fullMinMS, "full-list-min-ms", 20, "median full-listing total (ms) both sizes must reach before 19.list.full is judged; below it the check is SKIPPED")
	fs.Float64Var(&o.threshold, "threshold", 1.5, "maximum large/small ratio for write and first-page p99 and full-list time per entry")
	fs.BoolVar(&o.acceptance, "acceptance", false, fmt.Sprintf("require --small >= %d, --large >= %d and no --allow-skip for row 19 acceptance", flatAcceptanceSmall, flatAcceptanceLarge))
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if o.acceptance && (o.small < flatAcceptanceSmall || o.large < flatAcceptanceLarge || o.allowSkip) {
		fmt.Fprintf(stderr, "genrepo flat: --acceptance requires --small >= %d, --large >= %d and no --allow-skip\n", flatAcceptanceSmall, flatAcceptanceLarge)
		return 2
	}
	if o.small < 1 || o.large <= o.small || o.filesPerDir < 1 || o.samples < 1 || o.warmup < 0 ||
		o.batch < 1 || o.batch > 1000 || o.batchesPerDraft < 1 || o.fullRuns < 1 || !(o.fullMinMS >= 0) {
		fmt.Fprintln(stderr, "genrepo flat: need 1 <= --small < --large, --files-per-dir >= 1, --samples >= 1, --warmup >= 0, 1 <= --batch <= 1000, --full-list-runs >= 1, --full-list-min-ms >= 0")
		return 2
	}
	seedRand(o.seed)
	runID := newRunID()
	if o.dir == "" {
		o.dir = "flat-" + runID
	}
	if o.out == "" {
		o.out = defaultOut(runID, "flat")
	}
	k, err := dial(&o.commonOpts, getenv, runID)
	if err != nil {
		fmt.Fprintln(stderr, "genrepo flat:", err)
		return 2
	}
	f := &flatRun{o: o, k: k}
	rep := &Report{
		Tool: "genrepo", Command: "flat", Row: 19, Server: k.server, Repo: o.repo, Dir: k.abs(o.dir) + "/",
		RunID: runID, Started: time.Now().UTC(), Out: o.out,
		Params: map[string]any{
			"small": o.small, "large": o.large, "files_per_dir": o.filesPerDir, "batch": o.batch,
			"batches_per_draft": o.batchesPerDraft, "samples": o.samples, "warmup": o.warmup,
			"list_limit": o.listLimit, "full_page_limit": o.fullPageLimit, "full_list_runs": o.fullRuns,
			"full_list_min_ms": o.fullMinMS, "threshold": o.threshold, "acceptance": o.acceptance,
		},
	}
	data, err := f.run(ctx)
	if err != nil {
		fmt.Fprintln(stderr, "genrepo flat:", err)
		rep.Notes = append(rep.Notes, "run aborted: "+err.Error())
		rep.Checks = append(rep.Checks, Check{ID: "19.run", Name: "run completed", Status: Fail, Via: "client", Detail: err.Error()})
	} else {
		rep.Checks = flatChecks(data)
	}
	rep.Data = data
	rep.AllowSkip = o.allowSkip
	rep.Finish()
	if err := rep.Write(o.out); err != nil {
		fmt.Fprintln(stderr, "genrepo flat: write report:", err)
	}
	printFlat(stdout, rep, data)
	if !rep.Pass {
		return 1
	}
	return 0
}

type flatRun struct {
	o     flatOpts
	k     *conn
	nKeys int
}

func (f *flatRun) dirPath() string { return f.k.abs(f.o.dir) + "/" }

func (f *flatRun) key(tag string) string {
	f.nKeys++
	return fmt.Sprintf("genrepo-%s-flat-%d-%s", f.k.runID, f.nKeys, tag)
}

func (f *flatRun) run(ctx context.Context) (*flatData, error) {
	data := &flatData{Threshold: f.o.threshold, FullListMinMS: f.o.fullMinMS}
	// The directory must be new, or the subdirectory counts are wrong.
	if t, err := f.k.c.Tree(ctx, client.TreeRequest{Path: f.dirPath(), Limit: 1}); err == nil && len(t.Entries) > 0 {
		return data, fmt.Errorf("%s already has entries; pick a fresh --dir", f.dirPath())
	} else if err != nil {
		if e, ok := client.AsError(err); !ok || e.Code != apierr.NotFound {
			return data, fmt.Errorf("probe %s: %w", f.dirPath(), err)
		}
	}
	var err error
	if data.Small, err = f.size(ctx, 0, f.o.small, "s"); err != nil {
		return data, err
	}
	if data.Large, err = f.size(ctx, f.o.small, f.o.large, "l"); err != nil {
		return data, err
	}
	data.WriteRatio = Ratio(data.Large.Write.P99MS, data.Small.Write.P99MS)
	data.ListRatio = Ratio(data.Large.ListFirstPage.P99MS, data.Small.ListFirstPage.P99MS)
	data.FullListRatio = Ratio(data.Large.FullListPerEntryMS, data.Small.FullListPerEntryMS)
	return data, nil
}

// size seeds subdirectories [from, to) and measures at size to.
func (f *flatRun) size(ctx context.Context, from, to int, phase string) (sizeResult, error) {
	r := sizeResult{Subdirs: to}
	t0 := time.Now()
	files, merges, err := f.seed(ctx, from, to, &r)
	r.SeededFiles, r.SeedMerges, r.SeedSeconds = files, merges, time.Since(t0).Seconds()
	if err != nil {
		return r, fmt.Errorf("seed %d..%d: %w", from, to, err)
	}

	var writes []time.Duration
	for i := 0; i < f.o.warmup+f.o.samples; i++ {
		if ctx.Err() != nil {
			return r, ctx.Err()
		}
		d, retries, unchanged, err := f.writeOne(ctx, to, fmt.Sprintf("%s%d", phase, i))
		r.WriteRetries += retries
		switch {
		case err != nil:
			r.FailedWrites++
		case unchanged:
			r.UnchangedWrite++
		case i >= f.o.warmup:
			writes = append(writes, d)
		}
	}
	r.Write = Summarize(writes)

	var lists []time.Duration
	for i := 0; i < f.o.warmup+f.o.samples; i++ {
		if ctx.Err() != nil {
			return r, ctx.Err()
		}
		t := time.Now()
		tr, err := f.k.c.Tree(ctx, client.TreeRequest{Path: f.dirPath(), Limit: f.o.listLimit})
		d := time.Since(t)
		if err != nil {
			r.FailedLists++
			continue
		}
		r.FirstPageSize = len(tr.Entries)
		if i >= f.o.warmup {
			lists = append(lists, d)
		}
	}
	r.ListFirstPage = Summarize(lists)

	// One full listing is a few requests at the small size, so a single
	// timing is noisy; time several after a warm-up and keep the median.
	var fulls []time.Duration
	for i := 0; i <= f.o.fullRuns; i++ {
		if ctx.Err() != nil {
			return r, ctx.Err()
		}
		t := time.Now()
		pages, count, err := f.fullList(ctx)
		d := time.Since(t)
		if err != nil {
			return r, fmt.Errorf("full listing: %w", err)
		}
		r.FullListPages, r.FullListCount = pages, count
		if i > 0 {
			fulls = append(fulls, d)
		}
	}
	r.FullListMS = Summarize(fulls).P50MS
	if r.FullListCount > 0 {
		r.FullListPerEntryMS = r.FullListMS / float64(r.FullListCount)
	}
	return r, nil
}

// fullList pages through the whole directory and counts the entries.
func (f *flatRun) fullList(ctx context.Context) (pages, count int, err error) {
	cursor := ""
	for {
		tr, err := f.k.tree(ctx, f.dirPath(), cursor, f.o.fullPageLimit)
		if err != nil {
			return pages, count, err
		}
		pages++
		count += len(tr.Entries)
		if tr.NextCursor == nil || *tr.NextCursor == "" {
			return pages, count, nil
		}
		cursor = *tr.NextCursor
	}
}

func subdirName(i int) string { return fmt.Sprintf("d-%05d", i) }

// seed adds files-per-dir small files to subdirectories [from, to), a
// batch of changes per write and a few writes per merged draft.
func (f *flatRun) seed(ctx context.Context, from, to int, r *sizeResult) (files, merges int, err error) {
	perDraft := f.o.batch * f.o.batchesPerDraft
	var pending []client.Change
	flush := func() error {
		if len(pending) == 0 {
			return nil
		}
		d, _, err := f.k.open(ctx, "genrepo flat seed", []string{f.dirPath()}, f.key("seed-open"))
		if err != nil {
			return fmt.Errorf("open: %w", err)
		}
		rev := d.Rev
		for i := 0; i < len(pending); i += f.o.batch {
			end := min(i+f.o.batch, len(pending))
			t := time.Now()
			wr, _, err := f.k.write(ctx, d.DraftID, rev, pending[i:end], f.key("seed-write"))
			r.SeedWriteSec += time.Since(t).Seconds()
			if err != nil {
				return fmt.Errorf("write %s: %w", d.DraftID, err)
			}
			rev = wr.Rev
		}
		t := time.Now()
		m, _, err := f.k.merge(ctx, d.DraftID, rev, f.key("seed-merge"))
		r.SeedMergeSec += time.Since(t).Seconds()
		if err != nil {
			return fmt.Errorf("merge %s: %w", d.DraftID, err)
		}
		if m.Unchanged {
			return fmt.Errorf("seed merge of %s came back unchanged", d.DraftID)
		}
		files += len(pending)
		merges++
		pending = pending[:0]
		return nil
	}
	for i := from; i < to; i++ {
		for j := 0; j < f.o.filesPerDir; j++ {
			name := fmt.Sprintf("f-%d.txt", j)
			sub := subdirName(i)
			pending = append(pending, addChange(f.dirPath()+sub+"/"+name, smallFile(sub, name)))
			if len(pending) >= perDraft {
				if err := flush(); err != nil {
					return files, merges, err
				}
			}
		}
	}
	return files, merges, flush()
}

// writeOne is one timed "write one file and merge": open a draft on a new
// file in a random subdirectory, write it, merge.
func (f *flatRun) writeOne(ctx context.Context, subdirs int, tag string) (d time.Duration, retries int, unchanged bool, err error) {
	sub := subdirName(randInt(subdirs))
	path := f.dirPath() + sub + "/w-" + tag + ".txt"
	t := time.Now()
	dr, r1, err := f.k.open(ctx, "genrepo flat write", []string{path}, f.key("open"))
	retries += r1
	if err != nil {
		return 0, retries, false, err
	}
	rr, r2, err := f.k.write(ctx, dr.DraftID, dr.Rev, []client.Change{addChange(path, smallFile(sub, tag))}, f.key("write"))
	retries += r2
	if err != nil {
		return 0, retries, false, err
	}
	m, r3, err := f.k.merge(ctx, dr.DraftID, rr.Rev, f.key("merge"))
	retries += r3
	if err != nil {
		return 0, retries, false, err
	}
	return time.Since(t), retries, m.Unchanged, nil
}

func flatChecks(d *flatData) []Check {
	ratioCheck := func(id, name string, small, large Summary, ratio float64) Check {
		c := Check{ID: id, Name: name, Via: "client",
			Detail: fmt.Sprintf("p99 %s ms at %d subdirs vs %s ms at %d: ratio %s (threshold %.2f)",
				fmtMS(large.P99MS), d.Large.Subdirs, fmtMS(small.P99MS), d.Small.Subdirs, fmtRatio(ratio), d.Threshold)}
		switch {
		case small.Count == 0 || large.Count == 0:
			c.Status, c.Detail = Fail, "no successful samples at one of the sizes"
		case ratio <= d.Threshold:
			c.Status = Pass
		default:
			c.Status = Fail
		}
		return c
	}
	checks := []Check{
		ratioCheck("19.write", "write one file and merge: large p99 / small p99", d.Small.Write, d.Large.Write, d.WriteRatio),
		ratioCheck("19.list", "list the big directory (first page): large p99 / small p99", d.Small.ListFirstPage, d.Large.ListFirstPage, d.ListRatio),
	}
	fullList := Check{ID: "19.list.full", Name: "full directory listing: large time per entry / small time per entry", Via: "client", Status: Fail,
		Detail: fmt.Sprintf("%.6f ms/entry at %d subdirs (%d entries, %s ms) vs %.6f ms/entry at %d (%d entries, %s ms): ratio %s (threshold %.2f)",
			d.Large.FullListPerEntryMS, d.Large.Subdirs, d.Large.FullListCount, fmtMS(d.Large.FullListMS),
			d.Small.FullListPerEntryMS, d.Small.Subdirs, d.Small.FullListCount, fmtMS(d.Small.FullListMS), fmtRatio(d.FullListRatio), d.Threshold)}
	switch {
	case d.Small.FullListCount <= 0 || d.Large.FullListCount <= 0 || d.Small.FullListPerEntryMS <= 0 || d.Large.FullListPerEntryMS <= 0:
		fullList.Detail = "no successful full listing with a positive time per entry at one of the sizes"
	case d.Small.FullListMS < d.FullListMinMS || d.Large.FullListMS < d.FullListMinMS:
		// Fixed cost and jitter dominate a total this small, so the ratio
		// says nothing about scaling; report it but do not judge it.
		fullList.Status = Skipped
		fullList.Detail = fmt.Sprintf("not judged: median full-listing total %s ms at %d subdirs and %s ms at %d, below --full-list-min-ms %s; "+
			"the %.2f threshold is meant for real sizes (%d/%d subdirs), small runs only check the mechanics (measured ratio %s)",
			fmtMS(d.Small.FullListMS), d.Small.Subdirs, fmtMS(d.Large.FullListMS), d.Large.Subdirs, fmtMS(d.FullListMinMS),
			d.Threshold, flatAcceptanceSmall, flatAcceptanceLarge, fmtRatio(d.FullListRatio))
	case d.FullListRatio <= d.Threshold:
		fullList.Status = Pass
	}
	checks = append(checks, fullList)
	ok := Check{ID: "19.errors", Name: "every sampled write merged with a new version, every listing answered", Via: "client", Status: Pass}
	var bad []string
	for _, s := range []sizeResult{d.Small, d.Large} {
		if s.FailedWrites+s.FailedLists+s.UnchangedWrite > 0 {
			bad = append(bad, fmt.Sprintf("%d subdirs: %d failed writes, %d failed listings, %d writes came back unchanged",
				s.Subdirs, s.FailedWrites, s.FailedLists, s.UnchangedWrite))
		}
	}
	if len(bad) > 0 {
		ok.Status, ok.Evidence = Fail, bad
		ok.Detail = fmt.Sprintf("%d problem(s)", len(bad))
	} else {
		ok.Detail = fmt.Sprintf("retries: %d at small, %d at large", d.Small.WriteRetries, d.Large.WriteRetries)
	}
	checks = append(checks, ok)
	count := Check{ID: "19.count", Name: "full listing shows every subdirectory", Via: "client", Status: Pass,
		Detail: fmt.Sprintf("%d of %d, %d of %d", d.Small.FullListCount, d.Small.Subdirs, d.Large.FullListCount, d.Large.Subdirs)}
	if d.Small.FullListCount != d.Small.Subdirs || d.Large.FullListCount != d.Large.Subdirs {
		count.Status = Fail
	}
	return append(checks, count)
}

func printFlat(w io.Writer, rep *Report, d *flatData) {
	fmt.Fprintf(w, "# genrepo flat (acceptance row 19): %s\n\n", rep.headline())
	fmt.Fprintf(w, "Server %s, directory `%s`, run %s, %s.\n\n", rep.Server, rep.Dir, rep.RunID,
		rep.Finished.Sub(rep.Started).Round(time.Second))
	if d != nil {
		fmt.Fprintln(w, "| subdirs | operation | samples | p50 ms | p90 ms | p99 ms | max ms |")
		fmt.Fprintln(w, "|---|---|---|---|---|---|---|")
		for _, s := range []sizeResult{d.Small, d.Large} {
			if s.Subdirs == 0 {
				continue
			}
			for _, row := range []struct {
				name string
				s    Summary
			}{{"write one file + merge", s.Write}, {fmt.Sprintf("list first page (%d entries)", s.FirstPageSize), s.ListFirstPage}} {
				fmt.Fprintf(w, "| %d | %s | %d | %s | %s | %s | %s |\n", s.Subdirs, row.name, row.s.Count,
					fmtMS(row.s.P50MS), fmtMS(row.s.P90MS), fmtMS(row.s.P99MS), fmtMS(row.s.MaxMS))
			}
		}
		fmt.Fprintln(w)
		fmt.Fprintf(w, "p99 ratio large/small: write %s, list first page %s (threshold %.2f).\n\n",
			fmtRatio(d.WriteRatio), fmtRatio(d.ListRatio), d.Threshold)
		fmt.Fprintln(w, "| subdirs | full-list entries | pages | total ms | ms/entry |")
		fmt.Fprintln(w, "|---|---|---|---|---|")
		for _, s := range []sizeResult{d.Small, d.Large} {
			if s.Subdirs > 0 {
				fmt.Fprintf(w, "| %d | %d | %d | %s | %.6f |\n", s.Subdirs, s.FullListCount, s.FullListPages, fmtMS(s.FullListMS), s.FullListPerEntryMS)
			}
		}
		fmt.Fprintf(w, "\nFull-list time per entry ratio large/small: %s (threshold %.2f, judged only when both totals reach %s ms).\n\n",
			fmtRatio(d.FullListRatio), d.Threshold, fmtMS(d.FullListMinMS))
		fmt.Fprintln(w, "Information only (not judged):")
		fmt.Fprintln(w)
		for _, s := range []sizeResult{d.Small, d.Large} {
			if s.Subdirs == 0 {
				continue
			}
			fmt.Fprintf(w, "- %d subdirs: seeded %d files in %d merges, %.1fs (writes %.1fs, merges %.1fs)\n",
				s.Subdirs, s.SeededFiles, s.SeedMerges, s.SeedSeconds, s.SeedWriteSec, s.SeedMergeSec)
		}
		fmt.Fprintln(w)
	}
	writeChecks(w, rep.Checks)
	for _, n := range rep.Notes {
		fmt.Fprintf(w, "\nNote: %s\n", n)
	}
	fmt.Fprintf(w, "\nJSON report: %s\n", rep.Out)
}
