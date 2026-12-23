package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/client"
	"github.com/airingursb/hum/internal/merge"
)

// isWorkspaceDraft reports whether hum sync or hum submit, run inside a
// workspace, is about the workspace's draft. A draft named on the command
// line counts only when it is the workspace's; with none named, HUM_DRAFT
// must be unset or name the workspace's draft. Anything else keeps the
// command's plain behaviour, so scripts that pass a draft are not turned
// into workspace writes by the directory they run in.
func (a *app) isWorkspaceDraft(w *workspace, pos []string, flagVal string) bool {
	if len(pos) > 1 {
		return false
	}
	if id := firstOf(pos, flagVal); id != "" {
		return w.st.Draft != "" && id == w.st.Draft
	}
	env := a.getenv("HUM_DRAFT")
	return env == "" || env == w.st.Draft
}

func firstOf(pos []string, flagVal string) string {
	if len(pos) > 0 {
		return pos[0]
	}
	return flagVal
}

// ---------- hum write (no path) ----------

// inlineBatch caps the inline content of one POST /drafts/{id}/changes
// (the server takes 32 MB bodies; base64 grows content by a third).
const inlineBatch = 12 << 20

// wsWriteResult is what writeWorkspace did.
type wsWriteResult struct {
	DraftID string   `json:"draft_id"`
	Rev     int      `json:"rev"`
	Opened  bool     `json:"opened"`
	Written []string `json:"written"`
	// Skipped are changed files left out, with the reason.
	Skipped []map[string]string `json:"skipped"`

	last *client.RevisionResult
	// mergedAlready: hum submit found the draft merged by an earlier run
	// and wrote nothing.
	mergedAlready bool
}

