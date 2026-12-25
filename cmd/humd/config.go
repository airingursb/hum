package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/airingursb/hum/internal/core/pgcore"
	"github.com/airingursb/hum/internal/merge"
)

// Config is humd's deployment configuration, read from the environment so
// it works the same under docker compose, systemd and a shell.
//
//	HUM_PG_DSN           PostgreSQL DSN (required)
//	HUM_PG_MAX_CONNS     pool size; 0 = pgxpool default
//	HUM_LISTEN           listen address, default :8080
//	HUM_PUBLIC_URL       how clients reach humd, default http://127.0.0.1:8080
//	                     (signed local-object URLs point here)
//	HUM_MIGRATE          "auto" (default) runs migrations on start; "off" skips
//
// Object storage, one of:
//
//	HUM_S3_ENDPOINT, HUM_S3_BUCKET, HUM_S3_ACCESS_KEY, HUM_S3_SECRET_KEY
//	HUM_S3_REGION (default us-east-1), HUM_S3_PUBLIC_ENDPOINT,
//	HUM_S3_VIRTUAL_HOST=true, HUM_S3_CREATE_BUCKET=true (create the bucket
//	                     on start when missing; for docker compose and tests)
//	HUM_FS_DIR           a local directory (single machine, development)
//
// Secrets:
//
//	HUM_MASTER_KEY       32 bytes, base64 or hex: encrypts webhook signing
//	                     secrets and keys the local-object URL signatures.
//	                     Without it webhooks are not delivered.
//
// Git bridge (POST /imports, POST /exports):
//
//	HUM_GIT_WORKDIR      scratch space for clones during a job, default the
//	                     system temp directory; nothing in it outlives a job
//	HUM_GIT_COMMITTER_NAME, HUM_GIT_COMMITTER_EMAIL
//	                     the fixed committer of exported commits, default
//	                     "hum" / "hum@localhost"
//	HUM_GIT_HOST         the one https host credentials are sent to, e.g.
//	                     github.com; required with HUM_GIT_USERNAME
//	HUM_GIT_USERNAME, HUM_GIT_PASSWORD or HUM_GIT_PASSWORD_FILE
//	                     https credentials for HUM_GIT_HOST (D22), e.g. a
//	                     fine-grained token with contents read/write
//	HUM_GIT_SSH_COMMAND  for ssh remotes, e.g.
//	                     "ssh -i /etc/hum/deploy_key -o IdentitiesOnly=yes"
//
// Events:
//
//	HUM_WEBHOOK_ALLOW_HTTP=true accepts http:// webhook URLs (local testing);
//	                     default https only
//	HUM_WEBHOOK_ALLOW_INTERNAL=true lets webhooks reach loopback, private,
//	                     link-local and other internal addresses (15.4);
//	                     default refused
//
// Merging:
//
//	HUM_MERGE_MAX_TEXT_BYTES the largest file a three-way text merge reads,
//	                     default 16777216 (16 MiB), at most merge.MaxTextBytes;
//	                     bigger files changed on both sides are a conflict,
//	                     as with strategy none
//
// Retention prune job (6.13, D42):
//
//	HUM_RETENTION        on | off (default): run the prune and reclaim loop.
//	                     Off: no loop, the retention-prune lease is never taken
//	HUM_RETENTION_MIN_AGE never prune a version replaced less than this ago,
//	                     a Go duration; default 24h (D26)
//	HUM_RETENTION_GRACE  interval rows deleted -> object deleted, a Go
//	                     duration of at least 1m; default 168h (7 days, D26)
//	HUM_RETENTION_SWEEP_PATHS paths one rule change sweep call reads;
//	                     default 10000 (D26)
//	HUM_RETENTION_MAX_HOLD the longest hold POST /admin/retention:hold may
//	                     set, a Go duration; default 720h (30 days, #135)
//
// Background jobs:
//
//	HUM_RECLASSIFY       "on" (default) runs the reclassify job, which copies
//	                     history and drafts under a prefix to its new level
//	                     after a .hum/policy.yaml change (13.4); "off" stops
//	                     it on this instance. Reads are decided by the new
//	                     level either way; until the job ran, content is
//	                     read from its old level and a draft whose content
//	                     sits only above its path's new level cannot merge.
//	                     One instance at a time runs it (the reclassify lease).
//	HUM_RECLASSIFY_INTERVAL how often an idle instance looks for jobs,
//	                     default 30s
//
// Background jobs:
//
//	HUM_RECLASSIFY       "on" (default) runs the reclassify job, which copies
//	                     history and drafts under a prefix to its new level
//	                     after a .hum/policy.yaml change (13.4); "off" stops
//	                     it on this instance. Reads are decided by the new
//	                     level either way; until the job ran, content is
//	                     read from its old level and a draft whose content
//	                     sits only above its path's new level cannot merge.
//	                     One instance at a time runs it (the reclassify lease).
//	HUM_RECLASSIFY_INTERVAL how often an idle instance looks for jobs,
//	                     default 30s
//
// Other:
//
//	HUM_LOG_LEVEL       debug | info (default) | warn | error
//	HUM_DRAIN_DELAY     on SIGTERM, how long /readyz answers 503 while
//	                     requests are still served, so the load balancer
//	                     takes this instance out before the listener closes;
//	                     default 5s, 0 skips the wait
//	HUM_SHUTDOWN_TIMEOUT after that, how long requests in flight may take to
//	                     finish, default 20s. With the 3s background jobs
//	                     get to stop, the whole exit stays under 30s by
//	                     default; give the orchestrator a grace period of at
//	                     least drain delay + shutdown timeout + 5s.
type Config struct {
	PGDSN      string
	PGMaxConns int32
	Listen     string
	PublicURL  string
	Migrate    bool

	S3 *S3Env
	FS string

	MasterKey []byte

	Git GitEnv

	WebhookAllowHTTP     bool
	WebhookAllowInternal bool

	MergeMaxTextBytes int64 // 0 = pgcore.DefaultMergeMaxTextBytes
	Retention         RetentionEnv
	Reclassify        bool          // HUM_RECLASSIFY
	ReclassifyEvery   time.Duration // HUM_RECLASSIFY_INTERVAL

	LogLevel        slog.Level
	DrainDelay      time.Duration
	ShutdownTimeout time.Duration
}

