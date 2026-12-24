package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"text/tabwriter"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/client"
)

// draft list: GET /drafts.
func (a *app) draftList(ctx context.Context, cmd string, args []string) error {
	fs, g := a.flags(cmd)
	var states stringList
	fs.Var(&states, "state", "states to list, comma separated (open, conflicted, merged, abandoned, expired); default the live ones")
	owner := fs.String("owner", "", "principal whose drafts to list, like user:alice; default your own")
	prefix := fs.String("prefix", "", "only drafts whose paths touch this path or prefix")
	kind := fs.String("kind", "", "draft or commit (temporary drafts of hum commit); default drafts plus unfinished temporary ones")
	limit := fs.Int("limit", 0, "drafts per page (server default 100)")
	cursor := fs.String("cursor", "", "cursor from next_cursor")
	jsonl := fs.Bool("jsonl", false, "one draft per line, following every page")
	pos, err := parse(fs, cmd, args)
	if err != nil {
		return err
	}
	if len(pos) != 0 {
		return usagef(cmd, "hum draft list takes no arguments; filter with --state, --owner or --prefix")
	}
	if *prefix != "" {
		if _, err := absPath(cmd, *prefix); err != nil {
			return err
		}
	}
	if *kind != "" && *kind != "draft" && *kind != "commit" {
		return usagef(cmd, "--kind is draft or commit")
	}
	c, err := a.client(g)
	if err != nil {
		return err
	}
	req := client.ListDraftsRequest{Owner: *owner, States: states, Prefix: *prefix, Kind: *kind, Limit: *limit, Cursor: *cursor}
	if *jsonl {
		for {
			page, err := c.ListDrafts(ctx, req)
			if err != nil {
				return err
			}
			if err := a.printItems(page.Raw, "drafts"); err != nil {
				return err
			}
			if page.NextCursor == nil || *page.NextCursor == "" {
				return nil
			}
			req.Cursor = *page.NextCursor
		}
	}
	page, err := c.ListDrafts(ctx, req)
	if err != nil {
		return err
	}
	if !g.human {
		return a.emit(page.Raw)
	}
	if len(page.Drafts) == 0 {
		fmt.Fprintln(a.stdout, "no drafts; open one with hum draft new <title> --paths <prefix>")
		return nil
	}
	tw := tabwriter.NewWriter(a.stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "DRAFT\tSTATE\tREV\tBASE\tCONFLICTS\tPATHS\tTITLE")
	for _, d := range page.Drafts {
		fmt.Fprintf(tw, "%s\t%s\t%d\t%s@%d\t%d\t%s\t%s\n", d.DraftID, d.State, d.Rev, d.Base.Ref, d.Base.Seq,
			d.Conflicts, strings.Join(d.Paths, ","), deref(d.Title))
	}
	_ = tw.Flush()
	if page.NextCursor != nil && *page.NextCursor != "" {
		fmt.Fprintf(a.stdout, "more: hum draft list --cursor %s\n", *page.NextCursor)
	}
	return nil
}

// printItems writes each element of the body's list field on its own line.
func (a *app) printItems(raw json.RawMessage, field string) error {
	var body map[string]json.RawMessage
	if err := json.Unmarshal(raw, &body); err != nil {
		return localError(apierr.Internal, "cannot decode page: "+err.Error())
	}
	var items []json.RawMessage
	if err := json.Unmarshal(body[field], &items); err != nil {
		return localError(apierr.Internal, "cannot decode page: "+err.Error())
	}
	for _, e := range items {
		b, err := compact(e)
		if err != nil {
			return err
		}
		fmt.Fprintf(a.stdout, "%s\n", b)
	}
	return nil
}

