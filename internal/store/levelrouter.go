package store

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/airingursb/hum/internal/core"
)

// ErrUnknownLevel: the key has a level segment (blobs/l{n}/, staging/l{n}/)
// for a level that is not in the level config. humd refuses to start when
// the database uses such a level (13.4 startup check), so this means a bug
// or a config that dropped a level.
var ErrUnknownLevel = errors.New("store: level not in the level config")

var _ core.ObjectStore = (*LevelRouter)(nil)

// LevelRouter is a core.ObjectStore that sends each key to its level's
// backend (13.4, proposal #130 4.3): keys blobs/l{n}/... and
// staging/l{n}/... go to level n's route, every other key (staging keys
// from before levels, readyz probes, backups) goes to the main backend. A
// level with no route of its own uses the main backend under the same key,
// so with DefaultLevels the router stores exactly what the main backend
// alone would. A level segment for a level not in the config is
// ErrUnknownLevel; it never falls back to the main backend, so restricted
// content cannot land in a lower level's bucket by mistake.
//
// Copy inside one backend is the backend's own Copy (server-side on S3).
// Between two S3 buckets on the same endpoint with the same credentials it
// is a server-side CopyObject too. Otherwise it streams Get into Put
// without holding the object in memory, and Put checks the length.
type LevelRouter struct {
	main   route
	levels map[core.Level]route
	// stores are the distinct backends, main first.
	stores []core.ObjectStore
	// fs maps the URL segment of each FS backend's signed URLs ("" for the
	// main one) to its handler.
	fs map[string]*FSStore
	// warnings: see Warnings.
	warnings []string
}

// LevelRoute is where one level's keys go: Store (nil = the main backend)
// under Prefix (joined with "/"; "" = the key as is).
type LevelRoute struct {
	Store  core.ObjectStore
	Prefix string
}

type route struct {
	store  core.ObjectStore
	prefix string // "" or ends with "/"
}

func (r route) key(k string) string { return r.prefix + k }

