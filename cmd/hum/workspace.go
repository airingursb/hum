package main

// The workspace (design 10, 10.2, 10.3): a directory on this machine that
// holds the files of one namespace prefix at one base version, with the
// client's index in <dir>/.hum/local/. This file has the index, the lock,
// the scan for local changes and the ignore rules; ws_cmds.go has the
// commands.

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/client"
)

const (
	// wsLocalDir is the per-machine state of a workspace (10.2). The
	// server rejects .hum/local/ at any depth as a reserved path, so it is
	// never uploaded and never collides with a versioned .hum/.
	wsLocalDir = ".hum/local"
	// wsStateName is the index. 10.2 names it state.db (SQLite); v0.1
	// keeps it as one JSON file to stay on the standard library, under a
	// name that does not pretend to be SQLite.
	wsStateName = "state.json"
	wsLockName  = "lock"
	// wsConflictsDir keeps the other side of conflicts that cannot carry
	// markers (binary files, 10.2).
	wsConflictsDir = "conflicts"

	wsStateVersion = 1

	// draftDeleted in wsFile.Draft means this workspace deleted the path
	// in its draft.
	draftDeleted = "deleted"

	conflictLocal  = "local"  // markers from a local three-way merge (hum sync)
	conflictServer = "server" // the draft has an unresolved conflict here
)

// wsState is the workspace index (10.2), kept in .hum/local/state.json.
type wsState struct {
	Version int    `json:"version"`
	Server  string `json:"server,omitempty"`
	// Prefix is the namespace directory the workspace root holds, like
	// "/hum/" or "/hum/internal/".
	Prefix string `json:"prefix"`
	// Line and BaseSeq are the base version, Line@BaseSeq.
	Line    string `json:"line"`
	BaseSeq int64  `json:"base_seq"`
	// Draft is the draft this workspace writes into, "" for none yet.
	Draft    string `json:"draft,omitempty"`
	DraftRev int    `json:"draft_rev,omitempty"`
	// DraftOpened: hum write opened Draft for this workspace, so it may
	// add paths to the draft's scope as more files change.
	DraftOpened bool `json:"draft_opened,omitempty"`
	// IndexedAt is when the index was last saved (Unix ns): a file whose
	// mtime is in the same second is hashed again (10.3, as git does).
	IndexedAt int64 `json:"indexed_at"`
	// Sync is set while a hum sync that rebased the draft on the server
	// has not finished moving the workspace: the next hum sync resumes
	// from it instead of answering BASE_MISMATCH.
	Sync *wsPendingSync `json:"pending_sync,omitempty"`
	// Files maps the path relative to the root ("cmd/hum/main.go") to
	// what the workspace knows about it.
	Files map[string]*wsFile `json:"files"`
}

// wsPendingSync is a sync in progress (10.2.1): saved before
// POST /drafts/{id}/rebase, cleared when the workspace is on the new base.
type wsPendingSync struct {
	Draft string `json:"draft"`
	// DraftRev is the draft's revision before the rebase: draft/<id>@r<rev>
	// is still the old clean side of the files this workspace wrote.
	DraftRev int `json:"draft_rev"`
	// To is the version asked for ("" for the head) until the sync stops
	// while placing files; then it is the version they were placed at
	// (<line>@<seq>), and the next hum sync finishes there (resumeTarget).
	To string `json:"to,omitempty"`
	// Placing is set when the sync stopped while placing files: some
	// index entries already follow the new version, so nothing is
	// written until hum sync finishes. (A sync without a live draft
	// records itself only then; Draft is the draft it forgot, if any.)
	Placing bool `json:"placing,omitempty"`
}