// draft scope: POST /drafts/{id}/scope. It re-checks the key and returns
// fresh active-change hints.
func (a *app) draftScope(ctx context.Context, cmd string, args []string) error {
	fs, g := a.flags(cmd)
	draftFlag := fs.String("draft", "", "draft id (else HUM_DRAFT)")
	var add, remove stringList
	fs.Var(&add, "add", "paths or prefixes to add, comma separated or repeated")
	fs.Var(&remove, "remove", "declared paths or prefixes to remove, comma separated or repeated")
	rev := fs.Int("rev", -1, "expected draft revision; default the draft's current one")
	pos, err := parse(fs, cmd, args)
	if err != nil {
		return err
	}
	id, err := a.draftID(cmd, pos, *draftFlag)
	if err != nil {
		return err
	}
	if len(add)+len(remove) == 0 {
		return usagef(cmd, "hum draft scope needs --add or --remove")
	}
	for _, p := range append(append([]string{}, add...), remove...) {
		if _, err := absPath(cmd, p); err != nil {
			return err
		}
	}
	c, err := a.client(g)
	if err != nil {
		return err
	}
	r, err := currentRev(ctx, c, id, *rev)
	if err != nil {
		return err
	}
	res, err := c.SetScope(ctx, id, client.ScopeRequest{ExpectedRev: r, Add: add, Remove: remove}, g.idemKey)
	if err != nil {
		return err
	}
	if !g.human {
		return a.emit(res.Raw)
	}
	fmt.Fprintf(a.stdout, "%s now covers %s (rev %d)\n", res.DraftID, strings.Join(res.Paths, " "), res.Rev)
	a.printActive(res.ActiveChanges)
	return nil
}

// draft restore: POST /drafts/{id}/restore.
func (a *app) draftRestore(ctx context.Context, cmd string, args []string) error {
	fs, g := a.flags(cmd)
	draftFlag := fs.String("draft", "", "draft id (else HUM_DRAFT)")
	pos, err := parse(fs, cmd, args)
	if err != nil {
		return err
	}
	id, err := a.draftID(cmd, pos, *draftFlag)
	if err != nil {
		return err
	}
	c, err := a.client(g)
	if err != nil {
		return err
	}
	d, err := c.Restore(ctx, id, g.idemKey)
	if err != nil {
		return err
	}
	if !g.human {
		return a.emit(d.Raw)
	}
	fmt.Fprintf(a.stdout, "restored %s: %s at rev %d on %s@%d\n", d.DraftID, d.State, d.Rev, d.Base.Ref, d.Base.Seq)
	fmt.Fprintf(a.stdout, "next: hum sync %s  # the base did not move; conflicts show at sync or submit\n", d.DraftID)
	return nil
}

// conflicts: GET /drafts/{id}/conflicts. An empty list is a success; the
// conflicts themselves are what the command shows, not an error.
func (a *app) conflicts(ctx context.Context, cmd string, args []string) error {
	fs, g := a.flags(cmd)
	draftFlag := fs.String("draft", "", "draft id (else HUM_DRAFT)")
	pos, err := parse(fs, cmd, args)
	if err != nil {
		return err
	}
	id, err := a.draftID(cmd, pos, *draftFlag)
	if err != nil {
		return err
	}
	c, err := a.client(g)
	if err != nil {
		return err
	}
	d, err := c.DraftConflicts(ctx, id)
	if err != nil {
		return err
	}
	if !g.human {
		return a.emit(d.Raw)
	}
	a.printConflicts(d)
	return nil
}

