package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/client"
)

// commonOpts are the flags every subcommand takes.
type commonOpts struct {
	server, keyFile, repo, dir, out, pgDSN string
	maxRetries                             int
	allowSkip                              bool
	httpTimeout                            time.Duration
	seed                                   uint64
}

func (o *commonOpts) register(fs *flag.FlagSet, dirDefault string) {
	fs.StringVar(&o.server, "server", "", "humd base address (default $HUM_SERVER)")
	fs.StringVar(&o.keyFile, "key-file", "", "file holding an admin key (default $HUM_KEY, then $HUM_KEY_FILE)")
	fs.StringVar(&o.repo, "repo", "", "existing repo name, created with `humd repo create` (required)")
	fs.StringVar(&o.dir, "dir", "", "directory under the repo to write into (default "+dirDefault+"-<run id>, fresh each run)")
	fs.StringVar(&o.out, "out", "", "JSON report path (default <tmp>/genrepo-<run id>/<command>.json)")
	fs.StringVar(&o.pgDSN, "pg-dsn", "", "optional PostgreSQL DSN of the same humd, for checks the HTTP API cannot do yet")
	fs.BoolVar(&o.allowSkip, "allow-skip", false, "let the report pass with skipped checks (for quick runs; never for acceptance)")
	fs.IntVar(&o.maxRetries, "max-retries", 8, "retries of one call on REF_MOVED, 5xx and network errors, always with the same idempotency key")
	fs.DurationVar(&o.httpTimeout, "http-timeout", 2*time.Minute, "timeout of one HTTP request")
	fs.Uint64Var(&o.seed, "seed", 0, "random seed for generated names and content (0 = random)")
}

// conn is one connection to humd plus the run's naming.
type conn struct {
	server, key, repo string
	runID             string
	c                 *client.Client
	hc                *http.Client
	maxRetries        int
}

func newRunID() string {
	var b [3]byte
	_, _ = rand.Read(b[:])
	return time.Now().UTC().Format("20060102t150405") + "-" + hex.EncodeToString(b[:])
}

func dial(o *commonOpts, getenv func(string) string, runID string) (*conn, error) {
	if o.repo == "" {
		return nil, errors.New("--repo is required")
	}
	if strings.ContainsAny(o.repo, "/ ") {
		return nil, fmt.Errorf("--repo is a repo name like demo, got %q", o.repo)
	}
	cfg, err := client.LoadConfig(getenv, client.Overrides{Server: o.server, KeyFile: o.keyFile})
	if err != nil {
		return nil, err
	}
	hc := &http.Client{
		Timeout: o.httpTimeout,
		Transport: &http.Transport{
			Proxy:               http.ProxyFromEnvironment, // skips loopback addresses by itself
			MaxIdleConns:        256,
			MaxIdleConnsPerHost: 256,
			IdleConnTimeout:     90 * time.Second,
		},
	}
	c := client.New(cfg.Server, cfg.Key)
	c.HTTP = hc
	c.MaxRetries = -1 // genrepo retries itself, so it can count and log every retry
	c.UserAgent = "hum-genrepo/" + client.Version
	return &conn{server: cfg.Server, key: cfg.Key, repo: o.repo, runID: runID, c: c, hc: hc, maxRetries: o.maxRetries}, nil
}

// abs returns /<repo>/<rel>.
func (k *conn) abs(rel string) string { return "/" + k.repo + "/" + strings.TrimPrefix(rel, "/") }

func defaultOut(runID, command string) string {
	return filepath.Join(os.TempDir(), "genrepo-"+runID, command+".json")
}

// retryable reports whether a failed call may be sent again with the same
// idempotency key: network errors, 5xx, and codes the server marks retryable
// (REF_MOVED, IDEM_IN_PROGRESS, RATE_LIMITED, ...).
func retryable(err error) bool {
	e, ok := client.AsError(err)
	if !ok {
		return false
	}
	if e.Local && e.Status == 0 {
		return true
	}
	if e.Status >= 500 {
		return true
	}
	if spec, ok := apierr.Specs[e.Code]; ok {
		return spec.Retryable
	}
	return e.Retryable
}

// retry runs f until it succeeds, fails for good, or uses up maxRetries.
// f must send the same request with the same idempotency key every time.
func (k *conn) retry(ctx context.Context, f func() error) (retries int, err error) {
	for attempt := 0; ; attempt++ {
		err = f()
		if err == nil || attempt >= k.maxRetries || !retryable(err) || ctx.Err() != nil {
			return attempt, err
		}
		wait := time.Duration(20<<min(attempt, 7)) * time.Millisecond
		if e, ok := client.AsError(err); ok && e.RetryAfter > 0 {
			wait = min(e.RetryAfter, 10*time.Second)
		}
		wait += time.Duration(randN(uint64(wait/2) + 1))
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return attempt, err
		case <-t.C:
		}
	}
}

