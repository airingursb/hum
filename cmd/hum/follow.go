package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/client"
)

// hum follow <prefix> <dir> keeps dir a read-only copy of prefix on main
// (20.2; proposal #180, recommended options). In short:
//
//   - The applied version N and the event cursor A live in a state file
//     outside dir (followStatePath), with a lock next to it.
//   - Start and every reconnect: one page of events after A without
//     waiting, then the head M of main, then the whole listing of main@M is
//     compared with what is on disk; only missing content is fetched.
//   - Then events: a changeset.merged under the prefix newer than N makes
//     hum read the head M again and apply the net diff main@N..main@M;
//     only changed content is fetched. Each apply ends with the listing of
//     main@M and a tree hash of both sides (followTreeHash); a difference is
//     repaired with a warning.
//   - A cursor the server answers 410 for (cleaned-up events) falls back to
//     the whole listing.
//   - Files are written to a temporary name next to their place, checked
//     against their blob hash, made read-only (0444, or 0555 for exec) and
//     renamed into place. A local change to a file hum wrote is reported and
//     replaced by main's; a file hum did not write stops the run.
func (a *app) follow(ctx context.Context, cmd string, args []string) error {
	fs, g := a.flags(cmd)
	statePath := fs.String("state", "", "state file (default: follow/<hash of dir>.json next to the config file); must be outside dir")
	once := fs.Bool("once", false, "bring dir up to the head of main, print one summary and exit")
	wait := fs.Int("wait", 30, "seconds each GET /events waits for news (1-60)")
	verifyEvery := fs.Duration("verify-every", 10*time.Minute, "also compare the whole listing this often (0: only on start and after updates)")
	pos, err := parse(fs, cmd, args)
	if err != nil {
		return err
	}
	if len(pos) != 2 {
		return usagef(cmd, "hum follow takes a prefix and a directory, like hum follow /kb/ /srv/kb")
	}
	prefix, err := absPath(cmd, pos[0])
	if err != nil {
		return err
	}
	if !strings.HasSuffix(prefix, "/") {
		prefix += "/"
	}
	if prefix == "/" {
		return usagef(cmd, "follow one repo or a directory in it, like /<repo>/ or /<repo>/docs/, not /")
	}
	if *wait < 1 || *wait > 60 {
		return usagef(cmd, "--wait is 1 to 60 seconds")
	}
	dir, err := filepath.Abs(expandTilde(pos[1], a.getenv))
	if err != nil {
		return usagef(cmd, "directory: %v", err)
	}
	if *statePath == "" {
		if *statePath, err = defaultFollowStatePath(a.getenv, dir); err != nil {
			return localError(apierr.InvalidArgument, err.Error(), "hum follow "+prefix+" "+dir+" --state <file outside the directory>")
		}
	} else if *statePath, err = filepath.Abs(expandTilde(*statePath, a.getenv)); err != nil {
		return usagef(cmd, "--state: %v", err)
	}
	if inside(dir, *statePath) {
		return usagef(cmd, "--state %s is inside %s; keep it outside so readers only see main's files", *statePath, dir)
	}
	c, err := a.client(g)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(*statePath), 0o700); err != nil {
		return localError(apierr.InvalidArgument, "state directory: "+err.Error())
	}
	unlock, err := lockFile(*statePath + ".lock")
	if err != nil {
		return localError(apierr.InvalidArgument, fmt.Sprintf("another hum follow is updating %s (lock %s.lock): %v", dir, *statePath, err))
	}
	defer unlock()

	f := &follower{a: a, c: c, human: g.human, prefix: prefix, dir: dir, statePath: *statePath,
		wait: *wait, verifyEvery: *verifyEvery, once: *once}
	if err := f.load(c.Server); err != nil {
		return err
	}
	return f.run(ctx, *once)
}

// followFile is one file of the listing: what the tree hash covers.
type followFile struct {
	Type string `json:"type"` // file or symlink
	Mode string `json:"mode"` // file, exec or symlink
	Blob string `json:"blob"` // sha256:<hex> of the content; a symlink's content is its target
}

// followPending is the batch being applied, saved before the first write so
// that after a crash hum knows the paths it may have written.
type followPending struct {
	Target int64    `json:"target"`
	Paths  []string `json:"paths"`
}

// followState is the state file. It never holds the key.
type followState struct {
	Format   int                   `json:"format"`
	Server   string                `json:"server"`
	Prefix   string                `json:"prefix"`
	Dir      string                `json:"dir"`
	KeyID    string                `json:"key_id,omitempty"`
	Applied  int64                 `json:"applied_seq"` // N: main@N is on disk; 0 before the first checkout
	Cursor   int64                 `json:"cursor"`      // A: events up to here are handled
	TreeHash string                `json:"tree_hash,omitempty"`
	Files    map[string]followFile `json:"files"` // relative path -> what hum wrote
	Pending  *followPending        `json:"pending,omitempty"`
}

type follower struct {
	a           *app
	c           *client.Client
	human       bool
	prefix, dir string
	statePath   string
	wait        int
	verifyEvery time.Duration
	once        bool

	st         *followState
	lastVerify time.Time
	// startSeq is N when the run started, for the --once summary.
	startSeq int64
	// stats counts one update while following, the whole run with --once.
	stats followStats
}

// resetStats starts the counts of a new update.
func (f *follower) resetStats() {
	if !f.once {
		f.stats = followStats{}
	}
}

