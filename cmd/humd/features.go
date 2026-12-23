package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/airingursb/hum/internal/core"
	"github.com/airingursb/hum/internal/events"
	"github.com/airingursb/hum/internal/gitbridge"
	"github.com/airingursb/hum/internal/merge"
	"github.com/airingursb/hum/internal/store"
)

// jobPoll is how often the git bridge runner looks for queued jobs when no
// job just finished.
const jobPoll = time.Second

// features are the parts served outside core: event pull and webhooks
// (internal/events, store.EventsAPI) and git import/export jobs
// (internal/gitbridge). serve builds them once core exists.
type features struct {
	eventsAPI  *store.EventsAPI   // GET /events, /webhooks; never nil
	webhooks   bool               // /webhooks served (needs HUM_MASTER_KEY)
	dispatcher *events.Dispatcher // nil without HUM_MASTER_KEY
	notify     store.Notifiers    // what core and the LISTEN loop wake
	runner     *gitbridge.Runner  // git jobs
	jobsAPI    gitbridge.APIJobs  // POST /imports, /exports
	retention  *retentionLoop     // nil unless HUM_RETENTION=on
	// policy is what eventsAPI and the dispatcher filter by (levels, agent
	// conditions). Core is built after them, so addGit sets it; until then
	// every event read or delivery fails closed.
	policy *store.LatePolicy
}

// noSecrets refuses to seal webhook secrets when there is no master key; the
// webhook routes are not served then, so this is only a backstop.
type noSecrets struct{}

var errNoMasterKey = errors.New("HUM_MASTER_KEY is not set: webhooks are off")

func (noSecrets) Seal([]byte) ([]byte, error) { return nil, errNoMasterKey }
func (noSecrets) Open([]byte) ([]byte, error) { return nil, errNoMasterKey }

// newEvents builds the event pull API and, with a master key, the webhook
// dispatcher. Both filter every event by the reading key's current paths,
// level and agent condition (store.KeyAccess, D38), with the policy core
// gives once addGit has set it.
func newEvents(cfg Config, pool *pgxpool.Pool, ids core.IDs, log *slog.Logger) (*features, error) {
	f := &features{policy: &store.LatePolicy{}}
	es := store.NewEventStore(pool)
	var secrets store.SecretBox = noSecrets{}
	if cfg.MasterKey != nil {
		box, err := NewSecretBox(cfg.MasterKey)
		if err != nil {
			return nil, err
		}
		secrets = box
		f.webhooks = true
		f.dispatcher, err = events.New(events.Config{
			Store: es, OpenSecret: box.Open, Access: store.NewKeyAccess(pool, store.WithPolicy(f.policy), store.WithLogger(log)),
			UserAgent: "humd/" + version, Logger: log,
			AllowHTTP: cfg.WebhookAllowHTTP, AllowInternal: cfg.WebhookAllowInternal,
		})
		if err != nil {
			return nil, err
		}
		f.notify = append(f.notify, f.dispatcher)
	} else {
		log.Warn("HUM_MASTER_KEY not set: webhooks are off (GET /events still works)")
	}
	var err error
	f.eventsAPI, err = store.NewEventsAPI(store.EventsAPIConfig{Store: es, Secrets: secrets, IDs: ids, AllowHTTP: cfg.WebhookAllowHTTP,
		Policy: f.policy, Logger: log})
	if err != nil {
		return nil, err
	}
	f.notify = append(f.notify, f.eventsAPI)
	return f, nil
}

// addGit builds the git bridge and its job runner on top of core. It
// creates the work directory now, so a bad HUM_GIT_WORKDIR stops humd at
// startup instead of failing every import and export later. It is also
// where features first get core, so it points the event filter's policy at
// svc (core.Service is a core.PolicyReader).
func (f *features) addGit(cfg Config, pool *pgxpool.Pool, svc core.Service, ids core.IDs) error {
	f.policy.Set(svc)
	if cfg.Git.WorkDir != "" {
		if err := os.MkdirAll(cfg.Git.WorkDir, 0o700); err != nil {
			return fmt.Errorf("HUM_GIT_WORKDIR: %w", err)
		}
	}
	bridge := gitbridge.New(svc, gitBridgeConfig(cfg))
	f.runner = gitbridge.NewRunner(bridge, store.NewJobStore(pool, 0), ids, store.NewKeyCaller(pool).JobCaller(), nil)
	f.jobsAPI = gitbridge.APIJobs{Runner: f.runner}
	return nil
}

