package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/client"
	"github.com/airingursb/hum/internal/core"
	"github.com/airingursb/hum/internal/core/pgcore"
	"github.com/airingursb/hum/internal/merge"
	"github.com/airingursb/hum/internal/store"
)

// genrepo retention: the history shape for the retention prune job (6.13,
// #119 R9). It writes a .hum/merge.yaml with a retention: section whose
// rules cover every kind the job distinguishes, gives every file under them
// a history of --versions versions, runs the job once to the end by calling
// pgcore's RetentionJobs directly (EnqueueRetention, PruneBatch,
// ReclaimBlobs) with a tiny MinAge and Grace, and checks what is left.
//
// Classes, one directory each under --dir:
//
//	kv/       keep_versions: K, export: skip     last K versions kept
//	kd/       keep_days: D (export defaults)     only the latest kept, since
//	                                             the job runs --clock-ahead later
//	both/     keep_versions: K, keep_days: D     last K kept
//	forever/  keep_days: 36500                   every version kept
//	plain/    no rule                            every version kept
//
// and three special files: kv/gap.txt is deleted halfway and added again
// (a pruned range must not span the delete), kv/once.txt has one version
// (nothing to prune), and kv/shared.txt starts with the same content as
// plain/twin.txt, which never changes: pruning shared.txt's first version
// must not reclaim content twin.txt still shows.
//
// The job runs in this process with its own lease holder; humd must not run
// its own loop on the same database at the same time (HUM_RETENTION=off, the
// default), or the lease is not ours and the run stops. keep_days is judged
// against run.Now, so the job runs as if --clock-ahead had passed; the lease
// it renews then expires that much later, and is released at the end.
// ReclaimBlobs is deployment-wide: it also reclaims content other repos'
// pruned versions left due. Use a test deployment.

type retOpts struct {
	commonOpts
	files, versions       int
	keepVersions          int
	keepDays, hugeDays    int
	ahead                 time.Duration
	minAge, grace         time.Duration
	fsDir                 string
	prune, forceMergeYAML bool
}

// retClass is one directory of the shape and its rule.
type retClass struct {
	name         string
	rule         bool
	keepVersions int
	keepDays     int
}

func (o *retOpts) classes() []retClass {
	return []retClass{
		{name: "kv", rule: true, keepVersions: o.keepVersions},
		{name: "kd", rule: true, keepDays: o.keepDays},
		{name: "both", rule: true, keepVersions: o.keepVersions, keepDays: o.keepDays},
		{name: "forever", rule: true, keepDays: o.hugeDays},
		{name: "plain"},
	}
}

