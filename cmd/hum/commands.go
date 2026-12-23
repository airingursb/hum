package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"text/tabwriter"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/client"
	"github.com/airingursb/hum/internal/mcpserver"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// cat: GET /files for one path, POST /files:batchGet for several.
func (a *app) cat(ctx context.Context, cmd string, args []string) error {
	fs, g := a.flags(cmd)
	ref := fs.String("ref", "", "version to read (main, main@N, draft/d_...[@rN], legacy/<repo>[@N], git:<sha>)")
	lines := fs.String("lines", "", "line ranges, e.g. 10-40,80-")
	noHints := fs.Bool("no-hints", false, "leave out active-change hints")
	pos, err := parse(fs, cmd, args)
	if err != nil {
		return err
	}
	if len(pos) == 0 {
		return usagef(cmd, "hum cat needs a path")
	}
	for _, p := range pos {
		if _, err := absPath(cmd, p); err != nil {
			return err
		}
	}
	c, err := a.client(g)
	if err != nil {
		return err
	}
	var hints *bool
	if *noHints {
		f := false
		hints = &f
	}

	if len(pos) == 1 {
		f, err := c.ReadFile(ctx, client.ReadFileRequest{Path: pos[0], Ref: *ref, Lines: *lines, Hints: hints})
		if err != nil {
			return err
		}
		if g.human {
			return a.printFile(ctx, &f.FileResult)
		}
		return a.emit(f.Raw)
	}

	req := client.BatchGetRequest{Ref: *ref, Hints: hints}
	for _, p := range pos {
		req.Files = append(req.Files, client.BatchFile{Path: p, Lines: *lines})
	}
	res, err := c.BatchGetFiles(ctx, req)
	if err != nil {
		return err
	}
	if !g.human {
		return a.emit(res.Raw)
	}
	for i := range res.Files {
		f := &res.Files[i]
		fmt.Fprintf(a.stdout, "==> %s <==\n", f.Path)
		if !f.Exists {
			fmt.Fprintln(a.stdout, "(does not exist)")
			continue
		}
		if err := a.printFile(ctx, f); err != nil {
			return err
		}
	}
	return nil
}

// printFile writes a file's content for -H: the requested ranges, the
// text, the decoded binary, or the download for files over 1 MB.
func (a *app) printFile(ctx context.Context, f *client.FileResult) error {
	switch {
	case f.Ranges != nil:
		for _, r := range f.Ranges {
			fmt.Fprint(a.stdout, r.Text)
		}
	case f.Content != nil:
		fmt.Fprint(a.stdout, *f.Content)
	case f.ContentB64 != nil:
		data, err := base64.StdEncoding.DecodeString(*f.ContentB64)
		if err != nil {
			return localError(apierr.Internal, "bad content_b64 from server: "+err.Error())
		}
		_, _ = a.stdout.Write(data)
	case f.DownloadURL != "":
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, f.DownloadURL, nil)
		if err != nil {
			return localError(apierr.Internal, "bad download_url from server: "+err.Error())
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return localError(apierr.Unavailable, "download failed: "+err.Error(), "hum cat "+f.Path)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return localError(apierr.Unavailable, fmt.Sprintf("download failed: HTTP %d", resp.StatusCode), "hum cat "+f.Path)
		}
		if _, err := io.Copy(a.stdout, resp.Body); err != nil {
			return localError(apierr.Unavailable, "download failed: "+err.Error(), "hum cat "+f.Path)
		}
	}
	return nil
}

