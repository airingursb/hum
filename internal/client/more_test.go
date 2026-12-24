package client_test

import (
	"context"
	"strings"
	"testing"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/client"
	"github.com/airingursb/hum/internal/client/clienttest"
)

func TestDraftListScopeRestore(t *testing.T) {
	srv := clienttest.New(map[string]string{"/hum/a.md": "a"})
	defer srv.Close()
	c, _ := newClient(t, srv)
	ctx := context.Background()

	d, err := c.OpenDraft(ctx, client.OpenDraftRequest{Title: "t", Paths: []string{"/hum/a.md"}}, "")
	if err != nil {
		t.Fatal(err)
	}
	list, err := c.ListDrafts(ctx, client.ListDraftsRequest{States: []string{"open", "conflicted"}, Prefix: "/hum/", Limit: 5})
	if err != nil || len(list.Drafts) != 1 || list.Drafts[0].DraftID != d.DraftID || list.Drafts[0].Files != nil {
		t.Fatalf("list: %v %+v", err, list)
	}
	if q := srv.Requests()[1].Query; q != "limit=5&prefix=%2Fhum%2F&state=open%2Cconflicted" {
		t.Fatalf("list query = %q", q)
	}
	sc, err := c.SetScope(ctx, d.DraftID, client.ScopeRequest{ExpectedRev: 0, Add: []string{"/hum/docs/"}}, "")
	if err != nil || len(sc.Paths) != 2 || sc.Paths[1] != "/hum/docs/" {
		t.Fatalf("scope: %v %+v", err, sc)
	}
	if _, err := c.Abandon(ctx, d.DraftID, "", ""); err != nil {
		t.Fatal(err)
	}
	r, err := c.Restore(ctx, d.DraftID, "")
	if err != nil || r.State != "open" {
		t.Fatalf("restore: %v %+v", err, r)
	}
	last := srv.Requests()[len(srv.Requests())-1]
	if last.Path != "/drafts/"+d.DraftID+"/restore" || last.Body != "" || last.IdempotencyKey == "" {
		t.Fatalf("restore request: %+v", last)
	}
}

func TestReposRetentionResolve(t *testing.T) {
	srv := clienttest.New(nil)
	defer srv.Close()
	c, _ := newClient(t, srv)
	ctx := context.Background()

	r, err := c.CreateRepo(ctx, client.CreateRepoRequest{Name: "kb"}, "")
	if err != nil || r.Prefix != "/kb/" || r.Mode != "normal" {
		t.Fatalf("create: %v %+v", err, r)
	}
	_, err = c.CreateRepo(ctx, client.CreateRepoRequest{Name: "kb"}, "")
	if ce, _ := client.AsError(err); ce == nil || ce.Code != apierr.AlreadyExists {
		t.Fatalf("second create: %v", err)
	}
	if r.ExportMaxLevel != nil {
		t.Fatalf("create without export_max_level: %+v", r)
	}
	lvl := clienttest.LevelPublic
	r, err = c.CreateRepo(ctx, client.CreateRepoRequest{Name: "pub", ExportMaxLevel: &lvl}, "")
	if err != nil || r.ExportMaxLevel == nil || *r.ExportMaxLevel != clienttest.LevelPublic {
		t.Fatalf("create with export_max_level: %v %+v", err, r)
	}
	if last := srv.Requests()[len(srv.Requests())-1]; last.Body != `{"name":"pub","export_max_level":0}` {
		t.Fatalf("request: %+v", last)
	}
	bad := 9
	_, err = c.CreateRepo(ctx, client.CreateRepoRequest{Name: "bad", ExportMaxLevel: &bad}, "")
	if ce, _ := client.AsError(err); ce == nil || ce.Code != apierr.InvalidArgument {
		t.Fatalf("unconfigured export_max_level: %v", err)
	}
	rl, err := c.ListRepos(ctx)
	if err != nil || len(rl.Repos) != 3 || rl.Repos[1].Name != "kb" || rl.Repos[1].ExportMaxLevel != nil ||
		rl.Repos[2].ExportMaxLevel == nil || *rl.Repos[2].ExportMaxLevel != 0 {
		t.Fatalf("list: %v %+v", err, rl)
	}

	srv.SetRetention("/hum/state/", 20)
	ri, err := c.Retention(ctx, "/hum/state/x.json", "")
	if err != nil || ri.Keep != "limited" || ri.Rule == nil || *ri.Rule.KeepVersions != 20 {
		t.Fatalf("retention: %v %+v", err, ri)
	}
	if ri, err = c.Retention(ctx, "/hum/a.md", "main"); err != nil || ri.Keep != "all" || ri.Rule != nil {
		t.Fatalf("retention all: %v %+v", err, ri)
	}

	sha := "3f9a2c1" + strings.Repeat("0", 33)
	srv.MapGit(sha, 1)
	g, err := c.ResolveGit(ctx, "hum", "3f9a2c1")
	if err != nil || g.Git != sha || g.Seq != 1 || g.Relation != "one_to_one" {
		t.Fatalf("resolve: %v %+v", err, g)
	}
}

