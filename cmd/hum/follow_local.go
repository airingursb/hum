package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"syscall"

	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/client"
)

// ---------- local side ----------

// tempPrefix starts the names of files hum follow is still writing. Each
// run picks a random token and records it in the state file before its
// first temporary file; temporary names are tempPrefix+token+"-"+random. A
// start removes only files carrying a recorded token (a crash's leftovers),
// never a file of main that merely starts with tempPrefix.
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
		// WalkDir does not go through links, so no parent of p is one
		le, _, err := statPath(p)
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

// errParentLink is a path whose parent directory is a link on disk: hum
// follow never reads, writes or removes through one.
type errParentLink struct{ rel, parent string }

func (e *errParentLink) Error() string {
	return fmt.Sprintf("%s: %s is a link, not a directory; hum follow does not go through it", e.rel, e.parent)
}

// checkParents walks rel's parents with Lstat. It returns an *errParentLink
// when one is a link; present is false when one is missing or not a
// directory (so rel cannot be there either).
func checkParents(dir, rel string) (present bool, err error) {
	segs := strings.Split(rel, "/")
	cur := dir
	for i, seg := range segs[:len(segs)-1] {
		cur = filepath.Join(cur, seg)
		fi, err := os.Lstat(cur)
		switch {
		case errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR):
			return false, nil
		case err != nil:
			return false, localError(apierr.Internal, err.Error())
		case fi.Mode()&os.ModeSymlink != 0:
			return false, &errParentLink{rel: rel, parent: strings.Join(segs[:i+1], "/")}
		case !fi.IsDir():
			return false, nil
		}
	}
	return true, nil
}

// statLocal reads one path; ok is false when nothing is there. A directory
// counts as nothing (place removes it if it is empty, scanLocal skips it).
// A parent that is a link gives an *errParentLink.
func statLocal(dir, rel string) (localEntry, bool, error) {
	if present, err := checkParents(dir, rel); err != nil || !present {
		return localEntry{}, false, err
	}
	return statPath(filepath.Join(dir, filepath.FromSlash(rel)))
}

// statPath reads p, whose parents the caller has checked.
func statPath(p string) (localEntry, bool, error) {
	fi, err := os.Lstat(p)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return localEntry{}, false, nil
	}
	if err != nil {
		return localEntry{}, false, localError(apierr.Internal, err.Error())
	}
	switch {
	case fi.IsDir():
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

// tempName is a new temporary name in directory d.
func (f *follower) tempName(d, kind string) string {
	return filepath.Join(d, tempPrefix+f.token+"-"+kind+randHex())
}

// recordToken adds this run's temporary-name token to the state (saved by
// the caller before the first temporary file).
func (f *follower) recordToken() {
	for _, t := range f.st.TempTokens {
		if t == f.token {
			return
		}
	}
	f.st.TempTokens = append(f.st.TempTokens, f.token)
}

// cleanTemps removes leftovers of an interrupted write: files and links
// named with a token the state file recorded, and nothing else.
func (f *follower) cleanTemps() error {
	if len(f.st.TempTokens) == 0 {
		return nil
	}
	var prefixes []string
	for _, t := range f.st.TempTokens {
		if t != "" {
			prefixes = append(prefixes, tempPrefix+t+"-")
		}
	}
	err := filepath.WalkDir(f.dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || !(d.Type().IsRegular() || d.Type()&fs.ModeSymlink != 0) {
			return nil
		}
		for _, pre := range prefixes {
			if strings.HasPrefix(d.Name(), pre) {
				return os.Remove(p)
			}
		}
		return nil
	})
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return localError(apierr.Internal, "cleaning "+f.dir+": "+err.Error())
	}
	f.st.TempTokens = nil
	return nil
}

// ---------- names that are one name on disk ----------

// foldName is NFC(casefold(NFC(name))), as the server folds names (6.2).
func foldName(caser cases.Caser, s string) string {
	return norm.NFC.String(caser.String(norm.NFC.String(s)))
}

// nameCollisions returns pairs of paths of m (or of their directories) that
// differ but fold to the same name: one name on a file system that ignores
// case or Unicode normalization.
func nameCollisions(m map[string]followFile) [][2]string {
	caser := cases.Fold()
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	seen := map[string]string{}
	found := map[[2]string]bool{}
	var out [][2]string
	for _, rel := range keys {
		segs := strings.Split(rel, "/")
		for i := range segs {
			p := strings.Join(segs[:i+1], "/")
			k := foldName(caser, p)
			prev, ok := seen[k]
			if !ok {
				seen[k] = p
				continue
			}
			if prev != p && !found[[2]string{prev, p}] {
				found[[2]string{prev, p}] = true
				out = append(out, [2]string{prev, p})
			}
		}
	}
	return out
}