func runRetention(ctx context.Context, args []string, getenv func(string) string, stdout, stderr io.Writer) int {
	var o retOpts
	fs := flag.NewFlagSet("genrepo retention", flag.ContinueOnError)
	fs.SetOutput(stderr)
	o.register(fs, "retention")
	fs.IntVar(&o.files, "files", 3, "files per rule class")
	fs.IntVar(&o.versions, "versions", 8, "versions of every file (one merge per version); at least 4")
	fs.IntVar(&o.keepVersions, "keep-versions", 3, "keep_versions of the kv/ and both/ rules")
	fs.IntVar(&o.keepDays, "keep-days", 1, "keep_days of the kd/ and both/ rules")
	fs.IntVar(&o.hugeDays, "huge-keep-days", merge.MaxKeepDays, "keep_days of the forever/ rule; nothing under it may be pruned")
	fs.DurationVar(&o.ahead, "clock-ahead", 72*time.Hour, "run the job as if this much time had passed (must pass --keep-days)")
	fs.DurationVar(&o.minAge, "min-age", time.Nanosecond, "RetentionConfig.MinAge of the job run here")
	fs.DurationVar(&o.grace, "grace", time.Nanosecond, "RetentionConfig.Grace of the job run here")
	fs.StringVar(&o.fsDir, "fs-dir", "", "humd's HUM_FS_DIR; needed to reclaim content and check the objects are gone")
	fs.BoolVar(&o.prune, "prune", true, "run the prune job after writing the history (needs --pg-dsn)")
	fs.BoolVar(&o.forceMergeYAML, "force-merge-yaml", false, "replace a .hum/merge.yaml that genrepo did not write")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if o.files < 1 || o.versions < 4 || o.keepVersions < 1 || o.keepVersions >= o.versions || o.keepDays < 1 ||
		o.hugeDays < 1 || o.hugeDays > merge.MaxKeepDays || o.minAge <= 0 || o.grace <= 0 ||
		o.ahead < time.Duration(o.keepDays)*24*time.Hour+time.Hour || o.minAge >= o.ahead ||
		time.Duration(o.hugeDays)*24*time.Hour < o.ahead+24*time.Hour {
		fmt.Fprintf(stderr, "genrepo retention: bad flags: need --files >= 1, --versions >= 4, 1 <= --keep-versions < --versions, --keep-days >= 1, "+
			"--clock-ahead >= --keep-days + 1h, 0 < --min-age < --clock-ahead, --grace > 0, "+
			"--huge-keep-days <= %d and at least a day past --clock-ahead\n", merge.MaxKeepDays)
		return 2
	}
	if o.prune && o.pgDSN == "" {
		fmt.Fprintln(stderr, "genrepo retention: --prune needs --pg-dsn (the job runs against humd's database); pass --prune=false to only write the history")
		return 2
	}
	seedRand(o.seed)
	runID := newRunID()
	if o.dir == "" {
		o.dir = "retention-" + runID
	}
	if o.out == "" {
		o.out = defaultOut(runID, "retention")
	}
	k, err := dial(&o.commonOpts, getenv, runID)
	if err != nil {
		fmt.Fprintln(stderr, "genrepo retention:", err)
		return 2
	}
	r := &retRun{o: o, k: k}
	rep := &Report{
		Tool: "genrepo", Command: "retention", Server: k.server, Repo: o.repo, Dir: k.abs(o.dir) + "/",
		RunID: runID, Started: time.Now().UTC(), Out: o.out,
		Params: map[string]any{
			"files": o.files, "versions": o.versions, "keep_versions": o.keepVersions, "keep_days": o.keepDays,
			"huge_keep_days": o.hugeDays, "clock_ahead": o.ahead.String(), "min_age": o.minAge.String(),
			"grace": o.grace.String(), "fs_dir_given": o.fsDir != "", "prune": o.prune, "pg_dsn_given": o.pgDSN != "",
		},
	}
	rep.Checks = r.run(ctx)
	rep.Data = r.data
	rep.Notes = r.notes
	rep.AllowSkip = o.allowSkip
	rep.Finish()
	if err := rep.Write(o.out); err != nil {
		fmt.Fprintln(stderr, "genrepo retention: write report:", err)
	}
	fmt.Fprintf(stdout, "# genrepo retention: %s\n\n", rep.headline())
	fmt.Fprintf(stdout, "%s on %s, %d paths x %d versions, job: %s\n\n", rep.Dir, k.server, len(r.files), o.versions, r.data.Job.summary())
	writeChecks(stdout, rep.Checks)
	for _, n := range rep.Notes {
		fmt.Fprintf(stdout, "\nnote: %s\n", n)
	}
	fmt.Fprintf(stdout, "\nreport: %s\n", o.out)
	if !rep.Pass {
		return 1
	}
	return 0
}

// retVersion is one version of a file: the main seq that wrote it, and its
// content ("" with deleted for a delete).
type retVersion struct {
	Seq     int64  `json:"seq"`
	Content string `json:"-"`
	Deleted bool   `json:"deleted,omitempty"`
}

// retFile is one path of the shape and every version it got.
type retFile struct {
	Path     string       `json:"path"`
	Class    string       `json:"class"`
	Versions []retVersion `json:"versions"`
}

// row is one expected path_versions interval [From, To) (To 0: live).
type row struct {
	From, To int64
	Content  string
}

// rows returns the file's intervals in order: one per non-delete version,
// ending at the next version of the file.
func (f *retFile) rows() []row {
	var out []row
	for i, v := range f.Versions {
		if v.Deleted {
			continue
		}
		r := row{From: v.Seq, Content: v.Content}
		if i+1 < len(f.Versions) {
			r.To = f.Versions[i+1].Seq
		}
		out = append(out, r)
	}
	return out
}

