// Package verify is the read-only check job of design 16.4: it re-reads a
// sample (or all) of the stored content and checks it against the blobs
// registry, re-walks the audit and changeset hash chains, and rebuilds
// sampled versions of a line from its change log to compare them with the
// interval tables (path_versions, dir_versions). The restore drill of 16.3
// runs it after rebuilding a database.
//
// Run never writes: it reads PostgreSQL and the object store and returns a
// Report listing every problem with where it is (blob hash, audit id, or
// version + path). tools/humverify is the command line around it.
package verify

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/airingursb/hum/internal/core"
)

// Check names, also the values Options.Checks accepts.
const (
	CheckContent = "content"
	CheckAudit   = "audit"
	CheckTree    = "tree"
	CheckLevels  = "level_coverage"
)

// AllChecks is the default order of the checks.
//
// CheckLevels is not in it yet: it runs only when Options.Checks names it
// (humverify --checks content,audit,tree,level_coverage). It joins the default
// once tools/humverify's tests stop pinning the default to three checks.
var AllChecks = []string{CheckContent, CheckAudit, CheckTree}

// KnownChecks are the values Options.Checks accepts.
var KnownChecks = []string{CheckContent, CheckAudit, CheckTree, CheckLevels}

// Defaults for zero Options fields.
const (
	DefaultRatio       = 0.01
	DefaultVersions    = 5
	DefaultRef         = "main"
	DefaultParallel    = 8
	DefaultMaxProblems = 1000
)

// Options tunes one run. The zero value is the daily job of 16.4: 1% of the
// content, the audit and changeset chains, and 5 versions of main.
type Options struct {
	// Ratio is the share of blobs rows re-read (0 < Ratio <= 1); 0 means
	// DefaultRatio. At least one row is read when the table is not empty.
	Ratio float64
	// Full re-reads every blob and, for the tree check, also checks every
	// interval row of the line against the change log (the monthly run of
	// 16.4). It does not change how many versions are rebuilt into a full
	// directory tree: that is still Versions.
	Full bool
	// AllowSkip lets a run pass when some picked blobs could not be
	// hash-checked (Check.Skipped: a compression this build cannot decode,
	// only their stored length was checked). Without it such a run fails, so
	// a green report always means every picked blob was hashed.
	AllowSkip bool
	// Seed drives every random choice; the same seed over the same data picks
	// the same blobs and versions. 0 picks a random seed, which the report
	// records so the run can be repeated.
	Seed int64
	// Versions is how many versions of the line the tree check rebuilds; the
	// head is always one of them. 0 means DefaultVersions, < 0 every version
	// (one interval-table read and compare per version: O(versions × files),
	// hours on a long line; Full's interval checks already cover every
	// version's files and are much cheaper).
	Versions int
	// Ref is the line whose versions are rebuilt; "" means main.
	Ref string
	// AuditFromID starts the audit chain at an already verified anchor (13.10).
	AuditFromID int64
	// Checks limits the run to some of AllChecks; empty means all.
	Checks []string
	// Parallel bounds concurrent object reads; 0 means DefaultParallel.
	Parallel int
	// MaxProblems caps the problems listed per check (the rest are counted in
	// Check.Truncated); 0 means DefaultMaxProblems.
	MaxProblems int
	// Levels is the deployment level config the level_coverage check
	// compiles the policy with; nil means core.DefaultLevelConfig(), and then
	// the check ends with an error when levels_used names a level that config
	// does not know (a deployment with its own levels file). It must be the
	// config humd runs with (HUM_LEVELS_FILE). There is no store.LoadLevels on
	// this branch yet; when it lands, humverify should load the same file and
	// pass it here.
	Levels *core.LevelConfig
	// LevelsStatementTimeout is the statement_timeout the level_coverage
	// transaction sets for itself (SET LOCAL, overriding the connection's);
	// 0 means DefaultLevelsStatementTimeout, < 0 keeps the connection's. A
	// statement that runs past it ends the check with an error.
	LevelsStatementTimeout time.Duration
}

// Status of one check.
type Status string

const (
	StatusOK     Status = "ok"     // ran, found nothing
	StatusFailed Status = "failed" // ran, found problems
	StatusError  Status = "error"  // could not finish (database or object store error)
)

