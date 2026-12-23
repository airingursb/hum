package main

import (
	"context"
	"fmt"
	"strings"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/client"
)

// draftAndPaths splits "[<draft>] <path>..." : a leading d_ argument is the
// draft, else it comes from --draft or HUM_DRAFT. Paths must be absolute.
func (a *app) draftAndPaths(cmd string, pos []string, flagVal string) (string, []string, error) {
	var id string
	if len(pos) > 0 && strings.HasPrefix(pos[0], "d_") {
		id, pos = pos[0], pos[1:]
	} else {
		var err error
		if id, err = a.draftID(cmd, nil, flagVal); err != nil {
			return "", nil, err
		}
	}
	for _, p := range pos {
		if _, err := absPath(cmd, p); err != nil {
			return "", nil, err
		}
	}
	return id, pos, nil
}

// currentRev returns rev, or the draft's current revision when rev < 0.
func currentRev(ctx context.Context, c *client.Client, id string, rev int) (int, error) {
	if rev >= 0 {
		return rev, nil
	}
	d, err := c.GetDraft(ctx, id)
	if err != nil {
		return 0, err
	}
	return d.Rev, nil
}

// sync without a workspace: POST /drafts/{id}/rebase. Conflicts come back
// as MERGE_CONFLICT (exit 4); the new revision is committed all the same.
func (a *app) sync(ctx context.Context, cmd string, args []string) error {
	fs, g := a.flags(cmd)
	draftFlag := fs.String("draft", "", "draft id (else HUM_DRAFT)")
	to := fs.String("to", "", "version to move the base to, main@N; default the main head")
	rev := fs.Int("rev", -1, "expected draft revision; default the draft's current one")
	pos, err := parse(fs, cmd, args)
	if err != nil {
		return err
	}
	if w, err := a.openWorkspace(); err != nil {
		return err
	} else if w != nil && a.isWorkspaceDraft(w, pos, *draftFlag) {
		if *rev >= 0 {
			return usagef(cmd, "--rev goes with hum sync outside a workspace")
		}
		// the draft is picked once the workspace is locked (its index read again)
		return a.wsSync(ctx, g, w, firstOf(pos, *draftFlag), *to)
	}
	id, err := a.draftID(cmd, pos, *draftFlag)
	if err != nil {
		return err
	}
	c, err := a.client(g)
	if err != nil {
		return err
	}
	r, err := currentRev(ctx, c, id, *rev)
	if err != nil {
		return err
	}
	res, err := c.Rebase(ctx, id, client.RebaseRequest{ExpectedRev: r, To: *to}, g.idemKey)
	if err != nil {
		return err
	}
	if !g.human {
		return a.emit(res.Raw)
	}
	fmt.Fprintf(a.stdout, "synced %s onto main@%d, now rev %d\n", res.DraftID, res.BaseSeq, res.Rev)
	for _, m := range res.AutoMerged {
		fmt.Fprintf(a.stdout, "auto-merged %s with %s (%s)\n", m.Path, m.With, m.Strategy)
	}
	a.printActive(res.ActiveChanges)
	return nil
}

