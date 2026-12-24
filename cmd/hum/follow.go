package main

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"golang.org/x/text/unicode/norm"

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
//     only changed content is fetched. Each apply ends with a check of the
//     paths it touched (proposal 4.4); a difference is repaired with a
//     warning. The whole listing and tree hash (followTreeHash) are compared
//     on start, on reconnect and every --verify-every.
//   - A cursor the server answers 410 for (cleaned-up events) falls back to
//     the whole listing.
//   - Files are written to a temporary name next to their place, checked
//     against their blob hash, made read-only (0444, or 0555 for exec) and
//     renamed into place. A local change to a file hum wrote is reported and
//     replaced by main's; a file hum did not write stops the run.
//   - The paths of a batch are saved (Pending) before its first write. A
//     run that stops halfway leaves them; the next run keeps them as hum's
//     until a run finishes, also when it stops too (carryPending).
//   - Links are placed only when they resolve inside dir through the links
//     of main (4.3); paths that are one name on a case- or
//     normalization-insensitive file system stop the run (5).
//   - A file the server cannot give now (VERSION_PRUNED and the like) is
//     skipped and reported; no key or no access stops the run.
func (a *app) follow(ctx context.Context, cmd string, args []string) error {
	fs, g := a.flags(cmd)
	statePath := fs.String("state", "", "state file (default: follow/<hash of dir>.json next to the config file); must be outside dir")
	once := fs.Bool("once", false, "bring dir up to the head of main, print one summary and exit")
	wait := fs.Int("wait", 30, "seconds each GET /events waits for news (1-60)")
	verifyEvery := fs.Duration("verify-every", 10*time.Minute, "also compare the whole listing this often (0: only on start and reconnect); updates check only the paths they touch")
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
	if *verifyEvery < 0 {
		return usagef(cmd, "--verify-every must not be negative")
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
		wait: *wait, verifyEvery: *verifyEvery, once: *once, token: randHex(),
		sizes: map[string]int64{}, skipped: map[string]string{}}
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
	// TempTokens are the tokens of temporary names runs may have left
	// (tempPrefix); recorded before the first temporary file of a run.
	TempTokens []string `json:"temp_tokens,omitempty"`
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

	// token is in the names of this run's temporary files.
	token string
	// folds caches whether dir's file system folds names (probeFolding).
	folds *bool
	// sizes holds the sizes listings gave per blob, to limit downloads.
	sizes map[string]int64
	// skipped holds the paths left out of the current update, and why.
	skipped map[string]string
}

// resetStats starts the counts of a new update.
func (f *follower) resetStats() {
	if !f.once {
		f.stats = followStats{}
	}
	f.skipped = map[string]string{}
}