// ls: GET /tree.
func (a *app) ls(ctx context.Context, cmd string, args []string) error {
	fs, g := a.flags(cmd)
	ref := fs.String("ref", "", "version to list")
	depth := fs.Int("depth", 0, "levels to list (1-8, server default 1)")
	limit := fs.Int("limit", 0, "entries per page (server default 100)")
	cursor := fs.String("cursor", "", "cursor from next_cursor")
	jsonl := fs.Bool("jsonl", false, "one entry per line, following every page")
	pos, err := parse(fs, cmd, args)
	if err != nil {
		return err
	}
	dir := "/"
	switch len(pos) {
	case 0:
	case 1:
		if dir, err = absPath(cmd, pos[0]); err != nil {
			return err
		}
		if !strings.HasSuffix(dir, "/") {
			dir += "/"
		}
	default:
		return usagef(cmd, "hum ls takes one directory")
	}
	c, err := a.client(g)
	if err != nil {
		return err
	}
	req := client.TreeRequest{Path: dir, Ref: *ref, Depth: *depth, Limit: *limit, Cursor: *cursor}

	if *jsonl {
		for {
			page, err := c.Tree(ctx, req)
			if err != nil {
				return err
			}
			var raw struct {
				Entries []json.RawMessage `json:"entries"`
			}
			if err := json.Unmarshal(page.Raw, &raw); err != nil {
				return localError(apierr.Internal, "cannot decode tree page: "+err.Error())
			}
			for _, e := range raw.Entries {
				fmt.Fprintf(a.stdout, "%s\n", e)
			}
			if page.NextCursor == nil || *page.NextCursor == "" {
				return nil
			}
			// Later pages are read at the version of the first (9.8).
			req.Cursor = *page.NextCursor
		}
	}

	page, err := c.Tree(ctx, req)
	if err != nil {
		return err
	}
	if !g.human {
		return a.emit(page.Raw)
	}
	// A v0.2 humd sends every entry's level (13.4); then -H adds a LEVEL
	// column, named from GET /levels when that can be read.
	var levels *client.LevelList
	withLevel := treeHasLevel(page.Entries)
	if withLevel {
		levels = a.levelNames(ctx, c)
	}
	tw := tabwriter.NewWriter(a.stdout, 0, 4, 2, ' ', 0)
	if withLevel {
		fmt.Fprintf(tw, "TYPE\tSIZE\tLEVEL\tNAME\n")
	} else {
		fmt.Fprintf(tw, "TYPE\tSIZE\tNAME\n")
	}
	var walk func(es []client.TreeEntry, indent string)
	walk = func(es []client.TreeEntry, indent string) {
		for _, e := range es {
			name, size := e.Name, ""
			if e.Type == "dir" {
				name += "/"
			} else {
				size = fmt.Sprint(e.Size)
			}
			if withLevel {
				fmt.Fprintf(tw, "%s\t%s\t%s\t%s%s\n", e.Type, size, levelText(levels, e.Level), indent, name)
			} else {
				fmt.Fprintf(tw, "%s\t%s\t%s%s\n", e.Type, size, indent, name)
			}
			walk(e.Children, indent+"  ")
		}
	}
	walk(page.Entries, "")
	_ = tw.Flush()
	if page.NextCursor != nil && *page.NextCursor != "" {
		fmt.Fprintf(a.stdout, "more: hum ls %s --cursor %s\n", dir, *page.NextCursor)
	}
	return nil
}

// treeHasLevel reports whether any entry, nested ones included, carries a
// level: humd before v0.2 sends none.
func treeHasLevel(es []client.TreeEntry) bool {
	for _, e := range es {
		if e.Level != nil || treeHasLevel(e.Children) {
			return true
		}
	}
	return false
}

