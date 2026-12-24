package api

import (
	"context"
	"encoding/hex"
	"net/http"
	"regexp"

	"github.com/airingursb/hum/internal/core"
)

// Repo endpoints (6.8, D2). Who may create and which repos a key may list
// is core's (Repos comments); the HTTP layer checks x-hum-ops and the name.

// repoNameRE is the RepoName schema of api/openapi.yaml.
var repoNameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,62}$`)

func validRepoName(field, name string) error {
	if !repoNameRE.MatchString(name) {
		return badArg(field + " must match [a-z0-9][a-z0-9._-]{0,62}")
	}
	return nil
}

type createRepoReq struct {
	Name           *string `json:"name"`
	ExportRemote   string  `json:"export_remote"`
	ExportMaxLevel *int64  `json:"export_max_level"`
}

func (rc *reqCtx) createRepo() (writeOp, error) {
	var req createRepoReq
	if err := rc.decodeBody(&req); err != nil {
		return writeOp{}, err
	}
	if req.Name == nil {
		return writeOp{}, badArg("name is required")
	}
	if err := validRepoName("name", *req.Name); err != nil {
		return writeOp{}, err
	}
	in := core.CreateRepoRequest{Name: *req.Name, ExportRemote: req.ExportRemote}
	if req.ExportMaxLevel != nil {
		// openapi Level, as max_level of POST /keys. Whether the level is
		// configured is core's (D43 Q10); null or omitted is the
		// deployment default.
		if *req.ExportMaxLevel < 0 || *req.ExportMaxLevel > MaxLevelID {
			return writeOp{}, badArg("export_max_level must be a level id from 0 to 32767 (GET /levels)")
		}
		l := core.Level(*req.ExportMaxLevel)
		in.ExportMaxLevel = &l
	}
	return writeOp{
		status: http.StatusCreated,
		run: func(ctx context.Context, idem *core.Idempotency) (any, error) {
			in.Idem = idem
			return rc.s.core.CreateRepo(ctx, rc.caller, in)
		},
		wire: wireAs(func(r core.Repo) any { return toRepo(r) }),
	}, nil
}

func (rc *reqCtx) listRepos() (int, any, error) {
	repos, err := rc.s.core.ListRepos(rc.r.Context(), rc.caller)
	if err != nil {
		return 0, nil, err
	}
	out := wireRepoList{Repos: make([]wireRepo, 0, len(repos))}
	for _, r := range repos {
		out.Repos = append(out.Repos, toRepo(r))
	}
	return http.StatusOK, out, nil
}

type wireRepo struct {
	Name            string  `json:"name"`
	Prefix          string  `json:"prefix"`
	Mode            string  `json:"mode"`
	RemoteURL       *string `json:"remote_url"`
	DefaultBranch   *string `json:"default_branch"`
	ExportRemote    *string `json:"export_remote"`
	LegacyRef       *string `json:"legacy_ref"`
	CutoverSeq      *int64  `json:"cutover_seq"`
	LastExportedSeq *int64  `json:"last_exported_seq"`
	LastExportedSHA *string `json:"last_exported_sha"`
	ExportMaxLevel  *int    `json:"export_max_level"`
	CreatedAt       string  `json:"created_at"`
}

type wireRepoList struct {
	Repos []wireRepo `json:"repos"`
}

func repoModeStr(m core.RepoMode) string {
	switch m {
	case core.RepoNormal:
		return "normal"
	case core.RepoFollow:
		return "follow"
	case core.RepoFrozen:
		return "frozen"
	}
	return ""
}

func sha1Str(s core.SHA1) string { return hex.EncodeToString(s[:]) }

func sha1Ptr(s *core.SHA1) *string {
	if s == nil {
		return nil
	}
	v := sha1Str(*s)
	return &v
}

func toRepo(r core.Repo) wireRepo {
	prefix := r.Prefix
	if prefix == "" {
		prefix = "/" + r.Name + "/"
	}
	return wireRepo{
		Name:            r.Name,
		Prefix:          prefix,
		Mode:            repoModeStr(r.Mode),
		RemoteURL:       strPtr(r.RemoteURL),
		DefaultBranch:   strPtr(r.DefaultBranch),
		ExportRemote:    strPtr(r.ExportRemote),
		LegacyRef:       strPtr(r.LegacyRef),
		CutoverSeq:      int64Ptr(r.CutoverSeq),
		LastExportedSeq: int64Ptr(r.LastExportedSeq),
		LastExportedSHA: sha1Ptr(r.LastExportedSHA),
		ExportMaxLevel:  levelPtr(r.ExportMaxLevel),
		CreatedAt:       timeStr(r.CreatedAt),
	}
}
