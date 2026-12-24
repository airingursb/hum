package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/client"
)

const usage = `hum: versioned file store for agents (CLI for humd)

Usage:
  hum cat <path>... [--ref R] [--lines 10-40,80-] [--no-hints]
  hum ls [<dir>] [--ref R] [--depth N] [--limit N] [--cursor C] [--jsonl]
  hum refs
  hum log <path> [--ref LINE] [--limit N] [--cursor C] [--expand] [--jsonl]
  hum show <line>@<seq> [--patch]              (hum show main@1237)
  hum diff <from> <to> <prefix> [--patch]
  hum diff <draft> [--rev N] [--against base|rN] [--patch]
  hum diff                                     (in a workspace: like hum status)
  hum retention show <path> [--ref R]
  hum retention status <repo>                  (admin: prune job state)
  hum retention hold <repo> --until <time|72h|14d> [--reason R]
  hum retention release <repo>
  hum resolve-git [<repo>] <git sha> [--repo R]
  hum draft new <title> --paths <p>[,<p>...] [--base main@N] [--on <draft>] [--ticket T]
  hum draft list [--state S,...] [--owner P] [--prefix P] [--kind draft|commit] [--limit N] [--cursor C] [--jsonl]
  hum draft show [<draft>]
  hum draft scope [<draft>] [--add <p>,...] [--remove <p>,...] [--rev N]
  hum draft abandon [<draft>] [--reason R]     (also: hum abandon)
  hum draft restore [<draft>]
  hum write <path> [--from <file>|-] [--draft <draft>] [--base-blob sha256:...] [--rev N] [-m msg] [--mode file|exec]
  hum write [-m msg] [--draft <draft>]          (in a workspace: every changed file)
  hum rm [<draft>] <path>... [--rev N] [-m msg]
  hum mv [<draft>] <from> <to> [--rev N] [-m msg]
  hum conflicts [<draft>]
  hum sync [<draft>] [--to main@N] [--rev N]   (in a workspace: also its files; else the draft's base)
  hum resolve [<draft>] <path>... --take draft|target|file [--from <file>|-] [--rev N]
  hum resolve <path>...                        (in a workspace: the file, markers removed)
  hum submit [<draft>] [--rev N]               (in a workspace: writes unwritten changes first)
  hum commit -m msg <path>=<file>... [--rm <path>]... [--base main@N] [--ticket T] [--abandon-on-conflict]
                                               (open, write and merge in one request; files up to 1 MB)
  hum checkout <prefix> [--dir <dir>] [--ref V] (files under prefix into a new workspace)
  hum status                                   (also: hum diff with no arguments)
  hum auth set [--server URL] [--key-file FILE] [--output json|human]
  hum auth status                              (also: hum whoami)
  hum key create --paths <p>[,<p>...] [--ops read,write,...|--can-merge=false] [--ttl 12h]
                 [--kind K] [--session S] [--name N] [--out <new file>]
                 [--principal user:<name>|app:<name>] [--author-name N] [--author-email E]
                 [--max-level <level id or name>]
      --principal     who the key is for (another principal needs admin); default you
      --author-name   git author name on its changesets and git exports; default yours
      --author-email  git author email on its changesets and git exports; default yours
      --max-level     highest confidentiality level it may read or write (hum key show
                      prints yours; names from GET /levels); default min(yours, key default)
      (for someone else give all three, or their merges are audited/exported as you)
  hum key list [--principal P] [--include-revoked] [--limit N] [--cursor C]
  hum key show [<key>]
  hum key revoke <key> [--reason R]
  hum repo create <name> [--export-remote R]
  hum repo list
  hum import-git <git url> --to /<repo>/ [--branch B] [--wait]
  hum export-git /<repo>/ [--push <remote>|--no-push] [--wait]
  hum import-git|export-git --job <job> [--wait] [--poll 2s] [--timeout 1h]
  hum events [--after N] [--types T,...] [--prefix P] [--limit N] [--follow] [--wait S] [--jsonl]
  hum follow <prefix> <dir> [--once] [--state FILE] [--wait S] [--verify-every 10m]
                                               (keep dir a read-only copy of prefix on main)
  hum webhook add <url> [--types T,...] [--prefix P,...]   (also: create)
  hum webhook list
  hum webhook rm <hook>                        (also: delete)
  hum audit list [--after ID] [--principal P] [--action A] [--limit N] [--jsonl]
  hum audit verify [--audit-only] [--from-id ID]   (exit 1 when a chain is broken)
  hum admin purge <path> [--ref R] --reason R [--dry-run] [--yes]
  hum admin purge --blob sha256:... --reason R [--dry-run] [--yes]
                                               (admin: hard-delete a content everywhere; prints the record number)
  hum help [paths]
  hum mcp [--fake]                             (MCP server on stdin/stdout)

Flags every command takes:
  -H                   human-readable output (not stable; do not parse)
  --server URL         humd address (else HUM_SERVER, else ~/.hum/config.yaml)
  --key-file FILE      key file (else HUM_KEY, HUM_KEY_FILE, config key_file)
  -v                   log requests to stderr
Writes also take --idempotency-key K to reuse a key across runs.

Paths are absolute: /<repo>/dir/file (hum help paths). A draft can also come
from HUM_DRAFT. Output is one JSON object on stdout ("ok": true|false);
exit codes follow 9.10.
`