type followStats struct {
	Downloaded int      `json:"downloaded"` // files whose bytes came from the server
	Reused     int      `json:"reused"`     // files copied from bytes already on disk
	Removed    int      `json:"removed"`
	Chmod      int      `json:"chmod"`
	Repaired   int      `json:"repaired"` // paths fixed by the check after a diff
	Warnings   []string `json:"warnings"`
}

// defaultFollowStatePath is follow/<first 16 hex of sha256(dir)>.json in
// the directory of the config file (~/.hum by default).
func defaultFollowStatePath(getenv func(string) string, dir string) (string, error) {
	cfg, err := client.ConfigFilePath(getenv)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(dir))
	return filepath.Join(filepath.Dir(cfg), "follow", hex.EncodeToString(sum[:8])+".json"), nil
}

// inside reports whether p is dir or below it.
func inside(dir, p string) bool {
	rel, err := filepath.Rel(dir, p)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func (f *follower) warn(format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	f.stats.Warnings = append(f.stats.Warnings, msg)
	fmt.Fprintln(f.a.stderr, "hum follow: warning: "+msg)
}

// load reads the state file, or starts a new one for an empty directory.
func (f *follower) load(server string) error {
	data, err := os.ReadFile(f.statePath)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		ents, err := os.ReadDir(f.dir)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return localError(apierr.InvalidArgument, err.Error())
		}
		if len(ents) > 0 {
			return localError(apierr.InvalidArgument,
				fmt.Sprintf("%s is not empty and has no follow record (%s); hum follow only takes over an empty directory", f.dir, f.statePath),
				"hum follow "+f.prefix+" <empty or new directory>")
		}
		f.st = &followState{Format: 1, Server: server, Prefix: f.prefix, Dir: f.dir, Files: map[string]followFile{}}
		return nil
	case err != nil:
		return localError(apierr.InvalidArgument, "state file: "+err.Error())
	}
	var st followState
	if err := json.Unmarshal(data, &st); err != nil {
		return localError(apierr.InvalidArgument, fmt.Sprintf("state file %s: %v", f.statePath, err))
	}
	if st.Format != 1 {
		return localError(apierr.InvalidArgument, fmt.Sprintf("state file %s has format %d; this hum reads format 1", f.statePath, st.Format))
	}
	if st.Prefix != f.prefix || st.Dir != f.dir || st.Server != server {
		return localError(apierr.InvalidArgument,
			fmt.Sprintf("state file %s is for %s %s on %s, not %s %s on %s", f.statePath, st.Prefix, st.Dir, st.Server, f.prefix, f.dir, server),
			"hum follow "+f.prefix+" "+f.dir+" --state <another file>")
	}
	if st.Files == nil {
		st.Files = map[string]followFile{}
	}
	f.st = &st
	return nil
}

// save writes the state file atomically.
func (f *follower) save() error {
	data, err := json.MarshalIndent(f.st, "", "  ")
	if err != nil {
		return err
	}
	tmp := f.statePath + ".tmp"
	if err := writeSync(tmp, data, 0o600); err != nil {
		return localError(apierr.Internal, "state file: "+err.Error())
	}
	if err := os.Rename(tmp, f.statePath); err != nil {
		return localError(apierr.Internal, "state file: "+err.Error())
	}
	return nil
}

func writeSync(name string, data []byte, perm os.FileMode) error {
	fh, err := os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, perm)
	if err != nil {
		return err
	}
	if _, err := fh.Write(data); err != nil {
		fh.Close()
		return err
	}
	if err := fh.Sync(); err != nil {
		fh.Close()
		return err
	}
	return fh.Close()
}

// run is the follow loop; once stops after the first catch-up.
func (f *follower) run(ctx context.Context, once bool) error {
	if err := os.MkdirAll(f.dir, 0o755); err != nil {
		return localError(apierr.InvalidArgument, err.Error())
	}
	if err := f.cleanTemps(); err != nil {
		return err
	}
	f.startSeq = f.st.Applied
	if who, err := f.c.Whoami(ctx); err == nil {
		if f.st.KeyID != "" && f.st.KeyID != who.KeyID {
			f.warn("the key changed from %s to %s; the whole listing is checked again", f.st.KeyID, who.KeyID)
		}
		f.st.KeyID = who.KeyID
	} else if !retryable(err) {
		return err
	}

	backoff := time.Second
	reconnect := true
	for {
		if reconnect {
			err := f.catchUp(ctx)
			if err == nil {
				reconnect, backoff = false, time.Second
				if once {
					return f.drainOnce(ctx)
				}
				continue
			}
			if ctx.Err() != nil {
				return nil
			}
			if once || !retryable(err) {
				return err
			}
			fmt.Fprintf(f.a.stderr, "hum follow: %v; reconnecting in %s\n", err, backoff)
			if f.a.sleep(ctx, backoff) != nil {
				return nil
			}
			backoff = min(backoff*2, 30*time.Second)
			continue
		}

		page, err := f.c.ListEvents(ctx, client.EventQuery{After: f.st.Cursor, Types: []string{"changeset.merged"},
			Prefix: f.prefix, Wait: f.wait})
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			if cursorExpired(err) {
				f.warn("events after %d are cleaned up on the server; checking the whole listing", f.st.Cursor)
				f.st.Cursor = restartCursor(err)
				reconnect = true
				continue
			}
			if !retryable(err) {
				return err
			}
			fmt.Fprintf(f.a.stderr, "hum follow: %v; reconnecting in %s\n", err, backoff)
			if f.a.sleep(ctx, backoff) != nil {
				return nil
			}
			backoff = min(backoff*2, 30*time.Second)
			reconnect = true
			continue
		}
		if f.newer(page) {
			if err := f.update(ctx); err != nil {
				if ctx.Err() != nil {
					return nil
				}
				if !retryable(err) {
					return err
				}
				fmt.Fprintf(f.a.stderr, "hum follow: %v; reconnecting in %s\n", err, backoff)
				if f.a.sleep(ctx, backoff) != nil {
					return nil
				}
				backoff = min(backoff*2, 30*time.Second)
				reconnect = true
				continue
			}
		}
		if page.NextAfter > f.st.Cursor {
			f.st.Cursor = page.NextAfter
			if err := f.save(); err != nil {
				return err
			}
		}
		if f.verifyEvery > 0 && f.a.now().Sub(f.lastVerify) >= f.verifyEvery {
			reconnect = true // the periodic check is the same full comparison
		}
	}
}

