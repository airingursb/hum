package main

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/airingursb/hum/internal/api"
	"github.com/airingursb/hum/internal/core"
	"github.com/airingursb/hum/internal/core/pgcore"
	"github.com/airingursb/hum/internal/merge"
	"github.com/airingursb/hum/internal/store"
	"github.com/airingursb/hum/internal/webui"
)

// objectsPath is where local-directory objects are served for signed URLs.
const objectsPath = "/_objects/"

// expireEvery is how often drafts past expires_at are expired (7.1).
const expireEvery = time.Minute

// openDB migrates first when asked (store.Open refuses a database whose
// schema is missing, so migrations run on a plain pool of their own), then
// opens the pool humd uses.
func openDB(ctx context.Context, cfg Config, log *slog.Logger) (*pgxpool.Pool, error) {
	if cfg.Migrate {
		mp, err := pgxpool.New(ctx, cfg.PGDSN)
		if err != nil {
			return nil, fmt.Errorf("migrate: %w", err)
		}
		v, err := store.Migrate(ctx, mp, log)
		mp.Close()
		if err != nil {
			return nil, fmt.Errorf("migrate: %w", err)
		}
		log.Info("migrations applied", "version", v)
	}
	return store.Open(ctx, store.DBConfig{DSN: cfg.PGDSN, MaxConns: cfg.PGMaxConns})
}

// openObjects returns the object store and, for a local directory, the
// handler that serves its signed URLs.
func openObjects(cfg Config, log *slog.Logger) (core.ObjectStore, http.Handler, error) {
	if cfg.S3 != nil {
		s, err := store.NewS3Store(store.S3Config{
			Endpoint: cfg.S3.Endpoint, PublicEndpoint: cfg.S3.PublicEndpoint, Region: cfg.S3.Region,
			Bucket: cfg.S3.Bucket, AccessKeyID: cfg.S3.AccessKey, SecretKey: cfg.S3.SecretKey,
			VirtualHost: cfg.S3.VirtualHost,
		})
		return s, nil, err
	}
	secret := make([]byte, 32)
	if cfg.MasterKey != nil {
		secret = subKey(cfg.MasterKey, "fs-signed-url")
	} else {
		if _, err := io.ReadFull(rand.Reader, secret); err != nil {
			return nil, nil, err
		}
		log.Warn("HUM_MASTER_KEY not set: local-object download links are signed with a per-process key and break across restarts or several humd instances")
	}
	fs, err := store.NewFSStore(cfg.FS, store.WithSigning(store.SignConfig{
		BaseURL: cfg.PublicURL + objectsPath[:len(objectsPath)-1], Secret: secret,
	}))
	if err != nil {
		return nil, nil, err
	}
	return fs, fs.Handler(), nil
}

func serve(ctx context.Context, cfg Config, log *slog.Logger) error {
	pool, err := openDB(ctx, cfg, log)
	if err != nil {
		return err
	}
	defer closePool(pool, closeGrace)
	objects, objHandler, err := openObjects(cfg, log)
	if err != nil {
		return fmt.Errorf("object storage: %w", err)
	}
	if s3, ok := objects.(*store.S3Store); ok && cfg.S3.CreateBucket {
		if err := ensureBucket(ctx, s3, log); err != nil {
			return fmt.Errorf("object storage: %w", err)
		}
	}

	ids := store.NewULIDs(nil, nil)
	feat, err := newEvents(cfg, pool, ids, log)
	if err != nil {
		return err
	}
	svc, err := newService(cfg, pool, objects, ids, feat.notify)
	if err != nil {
		return err
	}
	if err := feat.addGit(cfg, pool, svc, ids); err != nil {
		return err
	}
	feat.addRetention(cfg, pool, svc, log)

	apiCfg := api.Config{
		Core: svc, Idem: store.NewIdemStore(pool), IdemWait: api.DefaultIdemWait, Version: version, Logger: log,
		PingDB: func(ctx context.Context) error { return store.Ready(ctx, pool) },
		PingObjectStore: func(ctx context.Context) error {
			_, err := objects.Exists(ctx, "readyz/probe")
			return err
		},
		Events:           feat.eventsAPI,
		Jobs:             feat.jobsAPI,
		WebhookAllowHTTP: cfg.WebhookAllowHTTP,
		LogMaskKey:       logMaskKey(cfg),
	}
	if feat.webhooks {
		apiCfg.Webhooks = feat.eventsAPI
	}
	srv := api.New(apiCfg)
	// The background loops log core's errors, which can name concealed
	// paths (the reclassify job works on exactly the restricted
	// directories): they go through the API server's mask (I-7).
	if feat.retention != nil {
		feat.retention.mask = srv.MaskError
	}
	return runServer(ctx, cfg, log, srv, objHandler, svc, pool, feat, srv.MaskError)
}

