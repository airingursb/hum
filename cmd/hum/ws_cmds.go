package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"text/tabwriter"

	"github.com/airingursb/hum/internal/apierr"
)

// workdir is the directory commands look for a workspace from.
func (a *app) workdir() string {
	if a.wd != "" {
		return a.wd
	}
	d, err := os.Getwd()
	if err != nil {
		return "."
	}
	return d
}

// openWorkspace finds the workspace around the working directory; nil
// when there is none.
func (a *app) openWorkspace() (*workspace, error) {
	w, err := findWorkspace(a.workdir())
	if w != nil {
		w.placeHook = a.placeHook
	}
	return w, err
}

func (a *app) emitJSON(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return a.emit(b)
}

// ---------- hum checkout ----------

// checkout: write the files under a prefix at a version into a directory
// and record the base and every file's hash in <dir>/.hum/local/ (10.1, 10.2).
func (a *app) checkout(ctx context.Context, cmd string, args []string) error {
	fs_, g := a.flags(cmd)
	dirFlag := fs_.String("dir", "", "directory to check out into (new or empty); default the prefix's last name")
	ref := fs_.String("ref", "", "version to check out: main (default), main@N, git:<sha>")
	pos, err := parse(fs_, cmd, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return usagef(cmd, "hum checkout takes one prefix, like hum checkout /hum/ --dir ~/work/hum")
	}
	prefix, err := absPath(cmd, pos[0])
	if err != nil {
		return err
	}
	if !strings.HasSuffix(prefix, "/") {
		prefix += "/"
	}
	if prefix == "/" {
		return usagef(cmd, "check out a repo or a directory in one, like /hum/ (hum repo list)")
	}
	dir := *dirFlag
	if dir == "" {
		dir = filepath.Base(strings.TrimSuffix(prefix, "/"))
	}
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(a.workdir(), dir)
	}
	dir = filepath.Clean(dir)
	created := false
	switch ents, err := os.ReadDir(dir); {
	case errors.Is(err, fs.ErrNotExist):
		created = true
	case err != nil:
		return usagef(cmd, "--dir %s: %v", dir, err)
	case len(ents) > 0:
		return localError(apierr.InvalidArgument, dir+" is not empty; check out into a new or empty directory",
			"hum checkout "+prefix+" --dir <new dir>")
	}

	c, err := a.client(g)
	if err != nil {
		return err
	}
	line, seq, files, err := listFiles(ctx, c, prefix, *ref)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Join(dir, filepath.FromSlash(wsLocalDir)), 0o755); err != nil {
		return localError(apierr.InvalidArgument, "create "+dir+": "+err.Error())
	}
	w := &workspace{root: dir, st: &wsState{Version: wsStateVersion, Server: c.Server, Prefix: prefix,
		Line: line, BaseSeq: seq, Files: map[string]*wsFile{}}, placeHook: a.placeHook}
	if err := w.lock(); err != nil {
		return err
	}
	defer w.unlock()
	ok := false
	defer func() {
		if !ok {
			w.unlock()
			if created {
				_ = os.RemoveAll(dir)
				return
			}
			// it was empty: take out everything placed, keep the directory
			ents, _ := os.ReadDir(dir)
			for _, e := range ents {
				_ = os.RemoveAll(filepath.Join(dir, e.Name()))
			}
		}
	}()

	version := fmt.Sprintf("%s@%d", line, seq)
	paths := make([]string, 0, len(files))
	sizes := map[string]int64{}
	byPath := map[string]remoteEntry{}
	for _, f := range files {
		byPath[f.Abs] = f
		if f.Mode == "gitlink" {
			continue
		}
		paths = append(paths, f.Abs)
		sizes[f.Abs] = f.Size
	}
	got, err := fetchFiles(ctx, c, version, paths, sizes)
	if err != nil {
		return err
	}
	type skip struct {
		Path   string `json:"path"`
		Reason string `json:"reason"`
	}
	var skipped []skip
	var total int64
	for _, f := range files {
		rel, _ := w.rel(f.Abs)
		wf := &wsFile{Blob: f.Blob, Mode: f.Mode}
		w.st.Files[rel] = wf
		data := got[f.Abs].data
		seen, why, err := w.placeFile(rel, data, f.Mode)
		if err != nil {
			return localError(apierr.Internal, "write "+rel+": "+err.Error())
		}
		if why != "" {
			wf.Skipped = why
			skipped = append(skipped, skip{f.Abs, why})
			continue
		}
		wf.Seen = seen
		total += int64(len(data))
	}
	if err := w.save(); err != nil {
		return err
	}
	ok = true
	if g.human {
		fmt.Fprintf(a.stdout, "checked out %s at %s into %s: %d files, %d bytes\n", prefix, version, dir, len(files)-len(skipped), total)
		for _, s := range skipped {
			fmt.Fprintf(a.stdout, "  not placed: %s (%s)\n", s.Path, s.Reason)
		}
		fmt.Fprintf(a.stdout, "next: cd %s && hum status\n", dir)
		return nil
	}
	if skipped == nil {
		skipped = []skip{}
	}
	return a.emitJSON(map[string]any{"dir": dir, "prefix": prefix, "base": version, "files": len(files) - len(skipped),
		"bytes": total, "skipped": skipped})
}

// ---------- hum status / hum diff ----------