// drainOnce, for --once, moves the cursor past the events the catch-up
// already covered, applying any newer head on the way, then prints.
func (f *follower) drainOnce(ctx context.Context) error {
	for {
		page, err := f.c.ListEvents(ctx, client.EventQuery{After: f.st.Cursor, Types: []string{"changeset.merged"}, Prefix: f.prefix})
		if err != nil {
			if cursorExpired(err) {
				f.st.Cursor = restartCursor(err)
				continue
			}
			return err
		}
		if f.newer(page) {
			if err := f.update(ctx); err != nil {
				return err
			}
		}
		moved := page.NextAfter > f.st.Cursor
		if moved {
			f.st.Cursor = page.NextAfter
		}
		if err := f.save(); err != nil {
			return err
		}
		if !moved || len(page.Events) == 0 {
			return f.print("caught up")
		}
	}
}

// newer reports whether the page has a merge on main newer than N.
func (f *follower) newer(page *client.EventList) bool {
	for _, e := range page.Events {
		var d struct {
			Ref string `json:"ref"`
			Seq int64  `json:"seq"`
		}
		_ = json.Unmarshal(e.Data, &d)
		if (d.Ref == "" || d.Ref == "main") && (d.Seq == 0 || d.Seq > f.st.Applied) {
			return true
		}
	}
	return false
}

// catchUp is the start and reconnect path (4.2 step 3): one page of events
// after A without waiting, then the head, then the whole listing.
func (f *follower) catchUp(ctx context.Context) error {
	f.resetStats()
	page, err := f.c.ListEvents(ctx, client.EventQuery{After: f.st.Cursor, Types: []string{"changeset.merged"}, Prefix: f.prefix})
	if cursorExpired(err) {
		f.warn("events after %d are cleaned up on the server; checking the whole listing", f.st.Cursor)
		f.st.Cursor = restartCursor(err)
		page, err = f.c.ListEvents(ctx, client.EventQuery{After: f.st.Cursor, Types: []string{"changeset.merged"}, Prefix: f.prefix})
	}
	if err != nil {
		return err
	}
	head, err := f.c.HeadSeq(ctx, "main")
	if err != nil {
		return err
	}
	if head < f.st.Applied {
		return localError(apierr.Internal, fmt.Sprintf("main is at %d, behind main@%d already applied to %s; not updating", head, f.st.Applied, f.dir))
	}
	from := f.st.Applied
	if err := f.settle(ctx, head, false); err != nil {
		return err
	}
	if page.NextAfter > f.st.Cursor {
		f.st.Cursor = page.NextAfter
	}
	if err := f.save(); err != nil {
		return err
	}
	if from == 0 {
		return f.emitUpdate("checkout", from)
	}
	return f.emitUpdate("reconnect", from)
}

// update reads the head and applies main@N..main@M as a diff.
func (f *follower) update(ctx context.Context) error {
	f.resetStats()
	head, err := f.c.HeadSeq(ctx, "main")
	if err != nil {
		return err
	}
	from := f.st.Applied
	switch {
	case head < from:
		return localError(apierr.Internal, fmt.Sprintf("main is at %d, behind main@%d already applied to %s; not updating", head, from, f.dir))
	case head == from:
		return nil
	}
	d, err := f.c.Diff(ctx, client.DiffRequest{From: fmt.Sprintf("main@%d", from), To: fmt.Sprintf("main@%d", head), Prefix: f.prefix})
	if err != nil {
		if e, ok := client.AsError(err); ok && e.Status == http.StatusGone {
			// main@N was reclaimed: compare the whole listing instead
			f.warn("main@%d is no longer kept; checking the whole listing", from)
			if err := f.settle(ctx, head, false); err != nil {
				return err
			}
			if err := f.save(); err != nil {
				return err
			}
			return f.emitUpdate("update", from)
		}
		return err
	}
	want, drop := map[string]followFile{}, []string{}
	for _, e := range d.Entries {
		rel, ok := strings.CutPrefix(e.Path, f.prefix)
		if !ok || rel == "" {
			continue
		}
		if err := checkRel(rel); err != nil {
			return err
		}
		if e.NewBlob == nil {
			drop = append(drop, rel)
			continue
		}
		mode := deref(e.NewMode)
		if mode == "" {
			mode = "file"
		}
		ff, ok := entryFile(mode, *e.NewBlob)
		if !ok {
			f.warn("%s has mode %s, which hum follow does not place", e.Path, mode)
			drop = append(drop, rel)
			continue
		}
		want[rel] = ff
	}
	local := map[string]localEntry{}
	for rel := range want {
		if le, ok, err := statLocal(f.dir, rel); err != nil {
			return err
		} else if ok {
			local[rel] = le
		}
	}
	for _, rel := range drop {
		if le, ok, err := statLocal(f.dir, rel); err != nil {
			return err
		} else if ok {
			local[rel] = le
		}
	}
	if err := f.apply(ctx, head, want, drop, local); err != nil {
		return err
	}
	for rel, ff := range want {
		f.st.Files[rel] = ff
	}
	for _, rel := range drop {
		delete(f.st.Files, rel)
	}
	if err := f.settle(ctx, head, true); err != nil {
		return err
	}
	if err := f.save(); err != nil {
		return err
	}
	return f.emitUpdate("update", from)
}

