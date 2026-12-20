package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/client"
)

// commit: POST /commit (design 7.8, D45). Each argument is
// <hum path>=<local file>; --rm deletes a path. It reads the paths at
// --base (default the head of main) first, so an existing file becomes a
// modify against what was read and a missing one an add, and it sends that
// version as base: a later change on main to the same file is merged
// three-way, not refused.
//
// Files go inline, so each is at most 1 MB; larger ones need a draft
// (hum draft new, hum write, hum submit), because POST /commit takes no
// uploads.
func (a *app) commit(ctx context.Context, cmd string, args []string) error {
	fs, g := a.flags(cmd)
	msg := fs.String("m", "", "changeset message (required)")
	base := fs.String("base", "", "version the files were read at, main or main@N; default the head of main")
	ticket := fs.String("ticket", "", "ticket, used only if the key carries none")
	abandon := fs.Bool("abandon-on-conflict", false, "abandon the temporary draft on a conflict instead of keeping it")
	var rms stringList
	fs.Var(&rms, "rm", "path to delete; repeat or comma separate")
	pos, err := parse(fs, cmd, args)
	if err != nil {
		return err
	}
	if strings.TrimSpace(*msg) == "" {
		return usagef(cmd, "hum commit needs -m <message>")
	}
	if len(pos) == 0 && len(rms) == 0 {
		return usagef(cmd, "hum commit needs <path>=<file> arguments or --rm <path>")
	}
	type item struct {
		path string
		data []byte // nil for --rm
	}
	var items []item
	seen := map[string]bool{}
	add := func(p string, data []byte) error {
		path, err := absPath(cmd, p)
		if err != nil {
			return err
		}
		if seen[path] {
			return usagef(cmd, "%s is given twice", path)
		}
		seen[path] = true
		items = append(items, item{path, data})
		return nil
	}
	for _, arg := range pos {
		p, file, ok := strings.Cut(arg, "=")
		if !ok || p == "" || file == "" {
			return usagef(cmd, "%q is not <path>=<file>", arg)
		}
		st, err := os.Stat(file)
		if err != nil {
			return usagef(cmd, "read %s: %v", file, err)
		}
		if st.Size() > client.InlineContentLimit {
			return usagef(cmd, "%s is over 1 MB; hum commit sends files inline, so use hum draft new, hum write and hum submit", file)
		}
		data, err := os.ReadFile(file)
		if err != nil {
			return usagef(cmd, "read %s: %v", file, err)
		}
		if data == nil {
			data = []byte{}
		}
		if err := add(p, data); err != nil {
			return err
		}
	}
	for _, p := range rms {
		if err := add(p, nil); err != nil {
			return err
		}
	}

	c, err := a.client(g)
	if err != nil {
		return err
	}
	read := client.BatchGetRequest{Ref: *base, Hints: new(bool)}
	if read.Ref == "" {
		read.Ref = "main"
	}
	for _, it := range items {
		read.Files = append(read.Files, client.BatchFile{Path: it.path})
	}
	got, err := c.BatchGetFiles(ctx, read)
	if err != nil {
		return err
	}
	req := client.CommitRequest{Base: fmt.Sprintf("main@%d", got.Seq), Message: *msg, Ticket: *ticket}
	if *abandon {
		req.OnConflict = "abandon"
	}
	for i, it := range items {
		f := got.Files[i]
		ch := client.Change{Path: it.path}
		switch {
		case it.data == nil && !f.Exists:
			return usagef(cmd, "--rm %s: no such file at %s", it.path, req.Base)
		case it.data == nil:
			blob := f.Blob
			ch.Op, ch.BaseBlob = "delete", &blob
		case f.Exists:
			blob := f.Blob
			ch.Op, ch.BaseBlob, ch.ContentB64 = "modify", &blob, client.InlineContent(it.data)
		default:
			ch.Op, ch.ContentB64 = "add", client.InlineContent(it.data)
		}
		req.Changes = append(req.Changes, ch)
	}
	res, err := c.Commit(ctx, req, g.idemKey)
	if err != nil {
		if ce, ok := client.AsError(err); ok && ce.Code == apierr.MergeConflict && g.human {
			a.printCommitConflict(ce)
		}
		return err
	}
	if !g.human {
		return a.emit(res.Raw)
	}
	if res.Unchanged {
		fmt.Fprintf(a.stdout, "unchanged: every file already equals main@%d (temporary draft %s)\n", res.Seq, res.DraftID)
		return nil
	}
	fmt.Fprintf(a.stdout, "committed %s@%d (temporary draft %s)\n", res.Ref, res.Seq, res.DraftID)
	for _, m := range res.AutoMerged {
		fmt.Fprintf(a.stdout, "auto-merged %s with %s (%s)\n", m.Path, m.With, m.Strategy)
	}
	return nil
}

// printCommitConflict says what became of the temporary draft before the
// error itself is printed.
func (a *app) printCommitConflict(ce *client.Error) {
	var det client.ConflictDetails
	if json.Unmarshal(ce.Details, &det) != nil || det.DraftID == "" {
		return
	}
	switch det.DraftState {
	case "abandoned":
		fmt.Fprintf(a.stderr, "temporary draft %s was abandoned\n", det.DraftID)
	default:
		fmt.Fprintf(a.stderr, "temporary draft %s is kept: hum conflicts %s, then hum resolve and hum submit\n", det.DraftID, det.DraftID)
	}
}