// wsFile is one path of the index.
type wsFile struct {
	// Blob and Mode are the path at the base version; Blob is "" when the
	// path does not exist there (added by this workspace).
	Blob string `json:"blob,omitempty"`
	Mode string `json:"mode,omitempty"`
	// Draft and DraftMode are what this workspace last wrote into its
	// draft for the path (draftDeleted for a delete); "" when untouched.
	Draft     string `json:"draft,omitempty"`
	DraftMode string `json:"draft_mode,omitempty"`
	// Seen is the file on disk the last time it was hashed, so an
	// unchanged size and mtime skip the hash (10.3 step 2).
	Seen *wsSeen `json:"seen,omitempty"`
	// Conflict is conflictLocal or conflictServer while the file carries
	// conflict markers or the draft has a conflict on it.
	Conflict string `json:"conflict,omitempty"`
	// Skipped says why the path is not on disk (a gitlink, a symlink
	// pointing outside the workspace); such paths are never scanned.
	Skipped string `json:"skipped,omitempty"`
}

type wsSeen struct {
	Size  int64  `json:"size"`
	MTime int64  `json:"mtime"`
	Blob  string `json:"blob"`
	Mode  string `json:"mode"`
}

// clean is the content the workspace counts as unchanged: what it wrote
// into the draft, else the base. ok is false when the path is absent there.
func (f *wsFile) clean() (blob, mode string, ok bool) {
	switch f.Draft {
	case "":
		return f.Blob, f.Mode, f.Blob != ""
	case draftDeleted:
		return "", "", false
	}
	return f.Draft, f.DraftMode, true
}

// workspace is an open workspace: its root on disk and its index.
type workspace struct {
	root  string // absolute
	st    *wsState
	locks *wsLock
	// placeHook, if set, runs before each file is placed and can fail
	// it (tests).
	placeHook func(rel string) error
}

func (w *workspace) localDir() string { return filepath.Join(w.root, filepath.FromSlash(wsLocalDir)) }

func (w *workspace) base() string { return fmt.Sprintf("%s@%d", w.st.Line, w.st.BaseSeq) }

// abs is the namespace path of a path relative to the root.
func (w *workspace) abs(rel string) string { return w.st.Prefix + rel }

// rel is the root-relative path of a namespace path, ok false when it is
// not under the prefix.
func (w *workspace) rel(abs string) (string, bool) {
	r, ok := strings.CutPrefix(abs, w.st.Prefix)
	return r, ok && r != ""
}

func (w *workspace) diskPath(rel string) string {
	return filepath.Join(w.root, filepath.FromSlash(rel))
}

// findWorkspace walks up from dir to the nearest directory holding
// .hum/local/state.json. It returns nil, nil when there is none.
func findWorkspace(dir string) (*workspace, error) {
	d, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	for {
		p := filepath.Join(d, filepath.FromSlash(wsLocalDir), wsStateName)
		if _, err := os.Stat(p); err == nil {
			st, err := loadState(p)
			if err != nil {
				return nil, err
			}
			return &workspace{root: d, st: st}, nil
		}
		parent := filepath.Dir(d)
		if parent == d {
			return nil, nil
		}
		d = parent
	}
}

func loadState(p string) (*wsState, error) {
	b, err := os.ReadFile(p)
	if err != nil {
		return nil, localError(apierr.Internal, "read workspace index: "+err.Error())
	}
	var st wsState
	if err := json.Unmarshal(b, &st); err != nil {
		return nil, localError(apierr.Internal, "workspace index "+p+" is damaged: "+err.Error(),
			"check out again into a new directory: hum checkout <prefix> --dir <new dir>")
	}
	if st.Version != wsStateVersion {
		return nil, localError(apierr.Internal, fmt.Sprintf("workspace index version %d; this hum reads version %d", st.Version, wsStateVersion))
	}
	if st.Files == nil {
		st.Files = map[string]*wsFile{}
	}
	return &st, nil
}

