package gitbridge

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/airingursb/hum/internal/core"
)

// Cold backup git bundle (16.3): the whole history of one repo — the imported
// history plus the commits hum's export rules give every main changeset after
// the cutover (12.4, 12.11) — as one `git bundle`, put in object storage, so
// that plain git can read the history back when hum and PostgreSQL are both
// gone, and so a restore drill has a head commit to compare against.
//
// A bundle is read-only towards core: it builds the same commits Export
// would, with the same code (exportRun.apply), but never calls RecordExport,
// so repos.last_exported_*, git_map and export_trees stay as they are and the
// real export is not affected.
//
// The imported history cannot come out of hum: side commits brought in by
// merges are only git_map rows (their trees and blobs were never stored), so
// the objects of the history before the cutover are fetched from a git remote
// that has it (the export remote, normally). Everything after the cutover is
// built from core.
//
// Levels (13.4, #148). A bundle is stored at one level, the one the caller
// gives (BundleRequest.Level); humbundle takes the highest blobs.level of the
// blobs the repo's path_versions rows refer to. Two limits of that measure:
//
//   - It only sees content still in path_versions. History whose interval
//     rows were removed (retention prune, pruned_ranges, 6.13) does not count, nor does
//     anything only in the git history fetched from the remote for the time
//     before the cutover; the bundle still carries that history. Content of
//     a higher level that exists only there does not raise the bundle.
//   - A repo's level can rise between runs. The bundles written before stay
//     where they were, at the lower level, and are not moved or deleted;
//     OpenRepoBundle(new level, old day) does not find them (it looks under
//     the new level, then at the key from before levels). Read an older
//     bundle by its key (OpenBundle) or with the level it was written at.
//
// The level is decided before the history is read, so BundleRequest.Recheck
// decides it again right before the upload; a rise in between refuses the
// upload (ErrBundleLevelRaised) instead of putting the new content at the
// old level.

// BundleObjects is where a bundle is uploaded; core.ObjectStore and
// store.LevelRouter satisfy it. When it also has Route (LevelRoutes, as
// store.LevelRouter does), the bundle goes to its level's backend; a plain
// store holds every level itself.
type BundleObjects interface {
	Put(ctx context.Context, key string, size int64, body io.Reader) error
}

// BundleRequest is one cold backup of one repo.
type BundleRequest struct {
	Repo string
	// Level is the highest confidentiality level of the repo's content
	// (13.4, #148): the bundle holds the whole history, so it is stored with
	// that level's objects. Required; the caller decides it (humbundle takes
	// the highest blobs.level the repo's interval rows refer to). There is
	// no default, so a forgotten level cannot put restricted history in a
	// lower level's storage.
	Level *core.Level
	// Remote holds the imported history (needed only for an imported repo);
	// default: the repo's export_remote, then its remote_url.
	Remote string
	// Branch is the branch name inside the bundle; default the repo's default
	// branch, else "main".
	Branch string
	// Key is the object key; default BundleKey(*Level, Repo, Now). A key
	// given here must be under backup/bundles/l{Level}/<Repo>/ too
	// (BundleKeyLevel, and the repo segment is this repo's name), so that
	// OpenBundle finds it in the same backend and it cannot land among
	// another repo's bundles.
	Key string
	// Now dates the default key; zero means time.Now().
	Now time.Time
	// Recheck, when set, decides the repo's level again once the bundle is
	// built and verified, right before the upload: Level is decided before
	// the history is read, and a merge in between can bring content of a
	// higher level into the bundle. If Recheck gives a level above Level,
	// nothing is uploaded and Bundle returns ErrBundleLevelRaised; the
	// caller decides the level again and runs Bundle again. A lower or equal
	// level keeps Level (a bundle may sit higher than needed, never lower).
	// Normally the same query the caller decided Level with.
	Recheck func(ctx context.Context) (core.Level, error)
}