// writeWorkspace writes every changed file of the workspace into its draft
// as one revision per batch, with base_blob from the index: what the
// workspace checked out or last wrote, never what the draft holds now
// (07 step 7). With no draft it opens one at the workspace base, declaring
// the changed files as its paths (10.1). w must be locked.
func (a *app) writeWorkspace(ctx context.Context, c *client.Client, w *workspace, cmd, draftFlag, msg, idemKey string) (*wsWriteResult, error) {
	sr, err := w.scan()
	if err != nil {
		return nil, err
	}
	if err := sr.mustBeReadable(cmd); err != nil {
		return nil, err
	}
	if w.st.Sync != nil && w.st.Sync.Placing {
		return nil, localError(apierr.BaseMismatch, "a hum sync stopped half way: some files are on the new version, "+
			"the workspace is still on "+w.base(), "hum sync  # finishes it")
	}
	res := &wsWriteResult{Written: []string{}}
	collides := caseCollisions(sr.found)
	// collect lists what to write: what differs from the clean side
	// (what this workspace wrote into its draft, else the base), less the
	// files left out and why. It runs again after adopting another draft,
	// which makes everything written into the old one a change again.
	collect := func() []wsChange {
		// new files the server would refuse (10.4) or that are too large
		// are left out up front, so one bad name does not fail a later
		// batch after earlier batches landed
		res.Skipped = []map[string]string{}
		for _, s := range sr.skipped {
			res.Skipped = append(res.Skipped, map[string]string{"path": s.Path, "reason": s.Reason})
		}
		var todo []wsChange
		for _, ch := range w.changes(sr.found, true) {
			f := w.st.Files[ch.Rel]
			if ch.local.exists && ch.local.size > maxUpload {
				res.Skipped = append(res.Skipped, map[string]string{"path": ch.Path,
					"reason": fmt.Sprintf("%d bytes, over the 100 MB upload limit of v0.1", ch.local.size)})
				continue
			}
			if other := collides[ch.Rel]; other != "" && ch.Status == "added" {
				res.Skipped = append(res.Skipped, map[string]string{"path": ch.Path,
					"reason": "differs only in case from " + w.abs(other) + " (CASE_COLLISION); rename one of them"})
				continue
			}
			if f != nil && f.Conflict == conflictServer {
				res.Skipped = append(res.Skipped, map[string]string{"path": ch.Path,
					"reason": "the draft has a conflict here; remove the markers, then hum resolve " + ch.Rel})
				continue
			}
			if f != nil && f.Conflict == conflictLocal && ch.local.exists {
				data, err := readLocal(w.diskPath(ch.Rel), ch.local.mode)
				if err == nil && hasMarkers(data) {
					res.Skipped = append(res.Skipped, map[string]string{"path": ch.Path,
						"reason": "still has conflict markers from hum sync; edit them out and write again"})
					continue
				}
			}
			todo = append(todo, ch)
		}
		return todo
	}
	todo := collect()

	id := w.wsDraftID(a, draftFlag)
	rev := 0
	if id == "" && len(todo) == 0 {
		return res, nil
	}
	if id == "" {
		paths := make([]string, len(todo))
		for i, ch := range todo {
			paths[i] = ch.Path
		}
		title := msg
		if title == "" {
			title = "workspace changes under " + w.st.Prefix
		}
		d, err := c.OpenDraft(ctx, client.OpenDraftRequest{Title: firstLine(title), Paths: paths, Base: w.base()}, "")
		if err != nil {
			return nil, err
		}
		if d.Base.Seq != w.st.BaseSeq || d.Base.Ref != w.st.Line {
			return nil, localError(apierr.Internal, fmt.Sprintf("opened %s on %s@%d, not on the workspace base %s", d.DraftID, d.Base.Ref, d.Base.Seq, w.base()),
				"hum draft abandon "+d.DraftID)
		}
		id, rev, res.Opened = d.DraftID, d.Rev, true
		w.st.Draft, w.st.DraftRev, w.st.DraftOpened = id, rev, true
		for _, f := range w.st.Files {
			f.Draft, f.DraftMode = "", ""
		}
		if err := w.save(); err != nil {
			return nil, err
		}
	} else {
		d, err := c.GetDraft(ctx, id)
		if err != nil {
			return nil, err
		}
		if d.State != "open" && d.State != "conflicted" {
			next := []string{"hum sync  # moves the workspace on and forgets the closed draft", "hum draft show " + id}
			if a.getenv("HUM_DRAFT") == id {
				next = append([]string{"unset HUM_DRAFT"}, next...)
			}
			return nil, localError(apierr.DraftClosed, fmt.Sprintf("draft %s is %s", id, d.State), next...)
		}
		if d.Base.Seq != w.st.BaseSeq || d.Base.Ref != w.st.Line || d.Base.StackedOn != nil {
			return nil, localError(apierr.BaseMismatch, fmt.Sprintf("draft %s is on %s@%d but the workspace is on %s; "+
				"writing would compare against content this workspace has not seen", id, d.Base.Ref, d.Base.Seq, w.base()),
				"hum sync  # moves the draft and the workspace to the same version")
		}
		if id != w.st.Draft {
			// adopting another draft: nothing in it came from this
			// workspace, so what was written into the old one is a
			// change again
			w.st.Draft, w.st.DraftOpened = id, false
			for _, f := range w.st.Files {
				f.Draft, f.DraftMode = "", ""
			}
			todo = collect()
		}
		rev = d.Rev
		res.DraftID = id
		var out []string
		for _, ch := range todo {
			if !inDraftScope(ch.Path, d.Paths) {
				out = append(out, ch.Path)
			}
		}
		if len(out) > 0 && w.st.DraftOpened {
			// the workspace declared these paths itself; it declares more
			sr, err := c.SetScope(ctx, id, client.ScopeRequest{ExpectedRev: rev, Add: out}, "")
			if err != nil {
				return nil, err
			}
			rev, out = sr.Rev, nil
		}
		if len(out) > 0 {
			return nil, localError(apierr.OutOfDraftScope, fmt.Sprintf("%s outside the paths of %s", strings.Join(out, ", "), id),
				"hum draft scope "+id+" --add "+strings.Join(out, ","))
		}
	}
	res.DraftID, res.Rev = id, rev
	if len(todo) == 0 {
		return res, nil
	}

	for len(todo) > 0 {
		var batch []client.Change
		var done []wsChange
		var unsent []wsUpload // uploads skipped because uploads:check said the draft had them
		budget := 0
		for len(todo) > 0 && len(batch) < 1000 {
			ch := todo[0]
			f := w.st.Files[ch.Rel]
			change := client.Change{Path: ch.Path}
			var cleanBlob, cleanMode string
			if f != nil {
				cleanBlob, cleanMode, _ = f.clean()
			}
			var data []byte
			switch ch.Status {
			case "deleted":
				change.Op, change.BaseBlob = "delete", &cleanBlob
			case "mode":
				change.Op, change.BaseBlob, change.Mode = "chmod", &cleanBlob, ch.local.mode
			default:
				if data, err = readLocal(w.diskPath(ch.Rel), ch.local.mode); err != nil {
					return nil, localError(apierr.Internal, "read "+ch.Rel+": "+err.Error())
				}
				if ch.Status == "added" {
					change.Op = "add"
				} else {
					change.Op, change.BaseBlob = "modify", &cleanBlob
				}
				if ch.Status == "added" || ch.local.mode != cleanMode {
					change.Mode = ch.local.mode
				}
			}
			if data != nil {
				if len(data) > client.InlineContentLimit {
					// as hum write <path> does (#93): uploads:check first,
					// then PUT unless the draft already has the content
					up, err := c.UploadFile(ctx, id, ch.Path, bytes.NewReader(data), int64(len(data)))
					if err != nil {
						return nil, err
					}
					change.NewBlob = up.SHA256
					if up.Skipped {
						unsent = append(unsent, wsUpload{ch.Rel, ch.local.mode, up.SHA256})
					}
				} else {
					if len(batch) > 0 && budget+len(data) > inlineBatch {
						break
					}
					budget += len(data)
					change.ContentB64 = client.InlineContent(data)
				}
			}
			batch = append(batch, change)
			done = append(done, ch)
			todo = todo[1:]
		}
		key := ""
		if len(todo) == 0 {
			key = idemKey // the given key goes with the last (usually only) batch
		}
		req := client.ChangesRequest{ExpectedRev: rev, Message: msg, Changes: batch}
		r, err := c.WriteChanges(ctx, id, req, key)
		if ce, ok := client.AsError(err); ok && !ce.Local && ce.Code == apierr.BlobMissing && len(unsent) > 0 {
			// uploads:check is advice (7.3): the content was not this
			// draft's after all. Send it and post once more, under a key
			// derived from the first, whose answer is stored (D21).
			if err := w.uploadAgain(ctx, c, id, unsent); err != nil {
				return nil, err
			}
			if key != "" {
				key = client.RetryKey(key)
			}
			r, err = c.WriteChanges(ctx, id, req, key)
		}
		if err != nil {
			return nil, err
		}
		rev = r.Rev
		res.last = r
		for _, ch := range done {
			f := w.st.Files[ch.Rel]
			if f == nil {
				f = &wsFile{}
				w.st.Files[ch.Rel] = f
			}
			if ch.Status == "deleted" {
				f.Draft, f.DraftMode, f.Seen = draftDeleted, "", nil
			} else {
				f.Draft, f.DraftMode = ch.local.blob, ch.local.mode
				f.Seen = &wsSeen{Size: ch.local.size, MTime: ch.local.mtime, Blob: ch.local.blob, Mode: ch.local.mode}
			}
			if f.Conflict == conflictLocal {
				f.Conflict = ""
			}
			res.Written = append(res.Written, ch.Path)
		}
		w.st.DraftRev = rev
		if err := w.save(); err != nil {
			return nil, err
		}
	}
	res.Rev = rev
	return res, nil
}

// wsUpload is content of a file in the workspace named by new_blob.
type wsUpload struct {
	rel, mode, blob string
}

// uploadAgain PUTs the content of ups into draft id, read from disk again;
// a file that changed since it was hashed stops the write.
func (w *workspace) uploadAgain(ctx context.Context, c *client.Client, id string, ups []wsUpload) error {
	for _, up := range ups {
		data, err := readLocal(w.diskPath(up.rel), up.mode)
		if err != nil {
			return localError(apierr.Internal, "read "+up.rel+": "+err.Error())
		}
		if client.BlobOf(data) != up.blob {
			return localError(apierr.Internal, up.rel+" changed while hum write was sending it", "hum write  # again")
		}
		if _, err := c.UploadContent(ctx, id, data); err != nil {
			return err
		}
	}
	return nil
}