// app is one run of the CLI; fields are swapped in tests.
type app struct {
	stdin  io.Reader
	stdout io.Writer
	stderr io.Writer
	getenv func(string) string
	// tune, if set, adjusts each new client (tests shorten retry waits).
	tune func(*client.Client)
	// sleepFn and nowFn, if set, replace the clock for polling (tests).
	sleepFn func(context.Context, time.Duration) error
	nowFn   func() time.Time
	// last is the client the command built, for error hints that read
	// more from humd (levelErrorHint); nil before a.client.
	last *client.Client
	// wd, if set, is the working directory a workspace is looked for
	// from (tests); else os.Getwd.
	wd string
	// placeHook, if set, is given to the workspace (tests: fail placing
	// a file).
	placeHook func(rel string) error
}

func (a *app) now() time.Time {
	if a.nowFn != nil {
		return a.nowFn()
	}
	return time.Now()
}

// sleep waits d or until ctx is done.
func (a *app) sleep(ctx context.Context, d time.Duration) error {
	if a.sleepFn != nil {
		return a.sleepFn(ctx, d)
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// globals are the flags every command takes (10.1).
type globals struct {
	human   bool
	server  string
	keyFile string
	verbose bool
	idemKey string
}

// usageError is a bad command line: exit 2, INVALID_ARGUMENT.
type usageError struct {
	cmd string
	msg string
}

func (e *usageError) Error() string { return e.msg }

func usagef(cmd, format string, args ...any) error {
	return &usageError{cmd: cmd, msg: fmt.Sprintf(format, args...)}
}

// localError makes an error object for a failure found before calling humd.
func localError(code apierr.Code, msg string, next ...string) *client.Error {
	if next == nil {
		next = apierr.Specs[code].Next
	}
	return &client.Error{Code: code, Message: msg, Next: next, Local: true}
}

type command struct {
	name string
	run  func(a *app, ctx context.Context, cmd string, args []string) error
}

// groups are the commands that take a subcommand, with the list of them
// for the usage error.
var groups = map[string]string{
	"draft":     "new, list, show, scope, abandon or restore",
	"audit":     "list or verify",
	"admin":     "purge",
	"key":       "create, list, show or revoke",
	"auth":      "set or status",
	"repo":      "create or list",
	"retention": "show, status, hold or release",
	"webhook":   "add, list or rm",
}

var commands = map[string]command{
	"cat":           {"cat", (*app).cat},
	"ls":            {"ls", (*app).ls},
	"draft new":     {"draft new", (*app).draftNew},
	"draft show":    {"draft show", (*app).draftShow},
	"draft abandon": {"draft abandon", (*app).abandon},
	"abandon":       {"abandon", (*app).abandon},
	"write":         {"write", (*app).write},
	"submit":        {"submit", (*app).submit},
	"commit":        {"commit", (*app).commit},
	"sync":          {"sync", (*app).sync},
	"resolve":       {"resolve", (*app).resolve},
	"rm":            {"rm", (*app).rm},
	"whoami":        {"whoami", (*app).whoami},
	"auth status":   {"auth status", (*app).whoami},
	"key create":    {"key create", (*app).keyCreate},
	"key list":      {"key list", (*app).keyList},
	"key show":      {"key show", (*app).keyShow},
	"key revoke":    {"key revoke", (*app).keyRevoke},
	"refs":          {"refs", (*app).refs},
	"log":           {"log", (*app).log},
	"diff":          {"diff", (*app).diff},
	"audit list":    {"audit list", (*app).auditList},
	"audit verify":  {"audit verify", (*app).auditVerify},
	"admin purge":   {"admin purge", (*app).adminPurge},

	"draft list":        {"draft list", (*app).draftList},
	"draft scope":       {"draft scope", (*app).draftScope},
	"draft restore":     {"draft restore", (*app).draftRestore},
	"conflicts":         {"conflicts", (*app).conflicts},
	"show":              {"show", (*app).show},
	"mv":                {"mv", (*app).mv},
	"auth set":          {"auth set", (*app).authSet},
	"repo create":       {"repo create", (*app).repoCreate},
	"repo list":         {"repo list", (*app).repoList},
	"retention show":    {"retention show", (*app).retentionShow},
	"retention status":  {"retention status", (*app).retentionStatus},
	"retention hold":    {"retention hold", (*app).retentionHold},
	"retention release": {"retention release", (*app).retentionRelease},
	"checkout":          {"checkout", (*app).checkout},
	"status":            {"status", (*app).status},
	"resolve-git":       {"resolve-git", (*app).resolveGit},
	"import-git":        {"import-git", (*app).importGit},
	"export-git":        {"export-git", (*app).exportGit},
	"events":            {"events", (*app).events},
	"follow":            {"follow", (*app).follow},
	"webhook add":       {"webhook add", (*app).webhookAdd},
	"webhook create":    {"webhook add", (*app).webhookAdd},
	"webhook list":      {"webhook list", (*app).webhookList},
	"webhook rm":        {"webhook rm", (*app).webhookRm},
	"webhook delete":    {"webhook rm", (*app).webhookRm},
}

// writeCommands send exactly one write and take --idempotency-key. (hum
// write may post its changes a second time, under client.RetryKey of the
// key, after uploading content the server said was missing.)
var writeCommands = map[string]bool{
	"draft new": true, "draft abandon": true, "abandon": true, "write": true, "submit": true, "commit": true,
	"sync": true, "resolve": true, "rm": true, "key create": true, "key revoke": true,
	"draft scope": true, "draft restore": true, "mv": true, "repo create": true,
	"import-git": true, "export-git": true, "webhook add": true, "webhook rm": true,
	"retention hold": true, "retention release": true, "admin purge": true,
}

func (a *app) run(ctx context.Context, args []string) int {
	if len(args) == 0 {
		fmt.Fprint(a.stderr, usage)
		return apierr.ExitUsage
	}
	switch args[0] {
	case "help":
		return a.help(args[1:])
	case "-h", "--help":
		fmt.Fprint(a.stdout, usage)
		return apierr.ExitOK
	case "mcp":
		return a.mcp(ctx, args[1:])
	}
	name, rest := args[0], args[1:]
	if subs, ok := groups[name]; ok {
		if len(rest) == 0 {
			return a.fail(false, usagef(name, "hum %s needs a subcommand: %s", name, subs))
		}
		name, rest = name+" "+rest[0], rest[1:]
	}
	cmd, ok := commands[name]
	if !ok {
		return a.fail(false, usagef(name, "unknown command %q; run hum help", name))
	}
	human := hasHumanFlag(rest)
	if err := cmd.run(a, ctx, cmd.name, rest); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprint(a.stdout, usage)
			return apierr.ExitOK
		}
		if errors.As(err, new(chainBrokenError)) {
			// the report is already on stdout
			return apierr.ExitOther
		}
		return a.failHint(human, err, a.levelErrorHint(ctx, err))
	}
	return apierr.ExitOK
}