// save writes the index atomically (temp file and rename).
func (w *workspace) save() error {
	w.st.IndexedAt = time.Now().UnixNano()
	b, err := json.MarshalIndent(w.st, "", " ")
	if err != nil {
		return err
	}
	dir := w.localDir()
	tmp, err := os.CreateTemp(dir, "state-*.tmp")
	if err != nil {
		return localError(apierr.Internal, "write workspace index: "+err.Error())
	}
	_, werr := tmp.Write(append(b, '\n'))
	if werr == nil {
		werr = tmp.Sync() // the rename must not land before the content
	}
	cerr := tmp.Close()
	if werr == nil {
		werr = cerr
	}
	if werr == nil {
		werr = os.Rename(tmp.Name(), filepath.Join(dir, wsStateName))
	}
	if werr != nil {
		_ = os.Remove(tmp.Name())
		return localError(apierr.Internal, "write workspace index: "+werr.Error())
	}
	if d, err := os.Open(dir); err == nil { // the rename itself, best effort
		_ = d.Sync()
		d.Close()
	}
	return nil
}

// lock takes .hum/local/lock so only one hum changes the workspace at a
// time (10.2), then reads the index again: what was read before the lock
// may be from before another hum's last save.
func (w *workspace) lock() error {
	l, err := acquireLock(filepath.Join(w.localDir(), wsLockName))
	if err != nil {
		return err
	}
	p := filepath.Join(w.localDir(), wsStateName)
	if _, err := os.Stat(p); err == nil { // hum checkout locks before the first save
		st, err := loadState(p)
		if err != nil {
			l.release()
			return err
		}
		w.st = st
	}
	w.locks = l
	return nil
}

func (w *workspace) unlock() {
	if w.locks != nil {
		w.locks.release()
		w.locks = nil
	}
}

// ---------- the scan (10.3) ----------

// localFile is a path as found on disk.
type localFile struct {
	exists bool
	blob   string
	mode   string // file, exec or symlink
	size   int64
	mtime  int64
}

// scanProblem is a path the scan could not read. Such a path is neither
// changed nor deleted: write, sync and submit refuse while there are any,
// because only "no such file" means a file was deleted.
type scanProblem struct {
	Path  string `json:"path"`
	Error string `json:"error"`
}

// scanSkip is an untracked file the scan leaves out because the server
// would refuse it (10.4) or it is too large to upload (v0.1).
type scanSkip struct {
	Path   string `json:"path"`
	Reason string `json:"reason"`
}

// scanResult is what scan found.
type scanResult struct {
	// found is every indexed path (exists false when deleted) and every
	// untracked file that is not ignored, by root-relative path. Paths in
	// problems are not in it.
	found    map[string]localFile
	problems []scanProblem
	skipped  []scanSkip
}

// mustBeReadable is the error write, sync, resolve and submit give when
// the scan could not read some paths.
func (sr *scanResult) mustBeReadable(cmd string) error {
	if len(sr.problems) == 0 {
		return nil
	}
	parts := make([]string, len(sr.problems))
	for i, p := range sr.problems {
		parts[i] = p.Path + " (" + p.Error + ")"
	}
	e := localError(apierr.InvalidArgument, fmt.Sprintf("hum %s stopped: %d path(s) could not be read, so it cannot tell whether they changed: %s",
		cmd, len(parts), strings.Join(parts, "; ")),
		"fix the permissions or close what holds the files, then run the command again",
		"add paths that should not be versioned to .humignore")
	e.Details, _ = json.Marshal(map[string]any{"unreadable": sr.problems})
	return e
}

// maxUpload is the largest content one PUT upload takes in v0.1
// (client.MaxUploadSize; multipart uploads are #85).
const maxUpload = client.MaxUploadSize

