package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/client"
)

// Acceptance row 20: several kinds of writers at once for a while, the way a
// knowledge-base repo is written, then check that every write is accounted
// for exactly once. Writer kinds:
//
//	json      high-frequency rewrites of small JSON files under state/, which
//	          has a retention rule; each file has one owning writer
//	append    appenders add unique lines to shared files under log/, which
//	          has the append merge strategy
//	doc       occasional whole-document rewrites under docs/, one owner each
//	conflict  pairs of drafts that edit the same line of a file under
//	          conflict/; the second merge must get MERGE_CONFLICT, and its
//	          draft is recorded as intentional
//	unchanged writes whose content equals what the draft read; the merge
//	          must come back unchanged and not make a version
//
// Ownership keeps unintended conflicts out: anything else that conflicts is
// a finding. Every logical write uses its own idempotency keys (one per
// call), and every retry reuses them.

type soakOpts struct {
	commonOpts
	duration                      time.Duration
	jsonWriters, jsonFiles        int
	jsonRate                      float64
	keepVersions                  int
	appenders, appendFiles        int
	appendRate                    float64
	appendMaxBytes                int
	docWriters, docFiles, docLine int
	docRate                       float64
	conflictWriters, conflictFile int
	conflictRate                  float64
	unchangedWriters              int
	unchangedRate                 float64
	replaySample                  int
	logPath                       string
	forceMergeYAML                bool
	acceptance                    bool
}