// caseCollisions maps each path on disk whose name differs only in case
// (Unicode case folding, 10.4) from another name in the same directory to
// that other name.
func caseCollisions(found map[string]localFile) map[string]string {
	byFold := map[string][]string{}
	for rel, lf := range found {
		if !lf.exists {
			continue
		}
		k := path.Dir(rel) + "/" + norm.NFC.String(foldCase.String(norm.NFC.String(path.Base(rel))))
		byFold[k] = append(byFold[k], rel)
	}
	out := map[string]string{}
	for _, rels := range byFold {
		if len(rels) < 2 {
			continue
		}
		sort.Strings(rels)
		for i, rel := range rels {
			out[rel] = rels[(i+1)%len(rels)]
		}
	}
	return out
}

var foldCase = cases.Fold()

// inDraftScope reports whether p is one of the draft's paths or under one
// of its prefixes.
func inDraftScope(p string, scope []string) bool {
	for _, s := range scope {
		if p == s || strings.HasSuffix(s, "/") && strings.HasPrefix(p, s) {
			return true
		}
	}
	return false
}

// writeAll is hum write with no path inside a workspace.
func (a *app) writeAll(ctx context.Context, g *globals, draftFlag, msg string) error {
	w, err := a.openWorkspace()
	if err != nil {
		return err
	}
	if w == nil {
		return usagef("write", "hum write takes one path, or none inside a workspace (hum checkout)")
	}
	if env := a.getenv("HUM_DRAFT"); draftFlag == "" && env != "" && w.st.Draft != "" && env != w.st.Draft {
		return usagef("write", "HUM_DRAFT is %s but this workspace writes into %s; pass --draft %s to switch, or unset HUM_DRAFT", env, w.st.Draft, env)
	}
	c, err := a.client(g)
	if err != nil {
		return err
	}
	if err := w.lock(); err != nil {
		return err
	}
	defer w.unlock()
	res, err := a.writeWorkspace(ctx, c, w, "write", draftFlag, msg, g.idemKey)
	if err != nil {
		return err
	}
	if g.human {
		if len(res.Written) == 0 {
			fmt.Fprintln(a.stdout, "nothing to write: the workspace matches its draft")
		} else {
			fmt.Fprintf(a.stdout, "wrote %d files to %s, now rev %d\n", len(res.Written), res.DraftID, res.Rev)
			if res.Opened {
				fmt.Fprintf(a.stdout, "opened %s on %s\n", res.DraftID, w.base())
			}
		}
		for _, s := range res.Skipped {
			fmt.Fprintf(a.stdout, "skipped %s: %s\n", s["path"], s["reason"])
		}
		if res.last != nil {
			for _, m := range res.last.AutoMerged {
				fmt.Fprintf(a.stdout, "auto-merged %s with %s (%s)\n", m.Path, m.With, m.Strategy)
			}
			a.printActive(res.last.ActiveChanges)
		}
		return nil
	}
	ws, _ := json.Marshal(res)
	if res.last != nil {
		return a.emitWith(res.last.Raw, "workspace", ws)
	}
	return a.emitJSON(map[string]any{"draft_id": nullIfEmpty(res.DraftID), "rev": res.Rev, "changed": []any{}, "workspace": json.RawMessage(ws)})
}

func nullIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// ---------- hum sync in a workspace ----------

// wsSyncReport is what syncWorkspace did to the files.
type wsSyncReport struct {
	From    string `json:"from"`
	To      string `json:"to"`
	DraftID string `json:"draft_id,omitempty"`
	Rev     int    `json:"rev,omitempty"`
	// Updated: replaced with the new version (no local edits).
	Updated []string `json:"updated"`
	// Merged: local edits kept and merged with the new version.
	Merged []string `json:"merged"`
	// Conflicts: paths left for the person or agent to settle.
	Conflicts []wsConflict `json:"conflicts"`

	rebase *client.RevisionResult
}

type wsConflict struct {
	Path string `json:"path"`
	// Kind: text (markers in the file), binary (other side in
	// .hum/local/conflicts/), changed_deleted (changed here, deleted
	// upstream; local file kept), deleted_changed (deleted here, changed
	// upstream; upstream file restored).
	Kind string `json:"kind"`
	// Where: server (the draft has the conflict; settle it with hum
	// resolve) or local (unwritten edits; edit and hum write).
	Where string `json:"where"`
	Next  string `json:"next,omitempty"`
}