// newLevelRouter routes the levels of lc: those in routes to their route,
// the others to main. A route for a level not in lc is an error, and so are
// two different FSStores whose directories are the same or nested
// (checkDisjointDirs, the check OpenLevelRouter runs before making them).
//
// Not exported: OpenLevelRouter is the one way in for callers outside the
// package. It also registers the signed URL handlers of extra FS
// directories, which this function does not.
func newLevelRouter(lc core.LevelConfig, main core.ObjectStore, routes map[core.Level]LevelRoute) (*LevelRouter, error) {
	if main == nil {
		return nil, errors.New("store: level router needs a main backend")
	}
	r := &LevelRouter{main: route{store: main}, levels: map[core.Level]route{}, fs: map[string]*FSStore{}}
	r.addStore(main)
	if fs, ok := main.(*FSStore); ok {
		r.fs[""] = fs
	}
	for _, ld := range lc.Levels {
		r.levels[ld.ID] = r.main
	}
	ids := make([]core.Level, 0, len(routes))
	for id := range routes {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	for _, id := range ids {
		lr := routes[id]
		if _, ok := r.levels[id]; !ok {
			return nil, fmt.Errorf("%w: route for level %d", ErrUnknownLevel, id)
		}
		rt := route{store: lr.Store}
		if rt.store == nil {
			rt.store = main
		}
		if p := strings.Trim(lr.Prefix, "/"); p != "" {
			if !ValidKey(p) {
				return nil, fmt.Errorf("store: level %d prefix %q is not a clean relative path", id, lr.Prefix)
			}
			// A prefixed key must never look like an unprefixed one: in a
			// backend the level shares with the main route, blobs/... or
			// staging/... under the prefix would read as main-route keys
			// (archived content, or another staging upload).
			if first, _, _ := strings.Cut(p, "/"); first == "blobs" || first == "staging" {
				return nil, fmt.Errorf("store: level %d prefix %q may not start with %s/", id, lr.Prefix, first)
			}
			rt.prefix = p + "/"
			// Multipart uploads to this level's staging keys reach the
			// backend as prefix + "staging/...": let it accept those.
			if st, ok := rt.store.(interface{ allowStagingRoot(string) }); ok {
				st.allowStagingRoot(rt.prefix + StagingPrefix)
			}
		}
		r.levels[id] = rt
		r.addStore(rt.store)
	}
	var dirs []namedDir
	for _, s := range r.stores {
		if fs, ok := s.(*FSStore); ok {
			what := "level " + r.levelList(s) + " dir"
			if s == main {
				what = "the main directory"
			}
			dirs = append(dirs, namedDir{what, fs.root})
		}
	}
	if err := checkDisjointDirs(dirs); err != nil {
		return nil, err
	}
	return r, nil
}

func (r *LevelRouter) addStore(s core.ObjectStore) {
	for _, x := range r.stores {
		if x == s {
			return
		}
	}
	r.stores = append(r.stores, s)
}

// MainBackend describes the main object store of a deployment (HUM_S3_* or
// HUM_FS_DIR). Exactly one of S3 and FSDir is set.
type MainBackend struct {
	S3    *S3Config
	FSDir string
	// FSSign signs download URLs of the FS backends (FSStore.WithSigning).
	// Levels in other directories get their own URL segment and a secret
	// derived from Secret; serve them all with LevelRouter.Handler.
	FSSign *SignConfig
	// Logger gets the warnings about the level storage layout
	// (LevelRouter.Warnings), one Warn line each. nil: slog.Default().
	Logger *slog.Logger
}

// OpenLevelRouter builds the backends lv.Storage asks for and routes the
// levels to them:
//
//   - S3 main: a level with bucket gets that bucket on the same endpoint
//     and credentials; a level with sse/kms_key_id (in its bucket or the
//     main one) gets a store that writes with that encryption. dir is an
//     error.
//   - FS main: a level with dir gets an FSStore there; bucket, sse and
//     kms_key_id are errors. Level dirs must differ from the main
//     directory and from each other and must not be nested in one another
//     (checkFSDirs).
//   - prefix applies on top of either.
//
// Layouts that work but keep levels apart less than they look are logged
// as warnings (see LevelRouter.Warnings): humd still starts.
//
// Levels with the same bucket and encryption share one store, so Copy
// between them stays inside the backend. All S3 stores share one HTTP
// client (mb.S3.Client, or one made here), so the buckets of one endpoint
// share a connection pool. Nothing is contacted; call Ping or
// EnsureBuckets for that.
func OpenLevelRouter(lv Levels, mb MainBackend) (*LevelRouter, error) {
	if (mb.S3 == nil) == (mb.FSDir == "") {
		return nil, errors.New("store: set exactly one of the S3 and FS main backends")
	}
	var main core.ObjectStore
	if mb.S3 != nil {
		cfg := *mb.S3
		if cfg.Client == nil {
			cfg.Client = newS3HTTPClient()
		}
		mb.S3 = &cfg
		s, err := NewS3Store(cfg)
		if err != nil {
			return nil, err
		}
		main = s
	} else {
		var opts []FSOption
		if mb.FSSign != nil {
			opts = append(opts, WithSigning(*mb.FSSign))
		}
		fs, err := NewFSStore(mb.FSDir, opts...)
		if err != nil {
			return nil, err
		}
		main = fs
	}

	ids := make([]core.Level, 0, len(lv.Storage))
	for id := range lv.Storage {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })

	type s3Key struct{ bucket, sse, kms string }
	s3s := map[s3Key]core.ObjectStore{}
	fsSeg := map[*FSStore]string{}
	if mb.S3 != nil {
		s3s[s3Key{mb.S3.Bucket, mb.S3.SSE, mb.S3.SSEKMSKeyID}] = main
	} else if err := checkFSDirs(mb.FSDir, lv.Storage, ids); err != nil {
		return nil, err
	}

	routes := map[core.Level]LevelRoute{}
	for _, id := range ids {
		st := lv.Storage[id]
		lr := LevelRoute{Prefix: st.Prefix}
		switch {
		case mb.S3 != nil:
			if st.Dir != "" {
				return nil, fmt.Errorf("store: level %d: storage dir needs an FS main backend (HUM_FS_DIR), not S3", id)
			}
			k := s3Key{mb.S3.Bucket, mb.S3.SSE, mb.S3.SSEKMSKeyID}
			if st.Bucket != "" {
				k.bucket = st.Bucket
			}
			if st.SSE != "" {
				k.sse, k.kms = st.SSE, st.KMSKeyID
			}
			s, ok := s3s[k]
			if !ok {
				cfg := *mb.S3
				cfg.Bucket, cfg.SSE, cfg.SSEKMSKeyID = k.bucket, k.sse, k.kms
				ns, err := NewS3Store(cfg)
				if err != nil {
					return nil, fmt.Errorf("store: level %d: %w", id, err)
				}
				s, s3s[k] = ns, ns
			}
			lr.Store = s
		default:
			if st.Bucket != "" || st.SSE != "" || st.KMSKeyID != "" {
				return nil, fmt.Errorf("store: level %d: storage bucket, sse and kms_key_id need an S3 main backend (HUM_S3_ENDPOINT)", id)
			}
			if st.Dir != "" {
				// checkFSDirs made every level dir distinct, so each
				// gets its own store, URL segment and signing secret.
				seg := "@l" + strconv.Itoa(int(id))
				var opts []FSOption
				if mb.FSSign != nil {
					opts = append(opts, WithSigning(SignConfig{
						BaseURL: strings.TrimRight(mb.FSSign.BaseURL, "/") + "/" + seg,
						Secret:  deriveSignSecret(mb.FSSign.Secret, seg),
					}))
				}
				fs, err := NewFSStore(st.Dir, opts...)
				if err != nil {
					return nil, fmt.Errorf("store: level %d: %w", id, err)
				}
				fsSeg[fs] = seg
				lr.Store = fs
			}
		}
		routes[id] = lr
	}
	r, err := newLevelRouter(lv.Config, main, routes)
	if err != nil {
		return nil, err
	}
	for fs, seg := range fsSeg {
		r.fs[seg] = fs
	}
	r.warnings = layoutWarnings(lv, mb)
	log := mb.Logger
	if log == nil {
		log = slog.Default()
	}
	for _, w := range r.warnings {
		log.Warn(w)
	}
	return r, nil
}