func runSoak(ctx context.Context, args []string, getenv func(string) string, stdout, stderr io.Writer) int {
	var o soakOpts
	fs := flag.NewFlagSet("genrepo soak", flag.ContinueOnError)
	fs.SetOutput(stderr)
	o.register(fs, "soak")
	fs.DurationVar(&o.duration, "duration", soakAcceptance, "how long the writers run; row 20 needs 30m, shorter runs skip 20.duration")
	fs.BoolVar(&o.acceptance, "acceptance", false, "require at least 30m of writes and disallow --allow-skip for row 20 acceptance")
	fs.IntVar(&o.jsonWriters, "json-writers", 4, "writers rewriting small JSON files (path with a retention rule)")
	fs.IntVar(&o.jsonFiles, "json-files", 40, "small JSON files, split among the JSON writers")
	fs.Float64Var(&o.jsonRate, "json-rate", 5, "writes per second per JSON writer (0 = as fast as possible)")
	fs.IntVar(&o.keepVersions, "keep-versions", 20, "retention rule for the JSON files: keep the last N versions")
	fs.IntVar(&o.appenders, "appenders", 4, "writers appending unique lines to shared append-strategy files")
	fs.IntVar(&o.appendFiles, "append-files", 4, "append-strategy files shared by the appenders")
	fs.Float64Var(&o.appendRate, "append-rate", 2, "appends per second per appender (0 = as fast as possible)")
	fs.IntVar(&o.appendMaxBytes, "append-max-bytes", 256<<10, "start a new append file once one grows past this")
	fs.IntVar(&o.docWriters, "doc-writers", 1, "writers rewriting whole documents")
	fs.IntVar(&o.docFiles, "doc-files", 10, "documents, split among the document writers")
	fs.IntVar(&o.docLine, "doc-lines", 40, "lines per document")
	fs.Float64Var(&o.docRate, "doc-rate", 0.5, "rewrites per second per document writer")
	fs.IntVar(&o.conflictWriters, "conflict-writers", 1, "writers making deliberate conflicts")
	fs.IntVar(&o.conflictFile, "conflict-files", 5, "files the conflict writers fight over, split among them")
	fs.Float64Var(&o.conflictRate, "conflict-rate", 0.2, "conflict pairs per second per conflict writer")
	fs.IntVar(&o.unchangedWriters, "unchanged-writers", 1, "writers writing back exactly what they read")
	fs.Float64Var(&o.unchangedRate, "unchanged-rate", 1, "writes per second per unchanged writer")
	fs.IntVar(&o.replaySample, "replay-sample", 50, "merge keys replayed at the end to check Idempotent-Replayed")
	fs.StringVar(&o.logPath, "log", "", "JSONL outcome log (default next to --out)")
	fs.BoolVar(&o.forceMergeYAML, "force-merge-yaml", false, "replace a .hum/merge.yaml that genrepo did not write")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if o.acceptance && (o.duration < soakAcceptance || o.allowSkip) {
		fmt.Fprintln(stderr, "genrepo soak: --acceptance requires --duration >= 30m and no --allow-skip")
		return 2
	}
	if o.duration <= 0 || o.jsonWriters < 0 || o.appenders < 0 || o.docWriters < 0 || o.conflictWriters < 0 ||
		o.unchangedWriters < 0 || o.keepVersions < 1 || o.docLine < 3 ||
		(o.jsonWriters > 0 && o.jsonFiles < o.jsonWriters) || (o.appenders > 0 && o.appendFiles < 1) ||
		(o.docWriters > 0 && o.docFiles < o.docWriters) || (o.conflictWriters > 0 && o.conflictFile < o.conflictWriters) {
		fmt.Fprintln(stderr, "genrepo soak: bad flags: need --duration > 0, non-negative writer counts, at least one file per writer, --keep-versions >= 1, --doc-lines >= 3")
		return 2
	}
	seedRand(o.seed)
	runID := newRunID()
	if o.dir == "" {
		o.dir = "soak-" + runID
	}
	if o.out == "" {
		o.out = defaultOut(runID, "soak")
	}
	if o.logPath == "" {
		o.logPath = strings.TrimSuffix(o.out, filepath.Ext(o.out)) + ".outcomes.jsonl"
	}
	k, err := dial(&o.commonOpts, getenv, runID)
	if err != nil {
		fmt.Fprintln(stderr, "genrepo soak:", err)
		return 2
	}
	if err := os.MkdirAll(filepath.Dir(o.logPath), 0o755); err != nil {
		fmt.Fprintln(stderr, "genrepo soak:", err)
		return 2
	}
	lf, err := os.Create(o.logPath)
	if err != nil {
		fmt.Fprintln(stderr, "genrepo soak:", err)
		return 2
	}
	defer lf.Close()

	s := &soakRun{o: o, k: k, log: &outcomeLog{w: lf}}
	rep := &Report{
		Tool: "genrepo", Command: "soak", Row: 20, Server: k.server, Repo: o.repo, Dir: k.abs(o.dir) + "/",
		RunID: runID, Started: time.Now().UTC(), Out: o.out, OutcomeLog: o.logPath,
		Params: map[string]any{
			"duration": o.duration.String(), "acceptance": o.acceptance, "json_writers": o.jsonWriters, "json_files": o.jsonFiles,
			"json_rate": o.jsonRate, "keep_versions": o.keepVersions, "appenders": o.appenders,
			"append_files": o.appendFiles, "append_rate": o.appendRate, "append_max_bytes": o.appendMaxBytes,
			"doc_writers": o.docWriters, "doc_files": o.docFiles, "doc_lines": o.docLine, "doc_rate": o.docRate,
			"conflict_writers": o.conflictWriters, "conflict_files": o.conflictFile, "conflict_rate": o.conflictRate,
			"unchanged_writers": o.unchangedWriters, "unchanged_rate": o.unchangedRate,
			"replay_sample": o.replaySample, "max_retries": o.maxRetries, "pg_dsn_given": o.pgDSN != "",
		},
	}
	data, err := s.run(ctx)
	if err != nil {
		fmt.Fprintln(stderr, "genrepo soak:", err)
		rep.Notes = append(rep.Notes, "run aborted: "+err.Error())
		rep.Checks = append(rep.Checks, Check{ID: "20.run", Name: "run completed", Status: Fail, Via: "client", Detail: err.Error()})
	}
	if data != nil {
		rep.Checks = append(rep.Checks, s.checks(ctx, data)...)
		rep.Notes = append(rep.Notes, data.Notes...)
	}
	if err := s.log.err(); err != nil {
		rep.Notes = append(rep.Notes, "outcome log write failed: "+err.Error())
	}
	rep.Data = data
	rep.AllowSkip = o.allowSkip
	rep.Finish()
	if err := rep.Write(o.out); err != nil {
		fmt.Fprintln(stderr, "genrepo soak: write report:", err)
	}
	printSoak(stdout, rep, data)
	if !rep.Pass {
		return 1
	}
	return 0
}

