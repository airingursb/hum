// Package testserver starts a complete humd inside the calling process, for
// end-to-end tests (tests/e2e) and local experiments.
//
// It is NOT cmd/humd (issue #23, Airing's). It only wires the packages that
// exist into the same shape humd will have, so the wiring below can be lifted
// into humd:
//
//	store.Open + store.Migrate  -> a fresh PostgreSQL database
//	store.FSStore               -> core.ObjectStore (temp dir, signed GETs on /_objects/)
//	store.ULIDs                 -> core.IDs
//	merge.Merger                -> core.FileMerger
//	events.Dispatcher           -> webhook delivery, woken by core and by store.Listener,
//	                               filtered by the hook key's paths (store.KeyAccess)
//	store.EventsAPI             -> api.Events, api.Webhooks (GET /events, /webhooks)
//	store.LatePolicy            -> the event filters' policy, set to pgcore.Service
//	gitbridge.Runner            -> api.Jobs (POST /imports, /exports) via gitbridge.APIJobs,
//	                               jobs in bridge_jobs (store.JobStore), run as their key
//	                               (store.KeyCaller)
//	pgcore.Service              -> core.Service
//	api.Server                  -> /healthz, /readyz, /api/v1/* on an httptest.Server
//	pgcore.Bootstrap            -> the first admin key (humd bootstrap)
//
// Test-only shortcuts, which humd must not copy: webhook secrets are stored
// in plaintext (store.PlainSecrets; humd seals them with its HUM_MASTER_KEY
// box), webhook URLs may be http, and every Server gets its own database
// that Close drops.
package testserver

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/airingursb/hum/internal/api"
	"github.com/airingursb/hum/internal/core"
	"github.com/airingursb/hum/internal/core/pgcore"
	"github.com/airingursb/hum/internal/events"
	"github.com/airingursb/hum/internal/gitbridge"
	"github.com/airingursb/hum/internal/merge"
	"github.com/airingursb/hum/internal/store"
)

// Options configures Start.
type Options struct {
	// DSN points at a PostgreSQL server where the role may CREATE DATABASE.
	// Start creates hum_e2e_<random> there and Close drops it.
	DSN string
	// Logger receives humd's logs; nil discards them.
	Logger *slog.Logger
	// WebhookBackoff is the first retry delay of webhook delivery; 0 means
	// 200 ms (events.DefaultBackoffBase is 5 s, too slow for tests).
	WebhookBackoff time.Duration
	// WebhookPoll is the dispatcher's safety poll; 0 means 500 ms.
	WebhookPoll time.Duration
	// Version is reported by /healthz; "" means "testserver".
	Version string
	// JobPoll is how often the git bridge runner looks for jobs queued
	// elsewhere; 0 means 200 ms. Jobs queued through this server start at
	// once.
	JobPoll time.Duration
	// WrapIdem, when set, wraps the idempotency store the API uses, for
	// tests that stand in for a crash between a write and the HTTP layer
	// storing its reply.
	WrapIdem func(api.IdemStore) api.IdemStore
}

// Server is one running in-process humd.
type Server struct {
	// URL is the base address (no /api/v1), for HUM_SERVER.
	URL string
	// AdminKey is the plaintext of the bootstrap admin key (paths "/", all
	// ops), and Admin the same key authenticated.
	AdminKey string
	Admin    core.Caller

	Pool       *pgxpool.Pool
	Core       *pgcore.Service
	Objects    *store.FSStore
	Events     *store.EventStore
	Dispatcher *events.Dispatcher
	// EventsAPI serves GET /events and /webhooks.
	EventsAPI *store.EventsAPI
	// Jobs and Runner serve /imports and /exports; Bridge is the runner's.
	Jobs   *store.JobStore
	Bridge *gitbridge.Bridge
	Runner *gitbridge.Runner
	// Database is the name of the database Start created.
	Database string

	http      *httptest.Server
	cancel    context.CancelFunc
	wg        sync.WaitGroup
	adminDSN  string
	objectDir string
	workDir   string
	closeOnce sync.Once
}