// syncWorkspace moves the draft (if any) and the workspace to a newer
// version: POST /drafts/{id}/rebase, then for every path that changed
// upstream or in the draft, files without local edits are replaced,
// local edits are kept and merged three-way (internal/merge), and what
// does not merge gets conflict markers (10.1). to is "" for the head.
// w must be locked.
func (a *app) syncWorkspace(ctx context.Context, c *client.Client, w *workspace, draftID, to, idemKey string) (*wsSyncReport, error) {
	to, err := w.resumeTarget(to)
	if err != nil {
		return nil, err
	}
	sr, err := w.scan()
	if err != nil {
		return nil, err
	}
	if err := sr.mustBeReadable("sync"); err != nil {
		return nil, err
	}
	found := sr.found
	rep := &wsSyncReport{From: w.base(), Updated: []string{}, Merged: []string{}, Conflicts: []wsConflict{}}
	oldBase := w.base()
	oldDraftRef := ""
	var serverConflicts map[string]bool
	var draftFiles []string
	newSeq := int64(0)

	live := false
	if draftID != "" {
		d, err := c.GetDraft(ctx, draftID)
		if err != nil {
			return nil, err
		}
		live = d.State == "open" || d.State == "conflicted"
		switch {
		case live:
		case d.State == "merged" && draftID == w.st.Draft:
			// what the workspace wrote is in main now: it stays the clean
			// side, so files the merge changed further are replaced
			oldDraftRef = "draft/" + draftID
		default:
			// abandoned or expired: what was written counts as local
			// edits again, so nothing is lost
			for _, f := range w.st.Files {
				f.Draft, f.DraftMode = "", ""
			}
		}
		resume := false
		if live && (d.Base.Seq != w.st.BaseSeq || d.Base.Ref != w.st.Line) && draftID == w.st.Draft {
			// A sync that rebased the draft and then failed (a read, a
			// file it could not place) left the draft on the new base and
			// the workspace on the old one: finish that sync now.
			ps := w.st.Sync
			if ps == nil || ps.Draft != draftID || d.Base.Ref != w.st.Line || d.Base.Seq < w.st.BaseSeq || d.Base.StackedOn != nil {
				return nil, localError(apierr.BaseMismatch, fmt.Sprintf("draft %s is on %s@%d but the workspace is on %s; "+
					"it was moved outside this workspace", draftID, d.Base.Ref, d.Base.Seq, w.base()),
					"hum checkout "+w.st.Prefix+" --dir <new dir>  # and copy your edits over")
			}
			resume = true
		}
		switch {
		case live && resume:
			// the rebase is done; the old clean side is the revision
			// before it. --to is not applied again: the sync finishes
			// where the rebase went (run hum sync again to go further)
			oldDraftRef = fmt.Sprintf("draft/%s@r%d", draftID, w.st.Sync.DraftRev)
		case live:
			oldDraftRef = fmt.Sprintf("draft/%s@r%d", draftID, d.Rev)
			// recorded before the rebase, so a failure after it (or a
			// lost answer) can be resumed instead of BASE_MISMATCH
			w.st.Sync = &wsPendingSync{Draft: draftID, DraftRev: d.Rev, To: to}
			if err := w.save(); err != nil {
				return nil, err
			}
			r, err := c.Rebase(ctx, draftID, client.RebaseRequest{ExpectedRev: d.Rev, To: to}, idemKey)
			ce, isAPI := client.AsError(err)
			switch {
			case err == nil:
				rep.rebase, newSeq = r, r.BaseSeq
			case isAPI && ce.Code == apierr.MergeConflict:
				var det client.ConflictDetails
				_ = json.Unmarshal(ce.Details, &det)
				serverConflicts = map[string]bool{}
				for _, cf := range det.Conflicts {
					serverConflicts[cf.Path] = true
				}
				newSeq = det.BaseSeq
			default:
				return nil, err
			}
		}
		if live {
			nd, err := c.GetDraft(ctx, draftID)
			if err != nil {
				return nil, err
			}
			newSeq = nd.Base.Seq
			rep.DraftID, rep.Rev = draftID, nd.Rev
			if draftID != w.st.Draft {
				w.st.DraftOpened = false
			}
			w.st.Draft, w.st.DraftRev = draftID, nd.Rev
			for _, df := range nd.Files {
				if rel, ok := w.rel(df.Path); ok {
					draftFiles = append(draftFiles, rel)
				}
			}
			if nd.State == "conflicted" {
				cd, err := c.DraftConflicts(ctx, draftID)
				if err != nil {
					return nil, err
				}
				serverConflicts = map[string]bool{}
				for _, cf := range cd.Conflicts {
					serverConflicts[cf.Path] = true
				}
			}
		}
	}
	if !live {
		// no draft, or it was merged or abandoned: it is forgotten once
		// every file is placed (a merged draft is still the clean side of
		// what it wrote if this sync stops half way)
		if to != "" {
			_, seq, err := parseLineSeq("sync", to)
			if err != nil {
				return nil, err
			}
			newSeq = seq
		} else {
			refs, err := c.Refs(ctx)
			if err != nil {
				return nil, err
			}
			for _, r := range refs.Refs {
				if r.Name == w.st.Line {
					newSeq = r.HeadSeq
				}
			}
			if newSeq == 0 {
				return nil, localError(apierr.NotFound, "line "+w.st.Line+" is not listed by GET /refs", "hum refs")
			}
		}
	}
	newBase := fmt.Sprintf("%s@%d", w.st.Line, newSeq)
	rep.To = newBase

	// paths to look at: changed upstream, or written into the draft
	upstream := map[string]client.DiffEntry{}
	if newSeq != w.st.BaseSeq {
		d, err := c.Diff(ctx, client.DiffRequest{From: oldBase, To: newBase, Prefix: w.st.Prefix})
		if err != nil {
			return nil, err
		}
		for _, e := range d.Entries {
			if rel, ok := w.rel(e.Path); ok {
				upstream[rel] = e
			}
		}
	}
	touched := map[string]bool{}
	for rel := range upstream {
		touched[rel] = true
	}
	for rel, f := range w.st.Files {
		if f.Draft != "" || f.Conflict != "" || strings.HasPrefix(f.Skipped, skippedInTheWay) {
			touched[rel] = true
		}
	}
	for _, rel := range draftFiles {
		touched[rel] = true
	}
	rels := make([]string, 0, len(touched))
	for rel := range touched {
		rels = append(rels, rel)
	}
	sort.Strings(rels)

	// The new clean side: the draft view after the rebase when there is a
	// live draft (it already holds upstream for paths the draft did not
	// change), else the new base.
	newRef := newBase
	if live {
		newRef = "draft/" + draftID
	}
	abs := make([]string, len(rels))
	for i, rel := range rels {
		abs[i] = w.abs(rel)
	}
	newSide, err := fetchFiles(ctx, c, newRef, abs, nil)
	if err != nil {
		return nil, err
	}
	var baseSide map[string]fetched // the new base itself, when it differs from newRef
	if live {
		if baseSide, err = fetchFiles(ctx, c, newBase, abs, nil); err != nil {
			return nil, err
		}
	} else {
		baseSide = newSide
	}

	// the old clean side, read only for paths with local edits
	var needOld []string
	for _, rel := range rels {
		f := w.st.Files[rel]
		lf := found[rel]
		if f == nil {
			continue
		}
		cb, cm, cok := f.clean()
		if lf.exists != cok || cok && (lf.blob != cb || lf.mode != cm) || serverConflicts[w.abs(rel)] {
			needOld = append(needOld, w.abs(rel))
		}
	}
	oldClean, oldBaseSide := map[string]fetched{}, map[string]fetched{}
	if len(needOld) > 0 {
		if oldBaseSide, err = fetchFiles(ctx, c, oldBase, needOld, nil); err != nil {
			return nil, err
		}
		oldClean = oldBaseSide
		if oldDraftRef != "" {
			if oldClean, err = fetchFiles(ctx, c, oldDraftRef, needOld, nil); err != nil {
				if live {
					return nil, err
				}
				oldClean = oldBaseSide // a merged draft that can no longer be read
			}
		}
	}

	// Each file's index entry follows the new version as soon as it is
	// placed, so a sync that stops half way (a file it cannot write) is
	// saved as it stands: placed files are not placed again, and conflict
	// markers already in a file are not wrapped in a second layer.
	place := func() error {
		for _, rel := range rels {
			p := w.abs(rel)
			f := w.st.Files[rel]
			if f == nil {
				f = &wsFile{}
				w.st.Files[rel] = f
			}
			nw := newSide[p]
			nb := baseSide[p]
			if f.Skipped != "" {
				inWay := strings.HasPrefix(f.Skipped, skippedInTheWay)
				if !inWay || !nw.exists || w.inTheWay(rel) {
					f.Blob, f.Mode = nb.blob, nb.mode
					if !nb.exists {
						delete(w.st.Files, rel)
					} else if inWay {
						if nw.exists {
							a.saveTarget(w, rel, nw.data)
						}
						rep.Conflicts = append(rep.Conflicts, wsConflict{Path: p, Kind: "in_the_way", Where: "local", Next: inTheWayNext(w, rel)})
					}
					continue
				}
				// what was in the way is gone: place the file now
				f.Skipped, f.Conflict = "", ""
				if err := w.putSide(rel, f, nw, localFile{}); err != nil {
					return err
				}
				rep.Updated = append(rep.Updated, p)
				w.followIndex(f, rel, live, nw, nb)
				continue
			}
			lf := found[rel]
			cb, cm, cok := f.clean()
			localEdited := lf.exists != cok || cok && (lf.blob != cb || lf.mode != cm)
			switch {
			case serverConflicts[p] && f.Conflict == conflictServer && lf.exists && fileHasMarkers(w, rel, lf):
				// already shown as markers and not settled yet: leave the file
				rep.Conflicts = append(rep.Conflicts, wsConflict{Path: p, Kind: "text", Where: "server",
					Next: "edit " + rel + ", then hum resolve " + rel})
			case serverConflicts[p]:
				// the draft keeps its content and records the conflict; show
				// it as markers: draft side (local file if edited) vs target
				ours := oldClean[p]
				if localEdited && lf.exists {
					data, err := readLocal(w.diskPath(rel), lf.mode)
					if err != nil {
						return localError(apierr.Internal, "read "+rel+": "+err.Error(), "hum sync  # again; it resumes")
					}
					ours = fetched{exists: true, data: data, mode: lf.mode}
				}
				kind := a.writeConflict(w, rel, oldBaseSide[p], ours, nb)
				f.Conflict = conflictServer
				rep.Conflicts = append(rep.Conflicts, wsConflict{Path: p, Kind: kind, Where: "server",
					Next: "edit " + rel + ", then hum resolve " + rel})
			case !lf.exists && nw.exists && !(cok && nw.blob == cb && nw.mode == cm) && w.inTheWay(rel):
				// an ignored file or a directory that is not in the index
				// sits where the new version has a file, or a directory on
				// the way is a symlink or a file: never overwrite it or
				// write through it; the path is not placed (and not
				// scanned) until it is moved away, the other side is kept
				// in .hum/local/conflicts/, and the rest of the sync goes on
				a.saveTarget(w, rel, nw.data)
				f.Seen = nil
				blocked := w.blockedParent(rel)
				if !localEdited || blocked {
					f.Skipped = skippedInTheWay + ": something not in the workspace's files is at this path"
					if blocked {
						f.Skipped = skippedInTheWay + ": a directory on the way is a symlink or a file"
					}
					f.Conflict = conflictLocal
				}
				rep.Conflicts = append(rep.Conflicts, wsConflict{Path: p, Kind: "in_the_way", Where: "local", Next: inTheWayNext(w, rel)})
			case !localEdited:
				if err := w.putSide(rel, f, nw, lf); err != nil {
					return err
				}
				if nw.blob != lf.blob || nw.exists != lf.exists || nw.mode != lf.mode {
					rep.Updated = append(rep.Updated, p)
				}
				f.Conflict = ""
			case nw.exists == cok && (!cok || nw.blob == cb && nw.mode == cm):
				// the clean side did not move: local edits stay as they are;
				// markers an earlier sync left (one that stopped half way
				// included) are still reported
				if f.Conflict == conflictLocal && lf.exists && fileHasMarkers(w, rel, lf) {
					rep.Conflicts = append(rep.Conflicts, wsConflict{Path: p, Kind: "text", Where: "local",
						Next: "edit " + rel + ", then hum write"})
				}
			case !lf.exists:
				// deleted here, changed upstream: bring the new version back
				if err := w.putSide(rel, f, nw, lf); err != nil {
					return err
				}
				rep.Conflicts = append(rep.Conflicts, wsConflict{Path: p, Kind: "deleted_changed", Where: "local",
					Next: "rm " + rel + " again if it should go, then hum write"})
			case !nw.exists:
				// changed here, deleted upstream: keep the local file
				rep.Conflicts = append(rep.Conflicts, wsConflict{Path: p, Kind: "changed_deleted", Where: "local",
					Next: "rm " + rel + " to accept the delete, or hum write to keep it"})
			default:
				data, err := readLocal(w.diskPath(rel), lf.mode)
				if err != nil {
					return localError(apierr.Internal, "read "+rel+": "+err.Error(), "hum sync  # again; it resumes")
				}
				base := oldClean[p]
				mode := lf.mode
				if lf.mode == cm {
					mode = nw.mode
				}
				merged, clean := mergeText(base.data, data, nw.data)
				if clean {
					seen, _, err := w.placeFile(rel, merged, mode)
					if err != nil {
						return localError(apierr.Internal, "write "+rel+": "+err.Error())
					}
					_ = seen // local edits stay unwritten: Seen is refreshed by the next scan
					rep.Merged = append(rep.Merged, p)
				} else {
					kind := a.writeConflict(w, rel, base, fetched{exists: true, data: data, mode: mode}, nw)
					f.Conflict = conflictLocal
					rep.Conflicts = append(rep.Conflicts, wsConflict{Path: p, Kind: kind, Where: "local",
						Next: "edit " + rel + ", then hum write"})
				}
			}
			w.followIndex(f, rel, live, nw, nb)
		}
		return nil
	}
	if err := place(); err != nil {
		if w.st.Sync == nil {
			w.st.Sync = &wsPendingSync{Draft: draftID}
		}
		// the files placed so far follow newBase: the next hum sync has
		// to finish there (resumeTarget), whatever --to or the head says
		w.st.Sync.To = newBase
		w.st.Sync.Placing = true
		if serr := w.save(); serr != nil {
			return nil, serr
		}
		return nil, err
	}
	if !live {
		w.st.Draft, w.st.DraftRev, w.st.DraftOpened = "", 0, false
	}
	w.st.BaseSeq = newSeq
	w.st.Sync = nil
	if err := w.save(); err != nil {
		return nil, err
	}
	return rep, nil
}