// Outcome is one logical write: open a draft, (read,) write, merge. It is
// one line of the JSONL log. Key is the merge call's idempotency key, the
// one that must map to exactly one changeset or one "unchanged".
type Outcome struct {
	At          time.Time       `json:"at"`
	Writer      string          `json:"writer"`
	Kind        string          `json:"kind"`
	Key         string          `json:"key"`
	OpenKey     string          `json:"open_key,omitempty"`
	WriteKey    string          `json:"write_key,omitempty"`
	Draft       string          `json:"draft,omitempty"`
	Rev         int             `json:"rev,omitempty"`
	Path        string          `json:"path"`
	Expect      string          `json:"expect"`           // merged | unchanged | conflict
	Result      string          `json:"result"`           // merged | unchanged | conflict | error
	Seq         int64           `json:"seq,omitempty"`    // merged: new version; unchanged: version it matched
	Step        string          `json:"step,omitempty"`   // error: open | read | write | merge
	Code        string          `json:"code,omitempty"`   // error code, MERGE_CONFLICT for conflicts
	Error       string          `json:"error,omitempty"`  // error message
	Status      int             `json:"status,omitempty"` // HTTP status of the merge
	Intentional bool            `json:"intentional,omitempty"`
	Line        string          `json:"line,omitempty"` // append: the unique token added
	Retries     int             `json:"retries"`
	LatencyMS   float64         `json:"latency_ms"`
	Resp        json.RawMessage `json:"resp,omitempty"` // merge body, or the error object for conflicts

	// respBytes is the merge body (or error object) exactly as received;
	// Resp gets compacted by encoding/json, so replay compares to this.
	respBytes []byte
}

const (
	resMerged    = "merged"
	resUnchanged = "unchanged"
	resConflict  = "conflict"
	resError     = "error"
)

// outcomeLog appends outcomes to the JSONL file and keeps them in memory.
type outcomeLog struct {
	mu   sync.Mutex
	w    io.Writer
	outs []Outcome
	werr error
}

func (l *outcomeLog) add(o Outcome) {
	if len(o.respBytes) > 0 && json.Valid(o.respBytes) {
		o.Resp = o.respBytes
	}
	b, err := json.Marshal(o)
	l.mu.Lock()
	defer l.mu.Unlock()
	l.outs = append(l.outs, o)
	if err == nil {
		_, err = l.w.Write(append(b, '\n'))
	}
	if err != nil && l.werr == nil {
		l.werr = err
	}
}

func (l *outcomeLog) all() []Outcome {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]Outcome(nil), l.outs...)
}

func (l *outcomeLog) err() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.werr
}

// appendSlot is one append file "lane": when its file grows past
// --append-max-bytes the next generation file takes over.
type appendSlot struct {
	mu   sync.Mutex
	idx  int
	gen  int
	path string
}

type soakRun struct {
	o   soakOpts
	k   *conn
	log *outcomeLog

	jsonPaths, docPaths, conflictPaths []string
	slots                              []*appendSlot

	mu          sync.Mutex
	appendPaths []string // every append file ever used, all generations
}

// soakData is the report's data section.
type soakData struct {
	StartHead     int64                  `json:"start_head"`
	SetupHead     int64                  `json:"setup_head"`
	EndHead       int64                  `json:"end_head"`
	WriteSeconds  float64                `json:"write_seconds"`
	Ops           int                    `json:"ops"`
	MergesPerSec  float64                `json:"merges_per_second"`
	Writers       map[string]*writerStat `json:"writers"`
	AppendFiles   []string               `json:"append_files"`
	Intentional   []string               `json:"intentional_conflict_drafts"`
	Notes         []string               `json:"-"`
	outcomes      []Outcome
	appendContent map[string]string
}

// writerStat is per writer kind.
type writerStat struct {
	Ops       int     `json:"ops"`
	Merged    int     `json:"merged"`
	Unchanged int     `json:"unchanged"`
	Conflicts int     `json:"conflicts"`
	Errors    int     `json:"errors"`
	Retries   int     `json:"retries"`
	PerSecond float64 `json:"ops_per_second"`
	Latency   Summary `json:"latency"`
}

func (s *soakRun) dirPath() string        { return s.k.abs(s.o.dir) + "/" }
func (s *soakRun) path(rel string) string { return s.dirPath() + rel }

