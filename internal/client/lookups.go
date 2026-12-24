package client

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
)

// Repos and single-object lookups: POST and GET /repos, GET /retention and
// GET /resolve.

// CreateRepoRequest is the body of POST /repos.
type CreateRepoRequest struct {
	Name         string `json:"name"`
	ExportRemote string `json:"export_remote,omitempty"`
	// ExportMaxLevel is the highest level a git export of the repo may
	// contain, a level id (GET /levels; LevelList.Lookup turns a name
	// into one). nil: the deployment default (D43 Q10).
	ExportMaxLevel *int `json:"export_max_level,omitempty"`
}

// Repo is one repo, a top-level prefix /<name>/ (schema Repo, D2).
type Repo struct {
	Name            string  `json:"name"`
	Prefix          string  `json:"prefix"`
	Mode            string  `json:"mode"`
	RemoteURL       *string `json:"remote_url,omitempty"`
	DefaultBranch   *string `json:"default_branch,omitempty"`
	ExportRemote    *string `json:"export_remote,omitempty"`
	LegacyRef       *string `json:"legacy_ref,omitempty"`
	CutoverSeq      *int64  `json:"cutover_seq,omitempty"`
	LastExportedSeq *int64  `json:"last_exported_seq,omitempty"`
	LastExportedSHA *string `json:"last_exported_sha,omitempty"`
	// ExportMaxLevel is the repo's export cap, a level id; nil: the
	// deployment default (v0.2).
	ExportMaxLevel *int   `json:"export_max_level,omitempty"`
	CreatedAt      string `json:"created_at"`

	Raw json.RawMessage `json:"-"`
}

// RepoList is the body of GET /repos.
type RepoList struct {
	Repos []Repo `json:"repos"`

	Raw json.RawMessage `json:"-"`
}

// RetentionRule is the rule that matched a path (6.13).
type RetentionRule struct {
	Pattern      string `json:"pattern"`
	KeepVersions *int   `json:"keep_versions,omitempty"`
	KeepDays     *int   `json:"keep_days,omitempty"`
	Export       string `json:"export,omitempty"`
}

// RetentionInfo is the body of GET /retention. Keep is "all" (no rule; the
// other fields are omitted) or "limited".
type RetentionInfo struct {
	Path          string         `json:"path"`
	Keep          string         `json:"keep"`
	Repo          string         `json:"repo,omitempty"`
	Rule          *RetentionRule `json:"rule,omitempty"`
	RuleSetSeq    *int64         `json:"rule_set_seq,omitempty"`
	OldestKept    string         `json:"oldest_kept,omitempty"`
	PrunedRanges  *int           `json:"pruned_ranges,omitempty"`
	PrunedChanges *int64         `json:"pruned_changes,omitempty"`

	Raw json.RawMessage `json:"-"`
}

// GitResolution is the body of GET /resolve: which changeset a git commit
// became. Relation is one_to_one, side_merge or exported.
type GitResolution struct {
	Repo     string `json:"repo"`
	Git      string `json:"git"`
	Ref      string `json:"ref"`
	Seq      int64  `json:"seq"`
	Relation string `json:"relation"`

	Raw json.RawMessage `json:"-"`
}

// CreateRepo creates a repo: POST /repos (admin).
func (c *Client) CreateRepo(ctx context.Context, r CreateRepoRequest, idemKey string) (*Repo, error) {
	var out Repo
	res, err := c.do(ctx, call{method: http.MethodPost, path: "/repos", body: r,
		idemKey: c.idemKey(idemKey), want: http.StatusCreated}, &out)
	if err != nil {
		return nil, err
	}
	out.Raw = res.body
	return &out, nil
}

// ListRepos lists the repos the key can read: GET /repos.
func (c *Client) ListRepos(ctx context.Context) (*RepoList, error) {
	var out RepoList
	res, err := c.do(ctx, call{method: http.MethodGet, path: "/repos"}, &out)
	if err != nil {
		return nil, err
	}
	out.Raw = res.body
	return &out, nil
}

// Retention says which retention rule applies to path at ref ("" = main):
// GET /retention.
func (c *Client) Retention(ctx context.Context, path, ref string) (*RetentionInfo, error) {
	q := url.Values{"path": {path}}
	setIf(q, "ref", ref)
	var out RetentionInfo
	res, err := c.do(ctx, call{method: http.MethodGet, path: "/retention", query: q}, &out)
	if err != nil {
		return nil, err
	}
	out.Raw = res.body
	return &out, nil
}

// ResolveGit maps a git commit id (7 to 40 lowercase hex) in repo to a
// changeset: GET /resolve.
func (c *Client) ResolveGit(ctx context.Context, repo, git string) (*GitResolution, error) {
	q := url.Values{"repo": {repo}, "git": {git}}
	var out GitResolution
	res, err := c.do(ctx, call{method: http.MethodGet, path: "/resolve", query: q}, &out)
	if err != nil {
		return nil, err
	}
	out.Raw = res.body
	return &out, nil
}
