// Command humbundle makes the daily cold backup git bundles of design 16.3:
// for each repo, the whole history (the imported history plus the commits
// hum's export rules give main after the cutover) as one `git bundle`, put in
// object storage at backup/bundles/l{level}/<repo>/<UTC date>.bundle, in the
// storage of the repo's highest level (see Levels below). A restore drill
// compares the bundle's head with the tree rebuilt from the interval tables;
// if hum and PostgreSQL are both lost, `git clone <file>.bundle` reads the
// history back with plain git.
//
// It reads PostgreSQL and object storage directly with the same settings as
// humd, and never changes the export progress (repos.last_exported_*,
// git_map): a bundle does not stand in for an export.
//
//	humbundle -repo hum                 one repo
//	humbundle -repo hum,docs            several
//	humbundle -all                      every repo the key can see
//
// Flags (each falls back to the environment variable in brackets):
//
//	-dsn       PostgreSQL DSN [HUM_PG_DSN]; required
//	-repo      comma-separated repo names [HUM_BUNDLE_REPOS]
//	-all       every repo
//	-remote    git remote holding the imported history [HUM_BUNDLE_REMOTE];
//	           default the repo's export remote; one repo only
//	-branch    branch name inside the bundle; default the repo's default branch, else main
//	-key       object key; default backup/bundles/l{level}/<repo>/<UTC date>.bundle;
//	           one repo only, and it must be under backup/bundles/l{level}/<repo>/ too
//	           (that repo's level and that repo's name)
//	-committer-name, -committer-email
//	           committer of the exported commits [HUM_GIT_COMMITTER_NAME,
//	           HUM_GIT_COMMITTER_EMAIL]; required, no default
//
// Environment, as for humd: HUM_FS_DIR or HUM_S3_ENDPOINT with HUM_S3_BUCKET,
// HUM_S3_ACCESS_KEY, HUM_S3_SECRET_KEY (and HUM_S3_REGION,
// HUM_S3_PUBLIC_ENDPOINT, HUM_S3_VIRTUAL_HOST); HUM_LEVELS_FILE, the level
// config with each level's storage (default: every level on the main
// backend); HUM_KEY or HUM_KEY_FILE, a
// key whose paths cover the whole repo; HUM_GIT_WORKDIR; HUM_GIT_HOST,
// HUM_GIT_USERNAME, HUM_GIT_PASSWORD or HUM_GIT_PASSWORD_FILE,
// HUM_GIT_SSH_COMMAND for the remote.
//
// Prints the committer it uses on stderr, then one JSON line per repo on
// stdout (each with a "committer" field). Exit status: 0 when every bundle
// was uploaded, 1 when any failed, 2 on bad usage or when it could not start.
//
// # Committer
//
// The committer must be exactly humd's HUM_GIT_COMMITTER_NAME and
// HUM_GIT_COMMITTER_EMAIL: it is part of every exported commit id. humbundle
// has no default and refuses to start without both. Once a repo has been
// exported, a wrong committer fails the run (the rebuilt commits do not match
// repos.last_exported_sha); before the first export there is nothing to
// compare with, so a wrong one would give a bundle whose commit ids differ
// from what the export will push, and still report success. A humd running
// on its defaults uses hum / hum@localhost; pass those explicitly.
//
// # Disk
//
// Each repo is built in a temporary directory under HUM_GIT_WORKDIR (default
// the system temp directory), removed when the repo is done: the bare repo
// with the fetched imported history and the commits built from hum, plus the
// bundle file itself before upload. Allow about 2 to 3 times the size of the
// repo's packed git history (the largest repo, as repos are done one at a
// time).
//
// # Fetching the imported history
//
// For an imported repo the history before the cutover comes from a git
// remote: humbundle first asks for the imported head by commit id
// (+<sha>:refs/hum/src/imported-head), which brings only that history; if
// the server refuses fetching by id, it fetches every branch instead.
//
// # Keys and reruns
//
// The default key is per repo and UTC day, so running again on the same day
// overwrites that day's bundle (with object versioning on, the old one is
// kept as a previous version). Use -key for an extra copy.
//
// # Levels
//
// A bundle holds the repo's whole history, restricted files included, so it
// goes to the storage of the highest level of the repo's content (13.4,
// 16.3, #148): the highest blobs.level of any blob an interval row
// (path_versions, on any line) under the repo's prefix refers to. A blob
// stored at several levels counts with the highest one. A repo with no
// such row gets the config's default level. One bundle per repo, not one
// per level: splitting the history would change its commit ids.
//
// The level counts only what is still in path_versions. Versions whose
// interval rows the retention prune removed (6.13), and the history before
// the cutover that is fetched from the git remote, are in the bundle but not
// in the measure: restricted content that exists only there does not raise
// the bundle's level.
//
// The level is decided before the history is read and again right before
// the upload. If it rose in between (a merge brought higher-level content),
// nothing is uploaded and the repo is bundled once more at the new level; if
// it rises again, that repo's line has an error (gitbridge's "level rose
// ... run again") and the exit status is 1: run humbundle again. With -key
// there is no second build, as the key names the old level: the line's error
// gives the old and new level and the directory the key must be under; drop
// -key or change it and run again.
//
// The key carries the level (backup/bundles/l{level}/<repo>/...); the bundle
// is put in the backend and under the prefix the level config gives that
// level's blobs. -key must name the repo's level and the repo itself. When a
// repo's level rises, its earlier bundles stay where they were, at the old
// level; nothing moves or deletes them, and gitbridge.OpenRepoBundle with
// the new level does not find the older days (open them with the old level,
// or by key). Bundles written before levels
// (backup/bundles/<repo>/<date>.bundle, main backend) are still found by
// gitbridge.OpenRepoBundle.
package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path"
	"strings"
	"syscall"
	"time"

	"github.com/airingursb/hum/internal/core"
	"github.com/airingursb/hum/internal/core/pgcore"
	"github.com/airingursb/hum/internal/gitbridge"
	"github.com/airingursb/hum/internal/store"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	os.Exit(run(ctx, os.Args[1:], os.Getenv, os.Stdout, os.Stderr))
}

