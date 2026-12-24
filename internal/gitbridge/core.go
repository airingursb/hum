package gitbridge

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
	"github.com/airingursb/hum/internal/merge"
)

// Core is what gitbridge needs from core: core.Bridge and core.PolicyReader
// (the policy version, to cache path levels during an export), plus
// ListTree, ReadFiles and ResolveGit from core.Reader and ListRepos from
// core.Repos. core.Service satisfies it.
type Core interface {
	core.Bridge
	core.PolicyReader
	ListTree(ctx context.Context, c core.Caller, req core.ListTreeRequest) (core.TreePage, error)
	ReadFiles(ctx context.Context, c core.Caller, req core.ReadFilesRequest) (core.ReadFilesResult, error)
	ResolveGit(ctx context.Context, c core.Caller, repo string, gitSHA string) (core.GitResolution, error)
	ListRepos(ctx context.Context, c core.Caller) ([]core.Repo, error)
}

var _ Core = (core.Service)(nil)

// Identity is a fixed committer identity from deployment config (12.4).
type Identity struct {
	Name  string
	Email string
}

// Config is deployment configuration for the bridge.
type Config struct {
	// Git is the git binary; default "git" from PATH.
	Git string
	// WorkDir holds temporary clones during a job (removed afterwards); default
	// os.TempDir(). Nothing in it is needed after a job ends (12.2, 12.4).
	WorkDir string
	// Committer is the fixed platform identity of exported commits (12.4),
	// e.g. {"hum", "hum@noreply.example.com"}. Required for export.
	Committer Identity
	// Credentials for fetch and push (D22). Optional.
	Credentials CredentialFunc
	// Matcher decides which retention rule covers a path; default
	// merge.RetentionMatcher, the pattern semantics of .hum/merge.yaml (6.8,
	// 6.13; #131).
	Matcher core.RetentionMatcher
	// Content opens file content for pushing blobs; default reads through
	// core.Reader.ReadFiles (following DownloadURL for large files).
	Content ContentSource
	// HTTPClient fetches DownloadURLs for the default Content; default
	// http.DefaultClient.
	HTTPClient *http.Client
	// VerifyEvery re-reads the tree from core every N commits and compares
	// tree hashes (import 12.2 step 5, export 12.4 step 5). 0 means 1 (every
	// commit, as the design asks); negative disables it (tests, benchmarks).
	VerifyEvery int
	// BatchSize is how many changesets the exporter asks for per call and
	// pushes per round; default 200.
	BatchSize int
}

func (c *Config) withDefaults() Config {
	out := *c
	if out.Git == "" {
		out.Git = "git"
	}
	if out.WorkDir == "" {
		out.WorkDir = os.TempDir()
	}
	if out.Matcher == nil {
		out.Matcher = merge.RetentionMatcher{}
	}
	if out.HTTPClient == nil {
		out.HTTPClient = http.DefaultClient
	}
	if out.VerifyEvery == 0 {
		out.VerifyEvery = 1
	}
	if out.BatchSize <= 0 {
		out.BatchSize = 200
	}
	return out
}

// ContentSource opens a file's content at a version, for writing blob
// objects before a push. size is the expected length.
type ContentSource interface {
	Open(ctx context.Context, c core.Caller, version, path string, blob core.Hash) (io.ReadCloser, error)
}

type readerContent struct {
	core Core
	http *http.Client
}

func (r readerContent) Open(ctx context.Context, c core.Caller, version, path string, blob core.Hash) (io.ReadCloser, error) {
	res, err := r.core.ReadFiles(ctx, c, core.ReadFilesRequest{Version: version, Files: []core.FileReadSpec{{Path: path}}})
	if err != nil {
		return nil, err
	}
	if len(res.Files) != 1 || !res.Files[0].Exists {
		return nil, fmt.Errorf("gitbridge: %s missing at %s", path, version)
	}
	f := res.Files[0]
	if f.Purged != nil {
		// 13.9: the content was hard-deleted; the commit that needs it
		// cannot be built. Its git sha1 is still known, but writing a
		// commit whose blob is missing would break the push.
		return nil, &core.Error{Code: apierr.Purged, Details: f.Purged,
			Message: fmt.Sprintf("%s at %s was purged (record %d); a git commit holding it cannot be exported", path, version, f.Purged.Record)}
	}
	if f.Blob != blob {
		return nil, fmt.Errorf("gitbridge: %s at %s has another blob than the changeset says", path, version)
	}
	if f.DownloadURL == "" {
		return io.NopCloser(strings.NewReader(string(f.Content))), nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, f.DownloadURL, nil)
	if err != nil {
		return nil, err
	}
	resp, err := r.http.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, fmt.Errorf("gitbridge: download %s: HTTP %d", path, resp.StatusCode)
	}
	return resp.Body, nil
}