func (s *soakRun) run(ctx context.Context) (*soakData, error) {
	d := &soakData{Writers: map[string]*writerStat{}}
	var err error
	if d.StartHead, err = s.k.head(ctx); err != nil {
		return nil, fmt.Errorf("read head: %w", err)
	}
	if err := s.setup(ctx); err != nil {
		d.outcomes = s.log.all()
		return d, fmt.Errorf("setup: %w", err)
	}
	if d.SetupHead, err = s.k.head(ctx); err != nil {
		return nil, fmt.Errorf("read head: %w", err)
	}

	stop := make(chan struct{})
	var wg sync.WaitGroup
	start := func(name string, rate float64, f func(n int)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			pace(stop, rate, f)
		}()
	}
	for w := 0; w < s.o.jsonWriters; w++ {
		name := fmt.Sprintf("json%d", w)
		files := s.owned(s.jsonPaths, w, s.o.jsonWriters)
		start(name, s.o.jsonRate, func(n int) { s.jsonWrite(ctx, name, n, files[randInt(len(files))]) })
	}
	for w := 0; w < s.o.appenders; w++ {
		name := fmt.Sprintf("append%d", w)
		start(name, s.o.appendRate, func(n int) { s.appendWrite(ctx, name, n) })
	}
	for w := 0; w < s.o.docWriters; w++ {
		name := fmt.Sprintf("doc%d", w)
		files := s.owned(s.docPaths, w, s.o.docWriters)
		start(name, s.o.docRate, func(n int) { s.docWrite(ctx, name, n, files[randInt(len(files))]) })
	}
	for w := 0; w < s.o.conflictWriters; w++ {
		name := fmt.Sprintf("conflict%d", w)
		files := s.owned(s.conflictPaths, w, s.o.conflictWriters)
		start(name, s.o.conflictRate, func(n int) { s.conflictPair(ctx, name, n, files[randInt(len(files))]) })
	}
	for w := 0; w < s.o.unchangedWriters; w++ {
		name := fmt.Sprintf("unchanged%d", w)
		start(name, s.o.unchangedRate, func(n int) { s.unchangedWrite(ctx, name, n) })
	}
	t0 := time.Now()
	select {
	case <-time.After(s.o.duration):
	case <-ctx.Done():
		d.Notes = append(d.Notes, "interrupted before --duration was up")
	}
	close(stop)
	wg.Wait() // writes in flight finish: stopping mid-call would leave outcomes unknown
	d.WriteSeconds = time.Since(t0).Seconds()

	if d.EndHead, err = s.k.head(context.WithoutCancel(ctx)); err != nil {
		return nil, fmt.Errorf("read head: %w", err)
	}
	d.outcomes = s.log.all()
	s.mu.Lock()
	d.AppendFiles = append([]string(nil), s.appendPaths...)
	s.mu.Unlock()
	d.appendContent = map[string]string{}
	for _, p := range d.AppendFiles {
		f, _, err := s.k.read(context.WithoutCancel(ctx), p, "")
		if err != nil {
			return d, fmt.Errorf("read %s: %w", p, err)
		}
		txt, err := fileText(f)
		if err != nil {
			return d, err
		}
		d.appendContent[p] = txt
	}
	s.stats(d)
	return d, nil
}

// owned returns the files writer w of n owns.
func (s *soakRun) owned(files []string, w, n int) []string {
	var out []string
	for i, f := range files {
		if i%n == w {
			out = append(out, f)
		}
	}
	return out
}

// pace calls f(0), f(1), ... at rate per second until stop closes; rate 0
// means back to back. A random start offset keeps writers out of lockstep.
func pace(stop <-chan struct{}, rate float64, f func(n int)) {
	var interval time.Duration
	if rate > 0 {
		interval = time.Duration(float64(time.Second) / rate)
	}
	sleep := func(d time.Duration) bool {
		if d <= 0 {
			return true
		}
		t := time.NewTimer(d)
		defer t.Stop()
		select {
		case <-stop:
			return false
		case <-t.C:
			return true
		}
	}
	if interval > 0 && !sleep(time.Duration(randN(uint64(interval)))) {
		return
	}
	next := time.Now()
	for n := 0; ; n++ {
		select {
		case <-stop:
			return
		default:
		}
		f(n)
		if interval > 0 {
			next = next.Add(interval)
			if d := time.Until(next); d > 0 {
				if !sleep(d) {
					return
				}
			} else {
				next = time.Now() // fell behind: do not burst to catch up
			}
		}
	}
}