// hasHumanFlag finds -H before flag parsing so even parse errors honour it.
func hasHumanFlag(args []string) bool {
	for _, s := range args {
		if s == "--" {
			return false
		}
		if s == "-H" || s == "--H" {
			return true
		}
	}
	return false
}

// flags returns a FlagSet with the global flags already defined.
func (a *app) flags(cmd string) (*flag.FlagSet, *globals) {
	g := &globals{}
	fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.BoolVar(&g.human, "H", false, "human-readable output")
	fs.StringVar(&g.server, "server", "", "humd address")
	fs.StringVar(&g.keyFile, "key-file", "", "key file")
	fs.BoolVar(&g.verbose, "v", false, "log requests to stderr")
	if writeCommands[cmd] {
		fs.StringVar(&g.idemKey, "idempotency-key", "", "Idempotency-Key for this write")
	}
	return fs, g
}

// parse parses flags anywhere among the arguments (hum cat /a --ref main)
// and returns the positional arguments. Everything after "--" is positional.
func parse(fs *flag.FlagSet, cmd string, args []string) ([]string, error) {
	var tail []string
	for i, s := range args {
		if s == "--" {
			args, tail = args[:i], args[i+1:]
			break
		}
	}
	var pos []string
	for {
		if err := fs.Parse(args); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return nil, err
			}
			return nil, usagef(cmd, "%v", err)
		}
		rest := fs.Args()
		if len(rest) == 0 {
			return append(pos, tail...), nil
		}
		pos, args = append(pos, rest[0]), rest[1:]
	}
}