// options is everything run needs, from flags and environment.
type options struct {
	dsn    string
	repos  []string
	all    bool
	remote string
	branch string
	key    string

	fsDir      string
	s3         *store.S3Config
	levelsFile string

	secret    string
	committer gitbridge.Identity
	workDir   string
	git       gitEnv

	// beforeRecheck, when set (tests only, not a flag), runs right before a
	// repo's level is decided again ahead of the upload.
	beforeRecheck func(repo string)
}

type gitEnv struct {
	host, username, password, sshCommand string
}

type usageError struct{ msg string }

func (e usageError) Error() string { return e.msg }

func parse(args []string, getenv func(string) string, stderr io.Writer) (options, error) {
	var o options
	fs := flag.NewFlagSet("humbundle", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var repos string
	fs.StringVar(&o.dsn, "dsn", getenv("HUM_PG_DSN"), "PostgreSQL DSN (HUM_PG_DSN)")
	fs.StringVar(&repos, "repo", getenv("HUM_BUNDLE_REPOS"), "comma-separated repo names (HUM_BUNDLE_REPOS)")
	fs.BoolVar(&o.all, "all", false, "bundle every repo")
	fs.StringVar(&o.remote, "remote", getenv("HUM_BUNDLE_REMOTE"), "git remote with the imported history; default the export remote (HUM_BUNDLE_REMOTE)")
	fs.StringVar(&o.branch, "branch", "", "branch name inside the bundle; default the repo's default branch, else main")
	fs.StringVar(&o.key, "key", "", "object key under backup/bundles/l{level}/<repo>/; default backup/bundles/l{level}/<repo>/<UTC date>.bundle")
	fs.StringVar(&o.committer.Name, "committer-name", getenv("HUM_GIT_COMMITTER_NAME"), "committer name of exported commits, humd's (HUM_GIT_COMMITTER_NAME); required")
	fs.StringVar(&o.committer.Email, "committer-email", getenv("HUM_GIT_COMMITTER_EMAIL"), "committer email of exported commits, humd's (HUM_GIT_COMMITTER_EMAIL); required")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return o, err
		}
		return o, usageError{err.Error()}
	}
	if fs.NArg() > 0 {
		return o, usageError{"unexpected arguments: " + strings.Join(fs.Args(), " ")}
	}
	for _, r := range strings.Split(repos, ",") {
		if r = strings.TrimSpace(r); r != "" {
			o.repos = append(o.repos, r)
		}
	}
	var errs []string
	bad := func(format string, a ...any) { errs = append(errs, fmt.Sprintf(format, a...)) }
	if o.dsn == "" {
		bad("-dsn or HUM_PG_DSN is required")
	}
	switch {
	case o.all && len(o.repos) > 0:
		bad("give -repo or -all, not both")
	case !o.all && len(o.repos) == 0:
		bad("-repo (or HUM_BUNDLE_REPOS) or -all is required")
	}
	if (o.remote != "" || o.key != "") && len(o.repos) != 1 {
		bad("-remote and -key need exactly one -repo")
	}

	o.fsDir = getenv("HUM_FS_DIR")
	o.levelsFile = getenv(store.LevelsFileEnv)
	if ep := getenv("HUM_S3_ENDPOINT"); ep != "" {
		o.s3 = &store.S3Config{
			Endpoint: ep, PublicEndpoint: getenv("HUM_S3_PUBLIC_ENDPOINT"), Region: getenv("HUM_S3_REGION"),
			Bucket: getenv("HUM_S3_BUCKET"), AccessKeyID: getenv("HUM_S3_ACCESS_KEY"), SecretKey: getenv("HUM_S3_SECRET_KEY"),
			VirtualHost: getenv("HUM_S3_VIRTUAL_HOST") == "true",
		}
		if o.s3.Region == "" {
			o.s3.Region = "us-east-1"
		}
		for _, v := range [][2]string{{"HUM_S3_BUCKET", o.s3.Bucket}, {"HUM_S3_ACCESS_KEY", o.s3.AccessKeyID}, {"HUM_S3_SECRET_KEY", o.s3.SecretKey}} {
			if v[1] == "" {
				bad("%s is required with HUM_S3_ENDPOINT", v[0])
			}
		}
	}
	switch {
	case o.s3 != nil && o.fsDir != "":
		bad("set HUM_S3_ENDPOINT or HUM_FS_DIR, not both")
	case o.s3 == nil && o.fsDir == "":
		bad("object storage is required: HUM_S3_ENDPOINT or HUM_FS_DIR")
	}

	o.secret = strings.TrimSpace(getenv("HUM_KEY"))
	if o.secret == "" {
		if f := getenv("HUM_KEY_FILE"); f != "" {
			b, err := os.ReadFile(f)
			if err != nil {
				bad("HUM_KEY_FILE: %v", err)
			}
			o.secret = strings.TrimSpace(string(b))
		}
	}
	if o.secret == "" {
		bad("HUM_KEY or HUM_KEY_FILE is required (a key whose paths cover the whole repo)")
	}

	// No default: the committer is in every exported commit id, and before a
	// repo's first export there is no recorded commit to catch a wrong one.
	o.committer.Name, o.committer.Email = strings.TrimSpace(o.committer.Name), strings.TrimSpace(o.committer.Email)
	if o.committer.Name == "" {
		bad("-committer-name or HUM_GIT_COMMITTER_NAME is required (humd's; no default)")
	}
	if o.committer.Email == "" {
		bad("-committer-email or HUM_GIT_COMMITTER_EMAIL is required (humd's; no default)")
	}
	o.workDir = getenv("HUM_GIT_WORKDIR")
	o.git = gitEnv{host: strings.ToLower(getenv("HUM_GIT_HOST")), username: getenv("HUM_GIT_USERNAME"),
		password: getenv("HUM_GIT_PASSWORD"), sshCommand: getenv("HUM_GIT_SSH_COMMAND")}
	if f := getenv("HUM_GIT_PASSWORD_FILE"); f != "" && o.git.password == "" {
		b, err := os.ReadFile(f)
		if err != nil {
			bad("HUM_GIT_PASSWORD_FILE: %v", err)
		}
		o.git.password = strings.TrimSpace(string(b))
	}
	if o.git.username != "" && (o.git.host == "" || o.git.password == "") {
		bad("HUM_GIT_USERNAME needs HUM_GIT_HOST and HUM_GIT_PASSWORD (credentials go to that host only)")
	}
	if len(errs) > 0 {
		return o, usageError{strings.Join(errs, "\n")}
	}
	return o, nil
}