// ErrBundleLevelRaised: the repo's level (BundleRequest.Recheck) rose above
// BundleRequest.Level while the bundle was built; nothing was uploaded.
// Decide the level again and run Bundle again.
var ErrBundleLevelRaised = errors.New("gitbridge: the repo's level rose while its bundle was built; nothing uploaded, run again")

// BundleResult says what was uploaded.
type BundleResult struct {
	Repo string `json:"repo"`
	Key  string `json:"key"`
	// Level is the level whose storage holds the bundle.
	Level core.Level `json:"level"`
	Size  int64      `json:"size"`
	// Head is the bundle's head commit: what an export of the whole of main
	// would leave on the branch.
	Head   string `json:"head"`
	Branch string `json:"branch"`
	// Seq is the last main changeset examined.
	Seq int64 `json:"seq"`
	// Commits is the number of commits built from hum (after the cutover).
	Commits int `json:"commits"`
	// SourceHead is the imported head the hum commits start from; empty for a
	// repo that was never imported.
	SourceHead string `json:"source_head,omitempty"`
	Remote     string `json:"remote,omitempty"`
	// Committer is the committer identity of the commits built from hum,
	// "Name <email>"; it has to be humd's for Head to match the export.
	Committer string `json:"committer,omitempty"`
}

// ErrNothingToBundle: the repo has no exported commit and no imported
// history, so there is no branch to put in a bundle.
var ErrNothingToBundle = errors.New("gitbridge: repo has no history to bundle")

// bundleRoot is the key prefix of every cold backup bundle.
const bundleRoot = "backup/bundles/"

// BundleKey is the default object key (16.3, 13.4):
// backup/bundles/l{level}/<repo>/<UTC date>.bundle.
func BundleKey(level core.Level, repo string, now time.Time) string {
	return bundleRoot + "l" + strconv.Itoa(int(level)) + "/" + repo + "/" + now.UTC().Format("2006-01-02") + ".bundle"
}

// LegacyBundleKey is the key bundles had before levels:
// backup/bundles/<repo>/<UTC date>.bundle, on the main backend. Only read
// (OpenRepoBundle); new bundles use BundleKey.
func LegacyBundleKey(repo string, now time.Time) string {
	return bundleRoot + repo + "/" + now.UTC().Format("2006-01-02") + ".bundle"
}

// BundleKeyLevel reads the level segment of a bundle key:
// backup/bundles/l{n}/<at least two more segments> gives (n, true, nil). Any
// other key gives ok = false, including the keys from before levels
// (backup/bundles/<repo>/<date>.bundle, even for a repo named like "l2":
// those have only one segment after the repo). A level segment that is not
// a plain non-negative decimal int16 (l01, l-1, l99999) is an error.
func BundleKeyLevel(key string) (level core.Level, ok bool, err error) {
	rest, found := strings.CutPrefix(key, bundleRoot)
	if !found {
		return 0, false, nil
	}
	parts := strings.Split(rest, "/")
	seg := parts[0]
	if len(parts) < 3 || len(seg) < 2 || seg[0] != 'l' || seg[1] < '0' || seg[1] > '9' {
		return 0, false, nil
	}
	n, perr := strconv.ParseUint(seg[1:], 10, 15)
	if perr != nil || (len(seg) > 2 && seg[1] == '0') {
		return 0, false, fmt.Errorf("gitbridge: bundle key %q has a bad level segment", key)
	}
	return core.Level(n), true, nil
}

// LevelRoutes is the part of store.LevelRouter a bundle needs: the backend
// that holds a key, and the key inside it.
//
// The router routes by key (store.KeyLevel), and only blobs/l{n}/ and
// staging/l{n}/ carry a level there; every other key, backup/bundles/
// included, goes to the main backend. Until the router knows bundle keys,
// a bundle asks it where level n's blob keys go (levelBackend) and uses that
// backend and prefix with its own key.
type LevelRoutes interface {
	Route(key string) (core.ObjectStore, string, error)
}

