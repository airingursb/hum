package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/client"
)

// key create: POST /keys. The secret is in the response only once: with
// --out it goes to that file (mode 600, never overwritten) and stdout
// carries "secret_file" instead.
func (a *app) keyCreate(ctx context.Context, cmd string, args []string) error {
	fs, g := a.flags(cmd)
	var paths, ops stringList
	fs.Var(&paths, "paths", "paths the key may touch; files or prefixes ending with /, comma separated or repeated")
	fs.Var(&ops, "ops", "operations: read, write, merge, admin, issue (comma separated)")
	canMerge := fs.Bool("can-merge", true, "without --ops: false means --ops read,write (D6)")
	ttl := fs.String("ttl", "", "lifetime, e.g. 12h, 30m or 7d; required for session keys")
	kind := fs.String("kind", "", "person, service, session or build; default session with --session, else person")
	name := fs.String("name", "", "label for the key")
	principal := fs.String("principal", "", "who the key is for, user:<name> or app:<name>; default the caller (another principal needs admin)")
	session := fs.String("session", "", "agent session the key is for (makes a session key)")
	runtime := fs.String("runtime", "", "agent runtime recorded on the key")
	model := fs.String("model", "", "agent model recorded on the key")
	ticket := fs.String("ticket", "", "ticket recorded on the key")
	authorName := fs.String("author-name", "", "git author name on the key's changesets and git exports; default the caller's, even with --principal")
	authorEmail := fs.String("author-email", "", "git author email on the key's changesets and git exports; default the caller's, even with --principal")
	out := fs.String("out", "", "write the secret to this new file (mode 600) instead of printing it")
	maxLevel := fs.String("max-level", "", "highest confidentiality level the key may read or write: a level id or name (GET /levels); default the lower of yours and the deployment's key default")
	pos, err := parse(fs, cmd, args)
	if err != nil {
		return err
	}
	if len(pos) != 0 {
		return usagef(cmd, "hum key create takes flags only")
	}
	if len(paths) == 0 {
		return usagef(cmd, "hum key create needs --paths")
	}
	for _, p := range paths {
		if _, err := absPath(cmd, p); err != nil {
			return err
		}
	}
	mergeSet := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "can-merge" {
			mergeSet = true
		}
	})
	switch {
	case len(ops) > 0 && mergeSet:
		return usagef(cmd, "give --ops or --can-merge, not both")
	case len(ops) == 0 && *canMerge:
		ops = stringList{"read", "write", "merge"}
	case len(ops) == 0:
		ops = stringList{"read", "write"}
	}
	k := *kind
	if k == "" {
		k = "person"
		if *session != "" {
			k = "session"
		}
	}
	var expiresIn int64
	if *ttl != "" {
		d, err := parseTTL(*ttl)
		if err != nil {
			return usagef(cmd, "--ttl: %v", err)
		}
		if d < time.Minute {
			return usagef(cmd, "--ttl must be at least 1m")
		}
		if d > maxTTL {
			return usagef(cmd, "--ttl must be at most %dd", maxTTLDays)
		}
		expiresIn = int64(d / time.Second)
	}
	if k == "session" && (*session == "" || expiresIn == 0) {
		return usagef(cmd, "a session key needs --session and --ttl")
	}
	if *out != "" {
		if _, err := os.Lstat(*out); err == nil {
			return usagef(cmd, "--out %s already exists; hum never overwrites a key file", *out)
		}
	}
	levelID, levelIsID, err := parseLevelArg(cmd, "--max-level", *maxLevel)
	if err != nil {
		return err
	}
	c, err := a.client(g)
	if err != nil {
		return err
	}
	req := client.IssueKeyRequest{Name: *name, Kind: k, Principal: *principal, AuthorName: *authorName,
		AuthorEmail: *authorEmail, Paths: paths, Ops: ops, ExpiresIn: expiresIn, AgentSession: *session,
		AgentRuntime: *runtime, AgentModel: *model, Ticket: *ticket}
	var levels *client.LevelList
	switch {
	case levelIsID:
		req.MaxLevel = &levelID
	case *maxLevel != "":
		// A name: GET /levels maps it to the id POST /keys takes.
		if levels, err = c.Levels(ctx); err != nil {
			return err
		}
		id, err := levels.Lookup(*maxLevel)
		if err != nil {
			return usagef(cmd, "--max-level: %v", err)
		}
		req.MaxLevel = &id
	}
	issued, err := c.IssueKey(ctx, req, g.idemKey)
	if err != nil {
		return err
	}

	raw := issued.Raw
	if *out != "" {
		if err := writeSecret(*out, issued.Secret); err != nil {
			return localError(apierr.Internal, fmt.Sprintf("key %s was issued but its secret could not be saved: %v",
				issued.Key.KeyID, err), "hum key revoke "+issued.Key.KeyID, "hum key create ... --out <new file>")
		}
		var m map[string]json.RawMessage
		if err := json.Unmarshal(raw, &m); err != nil {
			return localError(apierr.Internal, "cannot decode issued key: "+err.Error())
		}
		delete(m, "secret")
		m["secret_file"], _ = json.Marshal(*out)
		if raw, err = json.Marshal(m); err != nil {
			return localError(apierr.Internal, err.Error())
		}
	}
	if !g.human {
		return a.emit(raw)
	}
	if levels == nil {
		levels = a.levelsForDisplay(ctx, c, &issued.Key)
	}
	a.printKey(&issued.Key, levels)
	if *out != "" {
		fmt.Fprintf(a.stdout, "secret:    written to %s\n", *out)
	} else {
		fmt.Fprintf(a.stdout, "secret:    %s\n(shown only this once)\n", issued.Secret)
	}
	return nil
}