// logMaskKey keys the hashes of concealed paths in the log (I-7, 13.4):
// derived from HUM_MASTER_KEY, so a path hashes the same after a restart
// and on every instance. Nil without a master key: the API server then
// picks a random key per process (still safe, but tokens do not match
// across processes).
func logMaskKey(cfg Config) []byte {
	if cfg.MasterKey == nil {
		return nil
	}
	return subKey(cfg.MasterKey, "log-mask")
}

// errText renders a background error for the log. mask is the API
// server's MaskError, which hashes concealed paths; nil logs the error as
// it is.
type errText func(error) string

func (m errText) of(err error) string {
	if m == nil {
		return err.Error()
	}
	return m(err)
}

// newService is the core service serve runs.
func newService(cfg Config, pool *pgxpool.Pool, objects core.ObjectStore, ids core.IDs, notify core.Notifier) (*pgcore.Service, error) {
	return pgcore.New(pgcore.Config{
		Pool: pool, Objects: objects, IDs: ids,
		Merger: merge.Merger{}, ConfigParser: merge.ConfigParser{},
		Notifier:  notify,
		Retention: retentionConfig(cfg.Retention),

		MergeMaxTextBytes: cfg.MergeMaxTextBytes,
	})
}

// retentionConfig is pgcore's view of the HUM_RETENTION_* settings. Every
// field is passed on, MaxHold included: HoldRetention checks it in pgcore,
// so a setting dropped here would silently fall back to the default.
func retentionConfig(r RetentionEnv) *pgcore.RetentionConfig {
	return &pgcore.RetentionConfig{
		Enabled: r.Enabled, MinAge: r.MinAge, Grace: r.Grace,
		SweepPaths: r.SweepPaths, MaxHold: r.MaxHold,
	}
}

// apiServer is what runServer needs of the API: its handler, and Drain to
// start a rolling restart's hand-over (api.Server).
type apiServer interface {
	Handler() http.Handler
	Drain()
}

// Shutdown budget beyond cfg.DrainDelay and cfg.ShutdownTimeout: how long
// requests still running at the shutdown timeout get to return once their
// contexts are cancelled, and how long background jobs and the pool get to
// stop. The defaults (5s + 20s + 2s + 2s) stay under the 30s most
// orchestrators wait between SIGTERM and SIGKILL.
const (
	cancelGrace = 2 * time.Second
	closeGrace  = 2 * time.Second
)

// backgroundCore is what humd's own background loops call on core.
type backgroundCore interface {
	core.Drafts
	core.Reclassifier
}