// jobTotals sums what the job reported.
type jobTotals struct {
	Ran           bool   `json:"ran"`
	EnqueueCalls  int    `json:"enqueue_calls"`
	Queued        int    `json:"queued_paths"`
	PruneCalls    int    `json:"prune_calls"`
	PrunedPaths   int    `json:"pruned_paths"`
	PrunedRows    int    `json:"pruned_rows"`
	Ranges        int    `json:"ranges"`
	Deferred      int    `json:"deferred"`
	ReclaimCalls  int    `json:"reclaim_calls"`
	Reclaimed     int    `json:"reclaimed"`
	KeptOnReclaim int    `json:"kept_on_reclaim"`
	ReclaimFailed int    `json:"reclaim_failed"`
	Error         string `json:"error,omitempty"`
}

func (j jobTotals) summary() string {
	if !j.Ran {
		return "not run"
	}
	s := fmt.Sprintf("%d rows pruned on %d paths in %d ranges, %d objects reclaimed, %d kept", j.PrunedRows, j.PrunedPaths,
		j.Ranges, j.Reclaimed, j.KeptOnReclaim)
	if j.Error != "" {
		s += ", error: " + j.Error
	}
	return s
}

type retData struct {
	StartHead int64     `json:"start_head"`
	RulesSeq  int64     `json:"rules_seq"`
	EndHead   int64     `json:"end_head"`
	Protected []int64   `json:"protected,omitempty"`
	Job       jobTotals `json:"job"`
	Files     []retFile `json:"files"`
}

type retRun struct {
	o     retOpts
	k     *conn
	files []*retFile
	data  retData
	notes []string
	n     int    // merges so far, for idempotency keys
	twin  string // content of plain/twin.txt and of kv/shared.txt's first version
}

func (r *retRun) path(rel string) string { return r.k.abs(r.o.dir) + "/" + rel }

func (r *retRun) mergeYAML() []byte {
	d := r.o.dir
	return []byte(fmt.Sprintf(`%s retention (run %s). Safe to replace.
retention:
  - paths: ["%s/kv/**"]
    keep_versions: %d
    export: skip
  - paths: ["%s/kd/**"]
    keep_days: %d
  - paths: ["%s/both/**"]
    keep_versions: %d
    keep_days: %d
  - paths: ["%s/forever/**"]
    keep_days: %d
`, mergeYAMLHeader, r.k.runID, d, r.o.keepVersions, d, r.o.keepDays, d, r.o.keepVersions, r.o.keepDays, d, r.o.hugeDays))
}

// commit opens a draft on paths, writes changes and merges, with one set of
// idempotency keys reused on every retry. It returns the new main seq.
func (r *retRun) commit(ctx context.Context, what string, paths []string, changes []client.Change) (int64, error) {
	r.n++
	base := fmt.Sprintf("genrepo-%s-retention-%d", r.k.runID, r.n)
	d, _, err := r.k.open(ctx, "genrepo retention "+what, paths, base+":open")
	if err != nil {
		return 0, fmt.Errorf("%s: open: %w", what, err)
	}
	w, _, err := r.k.write(ctx, d.DraftID, d.Rev, changes, base+":write")
	if err != nil {
		return 0, fmt.Errorf("%s: write: %w", what, err)
	}
	m, _, err := r.k.merge(ctx, d.DraftID, w.Rev, base+":merge")
	if err != nil {
		return 0, fmt.Errorf("%s: merge: %w", what, err)
	}
	if m.Unchanged || m.Seq <= 0 {
		return 0, fmt.Errorf("%s: merge made no version: %s", what, m.Raw)
	}
	return m.Seq, nil
}

// blobOf is the server's name for content (sha256 of the raw bytes).
func blobOf(content string) string {
	h := sha256.Sum256([]byte(content))
	return "sha256:" + hex.EncodeToString(h[:])
}