// resumeTarget is syncTarget for hum sync, which must finish a sync that
// stopped while placing files where it was going: some index entries
// already follow that version, and a sync anywhere else would diff from
// the old base and leave them there unreported (10.2.1). With no --to it
// returns that version; a different --to is INVALID_ARGUMENT.
func (w *workspace) resumeTarget(asked string) (string, error) {
	to, err := w.syncTarget(asked)
	if err != nil {
		return "", err
	}
	ps := w.st.Sync
	if ps == nil || !ps.Placing || ps.To == "" {
		return to, nil
	}
	switch {
	case asked == "":
		return ps.To, nil
	case to != ps.To:
		return "", localError(apierr.InvalidArgument, fmt.Sprintf("a hum sync to %s stopped half way: "+
			"some files are on %s, the workspace is still on %s; finish that sync before --to %s", ps.To, ps.To, w.base(), asked),
			"hum sync  # finishes the sync to "+ps.To+"; then hum sync --to "+asked, "hum sync --to "+ps.To)
	}
	return to, nil
}

// syncTarget checks hum sync's --to against the workspace's line and
// returns it as <line>@<seq>, or "" for the line's head: a workspace
// follows one line, so --to may name only that line (or a bare number,
// a version on it).
func (w *workspace) syncTarget(to string) (string, error) {
	if to == "" {
		return "", nil
	}
	if !strings.Contains(to, "@") {
		if to == w.st.Line {
			return "", nil
		}
		if n, err := strconv.ParseInt(to, 10, 64); err == nil && n >= 1 {
			return fmt.Sprintf("%s@%d", w.st.Line, n), nil
		}
	}
	line, seq, err := parseLineSeq("sync", to)
	if err != nil {
		return "", err
	}
	if line != w.st.Line {
		return "", localError(apierr.InvalidArgument, fmt.Sprintf("--to %s is on %s but this workspace follows %s", to, line, w.st.Line),
			fmt.Sprintf("hum sync --to %s@<seq>", w.st.Line), "hum checkout "+w.st.Prefix+" --ref "+to+" --dir <new dir>")
	}
	return fmt.Sprintf("%s@%d", line, seq), nil
}