// Problem kinds. Content: the blob is named by Blob. Audit: AuditID, or
// Chain + Seq for a line's changeset chain (the VerifyProblem values of
// core). Tree: Seq + Path on Report.Ref, or Chain + Seq + Path for the
// retention checks that cover every line.
const (
	ProblemObjectMissing  = "object_missing"      // no object at the blob's key
	ProblemObjectRead     = "object_read_error"   // the object store failed reading it
	ProblemSizeMismatch   = "size_mismatch"       // object length != blobs.size (or stored_size)
	ProblemHashMismatch   = "sha256_mismatch"     // sha256 of the object != blobs.sha256
	ProblemGitSHA1        = "git_sha1_mismatch"   // git blob sha1 != blobs.git_sha1
	ProblemUnknownCompr   = "unknown_compression" // blobs.compression has no decoder here
	ProblemPurgedObject   = "purged_object"       // an object of hard-deleted content (purges row) is still stored; purge it again
	ProblemFileMissing    = "file_missing"        // the change log has the file, path_versions does not
	ProblemFileExtra      = "file_extra"          // path_versions has the file, the change log does not
	ProblemBlobMismatch   = "blob_mismatch"       // both have it with different content
	ProblemModeMismatch   = "mode_mismatch"       // both have it with different mode
	ProblemOverlap        = "interval_overlap"    // two intervals of one path cover the same version
	ProblemBlobUnknown    = "blob_not_registered" // path_versions names a blob with no blobs row (a reclaimed row still counts)
	ProblemDirMissing     = "dir_missing"         // files exist under it but it has no dir_versions row
	ProblemDirExtra       = "dir_extra"           // dir_versions row for a directory with nothing under it
	ProblemDirCount       = "dir_children_mismatch"
	ProblemOpenWithout    = "interval_without_change" // an interval starts at a version whose change log does not write it (Full)
	ProblemCloseWithout   = "close_without_change"    // an interval ends at a version whose change log does not touch it (Full)
	ProblemChangeNoOpen   = "change_without_interval" // the change log writes a file but no interval starts there (Full)
	ProblemChangeNoClose  = "change_without_close"    // the change log replaces a file but no interval ends there (Full)
	ProblemBadInterval    = "bad_interval"            // to_seq <= from_seq, or past the head (Full)
	ProblemDirOverlap     = "dir_interval_overlap"    // (Full)
	ProblemRefMissing     = "ref_missing"
	ProblemContentChanged = string(core.VerifyContentChanged)
	// level_coverage: Path's content (Blob) has no live blobs row at a level
	// >= the path's level under the current policy.
	ProblemLevelNotCovered = "level_not_covered"
)

// Retention problem kinds (6.13), part of the tree check. blob_reclaimed is
// reported at every rebuilt version of Options.Ref (Seq + Path) and, with
// Full, for every path_versions row of any line (on Options.Ref only for
// the (blob, file) pairs not already reported at a rebuilt version, so not
// twice); the others only with Full, over every line. The Full ones carry the line name in Chain, Seq + Path
// on that line. See retentionChecks for what each one means.
const (
	ProblemInPrunedRange  = "interval_in_pruned_range" // a path_versions row overlaps a pruned_ranges row of the file (Full)
	ProblemBadPrunedRange = "bad_pruned_range"         // pruned_ranges from_seq >= to_seq (Full)
	ProblemPrunedOverlap  = "pruned_range_overlap"     // two pruned_ranges rows of one file overlap (Full)
	ProblemPrunedCount    = "pruned_change_count"      // change_count != changes of the file in the range (Full)
	ProblemPrunedDelete   = "pruned_range_has_delete"  // the change log deletes the file inside the range (Full)
	ProblemPrunedLatest   = "pruned_latest_version"    // a pruned range holds the file's latest version on its line (Full)
	ProblemBlobReclaimed  = "blob_reclaimed"           // path_versions names a blob whose every blobs row is reclaimed
	// A draft that still counts (open, or closed within the restore window
	// + 1 day), or an unexpired upload of one, names a blob whose every
	// blobs row is reclaimed (Full). Chain is "draft/<id>", Seq the row's
	// draft revision (0 for an upload); see draftRefsSQL.
	ProblemBlobReclaimedDraft = "blob_reclaimed_draft_ref"
)

// Problem is one thing that did not match.
type Problem struct {
	Kind    string `json:"kind"`
	Blob    string `json:"blob,omitempty"`     // "sha256:<hex>"
	Chain   string `json:"chain,omitempty"`    // "audit" or a line name
	AuditID int64  `json:"audit_id,omitempty"` // audit_log.id
	Seq     int64  `json:"seq,omitempty"`      // version on the line (Chain, or Report.Ref for tree)
	Path    string `json:"path,omitempty"`
	Detail  string `json:"detail,omitempty"`
}