// client builds a client from flags, environment and config file.
func (a *app) client(g *globals) (*client.Client, error) {
	cfg, err := client.LoadConfig(a.getenv, client.Overrides{Server: g.server, KeyFile: g.keyFile})
	switch {
	case errors.Is(err, client.ErrNoServer):
		return nil, localError(apierr.InvalidArgument, err.Error(), "export HUM_SERVER=<url>")
	case errors.Is(err, client.ErrNoKey):
		return nil, localError(apierr.Unauthenticated, err.Error())
	case err != nil && strings.Contains(err.Error(), "key file"):
		return nil, localError(apierr.Unauthenticated, err.Error())
	case err != nil:
		return nil, localError(apierr.InvalidArgument, err.Error(), "hum help")
	}
	if cfg.Output == "human" {
		g.human = true
	}
	c := client.New(cfg.Server, cfg.Key)
	if g.verbose {
		c.Logf = func(format string, args ...any) { fmt.Fprintf(a.stderr, format+"\n", args...) }
	}
	if a.tune != nil {
		a.tune(c)
	}
	a.last = c
	return c, nil
}

// emit prints a successful response body with "ok": true added in front,
// keeping the body otherwise exactly as received (9.10).
func (a *app) emit(raw json.RawMessage) error {
	var buf bytes.Buffer
	if err := json.Compact(&buf, raw); err != nil {
		return localError(apierr.Internal, "server sent invalid JSON: "+err.Error())
	}
	b := buf.Bytes()
	if len(b) < 2 || b[0] != '{' {
		_, err := fmt.Fprintf(a.stdout, "{\"ok\":true,\"result\":%s}\n", b)
		return err
	}
	sep := ","
	if string(b) == "{}" {
		sep = ""
	}
	_, err := fmt.Fprintf(a.stdout, "{\"ok\":true%s%s\n", sep, b[1:])
	return err
}

// emitWith is emit with one more member, name: extra, added to the object.
func (a *app) emitWith(raw json.RawMessage, name string, extra json.RawMessage) error {
	b, err := compact(raw)
	if err != nil {
		return err
	}
	x, err := compact(extra)
	if err != nil {
		return err
	}
	if len(b) < 2 || b[0] != '{' {
		return localError(apierr.Internal, "server sent a body that is not a JSON object")
	}
	key, _ := json.Marshal(name)
	out := append([]byte(nil), b[:len(b)-1]...)
	if len(out) > 1 {
		out = append(out, ',')
	}
	out = append(append(append(append(out, key...), ':'), x...), '}')
	return a.emit(out)
}

// compact returns raw without insignificant whitespace.
func compact(raw json.RawMessage) ([]byte, error) {
	var buf bytes.Buffer
	if err := json.Compact(&buf, raw); err != nil {
		return nil, localError(apierr.Internal, "server sent invalid JSON: "+err.Error())
	}
	return buf.Bytes(), nil
}

// fail prints err and returns its exit code.
func (a *app) fail(human bool, err error) int {
	return a.failHint(human, err, "")
}