// scan looks at every indexed path and every file on disk that is not
// ignored. Indexed paths come back even when missing (exists false), but
// only when they are really gone: any other error makes the path a
// problem. It refreshes each indexed file's Seen; the caller saves the
// index if it wants to keep that.
func (w *workspace) scan() (*scanResult, error) {
	sr := &scanResult{found: map[string]localFile{}}
	out := sr.found
	tracked := map[string]bool{} // directories that hold indexed paths
	for rel, f := range w.st.Files {
		if f.Skipped != "" {
			continue
		}
		out[rel] = localFile{}
		for d := path.Dir(rel); d != "."; d = path.Dir(d) {
			tracked[d] = true
		}
	}
	bad := map[string]string{} // rel -> error, for indexed and untracked paths
	racy := time.Unix(0, w.st.IndexedAt).Truncate(time.Second).UnixNano()
	ig := newIgnorer()
	err := filepath.WalkDir(w.root, func(p string, d fs.DirEntry, err error) error {
		if err != nil && p == w.root {
			return err
		}
		raw, _ := filepath.Rel(w.root, p)
		raw = filepath.ToSlash(raw)
		rel := norm.NFC.String(raw)
		if err != nil {
			// a directory that cannot be listed (EACCES, EMFILE): what is
			// below it is unknown; indexed paths there are checked after
			// the walk, and the directory itself is a problem unless it
			// is ignored
			bad[rel+"/"] = err.Error()
			return nil
		}
		if d.IsDir() {
			if rel == "." {
				ig.load(w.root, "")
				return nil
			}
			name := d.Name()
			if strings.EqualFold(name, ".git") || rel == wsLocalDir || strings.HasSuffix(rel, "/"+wsLocalDir) {
				return filepath.SkipDir
			}
			if ig.ignored(rel, true) && !tracked[rel] {
				return filepath.SkipDir
			}
			ig.load(p, rel)
			return nil
		}
		f := w.st.Files[rel]
		if f != nil && f.Skipped != "" {
			return nil
		}
		if f == nil && ig.ignoredPath(rel) {
			return nil
		}
		if f == nil {
			if why := localNameProblem(w.abs(raw), raw); why != "" {
				sr.skipped = append(sr.skipped, scanSkip{Path: w.abs(rel), Reason: why})
				return nil
			}
		}
		info, err := os.Lstat(p)
		if err != nil {
			if !errors.Is(err, fs.ErrNotExist) {
				bad[rel] = err.Error()
			}
			return nil
		}
		lf := localFile{exists: true, size: info.Size(), mtime: info.ModTime().UnixNano()}
		switch {
		case info.Mode()&fs.ModeSymlink != 0:
			lf.mode = "symlink"
		case info.Mode().IsRegular():
			lf.mode = "file"
			if info.Mode()&0o111 != 0 {
				lf.mode = "exec"
			}
		default:
			return nil // sockets, devices: not content (an indexed one is checked after the walk)
		}
		if f == nil && lf.size > maxUpload {
			sr.skipped = append(sr.skipped, scanSkip{Path: w.abs(rel),
				Reason: fmt.Sprintf("%d bytes, over the 100 MB upload limit of v0.1; add it to .humignore", lf.size)})
			return nil
		}
		if f != nil && f.Seen != nil && f.Seen.Size == lf.size && f.Seen.MTime == lf.mtime &&
			f.Seen.Mode == lf.mode && lf.mtime < racy {
			lf.blob = f.Seen.Blob
		} else {
			data, err := readLocal(p, lf.mode)
			if err != nil {
				if !errors.Is(err, fs.ErrNotExist) {
					bad[rel] = err.Error()
				}
				return nil
			}
			lf.blob = client.BlobOf(data)
			if f != nil {
				f.Seen = &wsSeen{Size: lf.size, MTime: lf.mtime, Blob: lf.blob, Mode: lf.mode}
			}
		}
		out[rel] = lf
		return nil
	})
	if err != nil {
		return nil, localError(apierr.Internal, "scan workspace: "+err.Error())
	}
	// An indexed path the walk did not see is deleted only when it is
	// really gone (it, or a directory above it, does not exist or is no
	// longer a directory); anything else is a problem, not a delete.
	for rel, lf := range out {
		if lf.exists || bad[rel] != "" {
			continue
		}
		if w.st.Files[rel] == nil {
			continue
		}
		info, err := w.lstatInside(rel)
		switch {
		case errors.Is(err, fs.ErrNotExist):
		case err != nil:
			bad[rel] = err.Error()
		case info.IsDir():
			// a directory took the file's place: the file is deleted
		case !info.Mode().IsRegular() && info.Mode()&fs.ModeSymlink == 0:
			bad[rel] = "not a regular file or symlink (" + info.Mode().Type().String() + ")"
		default:
			why := "the scan could not read it"
			for d := path.Dir(rel); d != "."; d = path.Dir(d) {
				if e := bad[d+"/"]; e != "" {
					why = "directory " + d + ": " + e
					break
				}
			}
			bad[rel] = why
		}
	}
	for rel, e := range bad {
		delete(out, strings.TrimSuffix(rel, "/"))
		sr.problems = append(sr.problems, scanProblem{Path: w.abs(rel), Error: e})
	}
	sort.Slice(sr.problems, func(i, j int) bool { return sr.problems[i].Path < sr.problems[j].Path })
	sort.Slice(sr.skipped, func(i, j int) bool { return sr.skipped[i].Path < sr.skipped[j].Path })
	return sr, nil
}

