// Command genrepo makes synthetic data and load for hum's acceptance rows 19
// and 20 (docs/acceptance.md, DECISIONS D36). It only talks to a running
// humd over HTTP with internal/client, except for checks the HTTP API cannot
// do yet, which read PostgreSQL directly when --pg-dsn is given.
//
//	genrepo flat --repo demo [flags]   row 19: wide flat directory, write and list latency at two sizes
//	genrepo soak --repo demo [flags]   row 20: several writer types at once, then consistency checks
//	genrepo retention --repo demo [flags]  #119 R9: retention rules and history, run the prune job, check what is left
//
// Every scale number is a flag; the defaults are small. The repo must exist
// (humd repo create <name>) and the key must be an admin key.
//
// Exit status: 0 when every check passed, 1 when a check failed, was skipped
// (unless --allow-skip) or none could run, 2 on bad usage or when the run
// could not start.
package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	os.Exit(run(ctx, os.Args[1:], os.Getenv, os.Stdout, os.Stderr))
}

const usage = `usage: genrepo <command> [flags]

commands:
  flat   acceptance row 19: a directory with many flat subdirectories; p99 of
         "write one file and merge" and "list the big directory" at two sizes
  soak   acceptance row 20: concurrent writers for a while, then checks that
         every write is accounted for exactly once
  retention  #119 R9: files under each kind of retention rule with a long
         history, then the prune job run to the end, then checks that what
         the rules keep is readable, the rest pruned and reclaimed, and the
         retention invariants of verify --full hold

Run "genrepo <command> -h" for the flags.
`

func run(ctx context.Context, args []string, getenv func(string) string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, usage)
		return 2
	}
	switch args[0] {
	case "flat":
		return runFlat(ctx, args[1:], getenv, stdout, stderr)
	case "soak":
		return runSoak(ctx, args[1:], getenv, stdout, stderr)
	case "retention":
		return runRetention(ctx, args[1:], getenv, stdout, stderr)
	case "-h", "--help", "help":
		fmt.Fprint(stdout, usage)
		return 0
	default:
		fmt.Fprintf(stderr, "genrepo: unknown command %q\n\n%s", args[0], usage)
		return 2
	}
}