type followStats struct {
	Downloaded int      `json:"downloaded"` // files whose bytes came from the server
	Reused     int      `json:"reused"`     // files copied from bytes already on disk
	Removed    int      `json:"removed"`
	Chmod      int      `json:"chmod"`
	Repaired   int      `json:"repaired"` // paths fixed by the check after a diff
	Skipped    []string `json:"skipped"`  // paths the server could not give now; tried again later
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
	expiredAt := int64(-1) // the cursor of the last 410, if the last answer was one
	for {
		page, err := f.c.ListEvents(ctx, client.EventQuery{After: f.st.Cursor, Types: []string{"changeset.merged"}, Prefix: f.prefix})
		if err != nil {
			if cursorExpired(err) {
				if expiredAt == f.st.Cursor {
					return localError(apierr.Internal, fmt.Sprintf("GET /events answers 410 for cursor %d twice in a row; not looping", f.st.Cursor))
				}
				expiredAt = f.st.Cursor
				f.st.Cursor = restartCursor(err)
				continue
			}
			return err
		}
		expiredAt = -1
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
	if err := f.settle(ctx, head); err != nil {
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
			if err := f.settle(ctx, head); err != nil {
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
		if err := followCheckRel(rel); err != nil {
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
	final := make(map[string]followFile, len(f.st.Files)+len(want))
	for rel, ff := range f.st.Files {
		final[rel] = ff
	}
	for rel, ff := range want {
		final[rel] = ff
	}
	for _, rel := range drop {
		delete(final, rel)
	}
	if err := f.applyPaths(ctx, head, final, want, drop); err != nil {
		return err
	}
	f.recordFiles(final)
	if err := f.checkTouched(ctx, head, final, want, drop); err != nil {
		return err
	}
	f.recordFiles(final)
	f.st.Applied, f.st.TreeHash = head, followTreeHash(final)
	f.donePending()
	if err := f.save(); err != nil {
		return err
	}
	return f.emitUpdate("update", from)
}

// applyPaths reads what is on disk at the paths of want and drop and
// applies them. A parent swapped for a link stops a removal; for a write,
// makeParents decides (a link hum placed is replaced, another stops).
func (f *follower) applyPaths(ctx context.Context, target int64, final, want map[string]followFile, drop []string) error {
	local := map[string]localEntry{}
	var pl *errParentLink
	for rel := range want {
		le, ok, err := statLocal(f.dir, rel)
		switch {
		case errors.As(err, &pl):
		case err != nil:
			return err
		case ok:
			local[rel] = le
		}
	}
	for _, rel := range drop {
		le, ok, err := statLocal(f.dir, rel)
		switch {
		case errors.As(err, &pl):
			return localError(apierr.InvalidArgument, "removing "+err.Error())
		case err != nil:
			return err
		case ok:
			local[rel] = le
		}
	}
	return f.apply(ctx, target, final, want, drop, local)
}

// checkTouched is the check after a diff (proposal 4.4): only the paths
// the diff wrote or removed are read again; one that differs from main is
// repaired with a warning. The rest of dir waits for the next full check.
func (f *follower) checkTouched(ctx context.Context, target int64, final, want map[string]followFile, drop []string) error {
	for attempt := 0; ; attempt++ {
		var diffs []string
		w2 := map[string]followFile{}
		var d2 []string
		for rel, ff := range want {
			if _, skipped := f.skipped[rel]; skipped {
				continue
			}
			le, ok, err := statLocal(f.dir, rel)
			if err != nil {
				return err
			}
			switch {
			case !ok:
				diffs = append(diffs, rel+" (missing)")
			case le.file() != ff:
				diffs = append(diffs, rel+" (changed)")
			default:
				continue
			}
			w2[rel] = ff
		}
		for _, rel := range drop {
			if _, ok, err := statLocal(f.dir, rel); err != nil {
				return err
			} else if ok {
				diffs = append(diffs, rel+" (extra)")
				d2 = append(d2, rel)
			}
		}
		if len(diffs) == 0 {
			return nil
		}
		sort.Strings(diffs)
		if attempt == 2 {
			return localError(apierr.HashMismatch, fmt.Sprintf("%s still differs from main@%d after repair: %s",
				f.dir, target, strings.Join(diffs, ", ")))
		}
		f.warn("%s differs from main@%d after the diff at %s; repairing", f.dir, target, strings.Join(diffs, ", "))
		f.stats.Repaired += len(diffs)
		if err := f.applyPaths(ctx, target, final, w2, d2); err != nil {
			return err
		}
	}
}

// recordFiles makes m the record of what hum wrote, except that a path
// skipped in this update keeps its old record (or none): the next full
// check fetches it again.
func (f *follower) recordFiles(m map[string]followFile) {
	files := make(map[string]followFile, len(m))
	for rel, ff := range m {
		files[rel] = ff
	}
	for rel := range f.skipped {
		if old, ok := f.st.Files[rel]; ok {
			files[rel] = old
		} else {
			delete(files, rel)
		}
	}
	f.st.Files = files
}

// withoutSkipped is m without the paths skipped in this update.
func (f *follower) withoutSkipped(m map[string]followFile) map[string]followFile {
	if len(f.skipped) == 0 {
		return m
	}
	out := make(map[string]followFile, len(m))
	for rel, ff := range m {
		if _, ok := f.skipped[rel]; !ok {
			out[rel] = ff
		}
	}
	return out
}

// settle lists main@target, compares it with dir by tree hash and, when
// they differ, makes dir match (warning when a first repair was not
// enough). It ends with the tree hashes equal
// (leaving out files skipped in this update) or an error, and records
// target as applied. This is the full check of start, reconnect and
// --verify-every.
func (f *follower) settle(ctx context.Context, target int64) error {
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
		mm := f.withoutSkipped(m)
		lm := localFiles(local)
		for rel := range f.skipped {
			delete(lm, rel)
		}
		lh := followTreeHash(lm)
		if lh == followTreeHash(mm) {
			f.fixPerms(local)
			f.recordFiles(m)
			f.st.Applied, f.st.TreeHash = target, remote
			f.donePending()
			f.lastVerify = f.a.now()
			return nil
		}
		diffs := treeDiff(mm, local)
		if attempt == 2 {
			return localError(apierr.HashMismatch, fmt.Sprintf("%s still differs from main@%d after repair (local %s, main %s): %s",
				f.dir, target, lh, remote, strings.Join(diffs, ", ")))
		}
		if attempt > 0 {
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
		if err := f.apply(ctx, target, m, mm, drop, local); err != nil {
			return err
		}
		f.recordFiles(m)
	}
}

// treeHashV1 is the version marker that starts every hum-tree-v1 tree hash.
// A change to anything below (fields, their encoding, the order) gets a new
// marker, so hashes of different versions never compare equal.
const treeHashV1 = "hum-tree-v1"

// Type codes of hum-tree-v1, the second field of an entry. Only these three
// exist: the local read-only bits are not part of the type, and any x bit
// makes a file exec. The strings are the API's mode names.
const (
	treeTypeFile    = "file"    // regular file without an x bit
	treeTypeExec    = "exec"    // regular file with an x bit
	treeTypeSymlink = "symlink" // symbolic link; its content is the target string
)

// followTreeHash is the tree hash of proposal #180 section 4.4 / 8, format
// hum-tree-v1 (agreed in #180; testdata/treehash-v1.json pins it):
//
//  1. Write the marker "hum-tree-v1" as a field.
//  2. Each visible file and link (no empty directories; entries skipped as
//     pruned or otherwise unavailable are left out by the caller) is three
//     fields: its path relative to the prefix in Unicode NFC, its type code
//     (treeTypeFile, treeTypeExec or treeTypeSymlink) and the 32 raw bytes
//     of the SHA-256 of its content (for a link, of the target string).
//  3. Entries go in the order of the UTF-8 bytes of their NFC path.
//
// A field is an 8-byte big-endian length followed by the bytes. The result
// is "sha256:" and the hex SHA-256 of all of it.
func followTreeHash(files map[string]followFile) string {
	type entry struct{ path, key string }
	entries := make([]entry, 0, len(files))
	for k := range files {
		entries = append(entries, entry{norm.NFC.String(k), k})
	}
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].path != entries[j].path {
			return entries[i].path < entries[j].path // byte order
		}
		return entries[i].key < entries[j].key // two spellings of one name: keep it deterministic
	})
	h := sha256.New()
	writeField(h, []byte(treeHashV1))
	for _, e := range entries {
		ff := files[e.key]
		writeField(h, []byte(e.path))
		writeField(h, []byte(treeType(ff)))
		writeField(h, blobDigest(ff.Blob))
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil))
}