// followNamesFold reports whether dir's file system treats names that
// differ in case or Unicode normalization as one. Tests replace it.
var followNamesFold = func(f *follower) (bool, error) { return f.probeFolding() }

// probeFolding creates a temporary file in dir and looks it up under a
// name that differs only in case, then only in normalization.
func (f *follower) probeFolding() (bool, error) {
	if f.folds != nil {
		return *f.folds, nil
	}
	f.recordToken()
	if err := f.save(); err != nil {
		return false, err
	}
	base := f.tempName(f.dir, "probe-")
	name := base + "aZé" // é precomposed (NFC)
	fh, err := os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return false, localError(apierr.Internal, err.Error())
	}
	fh.Close()
	defer os.Remove(name)
	folds := false
	for _, alt := range []string{base + "Azé", base + "aZé"} {
		if _, err := os.Lstat(alt); err == nil {
			folds = true
		}
	}
	f.folds = &folds
	return folds, nil
}

// checkNames refuses a tree with two paths that would be one name on this
// file system, before anything is written: hum follow could place only one
// of them and would repair the other forever.
func (f *follower) checkNames(target int64, final map[string]followFile) error {
	pairs := nameCollisions(final)
	if len(pairs) == 0 {
		return nil
	}
	folds, err := followNamesFold(f)
	if err != nil || !folds {
		return err
	}
	var names []string
	for _, p := range pairs {
		names = append(names, p[0]+" and "+p[1])
	}
	if len(names) > 10 {
		names = append(names[:10], fmt.Sprintf("and %d more", len(names)-10))
	}
	return localError(apierr.CaseCollision,
		fmt.Sprintf("main@%d has paths that differ only in case or Unicode normalization, which the file system of %s takes as one name: %s; rename one of each pair on main, or follow into a case-sensitive file system",
			target, f.dir, strings.Join(names, ", ")))
}

// ---------- links ----------

// maxLinkHops is how many links one resolution may go through (Linux's
// limit is 40); more counts as a loop and is refused.
const maxLinkHops = 40

// maxLinkTarget is the longest link target hum follow places.
const maxLinkTarget = 4096

// resolvesInside resolves target as the link at rel would be, segment by
// segment, inside the followed directory. lookup says whether a path
// (relative, "/"-separated, never through a link) is a link and to what.
// It reports false as soon as a step leaves the directory, when a link on
// the way is absolute or empty, or after maxLinkHops links.
func resolvesInside(rel, target string, lookup func(p string) (string, bool, error)) (bool, error) {
	if target == "" || strings.HasPrefix(target, "/") {
		return false, nil
	}
	var cur []string
	if d := path.Dir(rel); d != "." {
		cur = strings.Split(d, "/")
	}
	rest := strings.Split(target, "/")
	hops := 0
	for len(rest) > 0 {
		seg := rest[0]
		rest = rest[1:]
		switch seg {
		case "", ".":
			continue
		case "..":
			if len(cur) == 0 {
				return false, nil
			}
			cur = cur[:len(cur)-1]
			continue
		}
		p := strings.Join(append(append([]string(nil), cur...), seg), "/")
		t, isLink, err := lookup(p)
		if err != nil {
			return false, err
		}
		if !isLink {
			cur = append(cur, seg)
			continue
		}
		hops++
		if hops > maxLinkHops || t == "" || strings.HasPrefix(t, "/") {
			return false, nil
		}
		// the link's target is taken from the link's own directory: cur
		rest = append(strings.Split(t, "/"), rest...)
	}
	return true, nil
}

// followReadlink reads a link; tests replace it to make it fail.
var followReadlink = os.Readlink