const mergeYAMLHeader = "# Written by genrepo soak"

func (s *soakRun) mergeYAML() []byte {
	rel := s.o.dir
	return []byte(fmt.Sprintf(`%s (run %s). Safe to replace.
rules:
  - paths: ["%s/log/**"]
    strategy: append
retention:
  - paths: ["%s/state/**"]
    keep_versions: %d
`, mergeYAMLHeader, s.k.runID, rel, rel, s.o.keepVersions))
}

// setup writes .hum/merge.yaml (append + retention rules for this run's
// directory), then every starting file in one draft. Both merges are logged
// as outcomes, so the version checks cover them too.
func (s *soakRun) setup(ctx context.Context) error {
	cfgPath := s.k.abs(".hum/merge.yaml")
	f, _, err := s.k.read(ctx, cfgPath, "")
	if err != nil {
		if e, ok := client.AsError(err); !ok || e.Code != apierr.NotFound {
			return fmt.Errorf("read %s: %w", cfgPath, err)
		}
		f = nil
	}
	if f != nil && f.Exists {
		txt, _ := fileText(f)
		if !strings.HasPrefix(txt, mergeYAMLHeader) && !s.o.forceMergeYAML {
			return fmt.Errorf("%s exists and was not written by genrepo; use a test repo or pass --force-merge-yaml", cfgPath)
		}
	}
	if o := s.writeFiles(ctx, "setup", 0, "", "setup", []string{cfgPath},
		[]client.Change{putChange(cfgPath, f, s.mergeYAML())}); o.Result != resMerged {
		return fmt.Errorf("merge.yaml: %s %s %s", o.Result, o.Code, o.Error)
	}

	var changes []client.Change
	for i := 0; i < s.o.jsonFiles && s.o.jsonWriters > 0; i++ {
		p := s.path(fmt.Sprintf("state/s-%03d.json", i))
		s.jsonPaths = append(s.jsonPaths, p)
		changes = append(changes, addChange(p, jsonState("setup", 0)))
	}
	for i := 0; i < s.o.appendFiles && s.o.appenders > 0; i++ {
		sl := &appendSlot{idx: i, path: s.appendPath(i, 0)}
		s.slots = append(s.slots, sl)
		s.appendPaths = append(s.appendPaths, sl.path)
		changes = append(changes, addChange(sl.path, appendHeader(i, 0)))
	}
	for i := 0; i < s.o.docFiles && s.o.docWriters > 0; i++ {
		p := s.path(fmt.Sprintf("docs/doc-%03d.md", i))
		s.docPaths = append(s.docPaths, p)
		changes = append(changes, addChange(p, document(fmt.Sprintf("Document %d", i), "setup", s.o.docLine)))
	}
	for i := 0; i < s.o.conflictFile && s.o.conflictWriters > 0; i++ {
		p := s.path(fmt.Sprintf("conflict/c-%03d.md", i))
		s.conflictPaths = append(s.conflictPaths, p)
		changes = append(changes, addChange(p, []byte("# contested\nline two\nline three\nline four\nline five\n")))
	}
	if len(changes) == 0 {
		return fmt.Errorf("no writers configured")
	}
	if o := s.writeFiles(ctx, "setup", 1, "", "setup", []string{s.dirPath()}, changes); o.Result != resMerged {
		return fmt.Errorf("seed files: %s %s %s", o.Result, o.Code, o.Error)
	}
	return nil
}

func (s *soakRun) appendPath(i, gen int) string {
	return s.path(fmt.Sprintf("log/a-%02d-%03d.md", i, gen))
}

func appendHeader(i, gen int) []byte {
	return []byte(fmt.Sprintf("# Log %d, part %d\n\n", i, gen))
}

func jsonState(writer string, n int) []byte {
	b, _ := json.Marshal(map[string]any{
		"writer": writer, "n": n, "at": time.Now().UTC().Format(time.RFC3339Nano),
		"status": words[randInt(len(words))], "score": randInt(1000),
	})
	return append(b, '\n')
}

