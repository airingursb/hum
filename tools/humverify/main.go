// Command humverify runs the check job of design 16.4 (internal/store/verify)
// against a hum deployment's PostgreSQL and object store, read-only. It is
// what the daily/monthly verify cron and the restore drill (16.3 step 4) run.
//
// Connection settings come from the same environment as humd, each with a
// flag that overrides it:
//
//	HUM_PG_DSN       -pg-dsn    PostgreSQL DSN (required)
//	HUM_FS_DIR       -fs-dir    local object directory, or
//	HUM_S3_ENDPOINT, HUM_S3_BUCKET, HUM_S3_ACCESS_KEY, HUM_S3_SECRET_KEY,
//	HUM_S3_REGION (default us-east-1), HUM_S3_VIRTUAL_HOST=true
//
// The JSON report goes to stdout (or -out), the one-line summary to stderr.
// Exit status: 0 every check passed, 1 a check found problems or could not
// finish, 2 bad usage or no connection.
//
//	humverify                       # daily: 1% of content, chains, 5 versions of main
//	humverify -full                 # monthly: all content, every interval row
//	humverify -seed 1734 -ratio 0.05 -versions 20
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/airingursb/hum/internal/core"
	"github.com/airingursb/hum/internal/store"
	"github.com/airingursb/hum/internal/store/verify"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := run(ctx, os.Args[1:], os.Getenv, os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

// Exit codes.
const (
	exitOK       = 0
	exitProblems = 1
	exitUsage    = 2
)

type config struct {
	dsn, fsDir, out string
	s3              *store.S3Config
	timeout         time.Duration
	opts            verify.Options
}

func parse(args []string, getenv func(string) string, stderr io.Writer) (config, error) {
	var c config
	fs := flag.NewFlagSet("humverify", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&c.dsn, "pg-dsn", "", "PostgreSQL DSN (default $HUM_PG_DSN)")
	fs.StringVar(&c.fsDir, "fs-dir", "", "local object directory (default $HUM_FS_DIR); otherwise $HUM_S3_* is used")
	fs.StringVar(&c.out, "out", "", "write the JSON report to this file instead of stdout")
	fs.Float64Var(&c.opts.Ratio, "ratio", verify.DefaultRatio, "share of blobs to re-read, in (0, 1]")
	fs.BoolVar(&c.opts.Full, "full", false, "re-read every blob and check every interval row against the change log")
	fs.Int64Var(&c.opts.Seed, "seed", 0, "random seed; the same seed picks the same blobs and versions (0 = random, printed in the report)")
	fs.IntVar(&c.opts.Versions, "versions", verify.DefaultVersions, "versions of the line to rebuild, head included (-1 = every version)")
	fs.StringVar(&c.opts.Ref, "ref", verify.DefaultRef, "line whose versions are rebuilt")
	fs.Int64Var(&c.opts.AuditFromID, "audit-from", 0, "start the audit chain at this already verified id (13.10)")
	checks := fs.String("checks", strings.Join(verify.AllChecks, ","), "comma-separated checks to run")
	fs.IntVar(&c.opts.Parallel, "parallel", verify.DefaultParallel, "concurrent object reads")
	fs.IntVar(&c.opts.MaxProblems, "max-problems", verify.DefaultMaxProblems, "problems listed per check; the rest are only counted")
	fs.DurationVar(&c.timeout, "timeout", 0, "give up after this long (0 = no limit)")
	if err := fs.Parse(args); err != nil {
		return c, err
	}
	if fs.NArg() > 0 {
		return c, fmt.Errorf("unexpected argument %q", fs.Arg(0))
	}
	if c.opts.Versions == 0 {
		return c, errors.New("-versions must be >= 1, or -1 for every version")
	}
	c.opts.Checks = nil
	for _, s := range strings.Split(*checks, ",") {
		if s = strings.TrimSpace(s); s != "" {
			c.opts.Checks = append(c.opts.Checks, s)
		}
	}
	if len(c.opts.Checks) == 0 {
		return c, errors.New("-checks is empty")
	}
	if c.dsn == "" {
		c.dsn = getenv("HUM_PG_DSN")
	}
	if c.dsn == "" {
		return c, errors.New("no database: set -pg-dsn or HUM_PG_DSN")
	}
	if c.fsDir == "" {
		c.fsDir = getenv("HUM_FS_DIR")
	}
	needObjects := false
	for _, ch := range c.opts.Checks {
		needObjects = needObjects || ch == verify.CheckContent
	}
	if ep := getenv("HUM_S3_ENDPOINT"); ep != "" && c.fsDir == "" {
		c.s3 = &store.S3Config{
			Endpoint:    ep,
			Region:      getenv("HUM_S3_REGION"),
			Bucket:      getenv("HUM_S3_BUCKET"),
			AccessKeyID: getenv("HUM_S3_ACCESS_KEY"),
			SecretKey:   getenv("HUM_S3_SECRET_KEY"),
			VirtualHost: getenv("HUM_S3_VIRTUAL_HOST") == "true",
		}
		if c.s3.Region == "" {
			c.s3.Region = "us-east-1"
		}
		for name, v := range map[string]string{"HUM_S3_BUCKET": c.s3.Bucket, "HUM_S3_ACCESS_KEY": c.s3.AccessKeyID, "HUM_S3_SECRET_KEY": c.s3.SecretKey} {
			if v == "" {
				return c, fmt.Errorf("%s is required with HUM_S3_ENDPOINT", name)
			}
		}
	}
	if needObjects && c.fsDir == "" && c.s3 == nil {
		return c, errors.New("no object store: set -fs-dir, HUM_FS_DIR or HUM_S3_ENDPOINT (or leave content out of -checks)")
	}
	return c, nil
}

func openObjects(c config) (core.ObjectStore, error) {
	switch {
	case c.fsDir != "":
		// NewFSStore creates a missing root; a mistyped directory must not
		// pass as "every object is missing".
		st, err := os.Stat(c.fsDir)
		if err != nil {
			return nil, fmt.Errorf("object directory: %w", err)
		}
		if !st.IsDir() {
			return nil, fmt.Errorf("object directory %s is not a directory", c.fsDir)
		}
		return store.NewFSStore(c.fsDir)
	case c.s3 != nil:
		return store.NewS3Store(*c.s3)
	}
	return nil, nil
}

func run(ctx context.Context, args []string, getenv func(string) string, stdout, stderr io.Writer) int {
	c, err := parse(args, getenv, stderr)
	if errors.Is(err, flag.ErrHelp) {
		return exitOK
	}
	if err != nil {
		fmt.Fprintln(stderr, "humverify:", err)
		return exitUsage
	}
	if c.timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, c.timeout)
		defer cancel()
	}
	objects, err := openObjects(c)
	if err != nil {
		fmt.Fprintln(stderr, "humverify:", err)
		return exitUsage
	}
	pc, err := pgxpool.ParseConfig(c.dsn)
	if err != nil {
		fmt.Fprintln(stderr, "humverify: database DSN:", err)
		return exitUsage
	}
	pool, err := pgxpool.NewWithConfig(ctx, pc)
	if err != nil {
		fmt.Fprintln(stderr, "humverify: database:", err)
		return exitUsage
	}
	defer pool.Close()
	if err := pool.Ping(ctx); err != nil {
		fmt.Fprintln(stderr, "humverify: database:", err)
		return exitUsage
	}

	rep, err := verify.Run(ctx, pool, objects, c.opts)
	if err != nil {
		fmt.Fprintln(stderr, "humverify:", err)
		return exitUsage
	}
	b, err := json.MarshalIndent(rep, "", "  ")
	if err != nil {
		fmt.Fprintln(stderr, "humverify: encode report:", err)
		return exitUsage
	}
	b = append(b, '\n')
	if c.out != "" {
		err = os.WriteFile(c.out, b, 0o644)
	} else {
		_, err = stdout.Write(b)
	}
	if err != nil {
		fmt.Fprintln(stderr, "humverify: write report:", err)
		return exitUsage
	}
	fmt.Fprintln(stderr, rep.Summary)
	if !rep.OK {
		return exitProblems
	}
	return exitOK
}