// checkLinks resolves every link of final through the links of final
// (targets for the ones being written, the disk for the others) and refuses
// the tree if any of them leaves the directory (proposal 4.3).
//
// A name on the way that folds (case and Unicode normalization, foldName)
// to the name of a link is taken as that link even when the bytes differ:
// on a file system that folds names, D/x is d/x. This holds whatever the
// probe of dir said, since folding can be set per directory (ext4 casefold)
// and dir's own answer does not cover its subdirectories; the cost is
// refusing a rare tree with a link and a directory one fold apart.
func (f *follower) checkLinks(final map[string]followFile, targets map[string]string) error {
	links := map[string]string{}
	for rel, ff := range final {
		if ff.Type != "symlink" {
			continue
		}
		if t, ok := targets[rel]; ok {
			links[rel] = t
			continue
		}
		if ok, err := checkParents(f.dir, rel); err != nil || !ok {
			continue // not placed (yet): resolution does not go through it
		}
		p := filepath.Join(f.dir, filepath.FromSlash(rel))
		fi, err := os.Lstat(p)
		switch {
		case errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR):
			continue // not placed (skipped)
		case err != nil:
			return localError(apierr.Internal, err.Error())
		case fi.Mode()&os.ModeSymlink == 0:
			continue // something else in the way; apply decides about it
		}
		t, err := followReadlink(p)
		if err != nil {
			// a link that cannot be read cannot be checked: refuse, as if
			// it left the directory
			return localError(apierr.InvalidPath,
				fmt.Sprintf("%s: reading the link: %v; hum follow cannot check where the links of main resolve and does not place them", rel, err))
		}
		links[rel] = t
	}
	caser := cases.Fold()
	folded := map[string][]string{} // folded name -> links with it
	for rel := range links {
		k := foldName(caser, rel)
		folded[k] = append(folded[k], rel)
	}
	lookup := func(p string) (string, bool, error) {
		if t, ok := links[p]; ok {
			return t, true, nil
		}
		same := folded[foldName(caser, p)]
		if len(same) == 0 {
			return "", false, nil
		}
		t := links[same[0]]
		for _, o := range same[1:] {
			if links[o] != t {
				sort.Strings(same)
				return "", false, fmt.Errorf("%s may be any of the links %s, which differ", p, strings.Join(same, ", "))
			}
		}
		return t, true, nil
	}
	rels := make([]string, 0, len(links))
	for rel := range links {
		rels = append(rels, rel)
	}
	sort.Strings(rels)
	for _, rel := range rels {
		ok, err := resolvesInside(rel, links[rel], lookup)
		if !ok {
			why := ""
			if err != nil {
				why = ": " + err.Error()
			}
			return localError(apierr.InvalidPath,
				fmt.Sprintf("%s is a link to %q, which resolves outside the followed directory %s (through the links of main, names compared as a case- and normalization-insensitive file system would)%s; hum follow does not place it",
					rel, links[rel], f.dir, why))
		}
	}
	return nil
}

// linkInsideOnDisk resolves target as the link at rel would be, through the
// links now on disk.
func (f *follower) linkInsideOnDisk(rel, target string) (bool, error) {
	return resolvesInside(rel, target, func(p string) (string, bool, error) {
		fi, err := os.Lstat(filepath.Join(f.dir, filepath.FromSlash(p)))
		switch {
		case errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR):
			return "", false, nil
		case err != nil:
			return "", false, localError(apierr.Internal, err.Error())
		case fi.Mode()&os.ModeSymlink == 0:
			return "", false, nil
		}
		t, err := followReadlink(filepath.Join(f.dir, filepath.FromSlash(p)))
		if err != nil {
			return "", false, localError(apierr.InvalidPath, fmt.Sprintf("%s: reading the link: %v", p, err))
		}
		return t, true, nil
	})
}

// ---------- applying ----------

// skipError is a file the server cannot give now (pruned, purged, gone):
// it is left out of this update, reported, and tried again at the next
// full check. Anything else (no key, no access, a wrong hash) stops.
type skipError struct {
	code apierr.Code
	msg  string
}

func (e *skipError) Error() string { return e.msg }

// skippable are the per-file errors of a batch read that skip the file.
func skippable(code apierr.Code) bool {
	switch code {
	case apierr.VersionPruned, apierr.Purged, apierr.NotFound, apierr.BlobMissing, apierr.TooLarge:
		return true
	}
	return false
}

func (f *follower) skip(rels []string, target int64, reason string) {
	for _, rel := range rels {
		f.skipped[rel] = reason
		f.stats.Skipped = append(f.stats.Skipped, rel)
		f.warn("%s skipped at main@%d: %s; tried again at the next full check", rel, target, reason)
	}
}