// localNameProblem says why the server would refuse a new file's path
// (10.4), "" when it would not. abs is the namespace path built from the
// name as it is on disk, raw the root-relative name on disk.
func localNameProblem(abs, raw string) string {
	if !utf8.ValidString(raw) {
		return "the name is not valid UTF-8; rename it"
	}
	if runtime.GOOS != "darwin" && runtime.GOOS != "ios" && !norm.NFC.IsNormalString(raw) {
		// macOS finds the NFC name too; elsewhere the stored (NFC) path
		// would not name this file
		return "the name is not Unicode NFC; rename it"
	}
	if len(abs) > 4096 {
		return "the path is longer than 4096 bytes"
	}
	for _, seg := range strings.Split(raw, "/") {
		switch {
		case len(seg) > 255:
			return "a name is longer than 255 bytes"
		case strings.ContainsRune(seg, '\\'):
			return `the name contains "\"; rename it`
		case strings.EqualFold(seg, ".git"):
			return ".git is reserved"
		}
		for _, r := range seg {
			if unicode.IsControl(r) {
				return "the name contains a control character; rename it"
			}
		}
	}
	return ""
}

// readLocal reads a file's content; a symlink's content is its target.
func readLocal(p, mode string) ([]byte, error) {
	if mode == "symlink" {
		t, err := os.Readlink(p)
		return []byte(t), err
	}
	return readFile(p)
}

// readFile is os.ReadFile; tests replace it to fail like a locked file or
// EMFILE would.
var readFile = os.ReadFile

// wsChange is one difference between the disk and a reference (the base
// or the clean side).
type wsChange struct {
	Rel    string `json:"-"`
	Path   string `json:"path"`
	Status string `json:"status"` // modified, added, deleted, mode
	Mode   string `json:"mode,omitempty"`
	// Written: the disk already matches what this workspace wrote into
	// its draft (status only).
	Written  bool   `json:"written,omitempty"`
	Conflict string `json:"conflict,omitempty"`

	local localFile
}

// changes compares the scan with the base (againstClean false) or with the
// clean side, the draft content this workspace wrote (true). Sorted by path.
func (w *workspace) changes(found map[string]localFile, againstClean bool) []wsChange {
	var out []wsChange
	for rel, lf := range found {
		f := w.st.Files[rel]
		var blob, mode string
		var ok bool
		if f != nil {
			if againstClean {
				blob, mode, ok = f.clean()
			} else {
				blob, mode, ok = f.Blob, f.Mode, f.Blob != ""
			}
		}
		ch := wsChange{Rel: rel, Path: w.abs(rel), local: lf}
		switch {
		case !ok && !lf.exists:
			continue
		case !ok:
			ch.Status, ch.Mode = "added", lf.mode
		case !lf.exists:
			ch.Status = "deleted"
		case lf.blob != blob:
			ch.Status = "modified"
			if lf.mode != mode {
				ch.Mode = lf.mode
			}
		case lf.mode != mode:
			ch.Status, ch.Mode = "mode", lf.mode
		default:
			continue
		}
		if f != nil {
			ch.Conflict = f.Conflict
			if !againstClean && f.Draft != "" {
				db, dm, dok := f.clean()
				ch.Written = dok == lf.exists && (!dok || db == lf.blob && dm == lf.mode)
			}
		}
		out = append(out, ch)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Rel < out[j].Rel })
	return out
}