// Warnings are the startup warnings of OpenLevelRouter, already logged:
//
//   - a level that has a storage: block shares its bucket (S3) or
//     directory (FS) with another level, so only the key prefix keeps
//     them apart and whoever can read that bucket or directory reads both;
//   - a level has no storage: block, so its new objects go to the main
//     backend. Not warned for DefaultLevels (no HUM_LEVELS_FILE), the v0.1
//     layout where every level is on the main backend by design.
func (r *LevelRouter) Warnings() []string { return r.warnings }

func layoutWarnings(lv Levels, mb MainBackend) []string {
	mainLoc := "main directory " + mb.FSDir
	if mb.S3 != nil {
		mainLoc = "main bucket " + mb.S3.Bucket
	}
	at := map[string][]core.Level{}
	var locs []string
	var bare []core.Level
	for _, ld := range lv.Config.Levels {
		st, ok := lv.Storage[ld.ID]
		loc := mainLoc
		switch {
		case !ok || st.empty():
			bare = append(bare, ld.ID)
		case st.Bucket != "" && (mb.S3 == nil || st.Bucket != mb.S3.Bucket):
			loc = "bucket " + st.Bucket
		case st.Dir != "":
			loc = "directory " + st.Dir
		}
		if _, seen := at[loc]; !seen {
			locs = append(locs, loc)
		}
		at[loc] = append(at[loc], ld.ID)
	}
	var out []string
	for _, loc := range locs {
		ids := at[loc]
		own := false
		for _, id := range ids {
			if st, ok := lv.Storage[id]; ok && !st.empty() {
				own = true
			}
		}
		if len(ids) > 1 && own {
			out = append(out, fmt.Sprintf("levels %s share %s: only the key prefix keeps them apart, and whoever can read it reads all of them; give a restricted level its own bucket or dir",
				joinLevels(ids), loc))
		}
	}
	isDefault := len(lv.Storage) == 0 && levelConfigEqual(lv.Config, core.DefaultLevelConfig())
	if len(bare) > 0 && !isDefault {
		subj := "level " + joinLevels(bare) + " has"
		if len(bare) > 1 {
			subj = "levels " + joinLevels(bare) + " have"
		}
		out = append(out, fmt.Sprintf("%s no storage: block in %s: new objects of these levels go to the %s",
			subj, LevelsFileEnv, mainLoc))
	}
	return out
}