// inTheWayNext says what to move away so rel can be placed.
func inTheWayNext(w *workspace, rel string) string {
	if w.blockedParent(rel) {
		return "a directory on the way to " + rel + " is a symlink or a file: move it away, then hum sync"
	}
	return "move " + rel + " away (it is not in the workspace's files), then hum sync"
}

// skippedInTheWay starts wsFile.Skipped for a path that hum sync did not
// place because a file or directory outside the index was there.
const skippedInTheWay = "in the way"

// followIndex makes the index entry of rel follow the new version: nb is
// the new base, nw the new clean side (the draft view for a live draft).
func (w *workspace) followIndex(f *wsFile, rel string, live bool, nw, nb fetched) {
	f.Blob, f.Mode = "", ""
	if nb.exists {
		f.Blob, f.Mode = nb.blob, nb.mode
	}
	f.Draft, f.DraftMode = "", ""
	if live && (nw.exists != nb.exists || nw.exists && (nw.blob != nb.blob || nw.mode != nb.mode)) {
		if nw.exists {
			f.Draft, f.DraftMode = nw.blob, nw.mode
		} else {
			f.Draft = draftDeleted
		}
	}
	if f.Blob == "" && f.Draft == "" && f.Conflict == "" && f.Skipped == "" {
		if _, err := w.lstatInside(rel); err != nil {
			delete(w.st.Files, rel)
		}
	}
}

// saveTarget keeps the other side of a conflict in .hum/local/conflicts/.
func (a *app) saveTarget(w *workspace, rel string, data []byte) {
	if checkRel(rel) != nil {
		return
	}
	p := filepath.Join(w.localDir(), wsConflictsDir, filepath.FromSlash(rel)+".target")
	if os.MkdirAll(filepath.Dir(p), 0o755) == nil {
		_ = os.WriteFile(p, data, 0o644)
	}
}

// putSide makes the disk hold side (or nothing when it does not exist).
func (w *workspace) putSide(rel string, f *wsFile, side fetched, lf localFile) error {
	if !side.exists {
		if lf.exists {
			if err := w.removeFile(rel); err != nil {
				return localError(apierr.Internal, "remove "+rel+": "+err.Error())
			}
		}
		f.Seen = nil
		return nil
	}
	if lf.exists && lf.blob == side.blob && lf.mode == side.mode {
		return nil
	}
	seen, why, err := w.placeFile(rel, side.data, side.mode)
	if err != nil {
		return localError(apierr.Internal, "write "+rel+": "+err.Error())
	}
	f.Seen, f.Skipped = seen, why
	return nil
}