// writeConfig writes .hum/merge.yaml unless one not written by genrepo is
// there (then --force-merge-yaml).
func (r *retRun) writeConfig(ctx context.Context) (int64, error) {
	cfgPath := r.k.abs(".hum/merge.yaml")
	f, _, err := r.k.read(ctx, cfgPath, "")
	if err != nil {
		if e, ok := client.AsError(err); !ok || e.Code != apierr.NotFound {
			return 0, fmt.Errorf("read %s: %w", cfgPath, err)
		}
		f = nil
	}
	if f != nil && f.Exists {
		txt, _ := fileText(f)
		if !strings.HasPrefix(txt, mergeYAMLHeader) && !r.o.forceMergeYAML {
			return 0, fmt.Errorf("%s exists and was not written by genrepo; use a test repo or pass --force-merge-yaml", cfgPath)
		}
	}
	return r.commit(ctx, "merge.yaml", []string{cfgPath}, []client.Change{putChange(cfgPath, f, r.mergeYAML())})
}

// history writes the shape: versions merges, each changing every file that
// changes at that version.
func (r *retRun) history(ctx context.Context) error {
	var plain *retFile
	for _, c := range r.o.classes() {
		for i := 0; i < r.o.files; i++ {
			r.files = append(r.files, &retFile{Path: r.path(fmt.Sprintf("%s/f-%03d.txt", c.name, i)), Class: c.name})
		}
		if c.name == "plain" {
			plain = &retFile{Path: r.path("plain/twin.txt"), Class: c.name}
		}
	}
	gap := &retFile{Path: r.path("kv/gap.txt"), Class: "kv"}
	once := &retFile{Path: r.path("kv/once.txt"), Class: "kv"}
	shared := &retFile{Path: r.path("kv/shared.txt"), Class: "kv"}
	r.files = append(r.files, gap, once, shared, plain)
	twin := fmt.Sprintf("shared content, run %s\n", r.k.runID)
	r.twin = twin
	gapDel := r.o.versions / 2

	for v := 1; v <= r.o.versions; v++ {
		type edit struct {
			f       *retFile
			content string
			del     bool
		}
		var edits []edit
		for _, f := range r.files {
			switch {
			case f == plain || f == once:
				if v == 1 {
					c := twin
					if f == once {
						c = fmt.Sprintf("%s: the only version, run %s\n", f.Path, r.k.runID)
					}
					edits = append(edits, edit{f: f, content: c})
				}
			case f == shared && v == 1:
				edits = append(edits, edit{f: f, content: twin})
			case f == gap && v == gapDel:
				edits = append(edits, edit{f: f, del: true})
			default:
				edits = append(edits, edit{f: f, content: fmt.Sprintf("%s v%d run %s: %s\n", f.Path, v, r.k.runID, sentence(6))})
			}
		}
		var changes []client.Change
		for _, e := range edits {
			var prev *retVersion
			if n := len(e.f.Versions); n > 0 {
				prev = &e.f.Versions[n-1]
			}
			switch {
			case e.del:
				b := blobOf(prev.Content)
				changes = append(changes, client.Change{Path: e.f.Path, Op: "delete", BaseBlob: &b})
			case prev == nil || prev.Deleted:
				changes = append(changes, addChange(e.f.Path, []byte(e.content)))
			default:
				changes = append(changes, modifyChange(e.f.Path, blobOf(prev.Content), []byte(e.content)))
			}
		}
		seq, err := r.commit(ctx, fmt.Sprintf("version %d", v), []string{r.k.abs(r.o.dir) + "/"}, changes)
		if err != nil {
			return err
		}
		for _, e := range edits {
			e.f.Versions = append(e.f.Versions, retVersion{Seq: seq, Content: e.content, Deleted: e.del})
		}
	}
	return nil
}

func (r *retRun) class(name string) retClass {
	for _, c := range r.o.classes() {
		if c.name == name {
			return c
		}
	}
	return retClass{}
}

// expect splits f's rows into kept and pruned as the job must (6.13 step
// 2): the latest row is always kept; keep_versions keeps the last K rows;
// keep_days has expired for every replaced row (--clock-ahead) except under
// forever/; no rule keeps everything; a row covering a protected version
// (an open draft's base) is kept too.
func (r *retRun) expect(f *retFile) (kept, pruned []row) {
	rows := f.rows()
	c := r.class(f.Class)
	for i, rw := range rows {
		keep := i == len(rows)-1 || rw.To == 0 || !c.rule ||
			(c.keepVersions > 0 && i >= len(rows)-c.keepVersions) ||
			(c.keepDays > 0 && time.Duration(c.keepDays)*24*time.Hour > r.o.ahead)
		for _, p := range r.data.Protected {
			if rw.From <= p && p < rw.To {
				keep = true
			}
		}
		if keep {
			kept = append(kept, rw)
		} else {
			pruned = append(pruned, rw)
		}
	}
	return kept, pruned
}

