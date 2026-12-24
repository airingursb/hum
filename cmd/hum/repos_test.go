package main

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/client/clienttest"
)

func TestRepoCreateList(t *testing.T) {
	srv := clienttest.New(nil)
	defer srv.Close()

	r := run(t, srv, nil, "", "repo", "create", "/kb/", "--export-remote", "git@example.com:kb.git")
	if r.code != 0 || r.out(t)["prefix"] != "/kb/" || r.out(t)["export_remote"] != "git@example.com:kb.git" {
		t.Fatalf("create: exit %d: %s", r.code, r.stdout)
	}
	if req := srv.Requests()[0]; req.IdempotencyKey == "" || req.Body != `{"name":"kb","export_remote":"git@example.com:kb.git"}` {
		t.Fatalf("request: %+v", req)
	}
	if r = run(t, srv, nil, "", "repo", "create", "kb"); r.code != apierr.ExitNotFound || r.errCode(t) != "ALREADY_EXISTS" {
		t.Fatalf("again: exit %d: %s", r.code, r.stdout)
	}
	r = run(t, srv, nil, "", "repo", "list", "-H")
	if r.code != 0 || !strings.Contains(r.stdout, "kb    /kb/    normal  git@example.com:kb.git") {
		t.Fatalf("list -H: exit %d:\n%s", r.code, r.stdout)
	}
	if r = run(t, srv, nil, "", "repo", "create", "a/b"); r.code != apierr.ExitUsage {
		t.Fatalf("bad name: exit %d", r.code)
	}
	if r = run(t, srv, nil, "", "repo", "create", "Bad"); r.code != apierr.ExitUsage || r.errCode(t) != "INVALID_ARGUMENT" {
		t.Fatalf("server-refused name: exit %d: %s", r.code, r.stdout)
	}
	srv.NoAdmin = true
	if r = run(t, srv, nil, "", "repo", "create", "docs"); r.code != apierr.ExitAuth {
		t.Fatalf("no admin: exit %d: %s", r.code, r.stdout)
	}
	if r = run(t, srv, nil, "", "repo"); r.code != apierr.ExitUsage || !strings.Contains(r.stdout, "create or list") {
		t.Fatalf("no subcommand: %s", r.stdout)
	}
}

// --export-max-level takes a level id or a name from GET /levels and sends
// the id as export_max_level in POST /repos, like key create --max-level
// (#118, D43 Q10); repo list -H names it.
func TestRepoCreateExportMaxLevel(t *testing.T) {
	srv := clienttest.New(nil)
	defer srv.Close()
	last := func() clienttest.Request { return srv.Requests()[len(srv.Requests())-1] }

	// A name: resolved through GET /levels, then sent as the id.
	n := len(srv.Requests())
	r := run(t, srv, nil, "", "repo", "create", "pub", "--export-max-level", "public")
	if r.code != 0 || r.out(t)["export_max_level"] != float64(0) {
		t.Fatalf("name: exit %d: %s", r.code, r.stdout)
	}
	reqs := srv.Requests()[n:]
	if len(reqs) != 2 || reqs[0].Path != "/levels" || reqs[1].Path != "/repos" ||
		reqs[1].Body != `{"name":"pub","export_max_level":0}` {
		t.Fatalf("name: requests %+v", reqs)
	}

	// An id: sent as is, without GET /levels.
	n = len(srv.Requests())
	r = run(t, srv, nil, "", "repo", "create", "inner", "--export-max-level", "1")
	if r.code != 0 || r.out(t)["export_max_level"] != float64(1) {
		t.Fatalf("id: exit %d: %s", r.code, r.stdout)
	}
	if reqs := srv.Requests()[n:]; len(reqs) != 1 || reqs[0].Body != `{"name":"inner","export_max_level":1}` {
		t.Fatalf("id: requests %+v", reqs)
	}

	// Without the flag it is left out: the deployment default applies.
	r = run(t, srv, nil, "", "repo", "create", "plain")
	if r.code != 0 || strings.Contains(last().Body, "export_max_level") || r.out(t)["export_max_level"] != nil {
		t.Fatalf("default: exit %d, body %s: %s", r.code, last().Body, r.stdout)
	}

	// -H names the level.
	r = run(t, srv, nil, "", "repo", "create", "-H", "sec", "--export-max-level", "restricted")
	if r.code != 0 || !strings.Contains(r.stdout, "export_max_level: restricted (2)\n") {
		t.Fatalf("-H: exit %d: %s", r.code, r.stdout)
	}
	r = run(t, srv, nil, "", "repo", "list", "-H")
	if r.code != 0 || !strings.Contains(r.stdout, "EXPORT MAX LEVEL") || !strings.Contains(r.stdout, "public (0)") ||
		!strings.Contains(r.stdout, "internal (1)") {
		t.Fatalf("list -H: exit %d:\n%s", r.code, r.stdout)
	}
	for _, line := range strings.Split(r.stdout, "\n") {
		if strings.HasPrefix(line, "plain ") && strings.Contains(line, "(") {
			t.Fatalf("plain repo shows a level: %q", line)
		}
	}

	// An unknown name is a usage error listing the names; no repo is made.
	n = len(srv.Requests())
	r = run(t, srv, nil, "", "repo", "create", "kb", "--export-max-level", "vault")
	if r.code != apierr.ExitUsage || r.errCode(t) != "INVALID_ARGUMENT" ||
		!strings.Contains(r.stdout, "public, internal, restricted") {
		t.Fatalf("unknown name: exit %d: %s", r.code, r.stdout)
	}
	if reqs := srv.Requests()[n:]; len(reqs) != 1 || reqs[0].Path != "/levels" {
		t.Fatalf("unknown name: requests %+v", reqs)
	}

	// Ids outside openapi Level never reach the server.
	n = len(srv.Requests())
	for _, v := range []string{"-1", "32768"} {
		r = run(t, srv, nil, "", "repo", "create", "kb", "--export-max-level", v)
		if r.code != apierr.ExitUsage || r.errCode(t) != "INVALID_ARGUMENT" || !strings.Contains(r.stdout, "--export-max-level") {
			t.Fatalf("--export-max-level %s: exit %d: %s", v, r.code, r.stdout)
		}
	}
	if len(srv.Requests()) != n {
		t.Fatalf("out-of-range ids reached the server: %+v", srv.Requests()[n:])
	}

	// A level id the deployment has not configured: the server's 400.
	r = run(t, srv, nil, "", "repo", "create", "kb", "--export-max-level", "7")
	if r.code != apierr.ExitUsage || r.errCode(t) != "INVALID_ARGUMENT" {
		t.Fatalf("unconfigured: exit %d: %s", r.code, r.stdout)
	}
}