// printConflicts writes each conflict for -H: the file, who changed the
// other side, the line ranges and both sides, and the commands that settle it.
func (a *app) printConflicts(d *client.ConflictDetails) {
	if len(d.Conflicts) == 0 {
		fmt.Fprintf(a.stdout, "%s has no conflicts (rev %d)\n", d.DraftID, d.Rev)
		fmt.Fprintf(a.stdout, "next: hum submit %s\n", d.DraftID)
		return
	}
	fmt.Fprintf(a.stdout, "%s rev %d: %d conflict(s) against %s\n", d.DraftID, d.Rev, len(d.Conflicts), d.Against)
	for _, cf := range d.Conflicts {
		fmt.Fprintf(a.stdout, "\n%s  (%s", cf.Path, cf.Kind)
		if cf.Strategy != "" {
			fmt.Fprintf(a.stdout, ", %s", cf.Strategy)
		}
		if cf.OtherPath != "" {
			fmt.Fprintf(a.stdout, ", with %s", cf.OtherPath)
		}
		fmt.Fprintln(a.stdout, ")")
		for _, tc := range cf.TargetChanges {
			fmt.Fprintf(a.stdout, "  changed on target by %s in main@%d", tc.Author, tc.Seq)
			if tc.DraftID != nil {
				fmt.Fprintf(a.stdout, " (%s)", *tc.DraftID)
			}
			if tc.Ticket != nil {
				fmt.Fprintf(a.stdout, " ticket %s", *tc.Ticket)
			}
			fmt.Fprintln(a.stdout)
		}
		for _, h := range cf.Hunks {
			fmt.Fprintf(a.stdout, "  lines: draft %d-%d, target %d-%d, base %d-%d\n", h.DraftLines.From, h.DraftLines.To,
				h.TargetLines.From, h.TargetLines.To, h.BaseLines.From, h.BaseLines.To)
			printSide(a, "draft", h.Draft)
			printSide(a, "target", h.Target)
			if h.Truncated {
				fmt.Fprintf(a.stdout, "  (cut short; read the sides with hum cat %s --ref draft/%s and --ref %s)\n", cf.Path, d.DraftID, d.Against)
			}
		}
		if cf.Command != "" {
			fmt.Fprintf(a.stdout, "  next: %s\n", cf.Command)
		}
		for _, take := range cf.Resolve {
			if take == "content" {
				take = "file --from <file>"
			}
			fmt.Fprintf(a.stdout, "  next: hum resolve %s %s --take %s\n", d.DraftID, cf.Path, take)
		}
	}
}

func printSide(a *app, name, text string) {
	if text == "" {
		return
	}
	fmt.Fprintf(a.stdout, "  %s:\n", name)
	for _, l := range strings.SplitAfter(strings.TrimSuffix(text, "\n"), "\n") {
		fmt.Fprintf(a.stdout, "    | %s", l)
		if !strings.HasSuffix(l, "\n") {
			fmt.Fprintln(a.stdout)
		}
	}
}

// draftDiff: hum diff <draft>, GET /drafts/{id}/diff; with patch,
// format=unified.
func (a *app) draftDiff(ctx context.Context, cmd string, id string, rev int, against string, patch bool, g *globals) error {
	c, err := a.client(g)
	if err != nil {
		return err
	}
	req := client.DraftDiffRequest{Rev: rev, Against: against}
	if patch {
		req.Format = "unified"
	}
	d, err := c.DraftDiff(ctx, id, req)
	if err != nil {
		return err
	}
	if !g.human {
		return a.emit(d.Raw)
	}
	a.printDiff(d, "", patch)
	return nil
}

// printDiff writes a diff for -H. With patch (format=unified was asked
// for), an entry the server sent no unified text for gets a one-line note
// saying why there is none.
func (a *app) printDiff(d *client.DiffResponse, prefix string, patch bool) {
	under := ""
	if prefix != "" {
		under = " under " + prefix
	}
	fmt.Fprintf(a.stdout, "%s..%s%s: %d paths\n", d.From, d.To, under, len(d.Entries))
	for _, e := range d.Entries {
		fmt.Fprintf(a.stdout, "%-6s %s\n", e.Op, e.Path)
		if e.Unified != "" {
			fmt.Fprint(a.stdout, e.Unified)
			if !strings.HasSuffix(e.Unified, "\n") {
				fmt.Fprintln(a.stdout)
			}
		} else if patch {
			fmt.Fprintf(a.stdout, "  (%s)\n", noLineDiff(e, d.From, d.To))
		}
	}
}

