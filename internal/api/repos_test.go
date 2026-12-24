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

// export_max_level of POST /repos (D43 Q10): range checked here, passed to
// core, echoed in Repo; null when unset. Whether the level is configured,
// and whether core stores it yet, is core's: its 400 comes back as is.
func TestCreateRepoExportMaxLevel(t *testing.T) {
	h := newHarness(t)
	var got *core.Level
	h.core.createRepo = func(c core.Caller, req core.CreateRepoRequest) (core.Repo, error) {
		got = req.ExportMaxLevel
		if req.Name == "unsupported" {
			return core.Repo{}, &core.Error{Code: apierr.InvalidArgument, Message: "export_max_level is not supported yet; leave it out"}
		}
		return core.Repo{ID: 2, Name: req.Name, Prefix: "/" + req.Name + "/", Mode: core.RepoNormal, ExportMaxLevel: req.ExportMaxLevel, CreatedAt: t0}, nil
	}
	for _, v := range []string{`-1`, `32768`, `1.5`, `"internal"`, `true`} {
		r := h.do("POST", "/api/v1/repos", secretAdmin, "bad"+v, `{"name":"kb","export_max_level":`+v+`}`)
		r.errObj(t, 400, apierr.InvalidArgument)
	}
	noCall(t, h, "CreateRepo")

	r := writeTwice(t, h, "CreateRepo", "POST", "/api/v1/repos", secretAdmin, "e1", map[string]any{"name": "kb", "export_max_level": 0}, 201)
	if got == nil || *got != 0 {
		t.Fatalf("core got export_max_level %v", got)
	}
	if m := r.json(t); m["export_max_level"] != float64(0) {
		t.Fatalf("repo: %s", r.body)
	}
	r = writeTwice(t, h, "CreateRepo", "POST", "/api/v1/repos", secretAdmin, "e2", map[string]any{"name": "top", "export_max_level": 32767}, 201)
	if got == nil || *got != 32767 || r.json(t)["export_max_level"] != float64(32767) {
		t.Fatalf("core got %v: %s", got, r.body)
	}
	// Omitted or null: the deployment default, null in the answer.
	for i, body := range []string{`{"name":"plain"}`, `{"name":"plain","export_max_level":null}`} {
		got = nil
		r = h.do("POST", "/api/v1/repos", secretAdmin, "e3"+string(rune('a'+i)), body)
		if m := r.json(t); r.status != 201 || got != nil || m["export_max_level"] != nil {
			t.Fatalf("%s: core got %v: %d %s", body, got, r.status, r.body)
		}
		if v, ok := r.json(t)["export_max_level"]; !ok || v != nil {
			t.Fatalf("export_max_level should be present as null: %s", r.body)
		}
	}
	// A core that cannot store it yet refuses rather than drop it.
	h.do("POST", "/api/v1/repos", secretAdmin, "e4", map[string]any{"name": "unsupported", "export_max_level": 1}).errObj(t, 400, apierr.InvalidArgument)
	if got == nil || *got != 1 {
		t.Fatalf("core got %v", got)
	}
}

func TestListRepos(t *testing.T) {
	h := newHarness(t)
	sha := core.SHA1{0xab, 0xcd}
	lvl := core.Level(0)
	h.core.listRepos = func(c core.Caller) ([]core.Repo, error) {
		return []core.Repo{{Name: "hum", Prefix: "/hum/", Mode: core.RepoNormal, RemoteURL: "https://example.test/hum.git",
			DefaultBranch: "main", LegacyRef: "legacy/hum", CutoverSeq: 1001, LastExportedSeq: 1200, LastExportedSHA: &sha,
			ExportMaxLevel: &lvl, CreatedAt: t0}}, nil
	}
	r := h.do("GET", "/api/v1/repos", secretReadOnly, "", nil)
	m := r.json(t)
	repos := m["repos"].([]any)
	repo := repos[0].(map[string]any)
	if r.status != 200 || len(repos) != 1 || repo["legacy_ref"] != "legacy/hum" || repo["cutover_seq"] != float64(1001) ||
		repo["last_exported_sha"] != "abcd000000000000000000000000000000000000" || repo["default_branch"] != "main" ||
		repo["export_max_level"] != float64(0) {
		t.Fatalf("list: %d %s", r.status, r.body)
	}
	h.do("GET", "/api/v1/repos", secretNoRead, "", nil).errObj(t, 403, apierr.OpForbidden)

	h.core.listRepos = func(core.Caller) ([]core.Repo, error) { return nil, nil }
	if r := h.do("GET", "/api/v1/repos", secretReadOnly, "", nil); r.status != 200 || string(r.body) != `{"repos":[]}` {
		t.Fatalf("empty: %d %s", r.status, r.body)
	}
}
