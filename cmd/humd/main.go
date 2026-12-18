// Command humd is the hum server: the HTTP API (internal/api) over the
// PostgreSQL core (internal/core/pgcore), with object storage, webhook
// delivery and background jobs in the same process (design 4, 16.2).
//
//	humd [serve]            run the server (default)
//	humd migrate            apply migrations and exit
//	humd migrate down N     roll back to version N (development)
//	humd bootstrap ...      create the first admin key and print it once
//	humd version
//
// Configuration comes from the environment; see Config.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"strconv"
	"syscall"
)

// version is set at build time: -ldflags "-X main.version=v0.1.0".
var version = "dev"

func main() {
	os.Exit(run(os.Args[1:], os.Getenv, os.Stdout, os.Stderr))
}

func run(args []string, getenv func(string) string, stdout, stderr io.Writer) int {
	cmd := "serve"
	if len(args) > 0 {
		cmd, args = args[0], args[1:]
	}
	if cmd == "version" || cmd == "--version" {
		fmt.Fprintln(stdout, "humd", version)
		return 0
	}
	if cmd == "help" || cmd == "-h" || cmd == "--help" {
		fmt.Fprint(stdout, usage)
		return 0
	}
	cfg, err := LoadConfig(getenv)
	if err != nil {
		fmt.Fprintf(stderr, "humd: bad configuration:\n%v\n", err)
		return 2
	}
	log := slog.New(slog.NewJSONHandler(stderr, &slog.HandlerOptions{Level: cfg.LogLevel}))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	switch cmd {
	case "serve":
		err = serve(ctx, cfg, log)
	case "migrate":
		err = migrate(ctx, cfg, log, args, stdout)
	case "bootstrap":
		err = bootstrap(ctx, cfg, log, args, stdout, stderr)
	case "repo":
		err = repoCreate(ctx, cfg, log, args, getenv, stdout)
	default:
		fmt.Fprintf(stderr, "humd: unknown command %q\n%s", cmd, usage)
		return 2
	}
	if err != nil && !errors.Is(err, context.Canceled) {
		var ue usageError
		if errors.As(err, &ue) {
			fmt.Fprintf(stderr, "humd %s: %v\n", cmd, err)
			return 2
		}
		log.Error("humd stopped", "command", cmd, "err", err)
		return 1
	}
	return 0
}

const usage = `usage:
  humd [serve]                      run the server
  humd migrate                      apply migrations and exit
  humd migrate down <version>       roll back to <version> (development only)
  humd bootstrap --principal user:<name> --author-name <name> --author-email <email> [--name <key name>]
                                    create the first admin key (only when there is none) and print it once
  humd repo create <name> [--export-remote <remote>]
                                    create a repo with the admin key in HUM_KEY / HUM_KEY_FILE
  humd version

configuration: environment variables HUM_PG_DSN, HUM_S3_* or HUM_FS_DIR,
HUM_MASTER_KEY, HUM_LISTEN, HUM_PUBLIC_URL; see cmd/humd/config.go.
`

type usageError struct{ msg string }

func (e usageError) Error() string { return e.msg }

func parseVersionArg(args []string) (int64, error) {
	if len(args) != 2 || args[0] != "down" {
		return 0, usageError{"want: humd migrate down <version>"}
	}
	v, err := strconv.ParseInt(args[1], 10, 64)
	if err != nil || v < 0 {
		return 0, usageError{"version must be a whole number >= 0"}
	}
	return v, nil
}

func bootstrapFlags(args []string, stderr io.Writer) (principal, name, authorName, authorEmail string, err error) {
	fs := flag.NewFlagSet("bootstrap", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&principal, "principal", "", "who the key belongs to: user:<name> or app:<name>")
	fs.StringVar(&name, "name", "root", "key name")
	fs.StringVar(&authorName, "author-name", "", "author name written on changesets")
	fs.StringVar(&authorEmail, "author-email", "", "author email written on changesets")
	if err = fs.Parse(args); err != nil {
		return "", "", "", "", usageError{err.Error()}
	}
	if fs.NArg() > 0 {
		return "", "", "", "", usageError{"unexpected arguments: " + fmt.Sprint(fs.Args())}
	}
	if principal == "" || authorName == "" || authorEmail == "" {
		return "", "", "", "", usageError{"--principal, --author-name and --author-email are required"}
	}
	return principal, name, authorName, authorEmail, nil
}