// runServer serves HTTP and runs the background jobs until ctx ends, then
// hands over to the other instances (rolling restart):
//
//  1. Drain: /readyz answers 503, waiting GET /events return, keep-alive
//     is off so each connection closes after its next response; background
//     jobs stop (each one gives up its lease, or the lease runs out, and
//     another instance carries on).
//  2. For cfg.DrainDelay new requests are still served, so the load
//     balancer has time to see /readyz and take this instance out.
//  3. The listener closes and requests in flight get cfg.ShutdownTimeout
//     to finish. Requests still running then have their contexts
//     cancelled: their transactions roll back and their idempotency
//     placeholders are released, so a retry elsewhere runs at once.
func runServer(ctx context.Context, cfg Config, log *slog.Logger, apiSrv apiServer, objHandler http.Handler,
	svc backgroundCore, pool *pgxpool.Pool, feat *features, mask errText) error {
	apiHandler := apiSrv.Handler()
	mux := http.NewServeMux()
	// The API owns /api/, the health checks and its own 404s there; every
	// other path is the browser UI (internal/webui).
	mux.Handle("/api/", apiHandler)
	mux.Handle("/healthz", apiHandler)
	mux.Handle("/readyz", apiHandler)
	mux.Handle("/", webui.Handler())
	if objHandler != nil {
		mux.Handle(objectsPath, http.StripPrefix(objectsPath[:len(objectsPath)-1], objHandler))
	}
	reqBase, cancelRequests := context.WithCancel(context.WithoutCancel(ctx))
	defer cancelRequests()
	var inflight sync.WaitGroup
	hs := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			inflight.Add(1)
			defer inflight.Done()
			mux.ServeHTTP(w, r)
		}),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
		ErrorLog:          slog.NewLogLogger(log.Handler(), slog.LevelWarn),
		BaseContext:       func(net.Listener) context.Context { return reqBase },
	}
	ln, err := net.Listen("tcp", cfg.Listen)
	if err != nil {
		return err
	}
	log.Info("humd listening", "addr", ln.Addr().String(), "version", version, "features", feat.String())

	bg, stopBG := context.WithCancel(context.WithoutCancel(ctx))
	var wg sync.WaitGroup
	goJob := func(name string, f func(context.Context) error) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := f(bg); err != nil && !errors.Is(err, context.Canceled) {
				log.Error("background job stopped", "job", name, "err", mask.of(err))
			}
		}()
	}
	feat.run(pool, log, goJob)
	goJob("expire drafts", func(ctx context.Context) error { return expireLoop(ctx, svc, log, mask) })
	if job := reclassifyJob(cfg, svc, log, mask); job != nil {
		goJob("reclassify", job)
	}
	bgDone := make(chan struct{})
	go func() { wg.Wait(); close(bgDone) }()

	serveErr := make(chan error, 1)
	go func() { serveErr <- hs.Serve(ln) }()
	select {
	case err := <-serveErr:
		stopBG()
		<-bgDone
		return err
	case <-ctx.Done():
	}
	log.Info("draining", "drain_delay", cfg.DrainDelay.String(), "shutdown_timeout", cfg.ShutdownTimeout.String())
	apiSrv.Drain()
	hs.SetKeepAlivesEnabled(false)
	stopBG()
	if cfg.DrainDelay > 0 {
		t := time.NewTimer(cfg.DrainDelay)
		select {
		case <-t.C:
		case err := <-serveErr:
			t.Stop()
			waitDone(bgDone, closeGrace)
			return err
		}
	}
	log.Info("shutting down", "timeout", cfg.ShutdownTimeout.String())
	sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cfg.ShutdownTimeout)
	defer cancel()
	err = hs.Shutdown(sctx)
	if err != nil {
		log.Warn("requests still running at the shutdown timeout; cancelling them", "err", err)
		cancelRequests()
		done := make(chan struct{})
		go func() { inflight.Wait(); close(done) }()
		if !waitDone(done, cancelGrace) {
			log.Warn("requests did not return after cancel; exiting anyway")
		}
	}
	if !waitDone(bgDone, closeGrace) {
		log.Warn("background jobs did not stop in time; exiting anyway")
	}
	if err != nil {
		return fmt.Errorf("shutdown: %w", err)
	}
	return nil
}

// waitDone waits until done is closed or d has passed; it reports whether
// done closed.
func waitDone(done <-chan struct{}, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-done:
		return true
	case <-t.C:
		return false
	}
}

// closePool closes the pool, waiting at most d: pgxpool.Close blocks until
// every acquired connection is back, and a request that ignored its
// cancelled context must not keep the process alive past the orchestrator's
// grace period.
func closePool(pool *pgxpool.Pool, d time.Duration) {
	done := make(chan struct{})
	go func() { pool.Close(); close(done) }()
	waitDone(done, d)
}

func expireLoop(ctx context.Context, svc core.Drafts, log *slog.Logger, mask errText) error {
	t := time.NewTicker(expireEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case now := <-t.C:
			n, err := svc.ExpireDrafts(ctx, now)
			switch {
			case err != nil && ctx.Err() == nil:
				log.Warn("expire drafts failed", "err", mask.of(err))
			case n > 0:
				log.Info("drafts expired", "count", n)
			}
		}
	}
}

// reclassifyBudget is the (content, level) pairs one reclassify step looks
// at (pgcore.ReclassifyBatch).
const reclassifyBudget = pgcore.ReclassifyBatch

// reclassifyJob is the reclassify loop, or nil when HUM_RECLASSIFY=off.
func reclassifyJob(cfg Config, r core.Reclassifier, log *slog.Logger, mask errText) func(context.Context) error {
	if !cfg.Reclassify {
		log.Info("reclassify job off on this instance (HUM_RECLASSIFY=off)")
		return nil
	}
	return func(ctx context.Context) error { return reclassifyLoop(ctx, r, cfg.ReclassifyEvery, log, mask) }
}

// reclassifyLoop runs reclassify steps back to back while there is work
// (ReclassifyStep not done), then waits every before it looks again. A
// failed step is logged and retried after the wait; the job resumes from
// its cursor.
func reclassifyLoop(ctx context.Context, r core.Reclassifier, every time.Duration, log *slog.Logger, mask errText) error {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		for ctx.Err() == nil {
			done, err := r.ReclassifyStep(ctx, time.Now(), reclassifyBudget)
			if err != nil {
				if ctx.Err() == nil {
					log.Warn("reclassify step failed", "err", mask.of(err))
				}
				break
			}
			if done {
				break
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
		}
	}
}