// draft new: POST /drafts.
func (a *app) draftNew(ctx context.Context, cmd string, args []string) error {
	fs, g := a.flags(cmd)
	var paths stringList
	fs.Var(&paths, "paths", "paths the draft will change; files or prefixes ending with /, comma separated or repeated")
	base := fs.String("base", "", "base version, main (default) or main@N")
	on := fs.String("on", "", "stack on this draft")
	ticket := fs.String("ticket", "", "ticket, when the key carries none")
	pos, err := parse(fs, cmd, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return usagef(cmd, "hum draft new takes one title (quote it)")
	}
	if len(paths) == 0 {
		return usagef(cmd, "hum draft new needs --paths")
	}
	for _, p := range paths {
		if _, err := absPath(cmd, p); err != nil {
			return err
		}
	}
	c, err := a.client(g)
	if err != nil {
		return err
	}
	req := client.OpenDraftRequest{Title: pos[0], Paths: paths, Base: *base, Ticket: *ticket}
	if *on != "" {
		req.StackedOn = on
	}
	d, err := c.OpenDraft(ctx, req, g.idemKey)
	if err != nil {
		return err
	}
	if !g.human {
		return a.emit(d.Raw)
	}
	fmt.Fprintf(a.stdout, "opened %s on %s@%d (rev %d)\n", d.DraftID, d.Base.Ref, d.Base.Seq, d.Rev)
	fmt.Fprintf(a.stdout, "paths:   %s\n", strings.Join(d.Paths, " "))
	fmt.Fprintf(a.stdout, "expires: %s\n", d.ExpiresAt)
	a.printActive(d.ActiveChanges)
	return nil
}

func (a *app) printActive(acs []client.ActiveChange) {
	if len(acs) == 0 {
		return
	}
	fmt.Fprintln(a.stdout, "also being changed by other drafts:")
	for _, ac := range acs {
		title := ""
		if ac.Title != nil {
			title = " " + *ac.Title
		}
		fmt.Fprintf(a.stdout, "  %s  %s by %s (%s)%s\n", ac.Path, ac.DraftID, ac.Owner, ac.How, title)
	}
}

// draft show: GET /drafts/{id}.
func (a *app) draftShow(ctx context.Context, cmd string, args []string) error {
	fs, g := a.flags(cmd)
	draftFlag := fs.String("draft", "", "draft id")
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
	d, err := c.GetDraft(ctx, id)
	if err != nil {
		return err
	}
	if !g.human {
		return a.emit(d.Raw)
	}
	a.printDraft(d)
	return nil
}

func (a *app) printDraft(d *client.Draft) {
	title := ""
	if d.Title != nil {
		title = *d.Title
	}
	fmt.Fprintf(a.stdout, "draft:     %s  %s\n", d.DraftID, title)
	fmt.Fprintf(a.stdout, "state:     %s (rev %d)\n", d.State, d.Rev)
	fmt.Fprintf(a.stdout, "base:      %s@%d\n", d.Base.Ref, d.Base.Seq)
	fmt.Fprintf(a.stdout, "owner:     %s\n", d.Owner)
	fmt.Fprintf(a.stdout, "paths:     %s\n", strings.Join(d.Paths, " "))
	if d.Conflicts > 0 {
		fmt.Fprintf(a.stdout, "conflicts: %d (hum conflicts %s)\n", d.Conflicts, d.DraftID)
	}
	if d.MergedSeq != nil {
		fmt.Fprintf(a.stdout, "merged:    %s@%d\n", d.Ref, *d.MergedSeq)
	}
	fmt.Fprintf(a.stdout, "expires:   %s\n", d.ExpiresAt)
	if len(d.Files) > 0 {
		tw := tabwriter.NewWriter(a.stdout, 0, 4, 2, ' ', 0)
		fmt.Fprintln(tw, "OP\tREV\tPATH")
		for _, f := range d.Files {
			fmt.Fprintf(tw, "%s\t%d\t%s\n", f.Op, f.Rev, f.Path)
		}
		_ = tw.Flush()
	}
}

// abandon (and draft abandon): POST /drafts/{id}/abandon.
func (a *app) abandon(ctx context.Context, cmd string, args []string) error {
	fs, g := a.flags(cmd)
	draftFlag := fs.String("draft", "", "draft id")
	reason := fs.String("reason", "", "why, kept with the draft")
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
	d, err := c.Abandon(ctx, id, *reason, g.idemKey)
	if err != nil {
		return err
	}
	if !g.human {
		return a.emit(d.Raw)
	}
	fmt.Fprintf(a.stdout, "abandoned %s", d.DraftID)
	if d.RestoreUntil != nil {
		fmt.Fprintf(a.stdout, "; restorable until %s with hum draft restore %s", *d.RestoreUntil, d.DraftID)
	}
	fmt.Fprintln(a.stdout)
	return nil
}