// treeType is the hum-tree-v1 type code of f.
func treeType(f followFile) string {
	switch {
	case f.Type == "symlink" || f.Mode == "symlink":
		return treeTypeSymlink
	case f.Mode == "exec":
		return treeTypeExec
	}
	return treeTypeFile
}

// blobDigest is the raw SHA-256 in a "sha256:<hex>" blob id. An id that is
// not one is written as its own bytes, so it still changes the hash (and
// never equals a well-formed digest of the same content).
func blobDigest(blob string) []byte {
	if s, ok := strings.CutPrefix(blob, "sha256:"); ok && len(s) == 2*sha256.Size && strings.ToLower(s) == s {
		if b, err := hex.DecodeString(s); err == nil {
			return b
		}
	}
	return []byte(blob)
}

func writeField(h hash.Hash, b []byte) {
	var n [8]byte
	binary.BigEndian.PutUint64(n[:], uint64(len(b)))
	h.Write(n[:])
	h.Write(b)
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
				if err := followCheckRel(rel); err != nil {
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
				if e.Size > 0 {
					f.sizes[e.Blob] = e.Size
				}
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

// followCheckRel refuses relative paths that could leave dir.
func followCheckRel(rel string) error {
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
	if st.Skipped == nil {
		st.Skipped = []string{}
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