// keys returns the three idempotency keys of one logical write.
func (s *soakRun) keys(writer string, n int, sub string) (open, write, merge string) {
	base := fmt.Sprintf("genrepo-%s-%s-%d%s", s.k.runID, writer, n, sub)
	return base + ":open", base + ":write", base + ":merge"
}

// writeFiles opens a draft on paths, writes changes and merges; used where
// the changes do not depend on the current content.
func (s *soakRun) writeFiles(ctx context.Context, writer string, n int, sub, kind string, paths []string, changes []client.Change) Outcome {
	ok, wk, mk := s.keys(writer, n, sub)
	o := Outcome{Writer: writer, Kind: kind, Key: mk, OpenKey: ok, WriteKey: wk, Path: paths[0], Expect: resMerged}
	t := time.Now()
	defer func() { o.LatencyMS = ms(time.Since(t)); o.At = time.Now().UTC(); s.log.add(o) }()
	d, r, err := s.k.open(ctx, "genrepo "+kind, paths, ok)
	o.Retries += r
	if err != nil {
		s.fail(&o, "open", err)
		return o
	}
	o.Draft = d.DraftID
	rr, r, err := s.k.write(ctx, d.DraftID, d.Rev, changes, wk)
	o.Retries += r
	if err != nil {
		s.fail(&o, "write", err)
		return o
	}
	o.Rev = rr.Rev
	s.doMerge(ctx, &o)
	return o
}

// edit is one logical write on one existing path: open, read the file as
// the draft sees it, compute the new content from it, write, merge.
// change returns the new content; returning the same bytes makes an
// "unchanged" write.
func (s *soakRun) edit(ctx context.Context, o *Outcome, n int, change func(cur string) []byte) {
	ok, wk, mk := s.keys(o.Writer, n, "")
	o.Key, o.OpenKey, o.WriteKey = mk, ok, wk
	t := time.Now()
	defer func() { o.LatencyMS = ms(time.Since(t)); o.At = time.Now().UTC(); s.log.add(*o) }()
	d, r, err := s.k.open(ctx, "genrepo "+o.Kind, []string{o.Path}, ok)
	o.Retries += r
	if err != nil {
		s.fail(o, "open", err)
		return
	}
	o.Draft = d.DraftID
	f, r, err := s.k.read(ctx, o.Path, "draft/"+d.DraftID)
	o.Retries += r
	if err != nil {
		s.fail(o, "read", err)
		return
	}
	cur, err := fileText(f)
	if err != nil {
		s.fail(o, "read", err)
		return
	}
	rr, r, err := s.k.write(ctx, d.DraftID, d.Rev, []client.Change{putChange(o.Path, f, change(cur))}, wk)
	o.Retries += r
	if err != nil {
		s.fail(o, "write", err)
		return
	}
	o.Rev = rr.Rev
	s.doMerge(ctx, o)
}

func (s *soakRun) doMerge(ctx context.Context, o *Outcome) {
	m, r, err := s.k.merge(ctx, o.Draft, o.Rev, o.Key)
	o.Retries += r
	if err != nil {
		if e, ok := client.AsError(err); ok && e.Code == apierr.MergeConflict {
			o.Result, o.Code, o.Status, o.respBytes = resConflict, string(e.Code), e.Status, e.Raw
			o.Error = e.Message
			return
		}
		s.fail(o, "merge", err)
		return
	}
	o.Status, o.Seq, o.respBytes = 200, m.Seq, m.Raw
	if m.Unchanged {
		o.Result = resUnchanged
	} else {
		o.Result = resMerged
	}
}

func (s *soakRun) fail(o *Outcome, step string, err error) {
	code, msg, status, raw := errFields(err)
	o.Result, o.Step, o.Code, o.Error, o.respBytes = resError, step, code, msg, raw
	if step == "merge" {
		o.Status = status
	}
}

func (s *soakRun) jsonWrite(ctx context.Context, writer string, n int, path string) {
	o := Outcome{Writer: writer, Kind: "json", Path: path, Expect: resMerged}
	s.edit(ctx, &o, n, func(string) []byte { return jsonState(writer, n) })
}