// levelBackend is the backend of level's objects and the key there for
// key: the route of a blobs/l{level}/ key (only computed, never written),
// with the route's prefix put in front of key.
func levelBackend(r LevelRoutes, level core.Level, key string) (core.ObjectStore, string, error) {
	probe := "blobs/l" + strconv.Itoa(int(level)) + "/" + key
	st, routed, err := r.Route(probe)
	if err != nil {
		return nil, "", fmt.Errorf("gitbridge: backend of level %d: %w", level, err)
	}
	prefix, ok := strings.CutSuffix(routed, probe)
	if !ok || st == nil {
		return nil, "", fmt.Errorf("gitbridge: backend of level %d: router gave key %q for %q", level, routed, probe)
	}
	return st, prefix + key, nil
}

// putBundle uploads to level's backend when objects routes by level, else
// to objects itself.
func putBundle(ctx context.Context, objects BundleObjects, level core.Level, key string, size int64, body io.Reader) error {
	if r, ok := objects.(LevelRoutes); ok {
		st, k, err := levelBackend(r, level, key)
		if err != nil {
			return err
		}
		return st.Put(ctx, k, size, body)
	}
	return objects.Put(ctx, key, size, body)
}

// BundleStore is what reading a bundle back needs; core.ObjectStore and
// store.LevelRouter satisfy it.
type BundleStore interface {
	Get(ctx context.Context, key string) (io.ReadCloser, error)
	Exists(ctx context.Context, key string) (bool, error)
}

// bundleTarget is where key is read: a levelled key (BundleKeyLevel) in its
// level's backend when objects routes by level; any other key, as objects
// routes it (a key from before levels: the main backend, where it was
// written).
func bundleTarget(objects BundleStore, key string) (BundleStore, string, error) {
	lvl, ok, err := BundleKeyLevel(key)
	if err != nil {
		return nil, "", err
	}
	if r, isRouter := objects.(LevelRoutes); ok && isRouter {
		return levelBackend(r, lvl, key)
	}
	return objects, key, nil
}

// OpenBundle opens the bundle at key (a restore drill reads it back with
// it): see bundleTarget for where it looks.
func OpenBundle(ctx context.Context, objects BundleStore, key string) (io.ReadCloser, error) {
	st, k, err := bundleTarget(objects, key)
	if err != nil {
		return nil, err
	}
	return st.Get(ctx, k)
}

// ErrBundleNotFound: neither the levelled nor the old key of a repo's bundle
// for that day exists.
var ErrBundleNotFound = errors.New("gitbridge: no bundle for that repo and day")

// OpenRepoBundle opens repo's bundle of day (UTC date) the way Bundle wrote
// it: BundleKey(level, …) in level's backend, level being decided the same
// way as for the write. When that key is missing it falls back to the key
// from before levels (LegacyBundleKey, main backend). It returns the key it
// opened. It does not look at other levels: after a repo's level rose, its
// older bundles are still at the old level and need that level (or their
// key, with OpenBundle).
func OpenRepoBundle(ctx context.Context, objects BundleStore, level core.Level, repo string, day time.Time) (io.ReadCloser, string, error) {
	for _, key := range []string{BundleKey(level, repo, day), LegacyBundleKey(repo, day)} {
		st, k, err := bundleTarget(objects, key)
		if err != nil {
			return nil, "", err
		}
		ok, err := st.Exists(ctx, k)
		if err != nil {
			return nil, "", err
		}
		if !ok {
			continue
		}
		rc, err := st.Get(ctx, k)
		return rc, key, err
	}
	return nil, "", fmt.Errorf("%w: %s on %s (level %d)", ErrBundleNotFound, repo, day.UTC().Format("2006-01-02"), level)
}

// bundleReader is what finding the imported head needs beyond Core.
type bundleReader interface {
	Refs(ctx context.Context, c core.Caller) ([]core.RefInfo, error)
	Changeset(ctx context.Context, c core.Caller, ref string, seq int64) (core.Changeset, error)
}