// settle lists main@target, compares it with dir by tree hash and, when
// they differ, makes dir match (warning when afterDiff: a diff was just
// applied and should have been enough). It ends with the tree hashes equal
// or an error, and records target as applied.
func (f *follower) settle(ctx context.Context, target int64, afterDiff bool) error {
	m, err := f.manifest(ctx, target)
	if err != nil {
		return err
	}
	remote := followTreeHash(m)
	for attempt := 0; ; attempt++ {
		local, err := scanLocal(f.dir)
		if err != nil {
			return err
		}
		lh := followTreeHash(localFiles(local))
		if lh == remote {
			f.fixPerms(local)
			f.st.Files, f.st.Applied, f.st.TreeHash, f.st.Pending = m, target, remote, nil
			f.lastVerify = f.a.now()
			return nil
		}
		diffs := treeDiff(m, local)
		if attempt == 2 {
			return localError(apierr.HashMismatch, fmt.Sprintf("%s still differs from main@%d after repair (local %s, main %s): %s",
				f.dir, target, lh, remote, strings.Join(diffs, ", ")))
		}
		if afterDiff || attempt > 0 {
			f.warn("tree hash of %s differs from main@%d at %s; repairing", f.dir, target, strings.Join(diffs, ", "))
			f.stats.Repaired += len(diffs)
		}
		var drop []string
		for rel := range local {
			if _, ok := m[rel]; !ok {
				drop = append(drop, rel)
			}
		}
		sort.Strings(drop)
		if err := f.apply(ctx, target, m, drop, local); err != nil {
			return err
		}
		f.st.Files = m
	}
}

// fixPerms makes managed files read-only again if someone loosened them.
func (f *follower) fixPerms(local map[string]localEntry) {
	for rel, le := range local {
		if le.typ != "file" || le.perm&0o222 == 0 {
			continue
		}
		perm := os.FileMode(0o444)
		if le.mode == "exec" {
			perm = 0o555
		}
		f.warn("%s was writable; made it read-only again", rel)
		_ = os.Chmod(filepath.Join(f.dir, filepath.FromSlash(rel)), perm)
	}
}

// manifest lists the files under the prefix at main@seq, every directory
// paged at that version.
func (f *follower) manifest(ctx context.Context, seq int64) (map[string]followFile, error) {
	ref := fmt.Sprintf("main@%d", seq)
	out := map[string]followFile{}
	queue := []string{f.prefix}
	for len(queue) > 0 {
		dir := queue[0]
		queue = queue[1:]
		cursor := ""
		for {
			tr, err := f.c.Tree(ctx, client.TreeRequest{Path: dir, Ref: ref, Cursor: cursor, Limit: followTreeLimit})
			if err != nil {
				if e, ok := client.AsError(err); ok && e.Code == apierr.NotFound && dir == f.prefix && cursor == "" {
					return out, nil // the prefix has no files at this version
				}
				return nil, err
			}
			for _, e := range tr.Entries {
				p := dir + e.Name
				rel := strings.TrimPrefix(p, f.prefix)
				if err := checkRel(rel); err != nil {
					return nil, err
				}
				switch {
				case e.Type == "dir":
					queue = append(queue, p+"/")
					continue
				case e.Pruned:
					return nil, localError(apierr.VersionPruned, fmt.Sprintf("%s has no content at %s (reclaimed)", p, ref))
				}
				mode := e.Mode
				if mode == "" {
					mode = e.Type
				}
				ff, ok := entryFile(mode, e.Blob)
				if !ok {
					f.warn("%s has mode %s, which hum follow does not place", p, mode)
					continue
				}
				out[rel] = ff
			}
			if tr.NextCursor == nil || *tr.NextCursor == "" {
				break
			}
			cursor = *tr.NextCursor
		}
	}
	return out, nil
}

// followTreeLimit is the page size of GET /tree (tests make it small).
var followTreeLimit = 1000

// entryFile maps a mode to the followFile placed for it; gitlinks are not.
func entryFile(mode, blob string) (followFile, bool) {
	switch mode {
	case "file", "exec":
		return followFile{Type: "file", Mode: mode, Blob: blob}, true
	case "symlink":
		return followFile{Type: "symlink", Mode: "symlink", Blob: blob}, true
	}
	return followFile{}, false
}

// checkRel refuses relative paths that could leave dir.
func checkRel(rel string) error {
	if rel == "" || strings.HasPrefix(rel, "/") || strings.ContainsRune(rel, 0) || strings.Contains(rel, "\\") {
		return localError(apierr.InvalidPath, fmt.Sprintf("refusing path %q from the server", rel))
	}
	for _, seg := range strings.Split(rel, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return localError(apierr.InvalidPath, fmt.Sprintf("refusing path %q from the server", rel))
		}
	}
	return nil
}