// credentials hands the https credentials only to the configured host and
// the ssh command only to ssh remotes, as humd does (D22).
func (g gitEnv) credentials() gitbridge.CredentialFunc {
	if g.username == "" && g.sshCommand == "" {
		return nil
	}
	return func(remote string) (gitbridge.Credentials, bool, error) {
		if strings.HasPrefix(remote, "https://") {
			u, err := url.Parse(remote)
			if err != nil || g.username == "" || !strings.EqualFold(u.Hostname(), g.host) || u.Port() != "" {
				return gitbridge.Credentials{}, false, nil
			}
			return gitbridge.Credentials{Username: g.username, Password: g.password}, true, nil
		}
		at, colon := strings.IndexByte(remote, '@'), strings.IndexByte(remote, ':')
		scp := at > 0 && colon > at && !strings.Contains(remote[:colon], "/")
		if g.sshCommand != "" && (strings.HasPrefix(remote, "ssh://") || scp) {
			return gitbridge.Credentials{SSHCommand: g.sshCommand}, true, nil
		}
		return gitbridge.Credentials{}, false, nil
	}
}

func run(ctx context.Context, args []string, getenv func(string) string, stdout, stderr io.Writer) int {
	return runWith(ctx, args, getenv, stdout, stderr, nil)
}

