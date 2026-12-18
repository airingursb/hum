package api

import (
	"testing"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

func TestGetChangeset(t *testing.T) {
	h := newHarness(t)
	var gotRef string
	var gits []core.SHA1
	h.core.changeset = func(c core.Caller, ref string, seq int64) (core.Changeset, error) {
		gotRef = ref
		if seq != 1237 {
			return core.Changeset{}, &core.Error{Code: apierr.NotFound, Message: "no changeset"}
		}
		ob, nb := hashOf(1), hashOf(2)
		return core.Changeset{Ref: ref, Seq: seq, Hash: hashOf(3), ParentHash: hashOf(4), Kind: core.ChangesetNormal, Message: "keep newline",
			By: core.Provenance{Author: "user:alice", AgentSession: "s_1", Ticket: "hum#42"}, DraftID: draftID, DraftRev: 1,
			AutoMergedFiles: 1, FileCount: 2, CreatedAt: t0, GitCommits: gits,
			Files: []core.ChangesetFile{{Path: "/hum/a.go", Op: core.OpModify, OldBlob: &ob, NewBlob: &nb, OldMode: core.ModeFile, NewMode: core.ModeFile, MergeKind: core.MergeDiff3}}}, nil
	}
	r := h.do("GET", "/api/v1/changesets/1237", secretReadOnly, "", nil)
	m := r.json(t)
	f := m["files"].([]any)[0].(map[string]any)
	if r.status != 200 || gotRef != "main" || m["kind"] != "normal" || m["hash"] != hashStr(hashOf(3)) || m["draft_rev"] != float64(1) ||
		m["file_count"] != float64(2) || m["by"].(map[string]any)["agent_session"] != "s_1" || f["merge_kind"] != "diff3" || f["old_mode"] != "file" {
		t.Fatalf("changeset: %d %s", r.status, r.body)
	}
	if gc, ok := m["git_commits"].([]any); !ok || len(gc) != 0 {
		t.Fatalf("git_commits without git rows: %s", r.body)
	}
	// An imported merge maps itself and its side commits; the reply sorts them.
	gits = []core.SHA1{{0xbb, 1}, {0xaa, 2}}
	r = h.do("GET", "/api/v1/changesets/1237?ref=legacy/hum", secretReadOnly, "", nil)
	if gotRef != "legacy/hum" {
		t.Fatalf("ref %q", gotRef)
	}
	if gc := r.json(t)["git_commits"].([]any); len(gc) != 2 || gc[0] != "aa02000000000000000000000000000000000000" || gc[1] != "bb01000000000000000000000000000000000000" {
		t.Fatalf("git_commits: %s", r.body)
	}
	h.do("GET", "/api/v1/changesets/9", secretReadOnly, "", nil).errObj(t, 404, apierr.NotFound)
	calls := h.core.count("Changeset")
	h.do("GET", "/api/v1/changesets/0", secretReadOnly, "", nil).errObj(t, 400, apierr.InvalidArgument)
	h.do("GET", "/api/v1/changesets/main@3", secretReadOnly, "", nil).errObj(t, 400, apierr.InvalidArgument)
	h.do("GET", "/api/v1/changesets/1237", secretNoRead, "", nil).errObj(t, 403, apierr.OpForbidden)
	if h.core.count("Changeset") != calls {
		t.Fatal("bad requests reached core")
	}
}

func TestResolveGitCommit(t *testing.T) {
	h := newHarness(t)
	h.core.resolveGit = func(c core.Caller, repo, git string) (core.GitResolution, error) {
		if git != "abc1234" {
			return core.GitResolution{}, &core.Error{Code: apierr.NotFound, Message: "unknown commit"}
		}
		return core.GitResolution{Repo: "/" + repo + "/", GitSHA: core.SHA1{0xab, 0xc1, 0x23, 0x40}, Ref: "legacy/hum", Seq: 88, Relation: core.GitSideMerge}, nil
	}
	r := h.do("GET", "/api/v1/resolve?repo=hum&git=abc1234", secretReadOnly, "", nil)
	if m := r.json(t); r.status != 200 || m["repo"] != "hum" || m["git"] != "abc1234"+"0000000000000000000000000000000000"[:33] ||
		m["ref"] != "legacy/hum" || m["seq"] != float64(88) || m["relation"] != "side_merge" {
		t.Fatalf("resolve: %d %s", r.status, r.body)
	}
	h.do("GET", "/api/v1/resolve?repo=hum&git=0000000", secretReadOnly, "", nil).errObj(t, 404, apierr.NotFound)
	calls := h.core.count("ResolveGit")
	for _, q := range []string{"?git=abc1234", "?repo=hum", "?repo=Hum&git=abc1234", "?repo=hum&git=abc12", "?repo=hum&git=ABC1234"} {
		h.do("GET", "/api/v1/resolve"+q, secretReadOnly, "", nil).errObj(t, 400, apierr.InvalidArgument)
	}
	h.do("GET", "/api/v1/resolve?repo=hum&git=abc1234", secretNoRead, "", nil).errObj(t, 403, apierr.OpForbidden)
	if h.core.count("ResolveGit") != calls {
		t.Fatal("bad requests reached core")
	}
}

func TestGetRetention(t *testing.T) {
	h := newHarness(t)
	var gotVersion string
	h.core.retention = func(c core.Caller, path, version string) (core.RetentionInfo, error) {
		gotVersion = version
		switch path {
		case "/kb/topics/x/state/owners.json":
			return core.RetentionInfo{Path: path, Keep: "limited", Repo: "/kb/", RuleSetSeq: 1001, OldestKept: "main@1003",
				Rule: &core.RetentionRule{Pattern: "topics/*/state/**", KeepVersions: 20, KeepDays: 7, Export: core.ExportSkip}}, nil
		case "/kb/docs/guide.md":
			return core.RetentionInfo{Path: path, Keep: "all"}, nil
		}
		return core.RetentionInfo{}, &core.Error{Code: apierr.NotFound, Message: "no such path"}
	}
	r := h.do("GET", "/api/v1/retention?path=/kb/topics/x/state/owners.json", secretAdmin, "", nil)
	want := `{"path":"/kb/topics/x/state/owners.json","keep":"limited","repo":"/kb/","rule":{"pattern":"topics/*/state/**","keep_versions":20,"keep_days":7,"export":"skip"},"rule_set_seq":1001,"oldest_kept":"main@1003","pruned_ranges":0,"pruned_changes":0}`
	if r.status != 200 || string(r.body) != want || gotVersion != "main" {
		t.Fatalf("limited: %d %s", r.status, r.body)
	}
	r = h.do("GET", "/api/v1/retention?path=/kb/docs/guide.md&ref=main@1200", secretAdmin, "", nil)
	if r.status != 200 || string(r.body) != `{"path":"/kb/docs/guide.md","keep":"all"}` || gotVersion != "main@1200" {
		t.Fatalf("all: %d %s", r.status, r.body)
	}
	h.do("GET", "/api/v1/retention?path=/kb/secret/x", secretAdmin, "", nil).errObj(t, 404, apierr.NotFound)
	h.do("GET", "/api/v1/retention", secretAdmin, "", nil).errObj(t, 400, apierr.InvalidArgument)
	h.do("GET", "/api/v1/retention?path=/kb/docs/guide.md", secretNoRead, "", nil).errObj(t, 403, apierr.OpForbidden)
}