// ---------- local side ----------

// tempPrefix starts the names of files hum follow is still writing; they
// never stay after a run and are removed at start (a crash's leftovers).
const tempPrefix = ".hum-tmp-"

// localEntry is a path in dir as found on disk.
type localEntry struct {
	typ  string // file, symlink or other
	mode string // file, exec or symlink; "" for other
	blob string // sha256 of the content, or of a symlink's target
	perm os.FileMode
}

func (l localEntry) file() followFile { return followFile{Type: l.typ, Mode: l.mode, Blob: l.blob} }

// scanLocal reads every file and link under dir (not following links).
func scanLocal(dir string) (map[string]localEntry, error) {
	out := map[string]localEntry{}
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if p == dir || d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil {
			return err
		}
		le, _, err := statLocal(dir, filepath.ToSlash(rel))
		if err != nil {
			return err
		}
		out[filepath.ToSlash(rel)] = le
		return nil
	})
	if err != nil {
		return nil, localError(apierr.Internal, "reading "+dir+": "+err.Error())
	}
	return out, nil
}

// statLocal reads one path; ok is false when nothing is there. A directory
// counts as "other".
func statLocal(dir, rel string) (localEntry, bool, error) {
	p := filepath.Join(dir, filepath.FromSlash(rel))
	fi, err := os.Lstat(p)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return localEntry{}, false, nil
	}
	if err != nil {
		return localEntry{}, false, localError(apierr.Internal, err.Error())
	}
	switch {
	case fi.IsDir():
		// not a file; place removes it if it is empty, scanLocal skips it
		return localEntry{}, false, nil
	case fi.Mode().IsRegular():
		h, err := hashFile(p)
		if err != nil {
			return localEntry{}, false, localError(apierr.Internal, err.Error())
		}
		mode := "file"
		if fi.Mode().Perm()&0o111 != 0 {
			mode = "exec"
		}
		return localEntry{typ: "file", mode: mode, blob: h, perm: fi.Mode().Perm()}, true, nil
	case fi.Mode()&os.ModeSymlink != 0:
		target, err := os.Readlink(p)
		if err != nil {
			return localEntry{}, false, localError(apierr.Internal, err.Error())
		}
		return localEntry{typ: "symlink", mode: "symlink", blob: blobOf([]byte(target))}, true, nil
	}
	return localEntry{typ: "other"}, true, nil
}

func hashFile(p string) (string, error) {
	fh, err := os.Open(p)
	if err != nil {
		return "", err
	}
	defer fh.Close()
	h := sha256.New()
	if _, err := io.Copy(h, fh); err != nil {
		return "", err
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil)), nil
}

func blobOf(b []byte) string {
	s := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(s[:])
}

func localFiles(local map[string]localEntry) map[string]followFile {
	out := make(map[string]followFile, len(local))
	for rel, le := range local {
		out[rel] = le.file()
	}
	return out
}

// followTreeHash is the tree hash of proposal #180 section 4.4 / 8: the
// visible files and links only (no empty directories), sorted by the UTF-8
// bytes of their path relative to the prefix; per entry the path, type
// (file|symlink), mode (file|exec|symlink) and content hash
// ("sha256:<hex>"; for a link, of its target), each written as an 8-byte
// big-endian length and the bytes; SHA-256 of it all. The local read-only
// bits do not count; any x bit makes a file exec.
func followTreeHash(files map[string]followFile) string {
	keys := make([]string, 0, len(files))
	for k := range files {
		keys = append(keys, k)
	}
	sort.Strings(keys) // byte order
	h := sha256.New()
	for _, k := range keys {
		e := files[k]
		for _, field := range []string{k, e.Type, e.Mode, e.Blob} {
			writeField(h, field)
		}
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil))
}

func writeField(h hash.Hash, s string) {
	var n [8]byte
	binary.BigEndian.PutUint64(n[:], uint64(len(s)))
	h.Write(n[:])
	h.Write([]byte(s))
}

// treeDiff names the paths where dir and the listing differ.
func treeDiff(m map[string]followFile, local map[string]localEntry) []string {
	var out []string
	for rel, want := range m {
		le, ok := local[rel]
		switch {
		case !ok:
			out = append(out, rel+" (missing)")
		case le.file() != want:
			out = append(out, rel+" (changed)")
		}
	}
	for rel := range local {
		if _, ok := m[rel]; !ok {
			out = append(out, rel+" (extra)")
		}
	}
	sort.Strings(out)
	if len(out) > 20 {
		out = append(out[:20], fmt.Sprintf("and %d more", len(out)-20))
	}
	return out
}

// cleanTemps removes leftovers of an interrupted write.
func (f *follower) cleanTemps() error {
	err := filepath.WalkDir(f.dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() && strings.HasPrefix(d.Name(), tempPrefix) {
			return os.Remove(p)
		}
		return nil
	})
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return localError(apierr.Internal, "cleaning "+f.dir+": "+err.Error())
	}
	return nil
}

// ---------- applying ----------