// write: one file into a draft as a new revision (POST /drafts/{id}/changes).
//
// Without --base-blob it reads the path in the draft view first: an
// existing file becomes a modify against the blob just read, a missing one
// an add. Without --rev it uses the draft's current revision.
func (a *app) write(ctx context.Context, cmd string, args []string) error {
	fs, g := a.flags(cmd)
	from := fs.String("from", "", "file to read the content from; - or omitted for stdin")
	draftFlag := fs.String("draft", "", "draft id (else HUM_DRAFT)")
	baseBlob := fs.String("base-blob", "", "content hash this write replaces (sha256:...); default: what the draft holds now")
	rev := fs.Int("rev", -1, "expected draft revision; default: the draft's current one")
	msg := fs.String("m", "", "revision message")
	mode := fs.String("mode", "", "file or exec; default: keep")
	pos, err := parse(fs, cmd, args)
	if err != nil {
		return err
	}
	if len(pos) == 0 {
		if *from != "" || *baseBlob != "" || *rev >= 0 || *mode != "" {
			return usagef(cmd, "hum write with no path writes the workspace's changed files; --from, --base-blob, --rev and --mode go with a path")
		}
		return a.writeAll(ctx, g, *draftFlag, *msg)
	}
	if len(pos) != 1 {
		return usagef(cmd, "hum write takes one path, or none inside a workspace")
	}
	path, err := absPath(cmd, pos[0])
	if err != nil {
		return err
	}
	id, err := a.draftID(cmd, nil, *draftFlag)
	if err != nil {
		return err
	}
	if *mode != "" && *mode != "file" && *mode != "exec" {
		return usagef(cmd, "--mode is file or exec")
	}

	src, err := a.openContent(ctx, cmd, path, *from)
	if err != nil {
		return err
	}
	defer src.close()

	c, err := a.client(g)
	if err != nil {
		return err
	}
	change := client.Change{Path: path, Op: "add", Mode: *mode}
	var up *client.FileUpload
	if src.file == nil {
		change.ContentB64 = client.InlineContent(src.data)
	} else {
		// Over 1 MB: into the draft's upload area first, then named by
		// new_blob (7.3 step 2); over 100 MB as a multipart upload, with
		// progress on stderr. Before the revision is read, so a long
		// upload does not leave it stale.
		c.Progress = a.uploadProgress()
		if up, err = c.UploadFile(ctx, id, path, src.file, src.size); err != nil {
			return err
		}
		change.NewBlob = up.SHA256
	}
	expected := *rev
	if expected < 0 {
		d, err := c.GetDraft(ctx, id)
		if err != nil {
			return err
		}
		expected = d.Rev
	}

	if *baseBlob != "" {
		change.Op, change.BaseBlob = "modify", baseBlob
	} else {
		noHints := false
		f, err := c.ReadFile(ctx, client.ReadFileRequest{Path: path, Ref: "draft/" + id, Hints: &noHints})
		ce, isAPI := client.AsError(err)
		switch {
		case err == nil && f.Exists:
			blob := f.Blob
			change.Op, change.BaseBlob = "modify", &blob
		case err == nil, isAPI && ce.Code == apierr.NotFound:
			// stays an add
		default:
			return err
		}
	}

	req := client.ChangesRequest{ExpectedRev: expected, Message: *msg, Changes: []client.Change{change}}
	var res *client.RevisionResult
	if up != nil {
		// uploads:check is advice: BLOB_MISSING after a skipped upload
		// uploads once and posts again (WriteChangesAfterUpload).
		res, err = c.WriteChangesAfterUpload(ctx, id, req, g.idemKey, up, src.file)
	} else {
		res, err = c.WriteChanges(ctx, id, req, g.idemKey)
	}
	if err != nil {
		return err
	}
	if !g.human {
		return a.emit(res.Raw)
	}
	switch {
	case up != nil && up.Skipped:
		fmt.Fprintf(a.stdout, "%s (%d bytes) is already in %s, not uploaded again\n", up.SHA256, up.Size, res.DraftID)
	case up != nil && up.Reuploaded:
		fmt.Fprintf(a.stdout, "uploaded %d bytes as %s (uploads:check said %s had it, the write said not)\n", up.Size, up.SHA256, res.DraftID)
	case up != nil && up.Multipart && up.Upload != nil:
		fmt.Fprintf(a.stdout, "uploaded %d bytes as %s in %d parts\n", up.Size, up.SHA256, up.Upload.PartCount)
	case up != nil:
		fmt.Fprintf(a.stdout, "uploaded %d bytes as %s\n", up.Size, up.SHA256)
	}
	fmt.Fprintf(a.stdout, "wrote %s to %s (%s), now rev %d\n", path, res.DraftID, change.Op, res.Rev)
	for _, m := range res.AutoMerged {
		fmt.Fprintf(a.stdout, "auto-merged %s with %s (%s)\n", m.Path, m.With, m.Strategy)
	}
	a.printActive(res.ActiveChanges)
	return nil
}