// gitBridgeConfig is the git bridge's config. Matcher is set explicitly:
// the bridge's own default is gitbridge.GlobMatcher, which does not agree
// with merge.RetentionMatcher on every path (it matches "docs/**" against a
// file named docs; #131 says it must not). Export must skip exactly the
// paths the prune job and GET /retention treat as under a rule (D42).
func gitBridgeConfig(cfg Config) gitbridge.Config {
	return gitbridge.Config{
		WorkDir:     cfg.Git.WorkDir,
		Committer:   gitbridge.Identity{Name: cfg.Git.CommitterName, Email: cfg.Git.CommitterEmail},
		Credentials: gitCredentials(cfg.Git),
		Matcher:     merge.RetentionMatcher{},
	}
}

// addRetention builds the prune loop when HUM_RETENTION=on. Off, nothing
// is built: no loop runs and the retention-prune lease is never touched.
func (f *features) addRetention(cfg Config, pool *pgxpool.Pool, jobs core.RetentionJobs, log *slog.Logger) {
	if cfg.Retention.Enabled {
		log.Warn("HUM_RETENTION=on: do not enable before R3 (reads of pruned versions answer 410) " +
			"and R4 (writers re-check content being reclaimed) are merged; until then pruned " +
			"versions and reclaimed content can still be read or reused")
		f.retention = newRetentionLoop(jobs, store.NewLeases(pool), log)
	}
}

// gitCredentials hands credentials to git only for the configured host over
// https, and the ssh command only for ssh remotes. A request can name any
// remote (POST /exports takes one), so nothing goes to a host the deployment
// did not name (D22).
func gitCredentials(g GitEnv) gitbridge.CredentialFunc {
	if g.Username == "" && g.SSHCommand == "" {
		return nil
	}
	return func(remote string) (gitbridge.Credentials, bool, error) {
		if strings.HasPrefix(remote, "https://") {
			u, err := url.Parse(remote)
			if err != nil || g.Username == "" || !strings.EqualFold(u.Hostname(), g.Host) || u.Port() != "" {
				return gitbridge.Credentials{}, false, nil
			}
			return gitbridge.Credentials{Username: g.Username, Password: g.Password}, true, nil
		}
		if g.SSHCommand != "" && (strings.HasPrefix(remote, "ssh://") || isSCPLike(remote)) {
			return gitbridge.Credentials{SSHCommand: g.SSHCommand}, true, nil
		}
		return gitbridge.Credentials{}, false, nil
	}
}

// isSCPLike reports user@host:path, git's short ssh form.
func isSCPLike(remote string) bool {
	at := strings.IndexByte(remote, '@')
	colon := strings.IndexByte(remote, ':')
	return at > 0 && colon > at && !strings.Contains(remote[:colon], "/")
}

// run starts the features' background loops with goJob.
func (f *features) run(pool *pgxpool.Pool, log *slog.Logger, goJob func(string, func(context.Context) error)) {
	if f.dispatcher != nil {
		goJob("webhooks", f.dispatcher.Run)
	}
	goJob("hum_events listener", store.NewListener(pool, f.notify, store.WithListenerLogger(log)).Run)
	if f.runner != nil {
		goJob("git jobs", func(ctx context.Context) error { return f.runner.Run(ctx, jobPoll) })
	}
	if f.retention != nil {
		goJob("retention", f.retention.Run)
	}
}

func (f *features) String() string {
	return fmt.Sprintf("webhooks=%t git=%t retention=%t", f.webhooks, f.runner != nil, f.retention != nil)
}