// apply makes each path of want hold its file and removes the paths of
// drop. local is what is on disk now for those paths. Nothing is changed
// when a path hum did not write is in the way.
func (f *follower) apply(ctx context.Context, target int64, want map[string]followFile, drop []string, local map[string]localEntry) error {
	pending := map[string]bool{}
	if f.st.Pending != nil {
		for _, p := range f.st.Pending.Paths {
			pending[p] = true
		}
	}
	managed := func(rel string) bool {
		_, ok := f.st.Files[rel]
		return ok || pending[rel]
	}

	var conflicts []string
	var writes, chmods []string
	dropSet := map[string]bool{}
	for _, rel := range drop {
		dropSet[rel] = true
	}
	for rel, w := range want {
		le, ok := local[rel]
		if ok && le.typ == w.Type && le.blob == w.Blob {
			if le.mode != w.Mode {
				if rec, had := f.st.Files[rel]; had && rec != le.file() {
					f.warn("%s was changed locally (mode %s); reset to %s as on main@%d", rel, le.mode, w.Mode, target)
				}
				chmods = append(chmods, rel)
			}
			continue
		}
		if ok && !managed(rel) {
			conflicts = append(conflicts, rel)
			continue
		}
		if ok {
			if rec, had := f.st.Files[rel]; had && rec != le.file() {
				f.warn("%s was changed locally; replaced with main@%d", rel, target)
			}
		}
		writes = append(writes, rel)
	}
	for _, rel := range drop {
		le, ok := local[rel]
		if !ok {
			continue
		}
		if !managed(rel) {
			conflicts = append(conflicts, rel)
			continue
		}
		if rec, had := f.st.Files[rel]; had && rec != le.file() {
			f.warn("%s was changed locally; removed, as on main@%d", rel, target)
		}
	}
	if len(conflicts) > 0 {
		sort.Strings(conflicts)
		return localError(apierr.InvalidArgument,
			fmt.Sprintf("%s has paths hum follow did not write, in the way of main@%d: %s; move them out of the directory",
				f.dir, target, strings.Join(conflicts, ", ")))
	}
	sort.Strings(writes)
	sort.Strings(chmods)

	// Remember the batch before the first write.
	plan := append(append(append([]string(nil), writes...), chmods...), drop...)
	if len(plan) == 0 {
		return nil
	}
	f.st.Pending = &followPending{Target: target, Paths: plan}
	if err := f.save(); err != nil {
		return err
	}

	// Bytes already on disk that the writes can reuse: files that stay,
	// checked again when copied. Files about to go are moved aside first.
	writeSet := map[string]bool{}
	for _, rel := range writes {
		writeSet[rel] = true
	}
	sources := map[string]string{} // blob -> absolute path
	addSource := func(rel, blob string) {
		if _, ok := sources[blob]; !ok && !writeSet[rel] && !dropSet[rel] {
			sources[blob] = filepath.Join(f.dir, filepath.FromSlash(rel))
		}
	}
	for rel, le := range local {
		addSource(rel, le.blob)
	}
	for rel, rec := range f.st.Files {
		addSource(rel, rec.Blob)
	}
	needed := map[string]bool{}
	for _, rel := range writes {
		needed[want[rel].Blob] = true
	}
	var stashes []string
	defer func() {
		for _, s := range stashes {
			_ = os.Remove(s)
		}
	}()
	for _, rel := range drop {
		le, ok := local[rel]
		if !ok || le.typ != "file" || !needed[le.blob] || sources[le.blob] != "" {
			continue
		}
		stash := filepath.Join(f.dir, tempPrefix+"keep-"+randHex())
		if err := os.Rename(filepath.Join(f.dir, filepath.FromSlash(rel)), stash); err == nil {
			stashes = append(stashes, stash)
			sources[le.blob] = stash
		}
	}

	for _, rel := range drop {
		if _, ok := local[rel]; !ok {
			continue
		}
		p := filepath.Join(f.dir, filepath.FromSlash(rel))
		if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return localError(apierr.Internal, err.Error())
		}
		f.stats.Removed++
		f.removeEmptyParents(rel)
	}

	for _, rel := range chmods {
		if err := os.Chmod(filepath.Join(f.dir, filepath.FromSlash(rel)), permFor(want[rel].Mode)); err != nil {
			return localError(apierr.Internal, err.Error())
		}
		f.stats.Chmod++
	}

	// Group the writes by blob: each missing blob is fetched once.
	byBlob := map[string][]string{}
	var blobs []string
	for _, rel := range writes {
		b := want[rel].Blob
		if _, ok := byBlob[b]; !ok {
			blobs = append(blobs, b)
		}
		byBlob[b] = append(byBlob[b], rel)
	}
	var fetch []string // blobs to download, by their first path
	for _, b := range blobs {
		rels := byBlob[b]
		if src := sources[b]; src != "" {
			if err := f.copyLocal(src, rels[0], want[rels[0]]); err == nil {
				f.stats.Reused++
				if err := f.fanOut(rels, want); err != nil {
					return err
				}
				continue
			}
		}
		fetch = append(fetch, b)
	}
	for i := 0; i < len(fetch); i += 100 {
		batch := fetch[i:min(i+100, len(fetch))]
		if err := f.download(ctx, target, batch, byBlob, want); err != nil {
			return err
		}
	}
	return nil
}

// fanOut copies the first written path of rels to the others.
func (f *follower) fanOut(rels []string, want map[string]followFile) error {
	first := filepath.Join(f.dir, filepath.FromSlash(rels[0]))
	for _, rel := range rels[1:] {
		if err := f.copyLocal(first, rel, want[rel]); err != nil {
			return err
		}
		f.stats.Reused++
	}
	return nil
}