// findRepo looks a repo up by name.
func findRepo(ctx context.Context, cc Core, c core.Caller, name string) (core.Repo, error) {
	repos, err := cc.ListRepos(ctx, c)
	if err != nil {
		return core.Repo{}, err
	}
	for _, r := range repos {
		if r.Name == name {
			return r, nil
		}
	}
	return core.Repo{}, &core.Error{Code: apierr.NotFound, Message: "repo " + name + " not found"}
}

func isNotFound(err error) bool {
	var ce *core.Error
	return errors.As(err, &ce) && ce.Code == apierr.NotFound
}

// coreTree reads every file under prefix at version from core and returns
// the git tree it implies, leaving out paths skip says to (export 12.11).
// It is the "recompute from the interval table" side of tree verification.
func coreTree(ctx context.Context, cc Core, c core.Caller, version, prefix string, skip func(rel string) bool) (*Tree, map[string]core.Hash, error) {
	type item struct {
		rel  string
		mode core.Mode
		blob core.Hash
		path string
	}
	var files []item
	var list func(dir string) error
	list = func(dir string) error {
		cursor := ""
		for {
			page, err := cc.ListTree(ctx, c, core.ListTreeRequest{Version: version, Path: dir, Depth: 1, Page: core.Page{Cursor: cursor, Limit: core.MaxPageLimit}})
			if err != nil {
				return err
			}
			for _, e := range page.Entries {
				if e.Type == core.EntryDir {
					if err := list(dir + e.Name + "/"); err != nil {
						return err
					}
					continue
				}
				p := dir + e.Name
				rel := strings.TrimPrefix(p, prefix)
				// Skip first: retention may reclaim a skipped path's history
				// (6.13), and the export never needs it. A pruned path the
				// export does need breaks the reclaim invariant.
				if skip != nil && skip(rel) {
					continue
				}
				if e.Pruned {
					return fmt.Errorf("gitbridge: %s pruned at %s but not skipped by export", p, version)
				}
				files = append(files, item{rel: rel, mode: e.Mode, blob: e.Blob, path: p})
			}
			if page.NextCursor == "" {
				return nil
			}
			cursor = page.NextCursor
		}
	}
	if err := list(prefix); err != nil {
		if isNotFound(err) {
			return NewTree(), map[string]core.Hash{}, nil // nothing under prefix at this version
		}
		return nil, nil, err
	}
	hashes := make([]core.Hash, 0, len(files))
	for _, f := range files {
		if f.mode != core.ModeGitlink {
			hashes = append(hashes, f.blob)
		}
	}
	infos, err := blobInfos(ctx, cc, hashes)
	if err != nil {
		return nil, nil, err
	}
	t := NewTree()
	blobs := make(map[string]core.Hash, len(files))
	for _, f := range files {
		gm, err := GitMode(f.mode)
		if err != nil {
			return nil, nil, err
		}
		var id core.SHA1
		if f.mode == core.ModeGitlink {
			if id, err = readGitlink(ctx, cc, c, version, f.path); err != nil {
				return nil, nil, err
			}
		} else {
			info, ok := infos[f.blob]
			if !ok {
				return nil, nil, fmt.Errorf("gitbridge: no blob info for %s", f.path)
			}
			id = info.GitSHA1
		}
		t.Set(f.rel, FileEntry{Mode: gm, ID: id})
		blobs[f.rel] = f.blob
	}
	return t, blobs, nil
}

const blobInfoChunk = 1000

func blobInfos(ctx context.Context, cc Core, hashes []core.Hash) (map[core.Hash]core.BlobInfo, error) {
	out := map[core.Hash]core.BlobInfo{}
	seen := map[core.Hash]bool{}
	var uniq []core.Hash
	for _, h := range hashes {
		if !seen[h] {
			seen[h] = true
			uniq = append(uniq, h)
		}
	}
	for len(uniq) > 0 {
		n := min(len(uniq), blobInfoChunk)
		m, err := cc.BlobInfo(ctx, uniq[:n])
		if err != nil {
			return nil, err
		}
		for k, v := range m {
			out[k] = v
		}
		uniq = uniq[n:]
	}
	return out, nil
}

// readGitlink reads a gitlink's content: the submodule commit id as 40 hex
// characters (assumed encoding of core's "content is the external commit
// id"; surrounding whitespace is ignored).
func readGitlink(ctx context.Context, cc Core, c core.Caller, version, path string) (core.SHA1, error) {
	res, err := cc.ReadFiles(ctx, c, core.ReadFilesRequest{Version: version, Files: []core.FileReadSpec{{Path: path}}})
	if err != nil {
		return core.SHA1{}, err
	}
	if len(res.Files) != 1 || !res.Files[0].Exists {
		return core.SHA1{}, fmt.Errorf("gitbridge: gitlink %s missing at %s", path, version)
	}
	return ParseSHA(strings.TrimSpace(string(res.Files[0].Content)))
}