// carryPending returns the paths to remember before the first write of a
// batch: plan, and the paths of an unfinished earlier batch (Pending) that
// hum may have written and has no record of. Replacing Pending with plan
// alone would forget them: a resumed run finds the files it wrote already
// right and leaves them out of plan, and if it stops too, they would count
// as the user's from then on. Of those paths, one that holds its file of
// want is recorded in Files (hum's, like any file it wrote); one that is
// not on disk is dropped (nothing of hum's is there); the rest stay pending.
func (f *follower) carryPending(plan []string, want map[string]followFile, local map[string]localEntry) ([]string, error) {
	paths := append([]string(nil), plan...)
	if f.st.Pending == nil {
		return paths, nil
	}
	inPlan := make(map[string]bool, len(plan))
	for _, rel := range plan {
		inPlan[rel] = true
	}
	var carried []string
	for _, rel := range f.st.Pending.Paths {
		if _, rec := f.st.Files[rel]; rec || inPlan[rel] {
			continue
		}
		le, ok := local[rel]
		if !ok {
			var pl *errParentLink
			var err error
			le, ok, err = statLocal(f.dir, rel)
			switch {
			case errors.As(err, &pl):
				carried = append(carried, rel) // cannot tell; keep it
				continue
			case err != nil:
				return nil, err
			}
		}
		if !ok {
			continue
		}
		if w, wanted := want[rel]; wanted && le.file() == w {
			f.st.Files[rel] = w
			continue
		}
		carried = append(carried, rel)
	}
	sort.Strings(carried)
	return append(paths, carried...), nil
}

// donePending ends the batch once its target is applied and Files
// recorded. A path skipped in this update that hum may have written in an
// unfinished earlier batch, and of which Files has no record, stays
// pending, so that the next full check still counts it as hum's.
func (f *follower) donePending() {
	if f.st.Pending == nil {
		return
	}
	var keep []string
	for _, rel := range f.st.Pending.Paths {
		if _, skipped := f.skipped[rel]; !skipped {
			continue
		}
		if _, rec := f.st.Files[rel]; rec {
			continue
		}
		var pl *errParentLink
		if _, ok, err := statLocal(f.dir, rel); ok || errors.As(err, &pl) {
			keep = append(keep, rel)
		}
	}
	if len(keep) == 0 {
		f.st.Pending = nil
		return
	}
	f.st.Pending = &followPending{Target: f.st.Pending.Target, Paths: keep}
}

// apply makes each path of want hold its file and removes the paths of
// drop; final is the whole tree after it (for checks across paths). local
// is what is on disk now for those paths. Nothing is changed when a path
// hum did not write is in the way, when two paths would be one name on
// this file system, or when a link of final would resolve outside dir.
func (f *follower) apply(ctx context.Context, target int64, final, want map[string]followFile, drop []string, local map[string]localEntry) error {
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

	plan := append(append(append([]string(nil), writes...), chmods...), drop...)
	if len(plan) == 0 {
		return nil
	}
	if err := f.checkNames(target, final); err != nil {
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

	// Links first, without placing them: their targets are needed to
	// resolve every link of final before anything changes.
	var fileWrites, linkWrites []string
	for _, rel := range writes {
		if want[rel].Type == "symlink" {
			linkWrites = append(linkWrites, rel)
		} else {
			fileWrites = append(fileWrites, rel)
		}
	}
	targets, err := f.linkTargets(ctx, target, linkWrites, want, sources)
	if err != nil {
		return err
	}
	if err := f.checkLinks(final, targets); err != nil {
		return err
	}

	// Remember the batch (and the token of temporary names) before the
	// first write, and only then: a batch refused above wrote nothing, and
	// its paths must not count as hum's at the next start.
	paths, err := f.carryPending(plan, want, local)
	if err != nil {
		return err
	}
	f.st.Pending = &followPending{Target: target, Paths: paths}
	f.recordToken()
	if err := f.save(); err != nil {
		return err
	}

	needed := map[string]bool{}
	for _, rel := range fileWrites {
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
		if present, err := checkParents(f.dir, rel); err != nil {
			return err
		} else if !present {
			continue
		}
		stash := f.tempName(f.dir, "keep-")
		if err := os.Rename(filepath.Join(f.dir, filepath.FromSlash(rel)), stash); err == nil {
			stashes = append(stashes, stash)
			sources[le.blob] = stash
		}
	}

	for _, rel := range drop {
		if _, ok := local[rel]; !ok {
			continue
		}
		// a parent swapped for a link since local was read: stop, do not
		// remove through it
		present, err := checkParents(f.dir, rel)
		if err != nil {
			return err
		}
		if present {
			p := filepath.Join(f.dir, filepath.FromSlash(rel))
			if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return localError(apierr.Internal, err.Error())
			}
		}
		f.stats.Removed++
		f.removeEmptyParents(rel)
	}

	for _, rel := range chmods {
		if _, err := checkParents(f.dir, rel); err != nil {
			return err
		}
		if err := os.Chmod(filepath.Join(f.dir, filepath.FromSlash(rel)), permFor(want[rel].Mode)); err != nil {
			return localError(apierr.Internal, err.Error())
		}
		f.stats.Chmod++
	}

	// Group the file writes by blob: each missing blob is fetched once.
	byBlob, blobs := groupByBlob(fileWrites, want)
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
	put := func(rel string, r io.Reader, size int64) error { return f.place(rel, want[rel], r, size) }
	done := func(rels []string) error {
		f.stats.Downloaded++
		return f.fanOut(rels, want)
	}
	for i := 0; i < len(fetch); i += 100 {
		batch := fetch[i:min(i+100, len(fetch))]
		if err := f.download(ctx, target, batch, byBlob, put, done); err != nil {
			return err
		}
	}

	// Then the links, all checked above and each checked again on disk.
	// One placed early can resolve differently once a later one is there
	// (on a file system that folds names, D/x is the later d/x), so when
	// they are all placed every link is resolved by the file system itself.
	var placed []string
	var placeErr error
	for _, rel := range linkWrites {
		t, ok := targets[rel]
		if !ok {
			continue // skipped
		}
		if placeErr = f.place(rel, want[rel], strings.NewReader(t), -1); placeErr != nil {
			break
		}
		placed = append(placed, rel)
	}
	if err := f.verifyLinks(final, placed); err != nil {
		return err
	}
	return placeErr
}