func migrate(ctx context.Context, cfg Config, log *slog.Logger, args []string, stdout io.Writer) error {
	if len(args) == 0 {
		cfg.Migrate = true
		pool, err := openDB(ctx, cfg, log)
		if err != nil {
			return err
		}
		pool.Close()
		fmt.Fprintln(stdout, "migrations applied")
		return nil
	}
	v, err := parseVersionArg(args)
	if err != nil {
		return err
	}
	pool, err := store.Open(ctx, store.DBConfig{DSN: cfg.PGDSN})
	if err != nil {
		return err
	}
	defer pool.Close()
	if err := store.MigrateDown(ctx, pool, v); err != nil {
		return err
	}
	fmt.Fprintf(stdout, "migrated down to version %d\n", v)
	return nil
}

func bootstrap(ctx context.Context, cfg Config, log *slog.Logger, args []string, stdout, stderr io.Writer) error {
	principal, name, authorName, authorEmail, err := bootstrapFlags(args, stderr)
	if err != nil {
		return err
	}
	pool, err := openDB(ctx, cfg, log)
	if err != nil {
		return err
	}
	defer pool.Close()
	objects, _, err := openObjects(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		return err
	}
	svc, err := pgcore.New(pgcore.Config{Pool: pool, Objects: objects, IDs: store.NewULIDs(nil, nil)})
	if err != nil {
		return err
	}
	k, err := svc.Bootstrap(ctx, core.BootstrapRequest{
		Principal: principal, Name: name, AuthorName: authorName, AuthorEmail: authorEmail,
	})
	if err != nil {
		return err
	}
	fmt.Fprintf(stdout, "created admin key %s for %s\n\n  %s\n\nThis is the only time the key is shown. Store it, then:\n  export HUM_KEY=<the key above>\n", k.Info.KeyID, principal, k.Secret)
	return nil
}

// repoCreate is the server-side `humd repo create <name>`: the admin key
// comes from HUM_KEY or HUM_KEY_FILE and is checked by core, as over HTTP.
// Until the API has POST /repos this is the way to make the first repo.
func repoCreate(ctx context.Context, cfg Config, log *slog.Logger, args []string, getenv func(string) string, stdout io.Writer) error {
	if len(args) < 2 || args[0] != "create" {
		return usageError{"want: humd repo create <name> [--export-remote <git remote>]"}
	}
	req := core.CreateRepoRequest{Name: args[1]}
	switch rest := args[2:]; {
	case len(rest) == 2 && rest[0] == "--export-remote":
		req.ExportRemote = rest[1]
	case len(rest) != 0:
		return usageError{"unexpected arguments: " + strings.Join(rest, " ")}
	}
	secret, err := keyFromEnv(getenv)
	if err != nil {
		return err
	}
	pool, err := openDB(ctx, cfg, log)
	if err != nil {
		return err
	}
	defer pool.Close()
	objects, _, err := openObjects(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		return err
	}
	svc, err := pgcore.New(pgcore.Config{Pool: pool, Objects: objects, IDs: store.NewULIDs(nil, nil)})
	if err != nil {
		return err
	}
	caller, err := svc.Authenticate(ctx, secret)
	if err != nil {
		return err
	}
	repo, err := svc.CreateRepo(ctx, caller, req)
	if err != nil {
		return err
	}
	fmt.Fprintf(stdout, "created repo %s\n", repo.Prefix)
	return nil
}

func keyFromEnv(getenv func(string) string) (string, error) {
	if k := strings.TrimSpace(getenv("HUM_KEY")); k != "" {
		return k, nil
	}
	if f := getenv("HUM_KEY_FILE"); f != "" {
		b, err := os.ReadFile(f)
		if err != nil {
			return "", err
		}
		return strings.TrimSpace(string(b)), nil
	}
	return "", usageError{"set HUM_KEY or HUM_KEY_FILE to an admin key"}
}

// ensureBucket creates the bucket when HUM_S3_CREATE_BUCKET=true. The object
// store may still be starting (docker compose), so it retries for a while.
func ensureBucket(ctx context.Context, s3 *store.S3Store, log *slog.Logger) error {
	const tries = 30
	var err error
	for i := 1; i <= tries; i++ {
		if err = s3.EnsureBucket(ctx); err == nil {
			return nil
		}
		log.Warn("object store not ready, retrying", "attempt", i, "err", err)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
	return fmt.Errorf("create bucket: %w", err)
}