// Bundle writes the repo's full history into a temporary bare repo, makes a
// bundle of it (`git bundle create --all`), checks it and uploads it to
// objects. It never records export progress.
func (b *Bridge) Bundle(ctx context.Context, c core.Caller, objects BundleObjects, req BundleRequest) (BundleResult, error) {
	res := BundleResult{Repo: req.Repo}
	if objects == nil {
		return res, errors.New("gitbridge: Bundle needs an object store")
	}
	// No default identity: the committer is part of every exported commit
	// id, and before the first export there is no recorded commit to catch a
	// wrong one, so a guessed identity would make a bundle whose commits are
	// not the ones the export will push, and nothing would say so.
	if b.cfg.Committer.Name == "" || b.cfg.Committer.Email == "" {
		return res, errors.New("gitbridge: Config.Committer (name and email) is required for a bundle and must be the identity humd exports with; it is part of every exported commit id")
	}
	res.Committer = b.cfg.Committer.Name + " <" + b.cfg.Committer.Email + ">"
	repo, err := findRepo(ctx, b.core, c, req.Repo)
	if err != nil {
		return res, err
	}
	if err := requireRepoScope(c, repo); err != nil {
		return res, err
	}
	branch := req.Branch
	if branch == "" {
		branch = repo.DefaultBranch
	}
	if branch == "" {
		branch = "main"
	}
	if err := ValidateBranch(branch); err != nil {
		return res, err
	}
	res.Branch = branch
	if req.Level == nil {
		return res, errors.New("gitbridge: BundleRequest.Level is required: the highest level of the repo's content, whose storage holds the bundle")
	}
	if *req.Level < 0 {
		return res, invalid(fmt.Sprintf("bundle level %d is negative", *req.Level))
	}
	res.Level = *req.Level
	res.Key = req.Key
	if res.Key == "" {
		now := req.Now
		if now.IsZero() {
			now = time.Now()
		}
		res.Key = BundleKey(res.Level, repo.Name, now)
	} else if lvl, ok, err := BundleKeyLevel(res.Key); err != nil {
		return res, err
	} else if dir := bundleRoot + "l" + strconv.Itoa(int(res.Level)) + "/" + repo.Name + "/"; !ok || lvl != res.Level ||
		!strings.HasPrefix(res.Key, dir) || len(res.Key) == len(dir) {
		return res, invalid(fmt.Sprintf("bundle key %q must be under %s: the level of the repo's content, then the repo", res.Key, dir))
	}

	work, err := os.MkdirTemp(b.cfg.WorkDir, "hum-bundle-")
	if err != nil {
		return res, err
	}
	defer os.RemoveAll(work)
	g := b.git(work)
	if _, err := g.run(ctx, work, "", "", nil, "init", "--bare", "-q", "repo.git"); err != nil {
		return res, err
	}
	dir := filepath.Join(work, "repo.git")
	run := &exportRun{b: b, ctx: ctx, c: c, repo: repo, prefix: repo.Prefix, push: true, objDir: filepath.Join(dir, "objects")}

	var startSeq int64
	var parent *core.SHA1
	if repo.CutoverSeq > 0 {
		src, err := b.importedHead(ctx, c, repo)
		if err != nil {
			return res, err
		}
		remote := req.Remote
		if remote == "" {
			remote = repo.ExportRemote
		}
		if remote == "" {
			remote = repo.RemoteURL
		}
		if remote == "" {
			return res, invalid("repo " + repo.Name + " was imported but has no export_remote; pass the remote that holds the imported history")
		}
		remote = NormalizeRemote(remote)
		if err := ValidateRemote(remote, true); err != nil {
			return res, err
		}
		if err := fetchCommit(ctx, g, dir, remote, src); err != nil {
			return res, err
		}
		res.Remote, res.SourceHead = remote, Hex(src)
		startSeq, parent = repo.CutoverSeq, &src
	}
	res.Seq = startSeq

	rules, err := b.core.RetentionRulesAt(ctx, repo.Name, startSeq)
	if err != nil {
		return res, err
	}
	model := NewTree()
	if startSeq > 0 {
		if model, _, err = coreTree(ctx, b.core, c, mainAt(startSeq), repo.Prefix, run.skipper(rules)); err != nil {
			return res, err
		}
		// The snapshot on main must be the imported head's tree, or the
		// commits built on top would not belong on that history.
		root, _ := model.Hash()
		out, err := g.run(ctx, dir, "", "", nil, "rev-parse", "--verify", "--end-of-options", Hex(*parent)+"^{tree}")
		if err != nil {
			return res, err
		}
		if got := strings.TrimSpace(string(out)); got != Hex(root) {
			return res, fmt.Errorf("gitbridge: imported head %s has tree %s, main@%d has %s", Hex(*parent), got, startSeq, Hex(root))
		}
	} else {
		model.Hash()
	}

	// The commits rebuilt up to repos.last_exported_seq must be the ones the
	// real export recorded; otherwise this is not the history the export
	// remote has (same check as Export's anchor).
	lastSeq, lastSHA := repo.LastExportedSeq, repo.LastExportedSHA
	anchorChecked := lastSHA == nil || startSeq >= lastSeq
	checkAnchor := func() error {
		if anchorChecked {
			return nil
		}
		anchorChecked = true
		if !sameSHA(parent, lastSHA) {
			return fmt.Errorf("%w: at main@%d rebuilt %s, recorded %s", ErrNondeterministic, lastSeq, hexOrNone(parent), Hex(*lastSHA))
		}
		return nil
	}
	after := startSeq
	for {
		css, err := b.core.ChangesetsSince(ctx, "main", after, repo.Prefix, b.cfg.BatchSize)
		if err != nil {
			return res, err
		}
		for _, cs := range css {
			after = cs.Seq
			if cs.Seq > lastSeq {
				if err := checkAnchor(); err != nil {
					return res, err
				}
			}
			bc, next, err := run.apply(cs, model, rules, parent)
			if err != nil {
				return res, err
			}
			rules = next
			res.Seq = cs.Seq
			if bc == nil {
				continue // D31: nothing exported in this changeset
			}
			id := bc.rec.CommitSHA
			parent = &id
			res.Commits++
		}
		if len(css) < b.cfg.BatchSize {
			break
		}
	}
	if err := checkAnchor(); err != nil {
		return res, err
	}
	if parent == nil {
		return res, fmt.Errorf("%w: %s", ErrNothingToBundle, repo.Name)
	}
	res.Head = Hex(*parent)

	// Only our branch: fetchCommit left no refs behind, so --all is the
	// branch and HEAD.
	ref := "refs/heads/" + branch
	if _, err := g.run(ctx, dir, "", "", nil, "update-ref", ref, res.Head); err != nil {
		return res, err
	}
	if _, err := g.run(ctx, dir, "", "", nil, "symbolic-ref", "HEAD", ref); err != nil {
		return res, err
	}
	file := filepath.Join(work, "repo.bundle")
	if _, err := g.run(ctx, dir, "", "", nil, "bundle", "create", "--quiet", file, "--all"); err != nil {
		return res, err
	}
	if _, err := g.run(ctx, dir, "", "", nil, "bundle", "verify", "--quiet", file); err != nil {
		return res, err
	}
	// Everything the bundle holds has been read: a level decided now covers
	// it (Recheck).
	if req.Recheck != nil {
		now, err := req.Recheck(ctx)
		if err != nil {
			return res, fmt.Errorf("gitbridge: level of repo %s before upload: %w", repo.Name, err)
		}
		if now > res.Level {
			return res, fmt.Errorf("%w: repo %s was level %d when the bundle started, %d before upload", ErrBundleLevelRaised, repo.Name, res.Level, now)
		}
	}
	f, err := os.Open(file)
	if err != nil {
		return res, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return res, err
	}
	if err := putBundle(ctx, objects, res.Level, res.Key, st.Size(), f); err != nil {
		return res, err
	}
	res.Size = st.Size()
	return res, nil
}