func (s *soakRun) docWrite(ctx context.Context, writer string, n int, path string) {
	o := Outcome{Writer: writer, Kind: "doc", Path: path, Expect: resMerged}
	token := fmt.Sprintf("%s-%d", writer, n)
	s.edit(ctx, &o, n, func(string) []byte {
		return document("Document "+filepath.Base(path), token, s.o.docLine)
	})
}

func (s *soakRun) unchangedWrite(ctx context.Context, writer string, n int) {
	s.mu.Lock()
	pool := append(append(append(append([]string(nil), s.jsonPaths...), s.docPaths...), s.conflictPaths...), s.appendPaths...)
	s.mu.Unlock()
	if len(pool) == 0 {
		return
	}
	o := Outcome{Writer: writer, Kind: "unchanged", Path: pool[randInt(len(pool))], Expect: resUnchanged}
	s.edit(ctx, &o, n, func(cur string) []byte { return []byte(cur) })
}

// appendWrite adds one line with a unique token to an append file, and
// starts the next generation file once the current one is too big.
func (s *soakRun) appendWrite(ctx context.Context, writer string, n int) {
	sl := s.slots[randInt(len(s.slots))]
	sl.mu.Lock()
	path := sl.path
	sl.mu.Unlock()
	token := fmt.Sprintf("%s-%s-%d", s.k.runID, writer, n)
	o := Outcome{Writer: writer, Kind: "append", Path: path, Expect: resMerged, Line: token}
	size := 0
	s.edit(ctx, &o, n, func(cur string) []byte {
		size = len(cur)
		if cur != "" && !strings.HasSuffix(cur, "\n") {
			cur += "\n"
		}
		return []byte(cur + "- " + token + " " + sentence(4) + "\n")
	})
	if size < s.o.appendMaxBytes {
		return
	}
	sl.mu.Lock()
	defer sl.mu.Unlock()
	if sl.path != path {
		return // someone else rotated already
	}
	next := s.appendPath(sl.idx, sl.gen+1)
	r := s.writeFiles(ctx, writer, n, "-rotate", "append-rotate", []string{next}, []client.Change{addChange(next, appendHeader(sl.idx, sl.gen+1))})
	if r.Result != resMerged {
		return // keep appending to the old file; the failure is in the log
	}
	sl.gen++
	sl.path = next
	s.mu.Lock()
	s.appendPaths = append(s.appendPaths, next)
	s.mu.Unlock()
}

// conflictPair opens two drafts on the same file, has both change line two
// differently, and merges both: the first must merge, the second must get
// MERGE_CONFLICT (an intentional conflict, left in place).
func (s *soakRun) conflictPair(ctx context.Context, writer string, n int, path string) {
	type side struct {
		o   Outcome
		f   *client.FileResponse
		cur string
	}
	sides := [2]*side{}
	for i, tag := range []string{"a", "b"} {
		ok, wk, mk := s.keys(writer, n, tag)
		sides[i] = &side{o: Outcome{Writer: writer, Kind: "conflict-" + tag, Path: path, Key: mk, OpenKey: ok, WriteKey: wk,
			Expect: resMerged}}
	}
	sides[1].o.Expect, sides[1].o.Intentional = resConflict, true
	t := time.Now()
	finish := func(sd *side) {
		sd.o.LatencyMS = ms(time.Since(t))
		sd.o.At = time.Now().UTC()
		s.log.add(sd.o)
	}
	// Both drafts open and read before either writes, so they share a base.
	for _, sd := range sides {
		d, r, err := s.k.open(ctx, "genrepo "+sd.o.Kind, []string{path}, sd.o.OpenKey)
		sd.o.Retries += r
		if err != nil {
			s.fail(&sd.o, "open", err)
			continue
		}
		sd.o.Draft = d.DraftID
		sd.o.Rev = d.Rev
		f, r, err := s.k.read(ctx, path, "draft/"+d.DraftID)
		sd.o.Retries += r
		if err == nil {
			sd.cur, err = fileText(f)
		}
		if err != nil {
			s.fail(&sd.o, "read", err)
			continue
		}
		sd.f = f
	}
	for i, sd := range sides {
		if sd.o.Result != "" {
			continue
		}
		lines := strings.SplitAfter(sd.cur, "\n")
		if len(lines) < 3 {
			s.fail(&sd.o, "read", fmt.Errorf("%s has %d lines, want at least 3", path, len(lines)))
			continue
		}
		lines[1] = fmt.Sprintf("line two by %s %d%s\n", writer, n, []string{"a", "b"}[i])
		rr, r, err := s.k.write(ctx, sd.o.Draft, sd.o.Rev, []client.Change{putChange(path, sd.f, []byte(strings.Join(lines, "")))}, sd.o.WriteKey)
		sd.o.Retries += r
		if err != nil {
			s.fail(&sd.o, "write", err)
			continue
		}
		sd.o.Rev = rr.Rev
	}
	for _, sd := range sides {
		if sd.o.Result == "" {
			s.doMerge(ctx, &sd.o)
		}
		finish(sd)
	}
}