func levelConfigEqual(a, b core.LevelConfig) bool {
	if a.Default != b.Default || a.KeyDefault != b.KeyDefault || len(a.Levels) != len(b.Levels) {
		return false
	}
	for i := range a.Levels {
		if a.Levels[i] != b.Levels[i] {
			return false
		}
	}
	return true
}

func joinLevels(ids []core.Level) string {
	s := make([]string, len(ids))
	for i, id := range ids {
		s[i] = strconv.Itoa(int(id))
	}
	return strings.Join(s, ", ")
}

// deriveSignSecret gives each extra FS directory its own URL-signing key,
// so a URL signed for one directory does not open the same key in another.
func deriveSignSecret(secret []byte, seg string) []byte {
	m := hmac.New(sha256.New, secret)
	m.Write([]byte("hum-fs-level-dir-v1\n" + seg))
	return m.Sum(nil)
}

// checkFSDirs refuses level dirs that are the same as, or nested in or
// around, the main directory or another level's dir.
//
// Why: each FS backend serves its whole directory through its own signed
// URL handler with its own secret. If a restricted level's dir sat inside
// the main directory (or inside a lower level's dir), the outer handler
// would serve the restricted files under keys like
// "restricted/blobs/l2/...", accepting URLs signed with the main secret
// (or the lower level's), and backups or sweeps of the outer directory
// would also walk the restricted one. Separate, disjoint directories keep
// each level's files reachable only through its own secret.
//
// Paths are compared after filepath.Abs (which cleans them) and, where
// the directory or one of its ancestors exists, after EvalSymlinks too, so
// a symlink cannot hide the nesting.
func checkFSDirs(mainDir string, storage map[core.Level]LevelStorage, ids []core.Level) error {
	dirs := []namedDir{{"the main directory (HUM_FS_DIR)", mainDir}}
	for _, id := range ids {
		if d := storage[id].Dir; d != "" {
			dirs = append(dirs, namedDir{fmt.Sprintf("level %d dir", id), d})
		}
	}
	return checkDisjointDirs(dirs)
}

type namedDir struct{ what, dir string }

// checkDisjointDirs refuses two of dirs that are the same directory or
// nested in one another (see checkFSDirs for why and how paths compare).
func checkDisjointDirs(nd []namedDir) error {
	type dir struct {
		what  string
		paths []string
	}
	var dirs []dir
	for _, d := range nd {
		ps, err := dirAliases(d.dir)
		if err != nil {
			return fmt.Errorf("store: %s: %w", d.what, err)
		}
		dirs = append(dirs, dir{d.what, ps})
	}
	for i := 1; i < len(dirs); i++ {
		for j := 0; j < i; j++ {
			for _, p := range dirs[i].paths {
				for _, q := range dirs[j].paths {
					if pathsOverlap(p, q) {
						return fmt.Errorf("store: %s %s and %s %s are the same directory or nested in one another; give each level a separate directory outside the others",
							dirs[i].what, dirs[i].paths[0], dirs[j].what, dirs[j].paths[0])
					}
				}
			}
		}
	}
	return nil
}

// dirAliases is the absolute clean path of d and, when it differs, the path
// with symlinks resolved. For a directory that does not exist yet the
// deepest existing ancestor is resolved and the rest appended.
func dirAliases(d string) ([]string, error) {
	abs, err := filepath.Abs(d)
	if err != nil {
		return nil, err
	}
	out := []string{abs}
	existing, rest := abs, ""
	for {
		resolved, err := filepath.EvalSymlinks(existing)
		if err == nil {
			if r := filepath.Join(resolved, rest); r != abs {
				out = append(out, r)
			}
			return out, nil
		}
		parent := filepath.Dir(existing)
		if parent == existing {
			return out, nil
		}
		rest = filepath.Join(filepath.Base(existing), rest)
		existing = parent
	}
}

