package api

import (
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/airingursb/hum/internal/core"
)

// Single-object reads: one changeset, git commit -> changeset, and the
// retention rule of a path (9.2). Per-path filtering is core's.

func (rc *reqCtx) getChangeset() (int, any, error) {
	seq, err := strconv.ParseInt(rc.r.PathValue("seq"), 10, 64)
	if err != nil || seq < 1 {
		return 0, nil, badArg("seq must be an integer of 1 or more")
	}
	cs, err := rc.s.core.Changeset(rc.r.Context(), rc.caller, refParam(rc.r.URL.Query(), "ref"), seq)
	if err != nil {
		return 0, nil, err
	}
	return http.StatusOK, toChangeset(cs), nil
}

type wireChangesetFile struct {
	Path      string  `json:"path"`
	Op        string  `json:"op"`
	OldBlob   *string `json:"old_blob"`
	NewBlob   *string `json:"new_blob"`
	OldMode   *string `json:"old_mode"`
	NewMode   *string `json:"new_mode"`
	MergeKind string  `json:"merge_kind,omitempty"`
}

type wireChangeset struct {
	Ref             string              `json:"ref"`
	Seq             int64               `json:"seq"`
	Hash            string              `json:"hash"`
	ParentHash      string              `json:"parent_hash"`
	Kind            string              `json:"kind"`
	Message         string              `json:"message"`
	By              wireProvenance      `json:"by"`
	DraftID         *string             `json:"draft_id"`
	DraftRev        *int                `json:"draft_rev"`
	AutoMergedFiles int                 `json:"auto_merged_files"`
	FileCount       int                 `json:"file_count"`
	Files           []wireChangesetFile `json:"files"`
	GitCommits      []string            `json:"git_commits"`
	CreatedAt       string              `json:"created_at"`
}

func changesetKindStr(k core.ChangesetKind) string {
	switch k {
	case core.ChangesetNormal:
		return "normal"
	case core.ChangesetRevert:
		return "revert"
	case core.ChangesetImport:
		return "import"
	}
	return ""
}

func mergeKindStr(k core.MergeKind) string {
	switch k {
	case core.MergeAsIs:
		return "as_is"
	case core.MergeDiff3:
		return "diff3"
	case core.MergeAppend:
		return "append"
	}
	return ""
}

func toChangesetFiles(in []core.ChangesetFile) []wireChangesetFile {
	out := make([]wireChangesetFile, 0, len(in))
	for _, f := range in {
		out = append(out, wireChangesetFile{
			Path:      f.Path,
			Op:        fileOpStr(f.Op),
			OldBlob:   hashPtr(f.OldBlob),
			NewBlob:   hashPtr(f.NewBlob),
			OldMode:   modeOmit(f.OldMode),
			NewMode:   modeOmit(f.NewMode),
			MergeKind: mergeKindStr(f.MergeKind),
		})
	}
	return out
}

// wireHiddenChangeset is openapi HiddenChangeset: a changeset none of whose
// files the caller can read (13.4, D43). It says only that ref@seq exists.
type wireHiddenChangeset struct {
	Hidden    bool   `json:"hidden"`
	Ref       string `json:"ref"`
	Seq       int64  `json:"seq"`
	CreatedAt string `json:"created_at"`
}

// toChangeset renders a changeset, or the HiddenChangeset placeholder when
// core marked it Hidden: then nothing but ref, seq and created_at is sent,
// whatever else core left in the struct.
func toChangeset(c core.Changeset) any {
	if c.Hidden {
		return wireHiddenChangeset{Hidden: true, Ref: c.Ref, Seq: c.Seq, CreatedAt: timeStr(c.CreatedAt)}
	}
	return wireChangeset{
		Ref:             c.Ref,
		Seq:             c.Seq,
		Hash:            hashStr(c.Hash),
		ParentHash:      hashStr(c.ParentHash),
		Kind:            changesetKindStr(c.Kind),
		Message:         c.Message,
		By:              toProvenance(c.By),
		DraftID:         strPtr(c.DraftID),
		DraftRev:        intPtr(c.DraftRev),
		AutoMergedFiles: c.AutoMergedFiles,
		FileCount:       c.FileCount,
		Files:           toChangesetFiles(c.Files),
		GitCommits:      gitCommitStrs(c.GitCommits),
		CreatedAt:       timeStr(c.CreatedAt),
	}
}