// resolve: POST /drafts/{id}/resolve, one way for every path given.
// --take file sends the content of --from (or stdin) as take=content.
func (a *app) resolve(ctx context.Context, cmd string, args []string) error {
	fs, g := a.flags(cmd)
	draftFlag := fs.String("draft", "", "draft id (else HUM_DRAFT)")
	take := fs.String("take", "", "draft, target or file")
	from := fs.String("from", "", "with --take file: file to read the content from; - or omitted for stdin")
	rev := fs.Int("rev", -1, "expected draft revision; default the draft's current one")
	pos, err := parse(fs, cmd, args)
	if err != nil {
		return err
	}
	if *take == "" {
		w, err := a.openWorkspace()
		if err != nil {
			return err
		}
		if w == nil {
			return usagef(cmd, "--take is draft, target or file (with no --take, hum resolve needs a workspace)")
		}
		if len(pos) > 0 && strings.HasPrefix(pos[0], "d_") {
			*draftFlag, pos = pos[0], pos[1:]
		}
		if len(pos) == 0 {
			return usagef(cmd, "hum resolve needs a path")
		}
		return a.wsResolve(ctx, g, w, *draftFlag, pos)
	}
	id, paths, err := a.draftAndPaths(cmd, pos, *draftFlag)
	if err != nil {
		return err
	}
	if len(paths) == 0 {
		return usagef(cmd, "hum resolve needs a path")
	}
	var data []byte
	switch *take {
	case "draft", "target":
		if *from != "" {
			return usagef(cmd, "--from goes with --take file")
		}
	case "file":
		if len(paths) != 1 {
			return usagef(cmd, "--take file resolves one path at a time")
		}
		if data, err = a.readContent(cmd, *from); err != nil {
			return err
		}
		if len(data) > client.InlineContentLimit {
			return localError(apierr.TooLarge, fmt.Sprintf("%s is %d bytes; this hum sends at most %d inline",
				paths[0], len(data), client.InlineContentLimit))
		}
	default:
		return usagef(cmd, "--take is draft, target or file")
	}
	c, err := a.client(g)
	if err != nil {
		return err
	}
	r, err := currentRev(ctx, c, id, *rev)
	if err != nil {
		return err
	}
	req := client.ResolveRequest{ExpectedRev: r}
	for _, p := range paths {
		res := client.Resolution{Path: p, Take: *take}
		if *take == "file" {
			res.Take, res.ContentB64 = "content", client.InlineContent(data)
		}
		req.Resolutions = append(req.Resolutions, res)
	}
	out, err := c.Resolve(ctx, id, req, g.idemKey)
	if err != nil {
		return err
	}
	if !g.human {
		return a.emit(out.Raw)
	}
	fmt.Fprintf(a.stdout, "resolved %s in %s (take %s), now rev %d, %s\n", strings.Join(paths, " "), out.DraftID, *take, out.Rev, out.State)
	return nil
}

// rm: delete paths in a draft as one revision (POST /drafts/{id}/changes).
// Each base_blob is what the draft holds now.
func (a *app) rm(ctx context.Context, cmd string, args []string) error {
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
	if len(paths) == 0 {
		return usagef(cmd, "hum rm needs a path")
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
	req := client.ChangesRequest{ExpectedRev: r, Message: *msg}
	for _, p := range paths {
		f, err := c.ReadFile(ctx, client.ReadFileRequest{Path: p, Ref: "draft/" + id, Hints: &noHints})
		if err != nil && !isNotFound(err) {
			return err
		}
		// A single GET /files of a missing path is 404 NOT_FOUND; older
		// servers said exists:false. Both get the same message and hint.
		if err != nil || !f.Exists {
			return localError(apierr.NotFound, p+" does not exist in "+id, "hum ls "+parentDir(p)+" --ref draft/"+id)
		}
		blob := f.Blob
		req.Changes = append(req.Changes, client.Change{Path: p, Op: "delete", BaseBlob: &blob})
	}
	res, err := c.WriteChanges(ctx, id, req, g.idemKey)
	if err != nil {
		return err
	}
	if !g.human {
		return a.emit(res.Raw)
	}
	fmt.Fprintf(a.stdout, "removed %s in %s, now rev %d\n", strings.Join(paths, " "), res.DraftID, res.Rev)
	a.printActive(res.ActiveChanges)
	return nil
}

// isNotFound reports whether err is the server's 404 NOT_FOUND.
func isNotFound(err error) bool {
	ce, ok := client.AsError(err)
	return ok && ce.Code == apierr.NotFound
}

func parentDir(p string) string {
	if i := strings.LastIndex(strings.TrimSuffix(p, "/"), "/"); i >= 0 {
		return p[:i+1]
	}
	return "/"
}
