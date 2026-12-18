package api

import (
	"testing"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

func TestCreateRepo(t *testing.T) {
	h := newHarness(t)
	h.core.createRepo = func(c core.Caller, req core.CreateRepoRequest) (core.Repo, error) {
		if req.Name == "taken" {
			return core.Repo{}, &core.Error{Code: apierr.AlreadyExists, Message: "repo taken exists"}
		}
		return core.Repo{ID: 2, Name: req.Name, Prefix: "/" + req.Name + "/", Mode: core.RepoNormal, ExportRemote: req.ExportRemote, CreatedAt: t0}, nil
	}
	// Bad input and missing ops never reach core.
	h.do("POST", "/api/v1/repos", secretAdmin, "r0", map[string]any{}).errObj(t, 400, apierr.InvalidArgument)
	h.do("POST", "/api/v1/repos", secretAdmin, "r0", map[string]any{"name": "Kb"}).errObj(t, 400, apierr.InvalidArgument)
	h.do("POST", "/api/v1/repos", secretAdmin, "r0", map[string]any{"name": "-kb"}).errObj(t, 400, apierr.InvalidArgument)
	h.do("POST", "/api/v1/repos", secretWriter, "r0", map[string]any{"name": "kb"}).errObj(t, 403, apierr.OpForbidden)
	h.do("POST", "/api/v1/repos", secretAdmin, "", map[string]any{"name": "kb"}).errObj(t, 400, apierr.IdemKeyRequired)
	noCall(t, h, "CreateRepo")

	r := writeTwice(t, h, "CreateRepo", "POST", "/api/v1/repos", secretAdmin, "r1", map[string]any{"name": "kb", "export_remote": "https://example.test/kb.git"}, 201)
	m := r.json(t)
	if m["name"] != "kb" || m["prefix"] != "/kb/" || m["mode"] != "normal" || m["export_remote"] != "https://example.test/kb.git" ||
		m["remote_url"] != nil || m["cutover_seq"] != nil || m["last_exported_sha"] != nil || m["created_at"] != "2026-12-19T10:00:00Z" {
		t.Fatalf("repo: %s", r.body)
	}
	// ALREADY_EXISTS is a final 4xx: stored and replayed.
	r = writeTwice(t, h, "CreateRepo", "POST", "/api/v1/repos", secretAdmin, "r2", map[string]any{"name": "taken"}, 409)
	r.errObj(t, 409, apierr.AlreadyExists)
}

func TestListRepos(t *testing.T) {
	h := newHarness(t)
	sha := core.SHA1{0xab, 0xcd}
	h.core.listRepos = func(c core.Caller) ([]core.Repo, error) {
		return []core.Repo{{Name: "hum", Prefix: "/hum/", Mode: core.RepoNormal, RemoteURL: "https://example.test/hum.git",
			DefaultBranch: "main", LegacyRef: "legacy/hum", CutoverSeq: 1001, LastExportedSeq: 1200, LastExportedSHA: &sha, CreatedAt: t0}}, nil
	}
	r := h.do("GET", "/api/v1/repos", secretReadOnly, "", nil)
	m := r.json(t)
	repos := m["repos"].([]any)
	repo := repos[0].(map[string]any)
	if r.status != 200 || len(repos) != 1 || repo["legacy_ref"] != "legacy/hum" || repo["cutover_seq"] != float64(1001) ||
		repo["last_exported_sha"] != "abcd000000000000000000000000000000000000" || repo["default_branch"] != "main" {
		t.Fatalf("list: %d %s", r.status, r.body)
	}
	h.do("GET", "/api/v1/repos", secretNoRead, "", nil).errObj(t, 403, apierr.OpForbidden)

	h.core.listRepos = func(core.Caller) ([]core.Repo, error) { return nil, nil }
	if r := h.do("GET", "/api/v1/repos", secretReadOnly, "", nil); r.status != 200 || string(r.body) != `{"repos":[]}` {
		t.Fatalf("empty: %d %s", r.status, r.body)
	}
}