func (a *app) readContent(cmd, from string) ([]byte, error) {
	if from != "" && from != "-" {
		data, err := os.ReadFile(from)
		if err != nil {
			return nil, usagef(cmd, "read --from: %v", err)
		}
		return data, nil
	}
	if isTerminal(a.stdin) {
		return nil, usagef(cmd, "no content: pass --from <file> or pipe it on stdin")
	}
	data, err := io.ReadAll(io.LimitReader(a.stdin, client.InlineContentLimit+1))
	if err != nil {
		return nil, usagef(cmd, "read stdin: %v", err)
	}
	return data, nil
}

// content is what hum write sends: data inline when it fits in 1 MB,
// else a file of size bytes to upload.
type content struct {
	data []byte
	file *os.File
	size int64
	temp bool // file is a spooled copy of stdin, removed by close
}

func (s *content) close() {
	if s.file == nil {
		return
	}
	s.file.Close()
	if s.temp {
		os.Remove(s.file.Name())
	}
}

// openContent opens what hum write sends to path: the --from file, else
// stdin. Up to 1 MB is read into memory and goes inline; a larger regular
// file is left on disk to be streamed, and larger stdin is copied to a
// temporary file first, since an upload is hashed before it is sent (and a
// multipart upload reads its parts at their offsets). Over 2 GiB
// (client.MaxMultipartSize) is TOO_LARGE before anything is sent.
//
// Failing to read --from or stdin is a usage error; failing to write the
// temporary copy (a full disk) is a local INTERNAL. The copy is removed by
// close, also on Ctrl-C or SIGTERM: main turns those into a cancelled ctx
// (signal.NotifyContext), the copy and the upload stop, and write returns
// through its deferred close.
func (a *app) openContent(ctx context.Context, cmd, path, from string) (*content, error) {
	r := a.stdin
	if from != "" && from != "-" {
		f, err := os.Open(from)
		if err != nil {
			return nil, usagef(cmd, "read --from: %v", err)
		}
		st, err := f.Stat()
		if err != nil {
			f.Close()
			return nil, usagef(cmd, "read --from: %v", err)
		}
		if st.Mode().IsRegular() {
			if st.Size() > client.MaxMultipartSize {
				f.Close()
				return nil, client.TooLargeForUpload(path, st.Size())
			}
			if st.Size() > client.InlineContentLimit {
				return &content{file: f, size: st.Size()}, nil
			}
		}
		defer f.Close()
		r = f // small, or a pipe: read it as a stream
	} else if isTerminal(a.stdin) {
		return nil, usagef(cmd, "no content: pass --from <file> or pipe it on stdin")
	}
	head, err := io.ReadAll(io.LimitReader(r, client.InlineContentLimit+1))
	if err != nil {
		return nil, usagef(cmd, "read content: %v", err)
	}
	if len(head) <= client.InlineContentLimit {
		return &content{data: head, size: int64(len(head))}, nil
	}
	tmp, err := os.CreateTemp("", "hum-write-*")
	if err != nil {
		return nil, localError(apierr.Internal, "spool content: "+err.Error())
	}
	src := &content{file: tmp, temp: true}
	in := &sourceReader{ctx: ctx, r: io.MultiReader(bytes.NewReader(head), io.LimitReader(r, client.MaxMultipartSize+1-int64(len(head))))}
	n, err := io.Copy(tmp, in)
	switch {
	case err != nil && in.err != nil && ctx.Err() != nil:
		src.close()
		return nil, localError(apierr.Internal, "interrupted while reading the content; nothing was sent")
	case err != nil && in.err != nil:
		src.close()
		return nil, usagef(cmd, "read content: %v", err)
	case err != nil:
		src.close()
		return nil, localError(apierr.Internal, "spool content to "+tmp.Name()+": "+err.Error())
	}
	if n > client.MaxMultipartSize {
		src.close()
		return nil, client.TooLargeForUpload(path, n)
	}
	src.size = n
	return src, nil
}