// hasMarkers reports whether data still holds a conflict marker line that
// hum sync writes.
func hasMarkers(data []byte) bool {
	for _, m := range [][]byte{[]byte("<<<<<<< "), []byte(">>>>>>> ")} {
		if bytes.HasPrefix(data, m) || bytes.Contains(data, append([]byte("\n"), m...)) {
			return true
		}
	}
	return false
}

// ---------- placing files ----------

// errNotInside: a path from the server, or a directory on the way to it,
// would put a file somewhere other than inside the workspace.
var errNotInside = errors.New("not inside the workspace")

// checkRel refuses a root-relative path that is not a plain path inside
// the workspace: absolute, "." or ".." or empty segments, a backslash,
// .git at any depth, or the workspace's own .hum/local/. The server
// refuses these too (10.4); the client does not trust that.
func checkRel(rel string) error {
	if rel == "" || strings.HasPrefix(rel, "/") || filepath.IsAbs(filepath.FromSlash(rel)) {
		return fmt.Errorf("%q: %w", rel, errNotInside)
	}
	for _, seg := range strings.Split(rel, "/") {
		if seg == "" || seg == "." || seg == ".." || strings.ContainsRune(seg, '\\') || strings.EqualFold(seg, ".git") {
			return fmt.Errorf("%q: %w", rel, errNotInside)
		}
	}
	if rel == wsLocalDir || strings.HasPrefix(rel, wsLocalDir+"/") || strings.Contains(rel, "/"+wsLocalDir+"/") {
		return fmt.Errorf("%q is in the reserved %s/: %w", rel, wsLocalDir, errNotInside)
	}
	return nil
}

// lstatInside is os.Lstat of rel that never goes through a symlink: every
// directory on the way must be a real directory. A missing directory, or
// one replaced by a file or a symlink, means rel does not exist in the
// workspace (fs.ErrNotExist).
func (w *workspace) lstatInside(rel string) (fs.FileInfo, error) {
	segs := strings.Split(rel, "/")
	p := w.root
	for i, seg := range segs {
		p = filepath.Join(p, seg)
		info, err := os.Lstat(p)
		if err != nil {
			return nil, err
		}
		if i == len(segs)-1 {
			return info, nil
		}
		if !info.IsDir() {
			return nil, fs.ErrNotExist
		}
	}
	return nil, fs.ErrNotExist
}

// parentInside makes the directories that rel goes in, one level at a
// time, and refuses when one of them is a symlink or not a directory, so
// a file is never written or removed through a link that leaves the
// workspace (or that points at another place in it). It returns rel's
// path on disk.
func (w *workspace) parentInside(rel string, create bool) (string, error) {
	if err := checkRel(rel); err != nil {
		return "", err
	}
	segs := strings.Split(rel, "/")
	p := w.root
	for _, seg := range segs[:len(segs)-1] {
		p = filepath.Join(p, seg)
		info, err := os.Lstat(p)
		switch {
		case err == nil && info.IsDir():
			continue
		case err == nil && info.Mode()&fs.ModeSymlink != 0:
			return "", fmt.Errorf("%s is a symlink; hum does not write through it: %w", filepath.ToSlash(strings.TrimPrefix(p, w.root+string(filepath.Separator))), errNotInside)
		case err == nil:
			return "", fmt.Errorf("%s is a file where a directory should be", filepath.ToSlash(strings.TrimPrefix(p, w.root+string(filepath.Separator))))
		case errors.Is(err, fs.ErrNotExist) && create:
			if err := os.Mkdir(p, 0o755); err != nil && !errors.Is(err, fs.ErrExist) {
				return "", err
			}
			// made, or made by someone else just now: look again
			if info, err := os.Lstat(p); err != nil || !info.IsDir() {
				return "", fmt.Errorf("%s: could not make the directory", p)
			}
		default:
			return "", err
		}
	}
	return filepath.Join(w.root, filepath.FromSlash(rel)), nil
}