// ranges merges adjacent pruned rows into the ranges pruned_ranges holds.
func ranges(pruned []row) [][3]int64 {
	var out [][3]int64 // from, to, change_count
	for _, p := range pruned {
		if n := len(out); n > 0 && out[n-1][1] == p.From {
			out[n-1][1] = p.To
			out[n-1][2]++
			continue
		}
		out = append(out, [3]int64{p.From, p.To, 1})
	}
	return out
}

func (r *retRun) run(ctx context.Context) []Check {
	r.data.Job = jobTotals{}
	var err error
	if r.data.StartHead, err = r.k.head(ctx); err != nil {
		return []Check{{ID: "R.history", Name: "history written", Status: Fail, Via: "client", Detail: "read head: " + err.Error()}}
	}
	hist := Check{ID: "R.history", Name: "rules and history written", Status: Pass, Via: "client"}
	if r.data.RulesSeq, err = r.writeConfig(ctx); err == nil {
		err = r.history(ctx)
	}
	if err != nil {
		hist.Status, hist.Detail = Fail, err.Error()
		return []Check{hist}
	}
	r.data.EndHead, _ = r.k.head(ctx)
	hist.Detail = fmt.Sprintf("merge.yaml at main@%d, %d paths x %d versions in main@%d..%d", r.data.RulesSeq, len(r.files),
		r.o.versions, r.data.RulesSeq+1, r.data.EndHead)
	for _, f := range r.files {
		r.data.Files = append(r.data.Files, *f)
	}
	checks := []Check{hist}

	ctx = context.WithoutCancel(ctx)
	var pool *pgxpool.Pool
	pgWhy := "no --pg-dsn given"
	if r.o.pgDSN != "" {
		p, err := pgxpool.New(ctx, r.o.pgDSN)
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
	rc := &retChecks{r: r, pool: pool, why: pgWhy}
	checks = append(checks, rc.rules(ctx))
	if !r.o.prune || pool == nil {
		why := "--prune=false"
		if r.o.prune {
			why = pgWhy
		}
		checks = append(checks, Check{ID: "R.job", Name: "prune job ran to the end", Status: Skipped, Via: "pg", Detail: why})
		checks = append(checks, rc.readKept(ctx), rc.readLatest(ctx))
		return checks
	}
	if r.data.Protected, err = protectedSeqs(ctx, pool); err != nil {
		r.notes = append(r.notes, "read open drafts' bases: "+err.Error())
	}
	if len(r.data.Protected) > 0 {
		r.notes = append(r.notes, fmt.Sprintf("open drafts on main protect versions %v; rows covering them are expected to stay", r.data.Protected))
	}
	checks = append(checks, r.runJob(ctx, pool))
	checks = append(checks, rc.readKept(ctx), rc.readLatest(ctx), rc.readPruned(ctx))
	checks = append(checks, rc.state(ctx), rc.forever(ctx), rc.invariants(ctx), rc.reclaimed(ctx))
	// Last: it adds a version, which the checks above do not expect.
	checks = append(checks, rc.revive(ctx))
	return checks
}

// protectedSeqs are the bases of open drafts on main, which the job keeps
// (Q9); the same query as PruneBatch's.
func protectedSeqs(ctx context.Context, pool *pgxpool.Pool) ([]int64, error) {
	rows, err := pool.Query(ctx, `SELECT DISTINCT d.base_seq FROM drafts d JOIN refs r ON r.ref_id = d.ref_id
		WHERE r.name = 'main' AND d.state IN (1, 2, 3, 4) ORDER BY 1`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var s int64
		if err := rows.Scan(&s); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// runJob runs one full round of the prune job, as humd's loop would but to
// the end: enqueue until no changeset is left, prune this repo until
// drained, then reclaim until nothing more is due.
func (r *retRun) runJob(ctx context.Context, pool *pgxpool.Pool) Check {
	c := Check{ID: "R.job", Name: "prune job ran to the end", Via: "pg", Status: Pass}
	j := &r.data.Job
	err := r.job(ctx, pool, j)
	j.Ran = true
	if err != nil {
		j.Error = err.Error()
		c.Status = Fail
	}
	c.Detail = j.summary()
	return c
}

func (r *retRun) job(ctx context.Context, pool *pgxpool.Pool, j *jobTotals) error {
	var objects core.ObjectStore
	if r.o.fsDir != "" {
		fs, err := store.NewFSStore(r.o.fsDir)
		if err != nil {
			return err
		}
		objects = fs
	}
	svc, err := pgcore.New(pgcore.Config{Pool: pool, Objects: objects, Retention: &pgcore.RetentionConfig{
		Enabled: true, MinAge: r.o.minAge, Grace: r.o.grace,
	}})
	if err != nil {
		return err
	}
	return runRetentionJob(ctx, svc, store.NewLeases(pool), "genrepo:"+r.k.runID, r.o.repo, time.Now().Add(r.o.ahead),
		r.o.grace, objects != nil, j)
}

// runRetentionJob holds the retention-prune lease as holder and runs the
// job to the end at now: enqueue, prune repo until drained, and when
// reclaim is set, ReclaimBlobs at now+grace+1s until a call finds nothing.
func runRetentionJob(ctx context.Context, jobs core.RetentionJobs, leases *store.Leases, holder, repo string,
	now time.Time, grace time.Duration, reclaim bool, j *jobTotals) (err error) {
	const ttl = 5 * time.Minute
	ok, err := leases.Acquire(ctx, pgcore.RetentionLeaseName, holder, ttl)
	if err != nil {
		return err
	}
	if !ok {
		return errors.New("lease retention-prune is held by someone else (is humd running with HUM_RETENTION=on?)")
	}
	defer func() {
		if rerr := leases.Release(context.WithoutCancel(ctx), pgcore.RetentionLeaseName, holder); rerr != nil && err == nil {
			err = rerr
		}
	}()
	run := core.RetentionRun{Holder: holder, Now: now, LeaseTTL: ttl}
	for i := 0; ; i++ {
		if i == 1000 {
			return errors.New("EnqueueRetention still reading changesets after 1000 calls")
		}
		rep, err := jobs.EnqueueRetention(ctx, run, 0)
		if err != nil {
			return fmt.Errorf("EnqueueRetention: %w", err)
		}
		j.EnqueueCalls++
		j.Queued += rep.Paths
		if rep.Changesets == 0 && rep.SweptPaths == 0 {
			break
		}
	}
	for i := 0; ; i++ {
		if i == 10000 {
			return errors.New("PruneBatch not drained after 10000 calls")
		}
		rep, err := jobs.PruneBatch(ctx, run, repo, 0)
		if err != nil {
			return fmt.Errorf("PruneBatch: %w", err)
		}
		j.PruneCalls++
		j.PrunedPaths += rep.Paths
		j.PrunedRows += rep.Rows
		j.Ranges += rep.Ranges
		j.Deferred += rep.Deferred
		if rep.Held {
			return fmt.Errorf("repo %s is on retention hold", repo)
		}
		if rep.Drained {
			break
		}
	}
	if !reclaim {
		return nil
	}
	run.Now = now.Add(grace + time.Second)
	for i := 0; ; i++ {
		if i == 10000 {
			return errors.New("ReclaimBlobs still busy after 10000 calls")
		}
		rep, err := jobs.ReclaimBlobs(ctx, run, 0)
		if err != nil {
			return fmt.Errorf("ReclaimBlobs: %w", err)
		}
		j.ReclaimCalls++
		j.Reclaimed += rep.Deleted
		j.KeptOnReclaim += rep.Kept
		j.ReclaimFailed += rep.Failed
		if rep.SkippedHeld {
			return errors.New("ReclaimBlobs skipped: some repo is on retention hold")
		}
		if rep.Deleted+rep.Kept+rep.Failed == 0 {
			return nil
		}
		if rep.Failed > 0 && rep.Deleted+rep.Kept == 0 {
			return fmt.Errorf("ReclaimBlobs: %d object deletes failed", rep.Failed)
		}
	}
}

// sortedFiles returns the files ordered by path, for stable evidence.
func sortedFiles(fs []*retFile) []*retFile {
	out := append([]*retFile(nil), fs...)
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out
}