// pathsOverlap reports whether two clean absolute paths are equal or one
// is inside the other.
func pathsOverlap(a, b string) bool {
	in := func(parent, child string) bool {
		rel, err := filepath.Rel(parent, child)
		return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
	}
	return in(a, b) || in(b, a)
}

// Route returns the backend and the key in it for key.
func (r *LevelRouter) Route(key string) (core.ObjectStore, string, error) {
	rt, err := r.route(key)
	if err != nil {
		return nil, "", err
	}
	return rt.store, rt.key(key), nil
}

func (r *LevelRouter) route(key string) (route, error) {
	if err := checkKey(key); err != nil {
		return route{}, err
	}
	lvl, ok, err := KeyLevel(key)
	if err != nil {
		return route{}, err
	}
	if !ok {
		return r.main, nil
	}
	rt, ok := r.levels[lvl]
	if !ok {
		return route{}, fmt.Errorf("%w: level %d in %q", ErrUnknownLevel, lvl, key)
	}
	return rt, nil
}

func (r *LevelRouter) Put(ctx context.Context, key string, size int64, body io.Reader) error {
	rt, err := r.route(key)
	if err != nil {
		return err
	}
	return rt.store.Put(ctx, rt.key(key), size, body)
}

func (r *LevelRouter) Get(ctx context.Context, key string) (io.ReadCloser, error) {
	rt, err := r.route(key)
	if err != nil {
		return nil, err
	}
	return rt.store.Get(ctx, rt.key(key))
}

// GetSized works when the key's backend is a SizedGetter.
func (r *LevelRouter) GetSized(ctx context.Context, key string) (io.ReadCloser, int64, error) {
	rt, err := r.route(key)
	if err != nil {
		return nil, 0, err
	}
	g, ok := rt.store.(SizedGetter)
	if !ok {
		return nil, 0, fmt.Errorf("store: backend of %q cannot report object sizes", key)
	}
	return g.GetSized(ctx, rt.key(key))
}

func (r *LevelRouter) GetRange(ctx context.Context, key string, offset, length int64) (io.ReadCloser, error) {
	rt, err := r.route(key)
	if err != nil {
		return nil, err
	}
	return rt.store.GetRange(ctx, rt.key(key), offset, length)
}

// Copy copies srcKey to dstKey, possibly between levels (reclassify,
// archiving a staged upload at the path's level).
func (r *LevelRouter) Copy(ctx context.Context, srcKey, dstKey string) error {
	src, err := r.route(srcKey)
	if err != nil {
		return err
	}
	dst, err := r.route(dstKey)
	if err != nil {
		return err
	}
	sk, dk := src.key(srcKey), dst.key(dstKey)
	if src.store == dst.store {
		return src.store.Copy(ctx, sk, dk)
	}
	if ss, ok := src.store.(*S3Store); ok {
		if ds, ok := dst.store.(*S3Store); ok && ds.sameService(ss) {
			return ds.copyFrom(ctx, ss.cfg.Bucket, sk, dk)
		}
	}
	return streamCopy(ctx, src.store, sk, dst.store, dk)
}

// streamCopy copies between two backends through humd: the source's length
// goes to Put, which fails with ErrSizeMismatch (and keeps no object) when
// the body read is not that long.
func streamCopy(ctx context.Context, src core.ObjectStore, srcKey string, dst core.ObjectStore, dstKey string) error {
	if err := checkKey(dstKey); err != nil {
		return err
	}
	g, ok := src.(SizedGetter)
	if !ok {
		return fmt.Errorf("store: copy %s: source backend cannot report object sizes", srcKey)
	}
	body, size, err := g.GetSized(ctx, srcKey)
	if err != nil {
		return err
	}
	defer body.Close()
	if err := dst.Put(ctx, dstKey, size, body); err != nil {
		return fmt.Errorf("store: copy %s -> %s: %w", srcKey, dstKey, err)
	}
	return nil
}

func (r *LevelRouter) Delete(ctx context.Context, key string) error {
	rt, err := r.route(key)
	if err != nil {
		return err
	}
	return rt.store.Delete(ctx, rt.key(key))
}

func (r *LevelRouter) Exists(ctx context.Context, key string) (bool, error) {
	rt, err := r.route(key)
	if err != nil {
		return false, err
	}
	return rt.store.Exists(ctx, rt.key(key))
}