func hexOrNone(id *core.SHA1) string {
	if id == nil {
		return "none"
	}
	return Hex(*id)
}

// importedHead is the source head commit the import snapshot stands for: the
// parent of the first exported commit (12.4). Right after an import it is
// repos.last_exported_sha; later it is the commit git_map ties one to one
// (relation 1) to the head of the legacy line.
func (b *Bridge) importedHead(ctx context.Context, c core.Caller, repo core.Repo) (core.SHA1, error) {
	if repo.LastExportedSHA != nil && repo.LastExportedSeq == repo.CutoverSeq {
		return *repo.LastExportedSHA, nil
	}
	if repo.LegacyRef == "" {
		return core.SHA1{}, ErrNoExportAnchor
	}
	rd, ok := b.core.(bundleReader)
	if !ok {
		return core.SHA1{}, errors.New("gitbridge: core cannot list refs and changesets; cannot find the imported head")
	}
	refs, err := rd.Refs(ctx, c)
	if err != nil {
		return core.SHA1{}, err
	}
	var head int64
	for _, r := range refs {
		if r.Name == repo.LegacyRef {
			head = r.HeadSeq
		}
	}
	if head == 0 {
		return core.SHA1{}, fmt.Errorf("gitbridge: legacy line %s of %s is empty or missing", repo.LegacyRef, repo.Name)
	}
	cs, err := rd.Changeset(ctx, c, repo.LegacyRef, head)
	if err != nil {
		return core.SHA1{}, err
	}
	for _, id := range cs.GitCommits {
		gr, err := b.core.ResolveGit(ctx, c, repo.Name, Hex(id))
		if err != nil {
			return core.SHA1{}, err
		}
		if gr.Relation == core.GitOneToOne && gr.Ref == repo.LegacyRef && gr.Seq == head {
			return id, nil
		}
	}
	return core.SHA1{}, fmt.Errorf("gitbridge: no git commit maps one to one to %s@%d", repo.LegacyRef, head)
}