// verifyLinks resolves every link of final now on disk with the file
// system (filepath.EvalSymlinks) once the links of a batch are placed, and
// requires each to stay inside dir. If one does not, the links placed in
// this batch (placed) are removed again and the update stops. A link that
// does not resolve yet (its target is missing) is walked through the links
// on disk instead.
func (f *follower) verifyLinks(final map[string]followFile, placed []string) error {
	if len(placed) == 0 {
		return nil
	}
	root, err := filepath.EvalSymlinks(f.dir)
	if err != nil {
		return f.rollbackLinks(placed, localError(apierr.Internal, err.Error()))
	}
	rels := make([]string, 0, len(final))
	for rel, ff := range final {
		if ff.Type == "symlink" {
			rels = append(rels, rel)
		}
	}
	sort.Strings(rels)
	for _, rel := range rels {
		if ok, err := checkParents(f.dir, rel); err != nil {
			return f.rollbackLinks(placed, err)
		} else if !ok {
			continue
		}
		p := filepath.Join(f.dir, filepath.FromSlash(rel))
		fi, err := os.Lstat(p)
		if err != nil || fi.Mode()&os.ModeSymlink == 0 {
			continue // not placed (skipped)
		}
		target, err := followReadlink(p)
		if err != nil {
			return f.rollbackLinks(placed, localError(apierr.InvalidPath,
				fmt.Sprintf("%s: reading the link: %v; hum follow does not place links it cannot check", rel, err)))
		}
		res, err := filepath.EvalSymlinks(p)
		in := err == nil && inside(root, res)
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
			// dangling: nothing to resolve past the missing name yet
			if in, err = f.linkInsideOnDisk(rel, target); err != nil {
				return f.rollbackLinks(placed, err)
			}
			res = "dangling"
		}
		if !in {
			if err != nil {
				res = err.Error()
			}
			return f.rollbackLinks(placed, localError(apierr.InvalidPath,
				fmt.Sprintf("%s is a link to %q, which the file system of %s resolves outside it (%s); the links of this update are removed again",
					rel, target, f.dir, res)))
		}
	}
	return nil
}

// rollbackLinks removes the links placed in this batch and returns cause.
func (f *follower) rollbackLinks(placed []string, cause error) error {
	for _, rel := range placed {
		if ok, err := checkParents(f.dir, rel); err != nil || !ok {
			continue
		}
		p := filepath.Join(f.dir, filepath.FromSlash(rel))
		if fi, err := os.Lstat(p); err != nil || fi.Mode()&os.ModeSymlink == 0 {
			continue
		}
		if err := os.Remove(p); err != nil {
			f.warn("%s: could not remove the link again: %v", rel, err)
			continue
		}
		f.removeEmptyParents(rel)
	}
	return cause
}