// stats fills the per-writer-kind numbers.
func (s *soakRun) stats(d *soakData) {
	lat := map[string][]time.Duration{}
	for _, o := range d.outcomes {
		w := d.Writers[o.Kind]
		if w == nil {
			w = &writerStat{}
			d.Writers[o.Kind] = w
		}
		w.Ops++
		w.Retries += o.Retries
		switch o.Result {
		case resMerged:
			w.Merged++
		case resUnchanged:
			w.Unchanged++
		case resConflict:
			w.Conflicts++
		default:
			w.Errors++
		}
		if o.Result != resError {
			lat[o.Kind] = append(lat[o.Kind], time.Duration(o.LatencyMS*float64(time.Millisecond)))
		}
		if o.Intentional && o.Draft != "" {
			d.Intentional = append(d.Intentional, o.Draft)
		}
		d.Ops++
	}
	merges := 0
	for kind, w := range d.Writers {
		w.Latency = Summarize(lat[kind])
		if d.WriteSeconds > 0 && kind != "setup" {
			w.PerSecond = float64(w.Ops) / d.WriteSeconds
		}
		merges += w.Merged + w.Unchanged
	}
	if d.WriteSeconds > 0 {
		merges -= d.Writers["setup"].mergedOrZero()
		d.MergesPerSec = float64(merges) / d.WriteSeconds
	}
}

func (w *writerStat) mergedOrZero() int {
	if w == nil {
		return 0
	}
	return w.Merged + w.Unchanged
}

func printSoak(w io.Writer, rep *Report, d *soakData) {
	fmt.Fprintf(w, "# genrepo soak (acceptance row 20): %s\n\n", rep.headline())
	fmt.Fprintf(w, "Server %s, directory `%s`, run %s, %s in all.\n\n", rep.Server, rep.Dir, rep.RunID,
		rep.Finished.Sub(rep.Started).Round(time.Second))
	if d != nil {
		fmt.Fprintf(w, "Writers ran %.1fs. main went %d -> %d (setup to %d). %d logical writes, %.1f merges/s.\n\n",
			d.WriteSeconds, d.StartHead, d.EndHead, d.SetupHead, d.Ops, d.MergesPerSec)
		fmt.Fprintln(w, "| writer | writes | per s | new version | unchanged | conflict | error | retries | p50 ms | p90 ms | p99 ms | max ms |")
		fmt.Fprintln(w, "|---|---|---|---|---|---|---|---|---|---|---|---|")
		kinds := make([]string, 0, len(d.Writers))
		for k := range d.Writers {
			kinds = append(kinds, k)
		}
		sort.Strings(kinds)
		for _, k := range kinds {
			s := d.Writers[k]
			fmt.Fprintf(w, "| %s | %d | %.2f | %d | %d | %d | %d | %d | %s | %s | %s | %s |\n", k, s.Ops, s.PerSecond,
				s.Merged, s.Unchanged, s.Conflicts, s.Errors, s.Retries,
				fmtMS(s.Latency.P50MS), fmtMS(s.Latency.P90MS), fmtMS(s.Latency.P99MS), fmtMS(s.Latency.MaxMS))
		}
		fmt.Fprintln(w, "\nLatency is one whole logical write (open, read, write, merge), retries included.")
		fmt.Fprintln(w)
	}
	writeChecks(w, rep.Checks)
	for _, n := range rep.Notes {
		fmt.Fprintf(w, "\nNote: %s\n", n)
	}
	fmt.Fprintf(w, "\nJSON report: %s\nOutcome log: %s\n", rep.Out, rep.OutcomeLog)
}