// copyLocal places want at rel from the bytes of src, checking their hash.
func (f *follower) copyLocal(src, rel string, want followFile) error {
	if want.Type == "symlink" {
		fi, err := os.Lstat(src)
		if err != nil {
			return err
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			target, err := os.Readlink(src)
			if err != nil {
				return err
			}
			return f.place(rel, want, strings.NewReader(target))
		}
	}
	if fi, err := os.Lstat(src); err != nil || !fi.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file", src)
	}
	fh, err := os.Open(src)
	if err != nil {
		return err
	}
	defer fh.Close()
	return f.place(rel, want, fh)
}

// download fetches blobs (by their first path) at main@target in one batch
// read and places every path of each.
func (f *follower) download(ctx context.Context, target int64, blobs []string, byBlob map[string][]string, want map[string]followFile) error {
	ref := fmt.Sprintf("main@%d", target)
	hints := false
	req := client.BatchGetRequest{Ref: ref, Hints: &hints}
	for _, b := range blobs {
		req.Files = append(req.Files, client.BatchFile{Path: f.prefix + byBlob[b][0]})
	}
	res, err := f.c.BatchGetFiles(ctx, req)
	if err != nil {
		return err
	}
	if len(res.Files) != len(blobs) {
		return localError(apierr.Internal, fmt.Sprintf("batch read of %d files returned %d", len(blobs), len(res.Files)))
	}
	for i, fr := range res.Files {
		b := blobs[i]
		rels := byBlob[b]
		if err := f.fetchOne(ctx, ref, fr, rels[0], want[rels[0]]); err != nil {
			return err
		}
		f.stats.Downloaded++
		if err := f.fanOut(rels, want); err != nil {
			return err
		}
	}
	return nil
}

// fetchOne places one file read in a batch: inline bytes, or its signed
// URL, asking again for a fresh URL when one has expired.
func (f *follower) fetchOne(ctx context.Context, ref string, fr client.FileResult, rel string, want followFile) error {
	for attempt := 0; ; attempt++ {
		switch {
		case !fr.Exists:
			return localError(apierr.NotFound, fmt.Sprintf("%s is listed at %s but reads as missing", fr.Path, ref))
		case fr.Error != "":
			return localError(apierr.Code(fr.Error), fmt.Sprintf("%s at %s: %s", fr.Path, ref, fr.Error))
		case fr.Blob != "" && fr.Blob != want.Blob:
			return localError(apierr.HashMismatch, fmt.Sprintf("%s at %s is %s, the listing said %s", fr.Path, ref, fr.Blob, want.Blob))
		}
		if data, ok, err := client.FileBytes(fr); err != nil {
			return localError(apierr.Internal, err.Error())
		} else if ok {
			return f.place(rel, want, strings.NewReader(string(data)))
		}
		if fr.DownloadURL == "" {
			return localError(apierr.Internal, fmt.Sprintf("%s at %s came back with neither content nor download_url", fr.Path, ref))
		}
		body, err := f.c.OpenDownload(ctx, fr.DownloadURL)
		if err == nil {
			err = f.place(rel, want, body)
			body.Close()
			if err == nil {
				return nil
			}
		}
		if attempt >= 2 || ctx.Err() != nil {
			return err
		}
		// most likely the 5-minute URL expired: ask for this file again
		hints := false
		res, rerr := f.c.BatchGetFiles(ctx, client.BatchGetRequest{Ref: ref, Hints: &hints,
			Files: []client.BatchFile{{Path: fr.Path}}})
		if rerr != nil {
			return rerr
		}
		if len(res.Files) != 1 {
			return localError(apierr.Internal, "batch read of 1 file returned "+fmt.Sprint(len(res.Files)))
		}
		fr = res.Files[0]
	}
}

// place writes rel from r: a temporary name in the same directory, hash
// checked, read-only, then renamed over whatever hum had there.
func (f *follower) place(rel string, want followFile, r io.Reader) error {
	p := filepath.Join(f.dir, filepath.FromSlash(rel))
	if err := f.makeParents(rel); err != nil {
		return err
	}
	tmp := filepath.Join(filepath.Dir(p), tempPrefix+randHex())
	if want.Type == "symlink" {
		b, err := io.ReadAll(io.LimitReader(r, 4097))
		if err != nil {
			return err
		}
		if got := blobOf(b); got != want.Blob {
			return localError(apierr.HashMismatch, fmt.Sprintf("%s: link target hashes to %s, want %s", rel, got, want.Blob))
		}
		target := string(b)
		if !linkStaysInside(rel, target) {
			return localError(apierr.InvalidPath,
				fmt.Sprintf("%s is a link to %q, outside the followed directory; hum follow does not place it", rel, target))
		}
		if err := os.Symlink(target, tmp); err != nil {
			return localError(apierr.Internal, err.Error())
		}
	} else {
		fh, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			return localError(apierr.Internal, err.Error())
		}
		h := sha256.New()
		_, err = io.Copy(io.MultiWriter(fh, h), r)
		if err == nil {
			err = fh.Sync()
		}
		if cerr := fh.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			os.Remove(tmp)
			return err
		}
		if got := "sha256:" + hex.EncodeToString(h.Sum(nil)); got != want.Blob {
			os.Remove(tmp)
			return localError(apierr.HashMismatch, fmt.Sprintf("%s: content hashes to %s, want %s", rel, got, want.Blob))
		}
		if err := os.Chmod(tmp, permFor(want.Mode)); err != nil {
			os.Remove(tmp)
			return localError(apierr.Internal, err.Error())
		}
	}
	// an empty directory left where a file now goes (dir -> file)
	if fi, err := os.Lstat(p); err == nil && fi.IsDir() {
		if err := os.Remove(p); err != nil {
			os.Remove(tmp)
			return localError(apierr.InvalidArgument, fmt.Sprintf("%s is a directory with other files in it; main@ has a file there", rel))
		}
	}
	if err := os.Rename(tmp, p); err != nil {
		os.Remove(tmp)
		return localError(apierr.Internal, err.Error())
	}
	return nil
}