// mergeText merges base->ours and base->theirs; clean is false for
// conflicts, binary content or files too far apart for a line merge.
func mergeText(base, ours, theirs []byte) ([]byte, bool) {
	if merge.IsBinary(base) || merge.IsBinary(ours) || merge.IsBinary(theirs) {
		return nil, false
	}
	r, err := merge.Merge3(base, ours, theirs)
	if err != nil || !r.Clean {
		return nil, false
	}
	return r.Merged, true
}

// writeConflict puts a conflict on disk: markers in the file for text
// (draft, base, target as in 7.5), or for binary content the workspace's
// side kept in place and the target side saved under
// .hum/local/conflicts/ (10.2). It returns the kind.
func (a *app) writeConflict(w *workspace, rel string, base, ours, theirs fetched) string {
	mode := ours.mode
	if mode == "" || mode == "symlink" {
		mode = "file"
	}
	if !merge.IsBinary(base.data) && !merge.IsBinary(ours.data) && !merge.IsBinary(theirs.data) {
		if out, err := merge.RenderMarkers(base.data, ours.data, theirs.data, merge.HumLabels); err == nil {
			if _, _, err := w.placeFile(rel, out, mode); err == nil {
				return "text"
			}
		}
	}
	if ours.exists {
		_, _, _ = w.placeFile(rel, ours.data, mode)
	}
	if theirs.exists {
		a.saveTarget(w, rel, theirs.data)
	}
	return "binary"
}

// wsSync is hum sync inside a workspace.
func (a *app) wsSync(ctx context.Context, g *globals, w *workspace, named, to string) error {
	c, err := a.client(g)
	if err != nil {
		return err
	}
	if err := w.lock(); err != nil {
		return err
	}
	defer w.unlock()
	rep, err := a.syncWorkspace(ctx, c, w, w.wsDraftID(a, named), to, g.idemKey)
	if err != nil {
		return err
	}
	return a.reportSync(rep, g)
}

func (a *app) reportSync(rep *wsSyncReport, g *globals) error {
	if len(rep.Conflicts) > 0 {
		det, _ := json.Marshal(rep)
		next := []string{}
		for _, cf := range rep.Conflicts {
			next = append(next, cf.Next)
		}
		e := localError(apierr.MergeConflict, fmt.Sprintf("synced %s to %s with %d conflict(s)", rep.From, rep.To, len(rep.Conflicts)), next...)
		e.Details = det
		if g.human {
			a.printSync(rep)
		}
		return e
	}
	if g.human {
		a.printSync(rep)
		return nil
	}
	b, _ := json.Marshal(rep)
	if rep.rebase != nil {
		return a.emitWith(rep.rebase.Raw, "workspace", b)
	}
	return a.emitJSON(map[string]any{"workspace": json.RawMessage(b)})
}

func (a *app) printSync(rep *wsSyncReport) {
	fmt.Fprintf(a.stdout, "workspace %s -> %s", rep.From, rep.To)
	if rep.DraftID != "" {
		fmt.Fprintf(a.stdout, ", draft %s now rev %d", rep.DraftID, rep.Rev)
	}
	fmt.Fprintf(a.stdout, ": %d updated, %d merged, %d conflicts\n", len(rep.Updated), len(rep.Merged), len(rep.Conflicts))
	for _, p := range rep.Merged {
		fmt.Fprintf(a.stdout, "  merged    %s\n", p)
	}
	for _, cf := range rep.Conflicts {
		fmt.Fprintf(a.stdout, "  conflict  %s (%s, %s): %s\n", cf.Path, cf.Kind, cf.Where, cf.Next)
	}
}

// ---------- hum resolve in a workspace ----------

// wsResolve settles a server-side conflict with the workspace file's
// content once its markers are gone (hum resolve <path> with no --take,
// 10.1): POST /drafts/{id}/resolve with take=content.
func (a *app) wsResolve(ctx context.Context, g *globals, w *workspace, draftFlag string, paths []string) error {
	c, err := a.client(g)
	if err != nil {
		return err
	}
	if err := w.lock(); err != nil {
		return err
	}
	defer w.unlock()
	id := w.wsDraftID(a, draftFlag)
	if id == "" {
		return localError(apierr.InvalidArgument, "the workspace has no draft", "hum status")
	}
	sr, err := w.scan()
	if err != nil {
		return err
	}
	found := sr.found
	req := client.ResolveRequest{}
	var rels []string
	for _, p := range paths {
		rel := w.relArg(a, p)
		f := w.st.Files[rel]
		lf := found[rel]
		if f == nil || !lf.exists {
			return localError(apierr.NotFound, w.abs(rel)+" is not in the workspace", "hum status")
		}
		data, err := readLocal(w.diskPath(rel), lf.mode)
		if err != nil {
			return localError(apierr.Internal, "read "+rel+": "+err.Error())
		}
		if hasMarkers(data) {
			return localError(apierr.InvalidArgument, rel+" still has conflict markers; edit them out first",
				"hum resolve "+w.abs(rel)+" --take draft|target")
		}
		if len(data) > client.InlineContentLimit {
			return localError(apierr.TooLarge, rel+" is over 1 MB; resolve it with --take draft|target, or write it after")
		}
		req.Resolutions = append(req.Resolutions, client.Resolution{Path: w.abs(rel), Take: "content", ContentB64: client.InlineContent(data)})
		rels = append(rels, rel)
	}
	r, err := currentRev(ctx, c, id, -1)
	if err != nil {
		return err
	}
	req.ExpectedRev = r
	out, err := c.Resolve(ctx, id, req, g.idemKey)
	if err != nil {
		return err
	}
	for _, rel := range rels {
		f := w.st.Files[rel]
		lf := found[rel]
		f.Draft, f.DraftMode, f.Conflict = lf.blob, lf.mode, ""
		f.Seen = &wsSeen{Size: lf.size, MTime: lf.mtime, Blob: lf.blob, Mode: lf.mode}
	}
	w.st.Draft, w.st.DraftRev = id, out.Rev
	if err := w.save(); err != nil {
		return err
	}
	if g.human {
		fmt.Fprintf(a.stdout, "resolved %s in %s from the workspace, now rev %d, %s\n", strings.Join(rels, " "), id, out.Rev, out.State)
		return nil
	}
	return a.emit(out.Raw)
}