func orEmpty(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// emptyBlob is the blob of a zero-byte file.
const emptyBlob = "sha256:e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"

// noLineDiff says why a format=unified entry has no unified text. The
// server leaves it out for pruned sides, mode-only changes, binary files
// and files over 1 MB (DiffEntry.unified); the last two look the same from
// here, so they share one note with the command that reads the content.
func noLineDiff(e client.DiffEntry, from, to string) string {
	old, cur := orEmpty(e.OldBlob), orEmpty(e.NewBlob)
	switch {
	case e.Purged:
		return "no line diff: one side's content was purged by an admin"
	case e.Pruned:
		return "no line diff: one side's content was reclaimed by the retention policy"
	case old != "" && old == cur:
		return fmt.Sprintf("mode only: %s -> %s", orEmpty(e.OldMode), orEmpty(e.NewMode))
	case (old == "" || old == emptyBlob) && (cur == "" || cur == emptyBlob):
		return "empty file, no lines to diff"
	}
	side := to
	if cur == "" {
		side = from
	}
	return fmt.Sprintf("no line diff: binary or over 1 MB; read it with hum cat %s --ref %s", e.Path, side)
}

// parseLineSeq splits "main@1237" or "legacy/hum@88" into line and seq. A
// bare number is a seq of main.
func parseLineSeq(cmd, v string) (string, int64, error) {
	line, n := "main", v
	if i := strings.LastIndexByte(v, '@'); i >= 0 {
		line, n = v[:i], v[i+1:]
	}
	seq, err := strconv.ParseInt(n, 10, 64)
	if err != nil || seq < 1 || line == "" || strings.HasPrefix(line, "draft/") {
		return "", 0, usagef(cmd, "want a changeset like main@1237 or legacy/<repo>@88, got %q", v)
	}
	return line, seq, nil
}

// show: GET /changesets/{seq}?ref=<line>. With --patch it also reads
// GET /diff?from=<line>@<seq-1>&to=<line>@<seq>&format=unified under the
// changeset's files and adds it to the output: JSON gets the body as is
// under "diff", -H prints the patch after the file table. A hidden
// changeset (none of its files readable, 13.4) prints as a placeholder
// and never reads the diff, --patch or not.
func (a *app) show(ctx context.Context, cmd string, args []string) error {
	fs, g := a.flags(cmd)
	patch := fs.Bool("patch", false, "add the changeset's unified text diff (GET /diff with format=unified)")
	pos, err := parse(fs, cmd, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return usagef(cmd, "hum show takes one changeset, like hum show main@1237")
	}
	line, seq, err := parseLineSeq(cmd, pos[0])
	if err != nil {
		return err
	}
	c, err := a.client(g)
	if err != nil {
		return err
	}
	ref := line
	if ref == "main" {
		ref = ""
	}
	cs, err := c.Changeset(ctx, seq, ref)
	if err != nil {
		return err
	}
	if cs.Hidden {
		// HiddenChangeset (13.4): the key can read none of its files, so
		// there is no message, author or file list, and no diff to ask for.
		if !g.human {
			return a.emit(cs.Raw)
		}
		fmt.Fprintf(a.stdout, "changeset %s@%d  (hidden: no readable files)\n", cs.Ref, cs.Seq)
		fmt.Fprintf(a.stdout, "at:      %s\n", cs.CreatedAt)
		fmt.Fprintf(a.stdout, "\n    a change you cannot see: your key can read none of its files\n")
		return nil
	}
	var d *client.DiffResponse
	prefix := ""
	if *patch {
		paths := make([]string, len(cs.Files))
		for i, f := range cs.Files {
			paths[i] = f.Path
		}
		prefix = commonDir(paths)
		d, err = c.Diff(ctx, client.DiffRequest{From: fmt.Sprintf("%s@%d", line, seq-1), To: fmt.Sprintf("%s@%d", line, seq),
			Prefix: prefix, Format: "unified"})
		if err != nil {
			return err
		}
	}
	if !g.human {
		if d == nil {
			return a.emit(cs.Raw)
		}
		return a.emitWith(cs.Raw, "diff", d.Raw)
	}
	fmt.Fprintf(a.stdout, "changeset %s@%d  %s\n", cs.Ref, cs.Seq, cs.Hash)
	fmt.Fprintf(a.stdout, "kind:    %s\n", cs.Kind)
	fmt.Fprintf(a.stdout, "author:  %s", cs.By.Author)
	if cs.By.AgentSession != nil {
		fmt.Fprintf(a.stdout, " (session %s)", *cs.By.AgentSession)
	}
	fmt.Fprintln(a.stdout)
	if cs.DraftID != nil {
		fmt.Fprintf(a.stdout, "draft:   %s", *cs.DraftID)
		if cs.DraftRev != nil {
			fmt.Fprintf(a.stdout, " rev %d", *cs.DraftRev)
		}
		fmt.Fprintln(a.stdout)
	}
	if cs.By.Ticket != nil {
		fmt.Fprintf(a.stdout, "ticket:  %s\n", *cs.By.Ticket)
	}
	fmt.Fprintf(a.stdout, "at:      %s\n", cs.CreatedAt)
	fmt.Fprintf(a.stdout, "\n    %s\n\n", strings.ReplaceAll(strings.TrimRight(cs.Message, "\n"), "\n", "\n    "))
	tw := tabwriter.NewWriter(a.stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "OP\tMERGE\tPATH")
	for _, f := range cs.Files {
		fmt.Fprintf(tw, "%s\t%s\t%s\n", f.Op, f.MergeKind, f.Path)
	}
	_ = tw.Flush()
	if cs.FileCount > len(cs.Files) {
		fmt.Fprintf(a.stdout, "(%d of %d files shown; your key cannot read the rest)\n", len(cs.Files), cs.FileCount)
	}
	if d != nil {
		fmt.Fprintln(a.stdout)
		a.printDiff(d, prefix, true)
	}
	return nil
}

// commonDir is the deepest directory ("/hum/internal/") that holds every
// path; "/" when there are none.
func commonDir(paths []string) string {
	if len(paths) == 0 {
		return "/"
	}
	dir := func(p string) string { return p[:strings.LastIndexByte(p, '/')+1] }
	out := dir(paths[0])
	for _, p := range paths[1:] {
		for !strings.HasPrefix(p, out) {
			out = dir(strings.TrimSuffix(out, "/"))
		}
	}
	if out == "" {
		return "/"
	}
	return out
}

// mv renames a file in a draft as one revision: delete the old path and
// add the new one with copy_from the draft's current revision
// (POST /drafts/{id}/changes; rename = delete + copy, 9.2).
func (a *app) mv(ctx context.Context, cmd string, args []string) error {
	fs, g := a.flags(cmd)
	draftFlag := fs.String("draft", "", "draft id (else HUM_DRAFT)")
	rev := fs.Int("rev", -1, "expected draft revision; default the draft's current one")
	msg := fs.String("m", "", "revision message")
	pos, err := parse(fs, cmd, args)
	if err != nil {
		return err
	}
	id, paths, err := a.draftAndPaths(cmd, pos, *draftFlag)
	if err != nil {
		return err
	}
	if len(paths) != 2 {
		return usagef(cmd, "hum mv takes [<draft>] <from> <to>")
	}
	from, to := paths[0], paths[1]
	if strings.HasSuffix(from, "/") || strings.HasSuffix(to, "/") {
		return usagef(cmd, "hum mv moves one file; give file paths, not directories")
	}
	if from == to {
		return usagef(cmd, "from and to are the same path")
	}
	c, err := a.client(g)
	if err != nil {
		return err
	}
	r, err := currentRev(ctx, c, id, *rev)
	if err != nil {
		return err
	}
	noHints := false
	f, err := c.ReadFile(ctx, client.ReadFileRequest{Path: from, Ref: fmt.Sprintf("draft/%s@r%d", id, r), Hints: &noHints})
	if err != nil && !isNotFound(err) {
		return err
	}
	// 404 NOT_FOUND from a single read, or exists:false from an older server.
	if err != nil || !f.Exists {
		return localError(apierr.NotFound, from+" does not exist in "+id, "hum ls "+parentDir(from)+" --ref draft/"+id)
	}
	blob := f.Blob
	req := client.ChangesRequest{ExpectedRev: r, Message: *msg, Changes: []client.Change{
		{Path: from, Op: "delete", BaseBlob: &blob},
		{Path: to, Op: "add", CopyFrom: &client.CopyFrom{Path: from, Version: fmt.Sprintf("draft/%s@r%d", id, r)}},
	}}
	res, err := c.WriteChanges(ctx, id, req, g.idemKey)
	if err != nil {
		return err
	}
	if !g.human {
		return a.emit(res.Raw)
	}
	fmt.Fprintf(a.stdout, "moved %s to %s in %s, now rev %d\n", from, to, res.DraftID, res.Rev)
	a.printActive(res.ActiveChanges)
	return nil
}