// makeParents creates rel's parent directories, refusing to go through a
// link or a file (a stale file of hum's in the way is removed).
func (f *follower) makeParents(rel string) error {
	segs := strings.Split(rel, "/")
	cur := f.dir
	for i, seg := range segs[:len(segs)-1] {
		cur = filepath.Join(cur, seg)
		fi, err := os.Lstat(cur)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			if err := os.Mkdir(cur, 0o755); err != nil {
				return localError(apierr.Internal, err.Error())
			}
			continue
		case err != nil:
			return localError(apierr.Internal, err.Error())
		case fi.IsDir():
			continue
		}
		sub := strings.Join(segs[:i+1], "/")
		if _, ok := f.st.Files[sub]; !ok {
			return localError(apierr.InvalidArgument, fmt.Sprintf("%s is in the way of %s and hum follow did not write it", sub, rel))
		}
		if err := os.Remove(cur); err != nil {
			return localError(apierr.Internal, err.Error())
		}
		if err := os.Mkdir(cur, 0o755); err != nil {
			return localError(apierr.Internal, err.Error())
		}
	}
	return nil
}

// removeEmptyParents removes rel's parent directories that became empty.
func (f *follower) removeEmptyParents(rel string) {
	for d := path.Dir(rel); d != "." && d != "/"; d = path.Dir(d) {
		if os.Remove(filepath.Join(f.dir, filepath.FromSlash(d))) != nil {
			return
		}
	}
}

// linkStaysInside reports whether a link at rel to target resolves inside
// the followed directory.
func linkStaysInside(rel, target string) bool {
	if target == "" || strings.HasPrefix(target, "/") {
		return false
	}
	j := path.Join(path.Dir(rel), target)
	return j != ".." && !strings.HasPrefix(j, "../")
}

func permFor(mode string) os.FileMode {
	if mode == "exec" {
		return 0o555
	}
	return 0o444
}

func randHex() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// ---------- errors and output ----------

// retryable reports whether the loop should reconnect rather than stop.
func retryable(err error) bool {
	e, ok := client.AsError(err)
	if !ok {
		return false
	}
	if e.Local && e.Code == apierr.Unavailable {
		return true
	}
	if e.Retryable {
		return true
	}
	return e.Status == http.StatusTooManyRequests || e.Status == http.StatusServiceUnavailable ||
		e.Status == http.StatusBadGateway || e.Status == http.StatusGatewayTimeout
}

// cursorExpired reports whether GET /events refused the cursor because the
// events after it are cleaned up: HTTP 410, whatever the code (the
// contract has none for it yet; proposal #180 section 8).
func cursorExpired(err error) bool {
	e, ok := client.AsError(err)
	return ok && e.Status == http.StatusGone
}

// restartCursor is where to read events again after an expired cursor:
// details.next_after when the server gives one, else from the start.
func restartCursor(err error) int64 {
	e, _ := client.AsError(err)
	var d struct {
		NextAfter int64 `json:"next_after"`
	}
	if e != nil {
		_ = json.Unmarshal(e.Details, &d)
	}
	return d.NextAfter
}

// followReport is one line of output per applied update, or the summary of
// --once.
type followReport struct {
	Event    string `json:"event"` // checkout, reconnect, update or caught up
	Prefix   string `json:"prefix"`
	Dir      string `json:"dir"`
	From     int64  `json:"from_seq"`
	Applied  int64  `json:"applied_seq"`
	Cursor   int64  `json:"cursor"`
	TreeHash string `json:"tree_hash"`
	Files    int    `json:"files"`
	followStats
}

func (f *follower) report(event string, from int64) followReport {
	st := f.stats
	if st.Warnings == nil {
		st.Warnings = []string{}
	}
	return followReport{Event: event, Prefix: f.prefix, Dir: f.dir, From: from, Applied: f.st.Applied,
		Cursor: f.st.Cursor, TreeHash: f.st.TreeHash, Files: len(f.st.Files), followStats: st}
}

// emitUpdate prints one line for an update while following (none when a
// periodic check found nothing to do); --once prints a summary at the end
// instead.
func (f *follower) emitUpdate(event string, from int64) error {
	if f.once {
		return nil
	}
	st := f.stats
	if event == "reconnect" && from == f.st.Applied && st.Downloaded+st.Reused+st.Removed+st.Chmod+st.Repaired == 0 && len(st.Warnings) == 0 {
		return nil
	}
	return f.printReport(f.report(event, from), true)
}

// print prints the --once summary.
func (f *follower) print(event string) error {
	return f.printReport(f.report(event, f.startSeq), false)
}

func (f *follower) printReport(r followReport, line bool) error {
	if f.human {
		fmt.Fprintf(f.a.stdout, "%s: %s at main@%d (from %d): %d downloaded, %d reused, %d removed, %d chmod; tree %s\n",
			r.Event, r.Dir, r.Applied, r.From, r.Downloaded, r.Reused, r.Removed, r.Chmod, r.TreeHash)
		return nil
	}
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	if line {
		_, err = fmt.Fprintf(f.a.stdout, "%s\n", b)
		return err
	}
	return f.a.emit(b)
}