// S3Env is the S3 part of Config.
type S3Env struct {
	Endpoint, PublicEndpoint, Region, Bucket, AccessKey, SecretKey string
	VirtualHost                                                    bool
	CreateBucket                                                   bool // create the bucket on start if missing
}

// GitEnv is the git bridge part of Config.
type GitEnv struct {
	WorkDir                       string
	CommitterName, CommitterEmail string
	Host, Username, Password      string
	SSHCommand                    string
}

// RetentionEnv is the retention part of Config. For MinAge, Grace and
// SweepPaths a zero means "not set": pgcore then uses the D26 initial
// value. MaxHold is always set, pgcore.RetentionMaxHold when not given:
// pgcore owns the default, humd keeps no copy of its own.
type RetentionEnv struct {
	Enabled    bool
	MinAge     time.Duration
	Grace      time.Duration
	SweepPaths int
	MaxHold    time.Duration
}

// minRetentionGrace is the smallest HUM_RETENTION_GRACE humd starts with.
// The grace period is what lets a writer that read a hash before its
// interval rows were pruned still find the content; a value like 1ns would
// make the reclaim step delete content in the same round that queued it.
const minRetentionGrace = time.Minute

// LoadConfig reads Config from getenv. Every problem is reported at once.
func LoadConfig(getenv func(string) string) (Config, error) {
	var errs []error
	bad := func(name, why string) { errs = append(errs, fmt.Errorf("%s: %s", name, why)) }

	c := Config{
		PGDSN:           getenv("HUM_PG_DSN"),
		Listen:          or(getenv("HUM_LISTEN"), ":8080"),
		PublicURL:       strings.TrimRight(or(getenv("HUM_PUBLIC_URL"), "http://127.0.0.1:8080"), "/"),
		Migrate:         true,
		FS:              getenv("HUM_FS_DIR"),
		LogLevel:        slog.LevelInfo,
		DrainDelay:      5 * time.Second,
		ShutdownTimeout: 20 * time.Second,
		Reclassify:      true,
		ReclassifyEvery: 30 * time.Second,
	}
	if c.PGDSN == "" {
		bad("HUM_PG_DSN", "required")
	}
	if v := getenv("HUM_PG_MAX_CONNS"); v != "" {
		n, err := strconv.ParseInt(v, 10, 32)
		if err != nil || n < 0 {
			bad("HUM_PG_MAX_CONNS", "must be a whole number >= 0")
		}
		c.PGMaxConns = int32(n)
	}
	if v := getenv("HUM_MERGE_MAX_TEXT_BYTES"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		switch {
		case err != nil || n < 1:
			bad("HUM_MERGE_MAX_TEXT_BYTES", "must be a whole number of bytes >= 1")
		case n > merge.MaxTextBytes:
			// the line merge itself treats bigger sides as a whole-file
			// conflict, so a higher value would only read more for nothing
			bad("HUM_MERGE_MAX_TEXT_BYTES", fmt.Sprintf("must be at most %d, the largest file the line merge takes", merge.MaxTextBytes))
		}
		c.MergeMaxTextBytes = n
	}
	switch m := or(getenv("HUM_MIGRATE"), "auto"); m {
	case "auto":
	case "off":
		c.Migrate = false
	default:
		bad("HUM_MIGRATE", "must be auto or off")
	}

	if ep := getenv("HUM_S3_ENDPOINT"); ep != "" {
		s3 := &S3Env{
			Endpoint:       ep,
			PublicEndpoint: getenv("HUM_S3_PUBLIC_ENDPOINT"),
			Region:         or(getenv("HUM_S3_REGION"), "us-east-1"),
			Bucket:         getenv("HUM_S3_BUCKET"),
			AccessKey:      getenv("HUM_S3_ACCESS_KEY"),
			SecretKey:      getenv("HUM_S3_SECRET_KEY"),
			VirtualHost:    getenv("HUM_S3_VIRTUAL_HOST") == "true",
			CreateBucket:   getenv("HUM_S3_CREATE_BUCKET") == "true",
		}
		for name, v := range map[string]string{"HUM_S3_BUCKET": s3.Bucket, "HUM_S3_ACCESS_KEY": s3.AccessKey, "HUM_S3_SECRET_KEY": s3.SecretKey} {
			if v == "" {
				bad(name, "required when HUM_S3_ENDPOINT is set")
			}
		}
		c.S3 = s3
	}
	switch {
	case c.S3 != nil && c.FS != "":
		bad("HUM_FS_DIR", "set either HUM_S3_ENDPOINT or HUM_FS_DIR, not both")
	case c.S3 == nil && c.FS == "":
		bad("HUM_S3_ENDPOINT", "object storage is required: set HUM_S3_ENDPOINT (any S3-compatible store) or HUM_FS_DIR (local directory)")
	}

	if v := getenv("HUM_MASTER_KEY"); v != "" {
		k, err := decodeKey(v)
		if err != nil {
			bad("HUM_MASTER_KEY", err.Error())
		}
		c.MasterKey = k
	}
	c.Git = GitEnv{
		WorkDir:        getenv("HUM_GIT_WORKDIR"),
		CommitterName:  or(getenv("HUM_GIT_COMMITTER_NAME"), "hum"),
		CommitterEmail: or(getenv("HUM_GIT_COMMITTER_EMAIL"), "hum@localhost"),
		Host:           strings.ToLower(getenv("HUM_GIT_HOST")),
		Username:       getenv("HUM_GIT_USERNAME"),
		Password:       getenv("HUM_GIT_PASSWORD"),
		SSHCommand:     getenv("HUM_GIT_SSH_COMMAND"),
	}
	if f := getenv("HUM_GIT_PASSWORD_FILE"); f != "" {
		if c.Git.Password != "" {
			bad("HUM_GIT_PASSWORD_FILE", "set HUM_GIT_PASSWORD or HUM_GIT_PASSWORD_FILE, not both")
		} else if b, err := readFile(f); err != nil {
			bad("HUM_GIT_PASSWORD_FILE", err.Error())
		} else {
			c.Git.Password = strings.TrimSpace(string(b))
		}
	}
	switch {
	case c.Git.Username != "" && c.Git.Host == "":
		bad("HUM_GIT_HOST", "required with HUM_GIT_USERNAME: credentials go to that host only")
	case c.Git.Username != "" && c.Git.Password == "":
		bad("HUM_GIT_PASSWORD", "required with HUM_GIT_USERNAME (or HUM_GIT_PASSWORD_FILE)")
	case c.Git.Username == "" && c.Git.Password != "":
		bad("HUM_GIT_USERNAME", "required with HUM_GIT_PASSWORD")
	case c.Git.Host != "" && strings.ContainsAny(c.Git.Host, "/:@ "):
		bad("HUM_GIT_HOST", "a bare host name like github.com")
	}
	c.WebhookAllowHTTP = getenv("HUM_WEBHOOK_ALLOW_HTTP") == "true"
	// Separate from ALLOW_HTTP: a deployment trying http locally must not
	// also let webhooks reach loopback, private or metadata addresses.
	c.WebhookAllowInternal = getenv("HUM_WEBHOOK_ALLOW_INTERNAL") == "true"

	switch v := or(getenv("HUM_RETENTION"), "off"); v {
	case "on":
		c.Retention.Enabled = true
	case "off":
	default:
		bad("HUM_RETENTION", "must be on or off")
	}
	c.Retention.MaxHold = pgcore.RetentionMaxHold
	for _, d := range []struct {
		name string
		to   *time.Duration
	}{
		{"HUM_RETENTION_MIN_AGE", &c.Retention.MinAge},
		{"HUM_RETENTION_GRACE", &c.Retention.Grace},
		{"HUM_RETENTION_MAX_HOLD", &c.Retention.MaxHold},
	} {
		if v := getenv(d.name); v != "" {
			x, err := time.ParseDuration(v)
			if err != nil || x <= 0 {
				bad(d.name, "must be a positive duration like 24h")
			}
			*d.to = x
		}
	}
	if g := c.Retention.Grace; g > 0 && g < minRetentionGrace {
		bad("HUM_RETENTION_GRACE", "must be at least "+minRetentionGrace.String())
	}
	if v := getenv("HUM_RETENTION_SWEEP_PATHS"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			bad("HUM_RETENTION_SWEEP_PATHS", "must be a whole number > 0")
		}
		c.Retention.SweepPaths = n
	}
	switch v := or(getenv("HUM_RECLASSIFY"), "on"); v {
	case "on":
	case "off":
		c.Reclassify = false
	default:
		bad("HUM_RECLASSIFY", "must be on or off")
	}
	if v := getenv("HUM_RECLASSIFY_INTERVAL"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d <= 0 {
			bad("HUM_RECLASSIFY_INTERVAL", "must be a positive duration like 30s")
		}
		c.ReclassifyEvery = d
	}

	if v := getenv("HUM_LOG_LEVEL"); v != "" {
		if err := c.LogLevel.UnmarshalText([]byte(v)); err != nil {
			bad("HUM_LOG_LEVEL", "must be debug, info, warn or error")
		}
	}
	if v := getenv("HUM_DRAIN_DELAY"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d < 0 {
			bad("HUM_DRAIN_DELAY", "must be a duration >= 0 like 5s")
		}
		c.DrainDelay = d
	}
	if v := getenv("HUM_SHUTDOWN_TIMEOUT"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d <= 0 {
			bad("HUM_SHUTDOWN_TIMEOUT", "must be a positive duration like 20s")
		}
		c.ShutdownTimeout = d
	}
	return c, errors.Join(errs...)
}

// readFile is os.ReadFile; a variable so tests need no files.
var readFile = os.ReadFile

func or(v, def string) string {
	if v == "" {
		return def
	}
	return v
}

// decodeKey accepts 32 bytes as 64 hex characters or standard/URL base64.
func decodeKey(s string) ([]byte, error) {
	s = strings.TrimSpace(s)
	if b, err := hex.DecodeString(s); err == nil && len(b) == 32 {
		return b, nil
	}
	for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding} {
		if b, err := enc.DecodeString(s); err == nil && len(b) == 32 {
			return b, nil
		}
	}
	return nil, errors.New("must be 32 bytes in hex (64 characters) or base64; generate one with: openssl rand -base64 32")
}

// subKey derives a purpose-bound key from the master key, so one secret in
// the deployment config never keys two different things directly.
func subKey(master []byte, purpose string) []byte {
	m := hmac.New(sha256.New, master)
	m.Write([]byte("hum-subkey-v1\x00" + purpose))
	return m.Sum(nil)
}