// Check is the result of one of AllChecks.
type Check struct {
	Name   string `json:"name"`
	Status Status `json:"status"`
	// Total is the population: blobs rows, audit rows + changesets, or
	// versions on the line.
	Total int64 `json:"total"`
	// Checked is how many of them were actually checked.
	Checked int64 `json:"checked"`
	// Skipped were picked but their content could not be hash-checked (a
	// compression this build cannot decode; only the stored length was
	// checked); see Note. They fail the check unless Options.AllowSkip.
	Skipped   int64     `json:"skipped,omitempty"`
	Versions  []int64   `json:"versions,omitempty"` // tree: the versions rebuilt
	Problems  []Problem `json:"problems,omitempty"`
	Truncated int       `json:"truncated,omitempty"` // problems found beyond MaxProblems
	// Pending are level_coverage problems under a prefix whose reclassify job
	// has not finished: listed, but they do not fail the check (at most
	// MaxProblems; Note gives the total).
	Pending []Problem `json:"pending,omitempty"`
	Note    string    `json:"note,omitempty"`
	Error   string    `json:"error,omitempty"`
}

// Report is the outcome of Run.
type Report struct {
	OK    bool    `json:"ok"`
	Mode  string  `json:"mode"` // "sample" or "full"
	Ratio float64 `json:"ratio"`
	Seed  int64   `json:"seed"`
	Ref   string  `json:"ref"`
	// Skipped is the number of picked blobs whose content was not
	// hash-checked (sum of Check.Skipped). Unless AllowSkip it fails the run.
	Skipped   int64     `json:"skipped,omitempty"`
	AllowSkip bool      `json:"allow_skip,omitempty"`
	StartedAt time.Time `json:"started_at"`
	Duration  string    `json:"duration"`
	Checks    []Check   `json:"checks"`
	Summary   string    `json:"summary"`
}

// Check returns the named check, or nil when it did not run.
func (r Report) Check(name string) *Check {
	for i := range r.Checks {
		if r.Checks[i].Name == name {
			return &r.Checks[i]
		}
	}
	return nil
}

func (o *Options) normalize() error {
	if o.Ratio == 0 {
		o.Ratio = DefaultRatio
	}
	if o.Ratio < 0 || o.Ratio > 1 {
		return fmt.Errorf("verify: ratio %v not in (0, 1]", o.Ratio)
	}
	if o.Full {
		o.Ratio = 1
	}
	if o.Versions == 0 {
		o.Versions = DefaultVersions
	}
	if o.Ref == "" {
		o.Ref = DefaultRef
	}
	if o.Parallel <= 0 {
		o.Parallel = DefaultParallel
	}
	if o.MaxProblems <= 0 {
		o.MaxProblems = DefaultMaxProblems
	}
	if o.Seed == 0 {
		o.Seed = time.Now().UnixNano()
		if o.Seed == 0 {
			o.Seed = 1
		}
	}
	if len(o.Checks) == 0 {
		o.Checks = AllChecks
	}
	for _, c := range o.Checks {
		switch c {
		case CheckContent, CheckAudit, CheckTree, CheckLevels:
		default:
			return fmt.Errorf("verify: unknown check %q (want %s)", c, strings.Join(KnownChecks, ", "))
		}
	}
	return nil
}

// Run performs the checks. The error is only for bad options or a missing
// pool; a check that cannot finish is reported with StatusError and makes
// the report not OK.
func Run(ctx context.Context, pool *pgxpool.Pool, objects core.ObjectStore, opts Options) (Report, error) {
	if pool == nil {
		return Report{}, errors.New("verify: nil pool")
	}
	if err := opts.normalize(); err != nil {
		return Report{}, err
	}
	start := time.Now()
	rep := Report{Mode: "sample", Ratio: opts.Ratio, Seed: opts.Seed, Ref: opts.Ref, AllowSkip: opts.AllowSkip, StartedAt: start.UTC()}
	if opts.Full {
		rep.Mode = "full"
	}
	for _, name := range opts.Checks {
		c := &checker{name: name, max: opts.MaxProblems, allowSkip: opts.AllowSkip}
		var err error
		switch name {
		case CheckContent:
			if objects == nil {
				err = errors.New("no object store configured")
				break
			}
			err = checkContent(ctx, pool, objects, opts, c)
		case CheckAudit:
			err = checkAudit(ctx, pool, opts, c)
		case CheckTree:
			err = checkTree(ctx, pool, opts, c)
		case CheckLevels:
			err = checkLevels(ctx, pool, opts, c)
		}
		rep.Checks = append(rep.Checks, c.finish(err))
	}
	rep.OK = true
	for _, c := range rep.Checks {
		if c.Status != StatusOK {
			rep.OK = false
		}
	}
	for _, c := range rep.Checks {
		rep.Skipped += c.Skipped
	}
	rep.Duration = time.Since(start).Round(time.Millisecond).String()
	rep.Summary = summary(rep)
	return rep, nil
}