// uploadProgress prints how a multipart upload goes to stderr: a line
// every 10% of the bytes sent, then while humd verifies the content. It
// stays off stdout, which carries the JSON answer.
func (a *app) uploadProgress() func(client.UploadProgress) {
	step := int64(-1)
	return func(p client.UploadProgress) {
		switch p.Phase {
		case "sending":
			if p.Total <= 0 {
				return
			}
			pct := p.Sent * 100 / p.Total
			if s := pct / 10; s > step {
				step = s
				fmt.Fprintf(a.stderr, "hum: uploading %s: %d%% (%d of %d MiB, %d of %d parts)\n",
					p.Path, pct, p.Sent>>20, p.Total>>20, p.Parts, p.PartCount)
			}
		case "verifying":
			step = -1 // a second try starts over
			fmt.Fprintf(a.stderr, "hum: %s sent; waiting for the server to verify it\n", p.Path)
		}
	}
}

// sourceReader reads the content hum write was given, stopping when ctx
// is done, and keeps its read error apart from the temporary file's write
// errors.
type sourceReader struct {
	ctx context.Context
	r   io.Reader
	err error // the last read error, io.EOF aside
}

func (s *sourceReader) Read(p []byte) (int, error) {
	if err := s.ctx.Err(); err != nil {
		s.err = err
		return 0, err
	}
	n, err := s.r.Read(p)
	if err != nil && err != io.EOF {
		s.err = err
	}
	return n, err
}

// submit: POST /drafts/{id}/merge.
func (a *app) submit(ctx context.Context, cmd string, args []string) error {
	fs, g := a.flags(cmd)
	draftFlag := fs.String("draft", "", "draft id (else HUM_DRAFT)")
	rev := fs.Int("rev", -1, "revision to merge; default: the draft's current one")
	pos, err := parse(fs, cmd, args)
	if err != nil {
		return err
	}
	if w, err := a.openWorkspace(); err != nil {
		return err
	} else if w != nil && a.isWorkspaceDraft(w, pos, *draftFlag) {
		return a.wsSubmit(ctx, g, w, firstOf(pos, *draftFlag), *rev)
	}
	id, err := a.draftID(cmd, pos, *draftFlag)
	if err != nil {
		return err
	}
	c, err := a.client(g)
	if err != nil {
		return err
	}
	r := *rev
	if r < 0 {
		d, err := c.GetDraft(ctx, id)
		if err != nil {
			return err
		}
		r = d.Rev
	}
	m, err := c.Merge(ctx, id, r, g.idemKey)
	if err != nil {
		return err
	}
	if !g.human {
		return a.emit(m.Raw)
	}
	if m.Unchanged {
		fmt.Fprintf(a.stdout, "%s already matched %s@%d; closed without a new version\n", id, m.Ref, m.Seq)
	} else {
		fmt.Fprintf(a.stdout, "merged %s rev %d as %s@%d\n", id, r, m.Ref, m.Seq)
	}
	for _, x := range m.AutoMerged {
		fmt.Fprintf(a.stdout, "auto-merged %s with %s (%s)\n", x.Path, x.With, x.Strategy)
	}
	return nil
}