func TestEventsWebhooksJobs(t *testing.T) {
	srv := clienttest.New(nil)
	defer srv.Close()
	c, _ := newClient(t, srv)
	ctx := context.Background()

	if _, err := c.OpenDraft(ctx, client.OpenDraftRequest{Title: "t", Paths: []string{"/hum/"}}, ""); err != nil {
		t.Fatal(err)
	}
	ev, err := c.ListEvents(ctx, client.EventQuery{Types: []string{"draft.created"}, Prefix: "/hum/", Limit: 10})
	if err != nil || len(ev.Events) != 1 || ev.Events[0].Type != "draft.created" || ev.NextAfter != 1 {
		t.Fatalf("events: %v %+v", err, ev)
	}

	h, err := c.CreateWebhook(ctx, client.CreateWebhookRequest{URL: "https://ci.example/hook", Types: []string{"changeset.merged"}}, "")
	if err != nil || h.Secret == "" || !strings.HasPrefix(h.Webhook.HookID, "wh_") || len(h.Webhook.HookID) != 29 {
		t.Fatalf("create webhook: %v %+v", err, h)
	}
	hl, err := c.ListWebhooks(ctx)
	if err != nil || len(hl.Webhooks) != 1 {
		t.Fatalf("list webhooks: %v %+v", err, hl)
	}
	if err := c.DeleteWebhook(ctx, h.Webhook.HookID, ""); err != nil {
		t.Fatal(err)
	}
	if err := c.DeleteWebhook(ctx, h.Webhook.HookID, ""); err == nil {
		t.Fatal("second delete should be NOT_FOUND")
	}

	j, err := c.StartImport(ctx, client.StartImportRequest{Repo: "hum", RemoteURL: "https://example.com/hum.git"}, "")
	if err != nil || j.State != "queued" || j.Kind != "import" {
		t.Fatalf("start import: %v %+v", err, j)
	}
	for !j.Done() {
		if j, err = c.GetJob(ctx, "import", j.JobID); err != nil {
			t.Fatal(err)
		}
	}
	if j.State != "succeeded" || len(j.Result) == 0 {
		t.Fatalf("import job: %+v", j)
	}
	if _, err := c.GetJob(ctx, "export", j.JobID); err == nil {
		t.Fatal("an import job is not found under /exports")
	}
	no := false
	if j, err = c.StartExport(ctx, client.StartExportRequest{Repo: "hum", Push: &no}, ""); err != nil || j.Kind != "export" {
		t.Fatalf("start export: %v %+v", err, j)
	}
	if body := srv.Requests()[len(srv.Requests())-1].Body; body != `{"repo":"hum","push":false}` {
		t.Fatalf("export body = %s", body)
	}
}