// failHint is fail with a hint to print when errorHint has none.
func (a *app) failHint(human bool, err error, extra string) int {
	var ce *client.Error
	var ue *usageError
	switch {
	case errors.As(err, &ce):
	case errors.As(err, &ue):
		ce = localError(apierr.InvalidArgument, ue.msg, "hum "+ue.cmd+" --help")
	default:
		ce = localError(apierr.Internal, err.Error(), "hum help")
	}
	code := ce.ExitCode()
	hint := errorHint(ce)
	if hint == "" {
		hint = extra
	}
	if human {
		fmt.Fprintf(a.stdout, "error: %s: %s\n", ce.Code, ce.Message)
		if hint != "" {
			fmt.Fprintln(a.stdout, "hint: "+hint)
		}
		if len(ce.Next) > 0 {
			fmt.Fprintln(a.stdout, "next:")
			for _, n := range ce.Next {
				fmt.Fprintln(a.stdout, "  "+n)
			}
		}
		if ce.RequestID != "" {
			fmt.Fprintln(a.stdout, "request id: "+ce.RequestID)
		}
		return code
	}
	enc := json.NewEncoder(a.stdout)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(struct {
		OK    bool `json:"ok"`
		Error any  `json:"error"`
	}{false, ce.Object()}); err != nil {
		fmt.Fprintf(a.stderr, "hum: cannot print error: %v\n", err)
		return apierr.ExitOther
	}
	if hint != "" {
		// stdout stays one JSON object; the hint is for a person reading.
		fmt.Fprintln(a.stderr, "hum: "+hint)
	}
	return code
}

// codeSecretNotReplayable is apierr.SecretNotReplayable (D40), spelled out
// here so this command set builds before the contract change (#57) lands.
const codeSecretNotReplayable apierr.Code = "SECRET_NOT_REPLAYABLE"

// errorHint says in plain words what to do about errors whose next commands
// alone are easy to misread; "" for the rest.
func errorHint(ce *client.Error) string {
	if ce.Code != codeSecretNotReplayable {
		return ""
	}
	var d struct {
		KeyID     string `json:"key_id"`
		WebhookID string `json:"webhook_id"`
	}
	_ = json.Unmarshal(ce.Details, &d)
	switch {
	case d.KeyID != "":
		return "key " + d.KeyID + " was already created by an earlier try of this command, and its secret is shown only once; revoke it (hum key revoke " + d.KeyID + ") and run hum key create again"
	case d.WebhookID != "":
		return "webhook " + d.WebhookID + " was already registered by an earlier try of this command, and its signing secret is shown only once; delete it (hum webhook rm " + d.WebhookID + ") and run hum webhook add again"
	default:
		return "this was already created by an earlier try, and its secret is shown only once; remove it and run the command again"
	}
}

// absPath checks that p is an absolute namespace path. Relative paths need a
// current repo, which only a workspace has (D23); that comes with
// hum checkout.
func absPath(cmd, p string) (string, error) {
	if !strings.HasPrefix(p, "/") {
		return "", usagef(cmd, "path %q is relative; write it absolute, like /<repo>/%s (relative paths need a workspace, not supported yet)", p, p)
	}
	return p, nil
}

// draftID picks the draft from the argument, --draft, or HUM_DRAFT.
func (a *app) draftID(cmd string, pos []string, flagVal string) (string, error) {
	switch {
	case len(pos) > 1:
		return "", usagef(cmd, "too many arguments: %v", pos)
	case len(pos) == 1:
		return pos[0], nil
	case flagVal != "":
		return flagVal, nil
	case a.getenv("HUM_DRAFT") != "":
		return a.getenv("HUM_DRAFT"), nil
	}
	return "", usagef(cmd, "no draft: pass it as an argument, --draft, or HUM_DRAFT")
}

// stringList is a repeatable, comma-separated flag.
type stringList []string

func (l *stringList) String() string { return strings.Join(*l, ",") }
func (l *stringList) Set(v string) error {
	for _, p := range strings.Split(v, ",") {
		if p = strings.TrimSpace(p); p != "" {
			*l = append(*l, p)
		}
	}
	return nil
}

// isTerminal reports whether r is an interactive terminal, so hum never
// waits for typed input (9.10).
func isTerminal(r io.Reader) bool {
	f, ok := r.(*os.File)
	if !ok {
		return false
	}
	st, err := f.Stat()
	return err == nil && st.Mode()&os.ModeCharDevice != 0
}