// maxTTLDays caps --ttl, the same 36500 days the server allows for
// expires_in (api.MaxKeyExpiresIn). time.Duration overflows past about
// 106751 days, so the day count is checked before it is multiplied
// (issue #150).
const (
	maxTTLDays = 36500
	maxTTL     = maxTTLDays * 24 * time.Hour
)

// parseTTL reads a Go duration, or a whole number of days like 7d.
func parseTTL(s string) (time.Duration, error) {
	if n, ok := strings.CutSuffix(s, "d"); ok {
		days, err := strconv.Atoi(n)
		if err != nil || days <= 0 {
			return 0, fmt.Errorf("bad duration %q", s)
		}
		if days > maxTTLDays {
			return 0, fmt.Errorf("%q is longer than %dd", s, maxTTLDays)
		}
		return time.Duration(days) * 24 * time.Hour, nil
	}
	return time.ParseDuration(s)
}

func writeSecret(path, secret string) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, werr := f.WriteString(secret + "\n")
	cerr := f.Close()
	if werr != nil {
		return werr
	}
	return cerr
}

// parseLevelArg reads a level flag (--max-level, --export-max-level). A
// number is a level id, sent as is (humd checks that it is configured and,
// for keys, not above the caller's); anything else is a level name for GET
// /levels to resolve. Empty: the flag was not given.
func parseLevelArg(cmd, flag, v string) (id int, isID bool, err error) {
	if v == "" {
		return 0, false, nil
	}
	n, aerr := strconv.Atoi(v)
	if aerr != nil {
		return 0, false, nil
	}
	if n < 0 || n > maxLevelID {
		return 0, false, usagef(cmd, "%s %s: a level id is from 0 to %d, or give a level name", flag, v, maxLevelID)
	}
	return n, true, nil
}

// maxLevelID is the maximum of openapi Level (smallint, api.MaxLevelID).
const maxLevelID = 32767

// levelsForDisplay reads GET /levels to name the max_level of keys in -H
// output. It is best effort: when no key has a max_level, or the call fails
// (an older humd, or a key without read), levels print as numbers.
func (a *app) levelsForDisplay(ctx context.Context, c *client.Client, keys ...*client.Key) *client.LevelList {
	need := false
	for _, k := range keys {
		need = need || k.MaxLevel != nil
	}
	if !need {
		return nil
	}
	return a.levelNames(ctx, c)
}

// levelText is a max_level for -H output: "internal (1)", or the bare id
// without the level names; "" when the server sent none.
func levelText(l *client.LevelList, id *int) string {
	if id == nil {
		return ""
	}
	n := strconv.Itoa(*id)
	if l == nil {
		return n
	}
	if name := l.Name(*id); name != n {
		return name + " (" + n + ")"
	}
	return n
}