func TestRetentionShow(t *testing.T) {
	srv := clienttest.New(nil)
	defer srv.Close()
	srv.SetRetention("/hum/state/", 20)

	r := run(t, srv, nil, "", "retention", "show", "/hum/state/owners.json")
	if r.code != 0 || r.out(t)["keep"] != "limited" || r.out(t)["oldest_kept"] != "main@1" {
		t.Fatalf("limited: exit %d: %s", r.code, r.stdout)
	}
	r = run(t, srv, nil, "", "retention", "show", "/hum/state/owners.json", "-H")
	if !strings.Contains(r.stdout, "keeps the last 20 versions") || !strings.Contains(r.stdout, "oldest kept: main@1") {
		t.Fatalf("-H: %s", r.stdout)
	}
	r = run(t, srv, nil, "", "retention", "show", "/hum/a.md", "--ref", "main@1", "-H")
	if r.code != 0 || !strings.Contains(r.stdout, "every version is kept") {
		t.Fatalf("all: exit %d: %s", r.code, r.stdout)
	}
	if q := srv.Requests()[len(srv.Requests())-1].Query; q != "path=%2Fhum%2Fa.md&ref=main%401" {
		t.Fatalf("query %q", q)
	}
	if r = run(t, srv, nil, "", "retention", "show", "docs/a.md"); r.code != apierr.ExitUsage {
		t.Fatalf("relative path: exit %d", r.code)
	}
}

func TestResolveGit(t *testing.T) {
	srv := clienttest.New(nil)
	defer srv.Close()
	sha := "3f9a2c1" + strings.Repeat("e", 33)
	srv.MapGit(sha, 1)

	r := run(t, srv, nil, "", "resolve-git", "hum", "3F9A2C1")
	if r.code != 0 || r.out(t)["git"] != sha || r.out(t)["seq"] != 1.0 {
		t.Fatalf("resolve: exit %d: %s", r.code, r.stdout)
	}
	r = run(t, srv, nil, "", "resolve-git", "git:3f9a2c1", "-H")
	if r.code != 0 || !strings.Contains(r.stdout, "is main@1 (one_to_one)") || !strings.Contains(r.stdout, "next: hum show main@1") {
		t.Fatalf("one repo, -H: exit %d: %s", r.code, r.stdout)
	}
	if r = run(t, srv, nil, "", "resolve-git", "0000000", "--repo", "/hum/"); r.code != apierr.ExitNotFound {
		t.Fatalf("unknown sha: exit %d: %s", r.code, r.stdout)
	}
	if r = run(t, srv, nil, "", "resolve-git", "hum", "xyz"); r.code != apierr.ExitUsage {
		t.Fatalf("bad sha: exit %d", r.code)
	}
	run(t, srv, nil, "", "repo", "create", "kb")
	if r = run(t, srv, nil, "", "resolve-git", "3f9a2c1"); r.code != apierr.ExitUsage || !strings.Contains(r.stdout, "hum repo list") {
		t.Fatalf("two repos, no repo given: exit %d: %s", r.code, r.stdout)
	}
}

