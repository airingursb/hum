package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/client"
)

// refs: GET /refs.
func (a *app) refs(ctx context.Context, cmd string, args []string) error {
	fs, g := a.flags(cmd)
	pos, err := parse(fs, cmd, args)
	if err != nil {
		return err
	}
	if len(pos) != 0 {
		return usagef(cmd, "hum refs takes no arguments")
	}
	c, err := a.client(g)
	if err != nil {
		return err
	}
	rl, err := c.Refs(ctx)
	if err != nil {
		return err
	}
	if !g.human {
		return a.emit(rl.Raw)
	}
	tw := tabwriter.NewWriter(a.stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "NAME\tKIND\tHEAD\tFROZEN")
	for _, r := range rl.Refs {
		frozen := "no"
		if r.Frozen {
			frozen = "yes"
			if r.FrozenReason != nil && *r.FrozenReason != "" {
				frozen += " (" + *r.FrozenReason + ")"
			}
		}
		fmt.Fprintf(tw, "%s\t%s\t%s@%d\t%s\n", r.Name, r.Kind, r.Name, r.HeadSeq, frozen)
	}
	_ = tw.Flush()
	return nil
}

// log: GET /history for one path.
func (a *app) log(ctx context.Context, cmd string, args []string) error {
	fs, g := a.flags(cmd)
	ref := fs.String("ref", "", "line to read the history of (main, legacy/<repo>); default main")
	limit := fs.Int("limit", 0, "entries per page (server default 100)")
	cursor := fs.String("cursor", "", "cursor from next_cursor")
	expand := fs.Bool("expand", false, "list pruned changes one by one")
	jsonl := fs.Bool("jsonl", false, "one entry per line, following every page")
	pos, err := parse(fs, cmd, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return usagef(cmd, "hum log takes one path")
	}
	path, err := absPath(cmd, pos[0])
	if err != nil {
		return err
	}
	c, err := a.client(g)
	if err != nil {
		return err
	}
	req := client.HistoryRequest{Path: path, Ref: *ref, Limit: *limit, Cursor: *cursor, Expand: *expand}

	if *jsonl {
		for {
			page, err := c.History(ctx, req)
			if err != nil {
				return err
			}
			if err := a.printEntries(page.Raw); err != nil {
				return err
			}
			if page.NextCursor == nil || *page.NextCursor == "" {
				return nil
			}
			req.Cursor = *page.NextCursor
		}
	}

	page, err := c.History(ctx, req)
	if err != nil {
		return err
	}
	if !g.human {
		return a.emit(page.Raw)
	}
	tw := tabwriter.NewWriter(a.stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "VERSION\tOP\tAUTHOR\tDRAFT\tAT\tMESSAGE")
	folded := false
	for i := range page.Entries {
		e := &page.Entries[i]
		if e.Kind != "change" {
			folded = a.printFolded(tw, e) || folded
			continue
		}
		author := ""
		if e.By != nil {
			author = e.By.Author
		}
		fmt.Fprintf(tw, "%s@%d\t%s\t%s\t%s\t%s\t%s\n", e.Ref, e.Seq, e.Op, author, deref(e.DraftID), e.CreatedAt,
			firstLine(e.Message))
	}
	_ = tw.Flush()
	if folded {
		fmt.Fprintf(a.stdout, "pruned: the content of those versions is gone; who changed it and when is kept (hum log %s --expand)\n", path)
	}
	if page.NextCursor != nil && *page.NextCursor != "" {
		fmt.Fprintf(a.stdout, "more: hum log %s --cursor %s\n", path, *page.NextCursor)
	}
	return nil
}

// printFolded writes a history entry that is not a change. A "pruned" entry
// (8.6) is the run of versions the retention policy removed, folded into
// one line: its range, how many changes, and when the first and last were
// made. It reports whether it wrote such a line.
func (a *app) printFolded(tw io.Writer, e *client.HistoryEntry) bool {
	p, err := e.PrunedRange()
	if err != nil || p == nil {
		fmt.Fprintf(tw, "(%s)\t\t\t\t\t%s\n", e.Kind, strings.TrimSpace(string(e.Pruned)))
		return false
	}
	when := deref(p.LastAt)
	if p.FirstAt != nil && *p.FirstAt != when {
		when = *p.FirstAt + ".." + when
	}
	changes := "changes"
	if p.Changes == 1 {
		changes = "change"
	}
	fmt.Fprintf(tw, "%s..%s\tpruned\t\t\t%s\t%d %s pruned by retention\n", p.From, p.To, when, p.Changes, changes)
	return true
}

// printEntries writes each element of the body's "entries" on its own line.
func (a *app) printEntries(raw json.RawMessage) error {
	var body struct {
		Entries []json.RawMessage `json:"entries"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		return localError(apierr.Internal, "cannot decode page: "+err.Error())
	}
	for _, e := range body.Entries {
		b, err := compact(e)
		if err != nil {
			return err
		}
		fmt.Fprintf(a.stdout, "%s\n", b)
	}
	return nil
}

func firstLine(s string) string {
	s, _, _ = strings.Cut(s, "\n")
	return s
}

// diff: GET /diff between two versions under a prefix, or, with one draft
// argument, GET /drafts/{id}/diff. The workspace form (no arguments) needs
// hum checkout, which is not here yet.
func (a *app) diff(ctx context.Context, cmd string, args []string) error {
	fs, g := a.flags(cmd)
	unified := fs.Bool("patch", false, "include a unified text diff for text files (format=unified)")
	rev := fs.Int("rev", 0, "with a draft: the revision to show; default the current one")
	against := fs.String("against", "", "with a draft: base (default) or rN, an earlier revision")
	pos, err := parse(fs, cmd, args)
	if err != nil {
		return err
	}
	if len(pos) == 0 {
		if *unified || *rev != 0 || *against != "" {
			return usagef(cmd, "hum diff with no arguments lists the workspace's changes; --patch, --rev and --against need versions or a draft")
		}
		return a.wsStatus(ctx, cmd, g, "")
	}
	if len(pos) == 1 {
		id := strings.TrimPrefix(pos[0], "draft/")
		if !strings.HasPrefix(id, "d_") || strings.Contains(id, "@") {
			return usagef(cmd, "hum diff with one argument takes a draft id, like hum diff d_01JFR2")
		}
		if *rev < 0 {
			return usagef(cmd, "--rev is 1 or more")
		}
		return a.draftDiff(ctx, cmd, id, *rev, *against, *unified, g)
	}
	if *rev != 0 || *against != "" {
		return usagef(cmd, "--rev and --against go with hum diff <draft>")
	}
	if len(pos) != 3 {
		return usagef(cmd, "hum diff takes <from> <to> <prefix>, like hum diff main@1230 main@1237 /hum/internal/, "+
			"or a draft, like hum diff d_01JFR2 (diffing a workspace is not supported yet)")
	}
	prefix, err := absPath(cmd, pos[2])
	if err != nil {
		return err
	}
	c, err := a.client(g)
	if err != nil {
		return err
	}
	req := client.DiffRequest{From: pos[0], To: pos[1], Prefix: prefix}
	if *unified {
		req.Format = "unified"
	}
	d, err := c.Diff(ctx, req)
	if err != nil {
		return err
	}
	if !g.human {
		return a.emit(d.Raw)
	}
	a.printDiff(d, prefix, *unified)
	return nil
}