// The call wrappers below return the number of retries next to the result.

func (k *conn) open(ctx context.Context, title string, paths []string, key string) (d *client.DraftOpened, retries int, err error) {
	retries, err = k.retry(ctx, func() (e error) {
		d, e = k.c.OpenDraft(ctx, client.OpenDraftRequest{Title: title, Paths: paths}, key)
		return e
	})
	return d, retries, err
}

func (k *conn) write(ctx context.Context, draft string, rev int, changes []client.Change, key string) (r *client.RevisionResult, retries int, err error) {
	retries, err = k.retry(ctx, func() (e error) {
		r, e = k.c.WriteChanges(ctx, draft, client.ChangesRequest{ExpectedRev: rev, Changes: changes}, key)
		return e
	})
	return r, retries, err
}

func (k *conn) merge(ctx context.Context, draft string, rev int, key string) (m *client.MergeResponse, retries int, err error) {
	retries, err = k.retry(ctx, func() (e error) {
		m, e = k.c.Merge(ctx, draft, rev, key)
		return e
	})
	return m, retries, err
}

func (k *conn) read(ctx context.Context, path, ref string) (f *client.FileResponse, retries int, err error) {
	retries, err = k.retry(ctx, func() (e error) {
		f, e = k.c.ReadFile(ctx, client.ReadFileRequest{Path: path, Ref: ref})
		return e
	})
	return f, retries, err
}

func (k *conn) tree(ctx context.Context, path, cursor string, limit int) (t *client.TreeResponse, err error) {
	_, err = k.retry(ctx, func() (e error) {
		t, e = k.c.Tree(ctx, client.TreeRequest{Path: path, Cursor: cursor, Limit: limit})
		return e
	})
	return t, err
}

// head returns main's head version number, read from a one-entry listing
// of the repo root.
func (k *conn) head(ctx context.Context) (int64, error) {
	t, err := k.tree(ctx, "/"+k.repo+"/", "", 1)
	if err != nil {
		return 0, err
	}
	return t.Seq, nil
}

// rawResp is a response read without the typed client, headers included.
type rawResp struct {
	Status int
	Header http.Header
	Body   []byte
}

// raw sends one request without retries; used for replay checks and for
// routes the typed client has no method for.
func (k *conn) raw(ctx context.Context, method, path string, q url.Values, body []byte, idemKey string) (*rawResp, error) {
	target := k.server + "/api/v1" + path
	if len(q) > 0 {
		target += "?" + q.Encode()
	}
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, target, rd)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+k.key)
	req.Header.Set("User-Agent", "hum-genrepo/"+client.Version)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if idemKey != "" {
		req.Header.Set("Idempotency-Key", idemKey)
	}
	resp, err := k.hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	return &rawResp{Status: resp.StatusCode, Header: resp.Header, Body: b}, nil
}

// routeMissing reports whether a 404 means "this server has no such
// endpoint" rather than "no such object".
func routeMissing(r *rawResp) bool {
	if r.Status != http.StatusNotFound {
		return false
	}
	var env struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	_ = json.Unmarshal(r.Body, &env)
	return env.Error.Code == string(apierr.NotFound) && strings.HasPrefix(env.Error.Message, "no such endpoint")
}

// errFields splits an error into what the outcome log keeps.
func errFields(err error) (code, msg string, status int, raw json.RawMessage) {
	if e, ok := client.AsError(err); ok {
		return string(e.Code), e.Message, e.Status, e.Raw
	}
	return "", err.Error(), 0, nil
}

func addChange(path string, content []byte) client.Change {
	return client.Change{Path: path, Op: "add", ContentB64: client.InlineContent(content)}
}

func modifyChange(path, baseBlob string, content []byte) client.Change {
	b := baseBlob
	return client.Change{Path: path, Op: "modify", BaseBlob: &b, ContentB64: client.InlineContent(content)}
}

// putChange adds or modifies path to content according to what f says.
func putChange(path string, f *client.FileResponse, content []byte) client.Change {
	if f != nil && f.Exists {
		return modifyChange(path, f.Blob, content)
	}
	return addChange(path, content)
}

// fileText returns the text content of a read, "" when absent.
func fileText(f *client.FileResponse) (string, error) {
	if f == nil || !f.Exists {
		return "", nil
	}
	if f.Content != nil {
		return *f.Content, nil
	}
	if f.Truncated || f.DownloadURL != "" {
		return "", fmt.Errorf("%s: content not inline (size %d)", f.Path, f.Size)
	}
	return "", fmt.Errorf("%s: no text content in read", f.Path)
}