type wsDraftInfo struct {
	DraftID string `json:"draft_id"`
	Rev     int    `json:"rev"`
	State   string `json:"state,omitempty"`
	Base    string `json:"base,omitempty"`
	// Error is why the draft could not be read, when it could not.
	Error string `json:"error,omitempty"`
}

// status: what changed in the workspace against its base, the current
// draft and its revision, and the conflicts (10.1).
func (a *app) status(ctx context.Context, cmd string, args []string) error {
	fs_, g := a.flags(cmd)
	draftFlag := fs_.String("draft", "", "draft id (else the workspace's, else HUM_DRAFT)")
	pos, err := parse(fs_, cmd, args)
	if err != nil {
		return err
	}
	if len(pos) != 0 {
		return usagef(cmd, "hum %s takes no arguments in a workspace", cmd)
	}
	return a.wsStatus(ctx, cmd, g, *draftFlag)
}

func (a *app) wsStatus(ctx context.Context, cmd string, g *globals, draftFlag string) error {
	w, err := a.openWorkspace()
	if err != nil {
		return err
	}
	if w == nil {
		return notInWorkspace(cmd)
	}
	sr, err := w.scan()
	if err != nil {
		return err
	}
	chs := w.changes(sr.found, false)
	unwritten := w.changes(sr.found, true)
	untracked := 0 // new files not written yet: hum write sends them all
	for _, ch := range chs {
		if ch.Status == "added" && !ch.Written {
			untracked++
		}
	}
	var conflicts []string
	for rel, f := range w.st.Files {
		if f.Conflict != "" {
			conflicts = append(conflicts, w.abs(rel))
		}
	}
	sort.Strings(conflicts)

	id := w.wsDraftID(a, draftFlag)
	var di *wsDraftInfo
	if id != "" {
		di = &wsDraftInfo{DraftID: id, Rev: w.st.DraftRev}
		if c, cerr := a.client(g); cerr == nil {
			if d, err := c.GetDraft(ctx, id); err == nil {
				di.Rev, di.State, di.Base = d.Rev, d.State, fmt.Sprintf("%s@%d", d.Base.Ref, d.Base.Seq)
			} else {
				di.Error = err.Error()
			}
		} else {
			di.Error = cerr.Error()
		}
	}
	if g.human {
		fmt.Fprintf(a.stdout, "workspace %s: %s at %s\n", w.root, w.st.Prefix, w.base())
		if di != nil {
			fmt.Fprintf(a.stdout, "draft:     %s rev %d", di.DraftID, di.Rev)
			if di.State != "" {
				fmt.Fprintf(a.stdout, " (%s, on %s)", di.State, di.Base)
			}
			fmt.Fprintln(a.stdout)
		} else {
			fmt.Fprintln(a.stdout, "draft:     none (hum write opens one)")
		}
		if len(chs) == 0 {
			fmt.Fprintln(a.stdout, "no changes against the base")
		}
		tw := tabwriter.NewWriter(a.stdout, 0, 4, 2, ' ', 0)
		for _, ch := range chs {
			note := ""
			if ch.Written {
				note = "written"
			}
			if ch.Conflict != "" {
				note = "conflict (" + ch.Conflict + ")"
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\n", ch.Status, ch.Rel, note)
		}
		_ = tw.Flush()
		if len(unwritten) > 0 {
			fmt.Fprintf(a.stdout, "%d not written into a draft yet; next: hum write -m <message>\n", len(unwritten))
		}
		if untracked > 0 {
			fmt.Fprintf(a.stdout, "%d of them new (untracked): hum write adds every new file that is not ignored; put what should not go into .humignore\n", untracked)
		}
		for _, s := range sr.skipped {
			fmt.Fprintf(a.stdout, "left out %s: %s\n", s.Path, s.Reason)
		}
		for _, pr := range sr.problems {
			fmt.Fprintf(a.stdout, "unreadable %s: %s\n", pr.Path, pr.Error)
		}
		if len(sr.problems) > 0 {
			fmt.Fprintln(a.stdout, "hum write, sync and submit refuse until every path can be read")
		}
		if w.st.Sync != nil {
			fmt.Fprintln(a.stdout, "an interrupted hum sync; next: hum sync")
		}
		return nil
	}
	if chs == nil {
		chs = []wsChange{}
	}
	if conflicts == nil {
		conflicts = []string{}
	}
	if sr.problems == nil {
		sr.problems = []scanProblem{}
	}
	if sr.skipped == nil {
		sr.skipped = []scanSkip{}
	}
	out := map[string]any{"root": w.root, "prefix": w.st.Prefix, "base": w.base(), "draft": di,
		"changes": chs, "unwritten": len(unwritten), "untracked": untracked, "conflicts": conflicts,
		"left_out": sr.skipped, "unreadable": sr.problems, "sync_interrupted": w.st.Sync != nil}
	return a.emitJSON(out)
}

func notInWorkspace(cmd string) error {
	return localError(apierr.InvalidArgument, "hum "+cmd+" needs a workspace and none was found here or above (no .hum/local/state.json)",
		"hum checkout <prefix> --dir <dir>")
}

// wsDraftID picks the workspace's draft: --draft, else the one in the
// index, else HUM_DRAFT (a draft opened for this workspace by hand).
func (w *workspace) wsDraftID(a *app, flagVal string) string {
	switch {
	case flagVal != "":
		return flagVal
	case w.st.Draft != "":
		return w.st.Draft
	}
	return a.getenv("HUM_DRAFT")
}