func (r *LevelRouter) SignGet(ctx context.Context, key string, ttl time.Duration) (string, error) {
	rt, err := r.route(key)
	if err != nil {
		return "", err
	}
	return rt.store.SignGet(ctx, rt.key(key), ttl)
}

// Handler serves the signed URLs of every FS backend (mount it where the
// main FSStore's Handler was: SignConfig.BaseURL's path). nil when no
// backend is an FSStore. URLs of extra directories carry a "@l{n}" segment
// right after the base; keys never produce a literal "@" in a URL path
// (escapeKey encodes it), so the two cannot collide.
func (r *LevelRouter) Handler() http.Handler {
	if len(r.fs) == 0 {
		return nil
	}
	hs := map[string]http.Handler{}
	for seg, fs := range r.fs {
		if seg == "" {
			hs[seg] = fs.Handler()
		} else {
			hs[seg] = http.StripPrefix("/"+seg, fs.Handler())
		}
	}
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		p := req.URL.EscapedPath()
		if strings.HasPrefix(p, "/@") {
			seg, _, _ := strings.Cut(p[1:], "/")
			if h, ok := hs[seg]; ok {
				h.ServeHTTP(w, req)
				return
			}
			http.NotFound(w, req)
			return
		}
		if h, ok := hs[""]; ok {
			h.ServeHTTP(w, req)
			return
		}
		http.NotFound(w, req)
	})
}

// Ping checks every backend (GET /readyz): HEAD on each S3 bucket, a probe
// Exists on each other store. The backends are probed at the same time, so
// one slow bucket does not add up with the others; each error names the
// backend (bucket or directory) and the levels it holds.
func (r *LevelRouter) Ping(ctx context.Context) error {
	errs := make([]error, len(r.stores))
	var wg sync.WaitGroup
	for i, s := range r.stores {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var err error
			if p, ok := s.(interface{ Ping(context.Context) error }); ok {
				err = p.Ping(ctx)
			} else {
				_, err = s.Exists(ctx, "readyz/probe")
			}
			if err != nil {
				errs[i] = fmt.Errorf("store: ping %s: %w", r.describe(s), err)
			}
		}()
	}
	wg.Wait()
	return errors.Join(errs...)
}

// describe names a backend for error messages: "main backend" when it is
// the main one, its bucket or directory, and the levels routed to it.
func (r *LevelRouter) describe(s core.ObjectStore) string {
	var parts []string
	if s == r.main.store {
		parts = append(parts, "main backend")
	}
	switch b := s.(type) {
	case *S3Store:
		parts = append(parts, "bucket "+b.cfg.Bucket)
	case *FSStore:
		parts = append(parts, "dir "+b.root)
	}
	switch lv := r.levelsOf(s); len(lv) {
	case 0:
	case 1:
		parts = append(parts, "(level "+joinLevels(lv)+")")
	default:
		parts = append(parts, "(levels "+joinLevels(lv)+")")
	}
	if len(parts) == 0 {
		return "backend"
	}
	return strings.Join(parts, " ")
}

// levelsOf lists, in order, the levels routed to s.
func (r *LevelRouter) levelsOf(s core.ObjectStore) []core.Level {
	var lv []core.Level
	for id, rt := range r.levels {
		if rt.store == s {
			lv = append(lv, id)
		}
	}
	sort.Slice(lv, func(i, j int) bool { return lv[i] < lv[j] })
	return lv
}

func (r *LevelRouter) levelList(s core.ObjectStore) string { return joinLevels(r.levelsOf(s)) }

// EnsureBuckets creates every S3 bucket the router writes to that is
// missing (HUM_S3_CREATE_BUCKET, development and compose).
func (r *LevelRouter) EnsureBuckets(ctx context.Context) error {
	done := map[string]bool{}
	for _, s := range r.stores {
		s3, ok := s.(*S3Store)
		if !ok || done[s3.cfg.Bucket] {
			continue
		}
		done[s3.cfg.Bucket] = true
		if err := s3.EnsureBucket(ctx); err != nil {
			return err
		}
	}
	return nil
}