// gitCommitStrs is git_commits, sorted so the reply is stable; [] when none.
func gitCommitStrs(in []core.SHA1) []string {
	out := make([]string, 0, len(in))
	for _, s := range in {
		out = append(out, sha1Str(s))
	}
	slices.Sort(out)
	return out
}

var gitPrefixRE = regexp.MustCompile(`^[0-9a-f]{7,40}$`)

func (rc *reqCtx) resolveGitCommit() (int, any, error) {
	q := rc.r.URL.Query()
	repo, err := required(q, "repo")
	if err != nil {
		return 0, nil, err
	}
	if err := validRepoName("repo", repo); err != nil {
		return 0, nil, err
	}
	git, err := required(q, "git")
	if err != nil {
		return 0, nil, err
	}
	if !gitPrefixRE.MatchString(git) {
		return 0, nil, badArg("git must be 7 to 40 lowercase hex characters")
	}
	res, err := rc.s.core.ResolveGit(rc.r.Context(), rc.caller, repo, git)
	if err != nil {
		return 0, nil, err
	}
	name := strings.Trim(res.Repo, "/") // core may give the prefix /<name>/
	if name == "" {
		name = repo
	}
	return http.StatusOK, wireGitResolution{Repo: name, Git: sha1Str(res.GitSHA), Ref: res.Ref, Seq: res.Seq, Relation: gitRelationStr(res.Relation)}, nil
}

type wireGitResolution struct {
	Repo     string `json:"repo"`
	Git      string `json:"git"`
	Ref      string `json:"ref"`
	Seq      int64  `json:"seq"`
	Relation string `json:"relation"`
}

func gitRelationStr(r core.GitRelation) string {
	switch r {
	case core.GitOneToOne:
		return "one_to_one"
	case core.GitSideMerge:
		return "side_merge"
	case core.GitExported:
		return "exported"
	}
	return ""
}

func (rc *reqCtx) getRetention() (int, any, error) {
	q := rc.r.URL.Query()
	path, err := required(q, "path")
	if err != nil {
		return 0, nil, err
	}
	info, err := rc.s.core.Retention(rc.r.Context(), rc.caller, path, refParam(q, "ref"))
	if err != nil {
		return 0, nil, err
	}
	return http.StatusOK, toRetention(path, info), nil
}

type wireRetentionRule struct {
	Pattern      string `json:"pattern"`
	KeepVersions *int   `json:"keep_versions"`
	KeepDays     *int   `json:"keep_days"`
	Export       string `json:"export"`
}

type wireRetention struct {
	Path          string             `json:"path"`
	Keep          string             `json:"keep"`
	Repo          string             `json:"repo,omitempty"`
	Rule          *wireRetentionRule `json:"rule,omitempty"`
	RuleSetSeq    *int64             `json:"rule_set_seq,omitempty"`
	OldestKept    string             `json:"oldest_kept,omitempty"`
	PrunedRanges  *int               `json:"pruned_ranges,omitempty"`
	PrunedChanges *int64             `json:"pruned_changes,omitempty"`
}

// toRetention renders RetentionInfo: {"path","keep":"all"} when no rule
// matches, every field otherwise (openapi RetentionInfo).
func toRetention(path string, in core.RetentionInfo) wireRetention {
	if in.Path != "" {
		path = in.Path
	}
	if in.Rule == nil || in.Keep == "all" {
		return wireRetention{Path: path, Keep: "all"}
	}
	seq, ranges, changes := in.RuleSetSeq, in.PrunedRanges, in.PrunedChanges
	return wireRetention{
		Path: path,
		Keep: "limited",
		Repo: in.Repo,
		Rule: &wireRetentionRule{
			Pattern:      in.Rule.Pattern,
			KeepVersions: intPtr(in.Rule.KeepVersions),
			KeepDays:     intPtr(in.Rule.KeepDays),
			Export:       "skip", // core.ExportSkip is the only value (12.11)
		},
		RuleSetSeq:    &seq,
		OldestKept:    in.OldestKept,
		PrunedRanges:  &ranges,
		PrunedChanges: &changes,
	}
}