// runWith is run with options.beforeRecheck set (tests).
func runWith(ctx context.Context, args []string, getenv func(string) string, stdout, stderr io.Writer, beforeRecheck func(repo string)) int {
	o, err := parse(args, getenv, stderr)
	if errors.Is(err, flag.ErrHelp) {
		return 0
	}
	if err != nil {
		fmt.Fprintf(stderr, "humbundle: %v\n", err)
		return 2
	}
	o.beforeRecheck = beforeRecheck
	fmt.Fprintf(stderr, "humbundle: committer %s <%s> (must be humd's HUM_GIT_COMMITTER_*)\n", o.committer.Name, o.committer.Email)
	results, err := bundleAll(ctx, o, time.Now())
	if err != nil {
		fmt.Fprintf(stderr, "humbundle: %v\n", err)
		return 2
	}
	code := 0
	enc := json.NewEncoder(stdout)
	for _, r := range results {
		if r.Error != "" {
			code = 1
		}
		if err := enc.Encode(r); err != nil {
			return 1
		}
	}
	return code
}

// line is one repo's outcome.
type line struct {
	gitbridge.BundleResult
	Error string `json:"error,omitempty"`
}

func bundleAll(ctx context.Context, o options, now time.Time) ([]line, error) {
	lv, err := store.LoadLevels(o.levelsFile)
	if err != nil {
		return nil, err
	}
	pool, err := store.Open(ctx, store.DBConfig{DSN: o.dsn, StatementTimeout: -1})
	if err != nil {
		return nil, err
	}
	defer pool.Close()
	objects, stopObjects, err := openObjects(o, lv)
	if err != nil {
		return nil, fmt.Errorf("object storage: %w", err)
	}
	defer stopObjects()
	svc, err := pgcore.New(pgcore.Config{Pool: pool, Objects: objects, IDs: store.NewULIDs(nil, nil)})
	if err != nil {
		return nil, err
	}
	caller, err := svc.Authenticate(ctx, o.secret)
	if err != nil {
		return nil, fmt.Errorf("HUM_KEY: %w", err)
	}
	if o.workDir != "" {
		if err := os.MkdirAll(o.workDir, 0o700); err != nil {
			return nil, fmt.Errorf("HUM_GIT_WORKDIR: %w", err)
		}
	}
	bridge := gitbridge.New(svc, gitbridge.Config{WorkDir: o.workDir, Committer: o.committer, Credentials: o.git.credentials()})
	list, err := svc.ListRepos(ctx, caller)
	if err != nil {
		return nil, err
	}
	prefixes := map[string]string{}
	repos := o.repos
	for _, r := range list {
		prefixes[r.Name] = r.Prefix
		if o.all {
			repos = append(repos, r.Name)
		}
	}
	var out []line
	for _, name := range repos {
		res, err := bundleOne(ctx, bridge, caller, objects, pool, o, lv, prefixes, name, now)
		l := line{BundleResult: res}
		l.Repo = name
		l.Committer = o.committer.Name + " <" + o.committer.Email + ">"
		if err != nil {
			l.Error = err.Error()
		}
		out = append(out, l)
	}
	return out, nil
}

// bundleAttempts is how many times bundleOne builds a repo's bundle when its
// level rises during the build (gitbridge.ErrBundleLevelRaised).
const bundleAttempts = 2