// checker collects one check's counters and problems.
type checker struct {
	name      string
	max       int
	allowSkip bool
	res       Check
	truncated int
}

func (c *checker) add(p Problem) {
	if len(c.res.Problems) >= c.max {
		c.truncated++
		return
	}
	c.res.Problems = append(c.res.Problems, p)
}

func (c *checker) finish(err error) Check {
	r := c.res
	r.Name = c.name
	r.Truncated = c.truncated
	switch {
	case err != nil:
		r.Status = StatusError
		r.Error = err.Error()
	case len(r.Problems) > 0 || r.Truncated > 0:
		r.Status = StatusFailed
	case r.Skipped > 0 && !c.allowSkip:
		r.Status = StatusFailed
	default:
		r.Status = StatusOK
	}
	return r
}

func summary(r Report) string {
	var parts []string
	for _, c := range r.Checks {
		n := len(c.Problems) + c.Truncated
		var s string
		switch c.Status {
		case StatusError:
			s = fmt.Sprintf("%s: error (%s)", c.Name, c.Error)
		case StatusFailed:
			if n > 0 {
				s = fmt.Sprintf("%s: %d problem(s), first %s", c.Name, n, where(c.Problems[0]))
			} else {
				s = fmt.Sprintf("%s: failed", c.Name)
			}
		default:
			s = fmt.Sprintf("%s: ok", c.Name)
		}
		switch c.Name {
		case CheckContent:
			s += fmt.Sprintf(" [%d of %d blobs", c.Checked, c.Total)
			if c.Skipped > 0 {
				s += fmt.Sprintf(", %d not hash-checked", c.Skipped)
			}
			s += "]"
		case CheckAudit:
			s += fmt.Sprintf(" [%d entries]", c.Checked)
		case CheckTree:
			s += fmt.Sprintf(" [%d of %d versions]", c.Checked, c.Total)
		case CheckLevels:
			s += fmt.Sprintf(" [%d of %d references", c.Checked, c.Total)
			if len(c.Pending) > 0 {
				s += fmt.Sprintf(", %d pending reclassify", len(c.Pending))
			}
			s += "]"
		}
		parts = append(parts, s)
	}
	head := "hum verify OK"
	if !r.OK {
		head = "hum verify FAILED"
	}
	// Skipped blobs lead the line: an "OK" that did not hash everything must
	// not read like a clean one.
	switch {
	case r.Skipped > 0 && r.AllowSkip:
		head += fmt.Sprintf(" (%d blob(s) could not be decoded and were not hash-checked; allowed by --allow-skip)", r.Skipped)
	case r.Skipped > 0:
		head += fmt.Sprintf(" (%d blob(s) could not be decoded and were not hash-checked; --allow-skip to accept)", r.Skipped)
	}
	return fmt.Sprintf("%s (%s, seed %d): %s", head, r.Mode, r.Seed, strings.Join(parts, "; "))
}

// where renders a problem's location for the summary line.
func where(p Problem) string {
	loc := p.Kind
	switch {
	case p.Kind == ProblemLevelNotCovered:
		loc += " " + p.Path + " " + p.Blob
	case p.Chain != "" && p.AuditID == 0:
		// a line's changeset chain, or a retention problem on some line
		loc += fmt.Sprintf(" %s@%d", p.Chain, p.Seq)
		if p.Path != "" {
			loc += " " + p.Path
		}
	case p.Blob != "":
		loc += " " + p.Blob
	case p.AuditID != 0:
		loc += fmt.Sprintf(" audit id %d", p.AuditID)
	case p.Path != "" || p.Seq != 0:
		loc += fmt.Sprintf(" @%d %s", p.Seq, p.Path)
	}
	return loc
}

// newRand is the run's deterministic source.
func newRand(seed int64, stream uint64) *rand.Rand {
	return rand.New(rand.NewPCG(uint64(seed), stream))
}

func hashText(b []byte) string {
	return fmt.Sprintf("sha256:%x", b)
}