// Start builds and starts a Server. Call Close when done.
func Start(ctx context.Context, opt Options) (srv *Server, err error) {
	if opt.DSN == "" {
		return nil, errors.New("testserver: Options.DSN is required")
	}
	log := opt.Logger
	if log == nil {
		log = slog.New(slog.NewTextHandler(discard{}, nil))
	}
	s := &Server{adminDSN: opt.DSN}
	defer func() {
		if err != nil {
			s.Close()
		}
	}()

	// A fresh database, so every run starts from migration 0001.
	var rb [6]byte
	_, _ = rand.Read(rb[:])
	s.Database = "hum_e2e_" + hex.EncodeToString(rb[:])
	if err := adminExec(ctx, opt.DSN, "CREATE DATABASE "+s.Database); err != nil {
		s.Database = ""
		return nil, fmt.Errorf("testserver: create database: %w", err)
	}
	dsn, err := withDatabase(opt.DSN, s.Database)
	if err != nil {
		return nil, err
	}
	// store.Open checks readiness, which needs the schema: migrate first on
	// a short-lived pool (humd runs `humd migrate` the same way).
	mp, err := pgxpool.New(ctx, dsn)
	if err != nil {
		return nil, fmt.Errorf("testserver: open pool: %w", err)
	}
	_, err = store.Migrate(ctx, mp, log)
	mp.Close()
	if err != nil {
		return nil, fmt.Errorf("testserver: migrate: %w", err)
	}
	if s.Pool, err = store.Open(ctx, store.DBConfig{DSN: dsn, MaxConns: 40}); err != nil {
		return nil, err
	}

	// The HTTP listener comes first: the object store's signed URLs need
	// its address.
	mux := http.NewServeMux()
	s.http = httptest.NewUnstartedServer(mux)
	s.URL = "http://" + s.http.Listener.Addr().String()

	if s.objectDir, err = os.MkdirTemp("", "hum-e2e-objects-"); err != nil {
		return nil, err
	}
	secret := make([]byte, 32)
	_, _ = rand.Read(secret)
	s.Objects, err = store.NewFSStore(s.objectDir, store.WithSigning(store.SignConfig{BaseURL: s.URL + "/_objects", Secret: secret}))
	if err != nil {
		return nil, err
	}

	s.Events = store.NewEventStore(s.Pool)
	backoff := opt.WebhookBackoff
	if backoff <= 0 {
		backoff = 200 * time.Millisecond
	}
	poll := opt.WebhookPoll
	if poll <= 0 {
		poll = 500 * time.Millisecond
	}
	secrets := store.PlainSecrets{} // test only: plaintext secrets
	// Both event readers filter by the key's level and agent condition with
	// core's policy, set below once core exists (as humd does).
	pol := &store.LatePolicy{}
	s.Dispatcher, err = events.New(events.Config{
		Store:      s.Events,
		OpenSecret: secrets.Open,
		Access:     store.NewKeyAccess(s.Pool, store.WithPolicy(pol), store.WithLogger(log)),
		// Receivers in end-to-end tests are httptest servers on
		// http://127.0.0.1, which the default policy refuses (15.4).
		AllowHTTP:     true,
		AllowInternal: true,
		Timeout:       2 * time.Second,
		BackoffBase:   backoff,
		BackoffMax:    2 * time.Second,
		PollInterval:  poll,
		Logger:        log,
	})
	if err != nil {
		return nil, err
	}

	ids := store.NewULIDs(time.Now, rand.Reader)
	s.EventsAPI, err = store.NewEventsAPI(store.EventsAPIConfig{Store: s.Events, Secrets: secrets, IDs: ids,
		AllowHTTP: true, Poll: poll, Policy: pol, Logger: log})
	if err != nil {
		return nil, err
	}
	notify := store.Notifiers{s.Dispatcher, s.EventsAPI}

	s.Core, err = pgcore.New(pgcore.Config{
		Pool:         s.Pool,
		Objects:      s.Objects,
		IDs:          ids,
		Merger:       merge.Merger{},
		ConfigParser: merge.ConfigParser{},
		Notifier:     notify,
	})
	if err != nil {
		return nil, err
	}
	pol.Set(s.Core)

	issued, err := s.Core.Bootstrap(ctx, core.BootstrapRequest{Principal: "user:e2e-admin",
		AuthorName: "E2E Admin", AuthorEmail: "e2e-admin@example.com", Name: "e2e bootstrap"})
	if err != nil {
		return nil, fmt.Errorf("testserver: bootstrap: %w", err)
	}
	s.AdminKey = issued.Secret
	if s.Admin, err = s.Core.Authenticate(ctx, issued.Secret); err != nil {
		return nil, fmt.Errorf("testserver: authenticate admin: %w", err)
	}

	if s.workDir, err = os.MkdirTemp("", "hum-e2e-bridge-"); err != nil {
		return nil, err
	}
	s.Bridge = gitbridge.New(s.Core, gitbridge.Config{WorkDir: s.workDir,
		Committer: gitbridge.Identity{Name: "hum", Email: "hum@example.com"}})
	s.Jobs = store.NewJobStore(s.Pool, 0)
	s.Runner = gitbridge.NewRunner(s.Bridge, s.Jobs, ids, store.NewKeyCaller(s.Pool).JobCaller(), nil)

	var idem api.IdemStore = store.NewIdemStore(s.Pool)
	if opt.WrapIdem != nil {
		idem = opt.WrapIdem(idem)
	}
	apiSrv := api.New(api.Config{
		Core:     s.Core,
		Events:   s.EventsAPI,
		Webhooks: s.EventsAPI,
		Jobs:     gitbridge.APIJobs{Runner: s.Runner},
		Idem:     idem,
		// Receivers are httptest servers, so http is allowed here as in
		// store.EventsAPI above; humd allows it only with
		// HUM_WEBHOOK_ALLOW_HTTP=true.
		WebhookAllowHTTP: true,
		Version:          orDefault(opt.Version, "testserver"),
		PingDB:           func(ctx context.Context) error { return store.Ready(ctx, s.Pool) },
		PingObjectStore: func(ctx context.Context) error {
			_, err := s.Objects.Exists(ctx, "blobs/ping")
			return err
		},
		Logger: log,
	})
	mux.Handle("/_objects/", http.StripPrefix("/_objects", s.Objects.Handler()))
	mux.Handle("/", apiSrv.Handler())
	s.http.Start()

	runCtx, cancel := context.WithCancel(context.Background())
	s.cancel = cancel
	listener := store.NewListener(s.Pool, notify, store.WithListenerLogger(log))
	jobPoll := opt.JobPoll
	if jobPoll <= 0 {
		jobPoll = 200 * time.Millisecond
	}
	s.wg.Add(3)
	go func() { defer s.wg.Done(); _ = listener.Run(runCtx) }()
	go func() { defer s.wg.Done(); _ = s.Dispatcher.Run(runCtx) }()
	go func() { defer s.wg.Done(); _ = s.Runner.Run(runCtx, jobPoll) }()
	return s, nil
}