// inTheWay reports whether something not in the index sits at rel on
// disk (an ignored file, a directory), so placing a file there would
// overwrite it, or a directory on the way is a symlink or a file.
func (w *workspace) inTheWay(rel string) bool {
	_, err := w.lstatInside(rel)
	return err == nil || w.blockedParent(rel)
}

// blockedParent reports whether a directory rel goes in is a symlink or a
// file, so rel cannot be placed (parentInside refuses) until it is moved.
func (w *workspace) blockedParent(rel string) bool {
	segs := strings.Split(rel, "/")
	p := w.root
	for _, seg := range segs[:len(segs)-1] {
		p = filepath.Join(p, seg)
		info, err := os.Lstat(p)
		if err != nil {
			return false // missing: placing makes it
		}
		if !info.IsDir() {
			return true
		}
	}
	return false
}

// placeFile writes data at rel with mode, replacing the file that is
// there (never a non-empty directory), and returns what is now on disk.
// Symlinks whose target leaves the workspace are not placed (10.4):
// skipped says why.
func (w *workspace) placeFile(rel string, data []byte, mode string) (seen *wsSeen, skipped string, err error) {
	if w.placeHook != nil {
		if err := w.placeHook(rel); err != nil {
			return nil, "", err
		}
	}
	if mode == "gitlink" {
		return nil, "gitlink (submodule) entries are not checked out", nil
	}
	if mode == "symlink" && !symlinkInside(rel, string(data)) {
		return nil, "symlink target " + string(data) + " is outside the workspace", nil
	}
	p, err := w.parentInside(rel, true)
	if err != nil {
		return nil, "", err
	}
	// a symlink or an empty directory in the way goes first (a file too,
	// for a symlink); a directory with files in it stays and the write fails
	if info, err := os.Lstat(p); err == nil && (!info.Mode().IsRegular() || mode == "symlink") {
		if err := os.Remove(p); err != nil {
			return nil, "", fmt.Errorf("%s is in the way: %w", rel, err)
		}
	}
	switch mode {
	case "symlink":
		if err := os.Symlink(string(data), p); err != nil {
			return nil, "", err
		}
	default:
		perm := os.FileMode(0o644)
		if mode == "exec" {
			perm = 0o755
		}
		tmp, err := os.CreateTemp(filepath.Dir(p), ".hum-*.tmp")
		if err != nil {
			return nil, "", err
		}
		_, werr := tmp.Write(data)
		if werr == nil {
			werr = tmp.Chmod(perm)
		}
		if cerr := tmp.Close(); werr == nil {
			werr = cerr
		}
		if werr == nil {
			werr = os.Rename(tmp.Name(), p)
		}
		if werr != nil {
			_ = os.Remove(tmp.Name())
			return nil, "", werr
		}
	}
	info, err := os.Lstat(p)
	if err != nil {
		return nil, "", err
	}
	lm := "file"
	switch {
	case info.Mode()&fs.ModeSymlink != 0:
		lm = "symlink"
	case info.Mode()&0o111 != 0:
		lm = "exec"
	}
	return &wsSeen{Size: info.Size(), MTime: info.ModTime().UnixNano(), Blob: client.BlobOf(data), Mode: lm}, "", nil
}

// removeFile deletes rel and the directories it leaves empty; it never
// removes through a symlinked directory.
func (w *workspace) removeFile(rel string) error {
	p, err := w.parentInside(rel, false)
	if errors.Is(err, fs.ErrNotExist) {
		return nil // a directory on the way is gone: so is the file
	}
	if err != nil {
		return err
	}
	if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	for d := filepath.Dir(p); d != w.root && strings.HasPrefix(d, w.root); d = filepath.Dir(d) {
		if os.Remove(d) != nil {
			break
		}
	}
	return nil
}

// symlinkInside reports whether a link at rel pointing at target stays in
// the workspace root.
func symlinkInside(rel, target string) bool {
	if target == "" || strings.HasPrefix(target, "/") || filepath.IsAbs(target) {
		return false
	}
	j := path.Join(path.Dir(rel), filepath.ToSlash(target))
	return j != ".." && !strings.HasPrefix(j, "../")
}