func TestImportExportGit(t *testing.T) {
	srv := clienttest.New(nil)
	defer srv.Close()

	r := run(t, srv, nil, "", "import-git", "https://example.com/hum.git", "--to", "/hum/", "--branch", "main")
	if r.code != 0 || r.out(t)["state"] != "queued" || r.out(t)["kind"] != "import" {
		t.Fatalf("start: exit %d: %s", r.code, r.stdout)
	}
	job := r.out(t)["job_id"].(string)
	if req := srv.Requests()[0]; req.Body != `{"repo":"hum","remote_url":"https://example.com/hum.git","branch":"main"}` || req.IdempotencyKey == "" {
		t.Fatalf("request: %+v", req)
	}
	r = run(t, srv, nil, "", "import-git", "--job", job)
	if r.code != 0 || r.out(t)["state"] != "running" {
		t.Fatalf("--job: exit %d: %s", r.code, r.stdout)
	}
	r = run(t, srv, nil, "", "import-git", "--job", job, "--wait", "-H")
	if r.code != 0 || !strings.Contains(r.stdout, "succeeded") || !strings.Contains(r.stdout, "next: hum ls /hum/") {
		t.Fatalf("--job --wait: exit %d: %s", r.code, r.stdout)
	}

	r = run(t, srv, nil, "", "import-git", "https://example.com/x.git", "--to", "/hum/", "--wait")
	if r.code != 0 || r.out(t)["state"] != "succeeded" || r.out(t)["result"].(map[string]any)["tree_mismatches"] != 0.0 {
		t.Fatalf("--wait: exit %d: %s", r.code, r.stdout)
	}
	if r = run(t, srv, nil, "", "import-git", "https://example.com/x.git", "--to", "/nope/"); r.code != apierr.ExitNotFound {
		t.Fatalf("missing repo: exit %d: %s", r.code, r.stdout)
	}
	for _, args := range [][]string{{"import-git", "x"}, {"import-git", "x", "--to", "/hum/", "--as-draft"}, {"import-git", "--job", job, "--to", "/hum/"}} {
		if r = run(t, srv, nil, "", args...); r.code != apierr.ExitUsage {
			t.Errorf("%v: exit %d: %s", args, r.code, r.stdout)
		}
	}

	r = run(t, srv, nil, "", "export-git", "/hum/", "--push", "git@example.com:hum.git", "--wait")
	res, _ := r.out(t)["result"].(map[string]any)
	if r.code != 0 || res["pushed"] != true || res["remote"] != "git@example.com:hum.git" {
		t.Fatalf("export: exit %d: %s", r.code, r.stdout)
	}
	r = run(t, srv, nil, "", "export-git", "hum", "--no-push", "-H")
	if r.code != 0 || !strings.Contains(r.stdout, "next: hum export-git --job j_") {
		t.Fatalf("export --no-push -H: exit %d: %s", r.code, r.stdout)
	}
	if body := srv.Requests()[len(srv.Requests())-1].Body; body != `{"repo":"hum","push":false}` {
		t.Fatalf("export body %s", body)
	}
	for _, args := range [][]string{{"export-git"}, {"export-git", "/hum/", "--push", "r", "--no-push"}, {"export-git", "/hum/", "--bundle", "x.bundle"}} {
		if r = run(t, srv, nil, "", args...); r.code != apierr.ExitUsage {
			t.Errorf("%v: exit %d: %s", args, r.code, r.stdout)
		}
	}

	srv.JobFailure = apierr.Unavailable
	r = run(t, srv, nil, "", "export-git", "/hum/", "--wait")
	if r.code != apierr.ExitRetry || r.errCode(t) != "UNAVAILABLE" || !strings.Contains(r.stdout, `"retryable":true}}`) ||
		!strings.Contains(r.stdout, `"details":{"job":{`) ||
		!strings.Contains(r.stdout, "hum export-git --job j_") {
		t.Fatalf("failed job: exit %d: %s", r.code, r.stdout)
	}

	srv.JobFailure = ""
	r = run(t, srv, nil, "", "export-git", "/hum/", "--wait", "--timeout", "1ns")
	if r.code != apierr.ExitRetry || !strings.Contains(r.stdout, "still running") && !strings.Contains(r.stdout, "it keeps running") {
		t.Fatalf("timeout: exit %d: %s", r.code, r.stdout)
	}
	srv.NoAdmin = true
	if r = run(t, srv, nil, "", "import-git", "--job", job); r.code != apierr.ExitAuth {
		t.Fatalf("no admin: exit %d", r.code)
	}
}