// fetchRefs is where fetchCommit puts the remote's branches for a moment.
const fetchRefs = "refs/hum/src/"

// fetchCommit brings commit id and everything it reaches into dir from
// remote: first the commit by id, which brings only the imported history
// (git protocol v2 servers, and v0 ones with uploadpack.allowReachableSHA1InWant,
// allow it); if the server refuses that or it did not bring the whole
// history, every branch (the imported head is normally on one), which may
// also bring branches the bundle does not need. It leaves no refs behind, so
// the bundle holds only what the caller points a ref at; the objects stay
// (auto gc is off for the fetch, and nothing else here runs gc).
func fetchCommit(ctx context.Context, g *gitRunner, dir, remote string, id core.SHA1) error {
	fetch := func(refspec string) error {
		_, err := g.run(ctx, dir, remote, exportProtocols, nil, "-c", "gc.auto=0", "fetch", "--no-tags", "--quiet", "--no-write-fetch-head", "--",
			remote, refspec)
		return err
	}
	byID := fetch("+" + Hex(id) + ":" + fetchRefs + "imported-head")
	if byID != nil || !hasCommit(ctx, g, dir, id) {
		err := fetch("+refs/heads/*:" + fetchRefs + "*")
		if err == nil && !hasCommit(ctx, g, dir, id) {
			err = errors.New("commit not found on any branch")
		}
		if err != nil {
			if byID != nil {
				err = fmt.Errorf("by id: %v; by branches: %w", byID, err)
			}
			return fmt.Errorf("gitbridge: remote %s does not have the imported head %s: %w", remote, Hex(id), err)
		}
	}
	out, err := g.run(ctx, dir, "", "", nil, "for-each-ref", "--format=delete %(refname)", fetchRefs)
	if err != nil {
		return err
	}
	_, err = g.run(ctx, dir, "", "", bytes.NewReader(out), "update-ref", "--stdin")
	return err
}

// hasCommit says whether id is a commit whose whole history is present.
func hasCommit(ctx context.Context, g *gitRunner, dir string, id core.SHA1) bool {
	_, err := g.run(ctx, dir, "", "", nil, "rev-list", "--objects", "--quiet", Hex(id), "--")
	return err == nil
}