// ---------- ignore rules (10.3 step 1) ----------

// ignorer holds .gitignore and .humignore rules, git style: a pattern in a
// directory's file applies below that directory; the last matching rule
// wins; "!" re-includes; a trailing "/" matches directories only; a "/"
// at the start or in the middle anchors the pattern to its directory;
// "**" matches any number of directories. Files in the index are never
// ignored, as in git.
type ignorer struct {
	rules []ignoreRule
}

type ignoreRule struct {
	dir      string // "" for the root, else "a/b"
	pattern  string
	negate   bool
	dirOnly  bool
	anchored bool
}

func newIgnorer() *ignorer { return &ignorer{} }

// load reads the ignore files of directory p (root-relative rel).
func (ig *ignorer) load(p, rel string) {
	for _, name := range []string{".gitignore", ".humignore"} {
		f, err := os.Open(filepath.Join(p, name))
		if err != nil {
			continue
		}
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			if r, ok := parseIgnoreLine(rel, sc.Text()); ok {
				ig.rules = append(ig.rules, r)
			}
		}
		f.Close()
	}
}

func parseIgnoreLine(dir, line string) (ignoreRule, bool) {
	line = strings.TrimRight(line, "\r")
	// trailing spaces are dropped unless escaped
	for strings.HasSuffix(line, " ") && !strings.HasSuffix(line, "\\ ") {
		line = line[:len(line)-1]
	}
	if line == "" || strings.HasPrefix(line, "#") {
		return ignoreRule{}, false
	}
	r := ignoreRule{dir: dir}
	if strings.HasPrefix(line, "!") {
		r.negate, line = true, line[1:]
	} else if strings.HasPrefix(line, "\\!") || strings.HasPrefix(line, "\\#") {
		line = line[1:]
	}
	if strings.HasSuffix(line, "/") {
		r.dirOnly, line = true, strings.TrimRight(line, "/")
	}
	if strings.Contains(line, "/") {
		r.anchored = true
		line = strings.TrimPrefix(line, "/")
	}
	if line == "" {
		return ignoreRule{}, false
	}
	r.pattern = line
	return r, true
}

// ignored reports whether rel (a file, or a directory when isDir) is
// ignored by the rules loaded so far.
func (ig *ignorer) ignored(rel string, isDir bool) bool {
	out := false
	for _, r := range ig.rules {
		sub := rel
		if r.dir != "" {
			var ok bool
			if sub, ok = strings.CutPrefix(rel, r.dir+"/"); !ok {
				continue
			}
		}
		if r.dirOnly && !isDir {
			continue
		}
		var m bool
		if r.anchored {
			m = globMatch(strings.Split(r.pattern, "/"), strings.Split(sub, "/"))
		} else {
			m = globMatch([]string{r.pattern}, []string{path.Base(sub)})
		}
		if m {
			out = !r.negate
		}
	}
	return out
}

// ignoredPath reports whether the file rel or one of its directories is
// ignored (a directory walked only because it holds indexed files).
func (ig *ignorer) ignoredPath(rel string) bool {
	if ig.ignored(rel, false) {
		return true
	}
	for d := path.Dir(rel); d != "."; d = path.Dir(d) {
		if ig.ignored(d, true) {
			return true
		}
	}
	return false
}

// globMatch matches path segments against pattern segments; "**" stands
// for zero or more segments, other segments follow path.Match.
func globMatch(pat, segs []string) bool {
	for len(pat) > 0 {
		if pat[0] == "**" {
			if len(pat) == 1 {
				return true
			}
			for i := 0; i <= len(segs); i++ {
				if globMatch(pat[1:], segs[i:]) {
					return true
				}
			}
			return false
		}
		if len(segs) == 0 {
			return false
		}
		if ok, err := path.Match(pat[0], segs[0]); err != nil || !ok {
			return false
		}
		pat, segs = pat[1:], segs[1:]
	}
	return len(segs) == 0
}