// bundleOne decides the repo's level (repoLevel) and bundles it there. The
// level is decided again right before the upload (BundleRequest.Recheck); if
// it rose meanwhile, nothing is uploaded and the repo is bundled once more at
// the new level. A second rise is an error: run humbundle again.
//
// With -key there is no second build: the key names the old level, so it
// cannot hold the bundle at the new one. The error says so and gives the
// directory the key has to be under.
func bundleOne(ctx context.Context, bridge *gitbridge.Bridge, caller core.Caller, objects *store.LevelRouter, q store.Querier,
	o options, lv store.Levels, prefixes map[string]string, name string, now time.Time) (gitbridge.BundleResult, error) {
	prefix, ok := prefixes[name]
	if !ok {
		return gitbridge.BundleResult{}, fmt.Errorf("repo %s not found", name)
	}
	var rechecked core.Level // the level the last Recheck gave
	recheck := func(ctx context.Context) (core.Level, error) {
		if o.beforeRecheck != nil {
			o.beforeRecheck(name)
		}
		l, err := repoLevel(ctx, q, prefix, lv.Config.Default)
		rechecked = l
		return l, err
	}
	for attempt := 1; ; attempt++ {
		level, err := repoLevel(ctx, q, prefix, lv.Config.Default)
		if err != nil {
			return gitbridge.BundleResult{}, fmt.Errorf("level of repo %s: %w", name, err)
		}
		res, err := bridge.Bundle(ctx, caller, objects, gitbridge.BundleRequest{
			Repo: name, Level: &level, Remote: o.remote, Branch: o.branch, Key: o.key, Now: now, Recheck: recheck,
		})
		if errors.Is(err, gitbridge.ErrBundleLevelRaised) && o.key != "" {
			dir := path.Dir(gitbridge.BundleKey(rechecked, name, now)) + "/"
			return res, fmt.Errorf("repo %s: its level rose from %d to %d while the bundle was built, nothing uploaded; "+
				"-key %q names level %d, the key must now be under %s: drop -key or change it, then run again (%w)",
				name, level, rechecked, o.key, level, dir, err)
		}
		if errors.Is(err, gitbridge.ErrBundleLevelRaised) && attempt < bundleAttempts {
			continue
		}
		return res, err
	}
}

// repoLevelSQL: the highest level of the blobs that interval rows (any line)
// of the files under a prefix refer to; NULL when there is none.
//
// path_versions' only index on path_id is its primary key (ref_id, path_id,
// from_seq), so the join names every line's ref_id: each path is then a
// primary key probe per line instead of a scan of the whole table.
const repoLevelSQL = `SELECT max(b.level)
FROM paths p
JOIN path_versions pv ON pv.ref_id = ANY (ARRAY(SELECT ref_id FROM refs)) AND pv.path_id = p.path_id
JOIN blobs b ON b.sha256 = pv.blob
WHERE p.path LIKE $1 ESCAPE '\' AND NOT p.is_dir`

// repoLevel is the level a repo's bundle is stored at: the highest
// blobs.level of the blobs that interval rows of any line under prefix
// refer to. path_versions names a blob by sha256 only, and the same content
// can be stored at several levels, so a blob counts with its highest level:
// this can put a bundle higher than needed, never lower. def (the config's
// default level) when the repo has no such row.
func repoLevel(ctx context.Context, q store.Querier, prefix string, def core.Level) (core.Level, error) {
	var top *int16
	if err := q.QueryRow(ctx, repoLevelSQL, likePrefix(prefix)).Scan(&top); err != nil {
		return 0, err
	}
	if top == nil {
		return def, nil
	}
	return core.Level(*top), nil
}

// likeEscaper escapes the LIKE wildcards and the escape character itself.
var likeEscaper = strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)

// likePrefix is a LIKE pattern (ESCAPE '\') matching every string that
// starts with s.
func likePrefix(s string) string { return likeEscaper.Replace(s) + "%" }

// openObjects opens object storage as humd does: the main backend and each
// level's backend from the level config, behind a store.LevelRouter. A
// local directory serves files over the inline limit through signed URLs,
// which humd answers on its own address; here a loopback listener for the
// length of the run does.
func openObjects(o options, lv store.Levels) (*store.LevelRouter, func(), error) {
	if o.s3 != nil {
		r, err := store.OpenLevelRouter(lv, store.MainBackend{S3: o.s3})
		return r, func() {}, err
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, nil, err
	}
	secret := make([]byte, 32)
	if _, err := rand.Read(secret); err != nil {
		ln.Close()
		return nil, nil, err
	}
	r, err := store.OpenLevelRouter(lv, store.MainBackend{FSDir: o.fsDir, FSSign: &store.SignConfig{BaseURL: "http://" + ln.Addr().String(), Secret: secret}})
	if err != nil {
		ln.Close()
		return nil, nil, err
	}
	srv := &http.Server{Handler: r.Handler(), ReadHeaderTimeout: 10 * time.Second}
	go srv.Serve(ln) //nolint:errcheck // ends with Close
	return r, func() { srv.Close() }, nil
}