func TestEvents(t *testing.T) {
	srv := clienttest.New(map[string]string{"/hum/a.md": "a\n"})
	defer srv.Close()
	mergeOne(t, srv, "/hum/a.md", "a2\n") // draft.created, draft.revised, changeset.merged

	r := run(t, srv, nil, "", "events")
	if r.code != 0 || len(r.out(t)["events"].([]any)) != 3 || r.out(t)["next_after"] != 3.0 {
		t.Fatalf("events: exit %d: %s", r.code, r.stdout)
	}
	r = run(t, srv, nil, "", "events", "--types", "changeset.merged", "--prefix", "/hum/", "--jsonl")
	if lines := strings.Split(strings.TrimSpace(r.stdout), "\n"); r.code != 0 || len(lines) != 1 || !strings.Contains(lines[0], `"type":"changeset.merged"`) {
		t.Fatalf("--jsonl: exit %d: %s", r.code, r.stdout)
	}
	r = run(t, srv, nil, "", "events", "--after", "1", "-H")
	if r.code != 0 || !strings.Contains(r.stdout, "draft.revised") || strings.Contains(r.stdout, "draft.created") ||
		!strings.Contains(r.stdout, "next: hum events --after 3") {
		t.Fatalf("-H: exit %d: %s", r.code, r.stdout)
	}
	if r = run(t, srv, nil, "", "events", "--types", "nope"); r.code != apierr.ExitUsage {
		t.Fatalf("bad type: exit %d", r.code)
	}

	// --follow keeps polling with after=next_after until interrupted.
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	r = runCtx(t, ctx, srv, nil, "", "events", "--follow", "--after", "1")
	lines := strings.Split(strings.TrimSpace(r.stdout), "\n")
	if r.code != 0 || len(lines) != 2 || !strings.Contains(lines[1], `"type":"changeset.merged"`) {
		t.Fatalf("--follow: exit %d: %s", r.code, r.stdout)
	}
	var polls int
	for _, req := range srv.Requests() {
		if req.Path == "/events" && strings.Contains(req.Query, "wait=30") {
			polls++
			if polls > 1 && !strings.Contains(req.Query, "after=3") {
				t.Fatalf("later poll did not move on: %q", req.Query)
			}
		}
	}
	if polls < 2 {
		t.Fatalf("follow polled %d times", polls)
	}
}

func TestWebhooks(t *testing.T) {
	srv := clienttest.New(nil)
	defer srv.Close()

	r := run(t, srv, nil, "", "webhook", "add", "https://ci.example/hook", "--types", "changeset.merged", "--prefix", "/hum/docs/")
	if r.code != 0 || r.out(t)["secret"] == "" {
		t.Fatalf("add: exit %d: %s", r.code, r.stdout)
	}
	id := r.out(t)["webhook"].(map[string]any)["hook_id"].(string)
	if body := srv.Requests()[0].Body; body != `{"url":"https://ci.example/hook","types":["changeset.merged"],"prefixes":["/hum/docs/"]}` {
		t.Fatalf("body %s", body)
	}
	r = run(t, srv, nil, "", "webhook", "create", "http://localhost:9/x", "-H")
	if r.code != 0 || !strings.Contains(r.stdout, "signing secret (shown only now)") {
		t.Fatalf("create alias -H: exit %d: %s", r.code, r.stdout)
	}
	r = run(t, srv, nil, "", "webhook", "list", "-H")
	if r.code != 0 || !strings.Contains(r.stdout, id) || !strings.Contains(r.stdout, "all") {
		t.Fatalf("list: exit %d: %s", r.code, r.stdout)
	}
	r = run(t, srv, nil, "", "webhook", "rm", id)
	if r.code != 0 || r.stdout != `{"ok":true,"hook_id":"`+id+`","deleted":true}`+"\n" {
		t.Fatalf("rm: exit %d: %q", r.code, r.stdout)
	}
	if r = run(t, srv, nil, "", "webhook", "delete", id); r.code != apierr.ExitNotFound {
		t.Fatalf("rm again: exit %d: %s", r.code, r.stdout)
	}
	if r = run(t, srv, nil, "", "webhook", "list"); len(r.out(t)["webhooks"].([]any)) != 1 {
		t.Fatalf("list after rm: %s", r.stdout)
	}
	for _, args := range [][]string{{"webhook", "add", "ftp://x"}, {"webhook", "rm", "x"}, {"webhook", "add", "https://x", "--prefix", "docs/"}} {
		if r = run(t, srv, nil, "", args...); r.code != apierr.ExitUsage {
			t.Errorf("%v: exit %d", args, r.code)
		}
	}
}