func (a *app) printKey(k *client.Key, levels *client.LevelList) {
	name := ""
	if k.Name != nil && *k.Name != "" {
		name = "  " + *k.Name
	}
	fmt.Fprintf(a.stdout, "key:       %s (%s)%s\n", k.KeyID, k.Kind, name)
	fmt.Fprintf(a.stdout, "principal: %s\n", k.Principal)
	fmt.Fprintf(a.stdout, "ops:       %s\n", strings.Join(k.Ops, ","))
	fmt.Fprintf(a.stdout, "paths:     %s\n", strings.Join(k.Paths, " "))
	if k.MaxLevel != nil {
		fmt.Fprintf(a.stdout, "max_level: %s\n", levelText(levels, k.MaxLevel))
	}
	if k.AgentSession != nil {
		fmt.Fprintf(a.stdout, "session:   %s\n", *k.AgentSession)
	}
	if k.ExpiresAt != nil {
		fmt.Fprintf(a.stdout, "expires:   %s\n", *k.ExpiresAt)
	}
	if k.RevokedAt != nil {
		fmt.Fprintf(a.stdout, "revoked:   %s\n", *k.RevokedAt)
	}
}

// key list: GET /keys.
func (a *app) keyList(ctx context.Context, cmd string, args []string) error {
	fs, g := a.flags(cmd)
	principal := fs.String("principal", "", "only keys of this principal")
	revoked := fs.Bool("include-revoked", false, "list revoked keys too")
	limit := fs.Int("limit", 0, "keys per page (server default 100)")
	cursor := fs.String("cursor", "", "cursor from next_cursor")
	pos, err := parse(fs, cmd, args)
	if err != nil {
		return err
	}
	if len(pos) != 0 {
		return usagef(cmd, "hum key list takes no arguments")
	}
	c, err := a.client(g)
	if err != nil {
		return err
	}
	kl, err := c.ListKeys(ctx, client.ListKeysRequest{Principal: *principal, IncludeRevoked: *revoked,
		Limit: *limit, Cursor: *cursor})
	if err != nil {
		return err
	}
	if !g.human {
		return a.emit(kl.Raw)
	}
	keys := make([]*client.Key, len(kl.Keys))
	for i := range kl.Keys {
		keys[i] = &kl.Keys[i]
	}
	levels := a.levelsForDisplay(ctx, c, keys...)
	tw := tabwriter.NewWriter(a.stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "KEY\tKIND\tPRINCIPAL\tOPS\tPATHS\tMAX_LEVEL\tEXPIRES\tREVOKED")
	for _, k := range kl.Keys {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", k.KeyID, k.Kind, k.Principal, strings.Join(k.Ops, ","),
			strings.Join(k.Paths, " "), levelText(levels, k.MaxLevel), deref(k.ExpiresAt), deref(k.RevokedAt))
	}
	_ = tw.Flush()
	if kl.NextCursor != nil && *kl.NextCursor != "" {
		fmt.Fprintf(a.stdout, "more: hum key list --cursor %s\n", *kl.NextCursor)
	}
	return nil
}

// key show: GET /keys/{id}; without an id, the calling key (GET /whoami).
func (a *app) keyShow(ctx context.Context, cmd string, args []string) error {
	fs, g := a.flags(cmd)
	pos, err := parse(fs, cmd, args)
	if err != nil {
		return err
	}
	if len(pos) > 1 {
		return usagef(cmd, "hum key show takes at most one key id")
	}
	c, err := a.client(g)
	if err != nil {
		return err
	}
	var k *client.Key
	if len(pos) == 0 {
		k, err = c.Whoami(ctx)
	} else {
		k, err = c.GetKey(ctx, pos[0])
	}
	if err != nil {
		return err
	}
	if !g.human {
		return a.emit(k.Raw)
	}
	a.printKey(k, a.levelsForDisplay(ctx, c, k))
	return nil
}

// key revoke: DELETE /keys/{id}, which revokes every key it issued too.
func (a *app) keyRevoke(ctx context.Context, cmd string, args []string) error {
	fs, g := a.flags(cmd)
	reason := fs.String("reason", "", "why, kept with the key")
	pos, err := parse(fs, cmd, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return usagef(cmd, "hum key revoke takes one key id")
	}
	c, err := a.client(g)
	if err != nil {
		return err
	}
	k, err := c.RevokeKey(ctx, pos[0], *reason, g.idemKey)
	if err != nil {
		return err
	}
	if !g.human {
		return a.emit(k.Raw)
	}
	fmt.Fprintf(a.stdout, "revoked %s and every key it issued\n", k.KeyID)
	return nil
}