// relArg turns a command-line path into a root-relative one: an absolute
// namespace path under the prefix, or a path relative to the working
// directory (D23).
func (w *workspace) relArg(a *app, p string) string {
	if rel, ok := w.rel(p); ok {
		return rel
	}
	dp := p
	if !filepath.IsAbs(dp) {
		dp = filepath.Join(a.workdir(), dp)
	}
	if r, err := filepath.Rel(w.root, dp); err == nil && !strings.HasPrefix(r, "..") {
		return filepath.ToSlash(r)
	}
	return p
}

func fileHasMarkers(w *workspace, rel string, lf localFile) bool {
	data, err := readLocal(w.diskPath(rel), lf.mode)
	return err == nil && hasMarkers(data)
}

// ---------- hum submit in a workspace ----------

// wsSubmit writes unwritten changes first (10.1), merges, and on success
// moves the workspace to the merged version.
func (a *app) wsSubmit(ctx context.Context, g *globals, w *workspace, draftFlag string, rev int) error {
	c, err := a.client(g)
	if err != nil {
		return err
	}
	if err := w.lock(); err != nil {
		return err
	}
	defer w.unlock()
	m, err := a.mergedAlready(ctx, c, g, w, draftFlag)
	if err != nil {
		return err
	}
	if m != nil {
		return a.afterMerge(ctx, c, g, w, w.st.Draft, w.st.DraftRev, m, &wsWriteResult{Written: []string{}, mergedAlready: true})
	}
	wr, err := a.writeWorkspace(ctx, c, w, "submit", draftFlag, "", "")
	if err != nil {
		return err
	}
	if len(wr.Skipped) > 0 {
		paths := make([]string, len(wr.Skipped))
		for i, s := range wr.Skipped {
			paths[i] = s["path"] + ": " + s["reason"]
		}
		return localError(apierr.ConflictUnresolved, "not submitting: "+strings.Join(paths, "; "), "hum status")
	}
	id := wr.DraftID
	if id == "" {
		return localError(apierr.InvalidArgument, "nothing to submit: no changes and no draft", "hum status")
	}
	r := rev
	if r < 0 {
		r = wr.Rev
	}
	m, err = c.Merge(ctx, id, r, g.idemKey)
	if err != nil {
		return err
	}
	return a.afterMerge(ctx, c, g, w, id, r, m, wr)
}

// mergedAlready answers for a hum submit run again after the first one's
// merge answer was lost: when the workspace's draft is merged already and
// nothing is left to write, it returns the merge (replayed under the same
// --idempotency-key when one is given, else as GET /drafts/{id} reports
// it) so the workspace just moves on. It returns nil when the draft is not
// merged, so the submit goes on as usual.
func (a *app) mergedAlready(ctx context.Context, c *client.Client, g *globals, w *workspace, draftFlag string) (*client.MergeResponse, error) {
	id := w.wsDraftID(a, draftFlag)
	if id == "" || id != w.st.Draft {
		return nil, nil
	}
	d, err := c.GetDraft(ctx, id)
	if err != nil {
		return nil, err
	}
	if d.State != "merged" || d.MergedSeq == nil {
		return nil, nil
	}
	sr, err := w.scan()
	if err != nil {
		return nil, err
	}
	if err := sr.mustBeReadable("submit"); err != nil {
		return nil, err
	}
	if left := w.changes(sr.found, true); len(left) > 0 {
		return nil, localError(apierr.DraftClosed, fmt.Sprintf("draft %s is merged already as %s@%d, and %d changed file(s) were not in it",
			id, d.Base.Ref, *d.MergedSeq, len(left)),
			"hum sync  # moves the workspace on and keeps the edits", "hum submit  # then, for the rest")
	}
	if g.idemKey != "" {
		if m, err := c.Merge(ctx, id, d.Rev, g.idemKey); err == nil {
			return m, nil
		}
	}
	m := &client.MergeResponse{Merged: true, Unchanged: d.MergedUnchanged, Ref: d.Base.Ref, Seq: *d.MergedSeq, AutoMerged: []client.AutoMerged{}}
	m.Raw, _ = json.Marshal(m)
	return m, nil
}

// afterMerge moves the workspace onto the version draft id was merged as
// and reports the submit.
func (a *app) afterMerge(ctx context.Context, c *client.Client, g *globals, w *workspace, id string, r int, m *client.MergeResponse, wr *wsWriteResult) error {
	// The draft is in main now: move the workspace onto that version.
	// Every file it wrote is clean against what it wrote, so files the
	// merge changed further (auto-merged with others) are replaced.
	rep, serr := a.syncWorkspace(ctx, c, w, id, fmt.Sprintf("%s@%d", m.Ref, m.Seq), "")
	if g.human {
		switch {
		case wr.mergedAlready:
			fmt.Fprintf(a.stdout, "%s was merged already as %s@%d\n", id, m.Ref, m.Seq)
		case m.Unchanged:
			fmt.Fprintf(a.stdout, "%s already matched %s@%d; closed without a new version\n", id, m.Ref, m.Seq)
		default:
			fmt.Fprintf(a.stdout, "merged %s rev %d as %s@%d\n", id, r, m.Ref, m.Seq)
		}
		for _, x := range m.AutoMerged {
			fmt.Fprintf(a.stdout, "auto-merged %s with %s (%s)\n", x.Path, x.With, x.Strategy)
		}
		if serr != nil {
			fmt.Fprintf(a.stdout, "the workspace stays on its old base: %v; next: hum sync\n", serr)
		} else {
			fmt.Fprintf(a.stdout, "workspace now on %s\n", rep.To)
		}
		return nil
	}
	info := map[string]any{"written": wr.Written, "opened": wr.Opened}
	if wr.mergedAlready {
		info["merged_already"] = true
	}
	if serr != nil {
		info["sync_error"] = serr.Error()
		info["base"] = w.base()
	} else {
		info["base"] = rep.To
		info["updated"] = rep.Updated
	}
	b, _ := json.Marshal(info)
	return a.emitWith(m.Raw, "workspace", b)
}