// whoami: GET /whoami.
func (a *app) whoami(ctx context.Context, cmd string, args []string) error {
	fs, g := a.flags(cmd)
	pos, err := parse(fs, cmd, args)
	if err != nil {
		return err
	}
	if len(pos) != 0 {
		return usagef(cmd, "hum %s takes no arguments", cmd)
	}
	c, err := a.client(g)
	if err != nil {
		return err
	}
	k, err := c.Whoami(ctx)
	if err != nil {
		return err
	}
	if !g.human {
		return a.emit(k.Raw)
	}
	fmt.Fprintf(a.stdout, "key:       %s (%s)\n", k.KeyID, k.Kind)
	fmt.Fprintf(a.stdout, "principal: %s\n", k.Principal)
	fmt.Fprintf(a.stdout, "ops:       %s\n", strings.Join(k.Ops, ","))
	fmt.Fprintf(a.stdout, "paths:     %s\n", strings.Join(k.Paths, " "))
	if k.MaxLevel != nil {
		fmt.Fprintf(a.stdout, "max_level: %s\n", levelText(a.levelsForDisplay(ctx, c, k), k.MaxLevel))
	}
	if k.ExpiresAt != nil {
		fmt.Fprintf(a.stdout, "expires:   %s\n", *k.ExpiresAt)
	}
	return nil
}

// mcp serves the hum_* MCP tools over stdin and stdout (10.9). It finds
// humd and the key like every other command; --fake serves an in-memory
// humd instead. stdout carries the protocol, so errors go to stderr as the
// 9.7 object.
func (a *app) mcp(ctx context.Context, args []string) int {
	fs, g := a.flags("mcp")
	fake := fs.Bool("fake", false, "serve an in-memory humd instead of a real one")
	if _, err := parse(fs, "mcp", args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprint(a.stdout, usage)
			return apierr.ExitOK
		}
		return a.mcpFail(err)
	}
	var backend mcpserver.Backend
	if *fake {
		f := mcpserver.NewFake(map[string]string{
			"/hum/README.md": "# hum\n\nin-memory backend of hum mcp --fake\n",
		})
		defer f.Close()
		backend = f
	} else {
		c, err := a.client(g)
		if err != nil {
			return a.mcpFail(err)
		}
		backend = mcpserver.NewHTTP(c)
	}
	tr := &mcp.IOTransport{Reader: io.NopCloser(a.stdin), Writer: nopWriteCloser{a.stdout}}
	// The agent closing stdin is the normal end of a session.
	if err := mcpserver.New(backend, nil).Run(ctx, tr); err != nil && !errors.Is(err, io.EOF) {
		fmt.Fprintln(a.stderr, "hum mcp:", err)
		return apierr.ExitOther
	}
	return apierr.ExitOK
}

// mcpFail prints err to stderr the way fail prints it to stdout.
func (a *app) mcpFail(err error) int {
	out := a.stdout
	a.stdout = a.stderr
	defer func() { a.stdout = out }()
	return a.fail(false, err)
}

type nopWriteCloser struct{ io.Writer }

func (nopWriteCloser) Close() error { return nil }
