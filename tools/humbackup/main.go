// Command humbackup writes and restores the logical export of hum's change
// log (design 16.3, internal/store/backup).
//
//	humbackup export [--prefix p] [--full]   one export; incremental after the last one in the index
//	humbackup restore [--prefix p] [--migrate]   rebuild an empty database from the exports
//
// Connection settings come from the same environment variables as humd:
//
//	HUM_PG_DSN                      PostgreSQL DSN (required; for restore, the new empty database)
//	HUM_FS_DIR                      object storage in a local directory, or
//	HUM_S3_ENDPOINT, HUM_S3_BUCKET, HUM_S3_ACCESS_KEY, HUM_S3_SECRET_KEY,
//	HUM_S3_REGION (default us-east-1), HUM_S3_VIRTUAL_HOST=true
//	HUM_BACKUP_PREFIX               object key prefix, default "backups/hum"; --prefix wins
//
// --dsn and --fs-dir override HUM_PG_DSN and HUM_FS_DIR.
//
// Exit status: 0 on success, 1 when the export or restore failed, 2 on bad
// usage.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"github.com/airingursb/hum/internal/core"
	"github.com/airingursb/hum/internal/store"
	"github.com/airingursb/hum/internal/store/backup"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	os.Exit(run(ctx, os.Args[1:], os.Getenv, os.Stdout, os.Stderr))
}

const usage = `usage: humbackup <command> [flags]

commands:
  export    write one logical export into object storage (16.3); incremental
            after the last export in <prefix>/index.json unless --full
  restore   rebuild an empty, migrated database from the exports under the
            prefix and recompute path_versions / dir_versions

Run "humbackup <command> -h" for the flags.
`

func run(ctx context.Context, args []string, getenv func(string) string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, usage)
		return 2
	}
	switch args[0] {
	case "export":
		return runExport(ctx, args[1:], getenv, stdout, stderr)
	case "restore":
		return runRestore(ctx, args[1:], getenv, stdout, stderr)
	case "-h", "--help", "help":
		fmt.Fprint(stdout, usage)
		return 0
	default:
		fmt.Fprintf(stderr, "humbackup: unknown command %q\n\n%s", args[0], usage)
		return 2
	}
}

// common holds the flags both commands take.
type common struct {
	dsn, fsDir, prefix string
}

func (c *common) register(fs *flag.FlagSet, getenv func(string) string) {
	prefix := getenv("HUM_BACKUP_PREFIX")
	if prefix == "" {
		prefix = "backups/hum"
	}
	fs.StringVar(&c.dsn, "dsn", getenv("HUM_PG_DSN"), "PostgreSQL DSN (env HUM_PG_DSN)")
	fs.StringVar(&c.fsDir, "fs-dir", getenv("HUM_FS_DIR"), "object storage directory (env HUM_FS_DIR); empty = S3 from HUM_S3_*")
	fs.StringVar(&c.prefix, "prefix", prefix, "object key prefix of the exports (env HUM_BACKUP_PREFIX)")
}

func openObjects(dir string, getenv func(string) string) (core.ObjectStore, error) {
	if dir != "" {
		return store.NewFSStore(dir)
	}
	ep := getenv("HUM_S3_ENDPOINT")
	if ep == "" {
		return nil, fmt.Errorf("set HUM_FS_DIR (or --fs-dir) or HUM_S3_ENDPOINT")
	}
	cfg := store.S3Config{
		Endpoint:    ep,
		Region:      getenv("HUM_S3_REGION"),
		Bucket:      getenv("HUM_S3_BUCKET"),
		AccessKeyID: getenv("HUM_S3_ACCESS_KEY"),
		SecretKey:   getenv("HUM_S3_SECRET_KEY"),
		VirtualHost: getenv("HUM_S3_VIRTUAL_HOST") == "true",
	}
	if cfg.Region == "" {
		cfg.Region = "us-east-1"
	}
	for name, v := range map[string]string{"HUM_S3_BUCKET": cfg.Bucket, "HUM_S3_ACCESS_KEY": cfg.AccessKeyID, "HUM_S3_SECRET_KEY": cfg.SecretKey} {
		if v == "" {
			return nil, fmt.Errorf("%s is required when HUM_S3_ENDPOINT is set", name)
		}
	}
	return store.NewS3Store(cfg)
}

func runExport(ctx context.Context, args []string, getenv func(string) string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("humbackup export", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var c common
	c.register(fs, getenv)
	full := fs.Bool("full", false, "write a full export and start a new chain")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 0 {
		fmt.Fprintf(stderr, "humbackup export: unexpected arguments %v\n", fs.Args())
		return 2
	}
	objects, err := openObjects(c.fsDir, getenv)
	if err != nil {
		fmt.Fprintf(stderr, "humbackup export: %v\n", err)
		return 2
	}
	if c.dsn == "" {
		fmt.Fprintln(stderr, "humbackup export: HUM_PG_DSN or --dsn is required")
		return 2
	}
	pool, err := store.Open(ctx, store.DBConfig{DSN: c.dsn, StatementTimeout: -1, IdleInTransactionTimeout: -1})
	if err != nil {
		fmt.Fprintf(stderr, "humbackup export: %v\n", err)
		return 1
	}
	defer pool.Close()
	var since backup.Watermark
	if !*full {
		idx, err := backup.ReadIndex(ctx, objects, c.prefix)
		if err != nil {
			fmt.Fprintf(stderr, "humbackup export: %v\n", err)
			return 1
		}
		if n := len(idx.Exports); n > 0 {
			since = idx.Exports[n-1].Upto
		}
	}
	w, err := backup.Export(ctx, pool, objects, c.prefix, since)
	if err != nil {
		fmt.Fprintf(stderr, "humbackup export: %v\n", err)
		return 1
	}
	b, _ := json.Marshal(map[string]any{"prefix": c.prefix, "full": since.IsZero(), "since": since, "upto": w})
	fmt.Fprintln(stdout, string(b))
	return 0
}

func runRestore(ctx context.Context, args []string, getenv func(string) string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("humbackup restore", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var c common
	c.register(fs, getenv)
	migrate := fs.Bool("migrate", false, "run the migrations on the target first (it must end at the export's schema version)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 0 {
		fmt.Fprintf(stderr, "humbackup restore: unexpected arguments %v\n", fs.Args())
		return 2
	}
	objects, err := openObjects(c.fsDir, getenv)
	if err != nil {
		fmt.Fprintf(stderr, "humbackup restore: %v\n", err)
		return 2
	}
	if c.dsn == "" {
		fmt.Fprintln(stderr, "humbackup restore: HUM_PG_DSN or --dsn is required")
		return 2
	}
	pool, err := store.Open(ctx, store.DBConfig{DSN: c.dsn, StatementTimeout: -1, IdleInTransactionTimeout: -1})
	if err != nil {
		fmt.Fprintf(stderr, "humbackup restore: %v\n", err)
		return 1
	}
	defer pool.Close()
	if *migrate {
		if _, err := store.Migrate(ctx, pool, nil); err != nil {
			fmt.Fprintf(stderr, "humbackup restore: %v\n", err)
			return 1
		}
	}
	if err := backup.Restore(ctx, pool, objects, c.prefix); err != nil {
		fmt.Fprintf(stderr, "humbackup restore: %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "restored %s\n", c.prefix)
	return 0
}