func groupByBlob(rels []string, want map[string]followFile) (map[string][]string, []string) {
	byBlob := map[string][]string{}
	var blobs []string
	for _, rel := range rels {
		b := want[rel].Blob
		if _, ok := byBlob[b]; !ok {
			blobs = append(blobs, b)
		}
		byBlob[b] = append(byBlob[b], rel)
	}
	return byBlob, blobs
}

// linkTargets gets the targets of the links to write: from a link (or
// file) on disk with the same bytes, else from the server.
func (f *follower) linkTargets(ctx context.Context, target int64, rels []string, want map[string]followFile, sources map[string]string) (map[string]string, error) {
	out := map[string]string{}
	byBlob, blobs := groupByBlob(rels, want)
	var fetch []string
	for _, b := range blobs {
		if t, ok := readSource(sources[b], b); ok {
			for _, rel := range byBlob[b] {
				out[rel] = t
			}
			f.stats.Reused += len(byBlob[b])
			continue
		}
		fetch = append(fetch, b)
	}
	put := func(rel string, r io.Reader, _ int64) error {
		data, err := io.ReadAll(io.LimitReader(r, maxLinkTarget+1))
		if err != nil {
			return err
		}
		if len(data) > maxLinkTarget {
			return localError(apierr.InvalidPath, fmt.Sprintf("%s: link target longer than %d bytes", rel, maxLinkTarget))
		}
		if got := blobOf(data); got != want[rel].Blob {
			return localError(apierr.HashMismatch, fmt.Sprintf("%s: link target hashes to %s, want %s", rel, got, want[rel].Blob))
		}
		out[rel] = string(data)
		return nil
	}
	done := func(rels []string) error {
		for _, rel := range rels[1:] {
			out[rel] = out[rels[0]]
		}
		f.stats.Downloaded++
		f.stats.Reused += len(rels) - 1
		return nil
	}
	for i := 0; i < len(fetch); i += 100 {
		batch := fetch[i:min(i+100, len(fetch))]
		if err := f.download(ctx, target, batch, byBlob, put, done); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// readSource reads a link target from src (a link, or a file holding the
// same bytes) when it hashes to blob.
func readSource(src, blob string) (string, bool) {
	if src == "" {
		return "", false
	}
	fi, err := os.Lstat(src)
	if err != nil {
		return "", false
	}
	var data []byte
	switch {
	case fi.Mode()&os.ModeSymlink != 0:
		t, err := os.Readlink(src)
		if err != nil {
			return "", false
		}
		data = []byte(t)
	case fi.Mode().IsRegular() && fi.Size() <= maxLinkTarget:
		if data, err = os.ReadFile(src); err != nil {
			return "", false
		}
	default:
		return "", false
	}
	if len(data) > maxLinkTarget || blobOf(data) != blob {
		return "", false
	}
	return string(data), true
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

// copyLocal places the file want at rel from the bytes of the regular file
// src, checking their hash.
func (f *follower) copyLocal(src, rel string, want followFile) error {
	if fi, err := os.Lstat(src); err != nil || !fi.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file", src)
	}
	fh, err := os.Open(src)
	if err != nil {
		return err
	}
	defer fh.Close()
	return f.place(rel, want, fh, -1)
}

// download fetches blobs (by their first path) at main@target in one batch
// read. For each, put places the first path and done the rest; a file the
// server cannot give now is skipped (skipError).
func (f *follower) download(ctx context.Context, target int64, blobs []string, byBlob map[string][]string,
	put func(rel string, r io.Reader, size int64) error, done func(rels []string) error) error {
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
		rels := byBlob[blobs[i]]
		err := f.fetchOne(ctx, ref, fr, blobs[i], rels[0], put)
		var se *skipError
		if errors.As(err, &se) {
			f.skip(rels, target, se.msg)
			continue
		}
		if err != nil {
			return err
		}
		if err := done(rels); err != nil {
			return err
		}
	}
	return nil
}

// fetchOne puts one file read in a batch: inline bytes, or its signed URL,
// asking again for a fresh URL when one has expired. The bytes are limited
// to the size of the listing (or of the read when the listing has none).
func (f *follower) fetchOne(ctx context.Context, ref string, fr client.FileResult, blob, rel string,
	put func(rel string, r io.Reader, size int64) error) error {
	for attempt := 0; ; attempt++ {
		pruned := len(fr.Pruned) > 0 && string(fr.Pruned) != "null"
		switch {
		case !fr.Exists:
			return &skipError{code: apierr.NotFound, msg: fmt.Sprintf("%s is listed at %s but reads as missing", fr.Path, ref)}
		case fr.Error != "" && skippable(apierr.Code(fr.Error)):
			return &skipError{code: apierr.Code(fr.Error), msg: fmt.Sprintf("%s at %s: %s", fr.Path, ref, fr.Error)}
		case fr.Error != "":
			return localError(apierr.Code(fr.Error), fmt.Sprintf("%s at %s: %s", fr.Path, ref, fr.Error))
		case fr.Blob != "" && fr.Blob != blob:
			return localError(apierr.HashMismatch, fmt.Sprintf("%s at %s is %s, the listing said %s", fr.Path, ref, fr.Blob, blob))
		case pruned && fr.Content == nil && fr.ContentB64 == nil && fr.DownloadURL == "":
			return &skipError{code: apierr.VersionPruned, msg: fmt.Sprintf("%s at %s: %s (content reclaimed)", fr.Path, ref, apierr.VersionPruned)}
		}
		size := f.sizes[blob]
		if size <= 0 {
			size = fr.Size
		}
		if data, ok, err := client.FileBytes(fr); err != nil {
			return localError(apierr.Internal, err.Error())
		} else if ok {
			return put(rel, strings.NewReader(string(data)), size)
		}
		if fr.DownloadURL == "" {
			return localError(apierr.Internal, fmt.Sprintf("%s at %s came back with neither content nor download_url", fr.Path, ref))
		}
		body, err := f.c.OpenDownload(ctx, fr.DownloadURL)
		if err == nil {
			err = put(rel, body, size)
			body.Close()
			if err == nil {
				return nil
			}
		}
		if e, ok := client.AsError(err); ok && e.Local && e.Code == apierr.InvalidArgument {
			return err // a download_url hum does not follow: asking again will not help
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
// checked, read-only, then renamed over whatever hum had there. size >= 0
// limits the bytes read: more than size is refused.
func (f *follower) place(rel string, want followFile, r io.Reader, size int64) error {
	p := filepath.Join(f.dir, filepath.FromSlash(rel))
	if err := f.makeParents(rel); err != nil {
		return err
	}
	tmp := f.tempName(filepath.Dir(p), "")
	if want.Type == "symlink" {
		b, err := io.ReadAll(io.LimitReader(r, maxLinkTarget+1))
		if err != nil {
			return err
		}
		if len(b) > maxLinkTarget {
			return localError(apierr.InvalidPath, fmt.Sprintf("%s: link target longer than %d bytes", rel, maxLinkTarget))
		}
		if got := blobOf(b); got != want.Blob {
			return localError(apierr.HashMismatch, fmt.Sprintf("%s: link target hashes to %s, want %s", rel, got, want.Blob))
		}
		target := string(b)
		inside, err := f.linkInsideOnDisk(rel, target)
		if err != nil {
			return err
		}
		if !inside {
			return localError(apierr.InvalidPath,
				fmt.Sprintf("%s is a link to %q, which resolves outside the followed directory %s; hum follow does not place it", rel, target, f.dir))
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
		src := r
		if size >= 0 {
			src = io.LimitReader(r, size+1)
		}
		n, err := io.Copy(io.MultiWriter(fh, h), src)
		if err == nil && size >= 0 && n > size {
			err = localError(apierr.HashMismatch, fmt.Sprintf("%s: the server sent more than the %d bytes listed", rel, size))
		}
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
// link or a file (a stale file or link of hum's in the way is removed).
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

// removeEmptyParents removes rel's parent directories that became empty,
// stopping at anything that is not a real directory.
func (f *follower) removeEmptyParents(rel string) {
	for d := path.Dir(rel); d != "." && d != "/"; d = path.Dir(d) {
		p := filepath.Join(f.dir, filepath.FromSlash(d))
		if present, err := checkParents(f.dir, d+"/x"); err != nil || !present {
			return
		}
		if fi, err := os.Lstat(p); err != nil || !fi.IsDir() {
			return
		}
		if os.Remove(p) != nil {
			return
		}
	}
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