// Close stops the server and drops its database and object directory.
func (s *Server) Close() {
	s.closeOnce.Do(func() {
		if s.http != nil {
			s.http.Close()
		}
		if s.cancel != nil {
			s.cancel()
		}
		s.wg.Wait()
		if s.Pool != nil {
			s.Pool.Close()
		}
		if s.Database != "" {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			_ = adminExec(ctx, s.adminDSN, "DROP DATABASE IF EXISTS "+s.Database+" WITH (FORCE)")
			cancel()
		}
		if s.objectDir != "" {
			_ = os.RemoveAll(s.objectDir)
		}
		if s.workDir != "" {
			_ = os.RemoveAll(s.workDir)
		}
	})
}

func adminExec(ctx context.Context, dsn, sql string) error {
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		return err
	}
	defer conn.Close(context.WithoutCancel(ctx))
	_, err = conn.Exec(ctx, sql)
	return err
}

// withDatabase returns dsn pointing at database db (URL or key=value form).
func withDatabase(dsn, db string) (string, error) {
	if strings.HasPrefix(dsn, "postgres://") || strings.HasPrefix(dsn, "postgresql://") {
		u, err := url.Parse(dsn)
		if err != nil {
			return "", fmt.Errorf("testserver: parse dsn: %w", err)
		}
		u.Path = "/" + db
		return u.String(), nil
	}
	return dsn + " dbname=" + db, nil
}

func orDefault(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

type discard struct{}

func (discard) Write(p []byte) (int, error) { return len(p), nil }
