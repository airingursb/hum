package client_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/client"
	"github.com/airingursb/hum/internal/client/clienttest"
)

// The client's level methods against the fake humd (clienttest), which
// models the default level config and per-prefix levels (v0.2, D43).

func TestLevelsFake(t *testing.T) {
	srv := clienttest.New(nil)
	defer srv.Close()
	c, _ := newClient(t, srv)
	l, err := c.Levels(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(l.Levels) != 3 || l.Levels[2] != (client.LevelDef{ID: 2, Name: "restricted", Conceal: true}) || l.Default != 1 || l.KeyDefault != 1 {
		t.Fatalf("levels %+v", l)
	}
	if !json.Valid(l.Raw) {
		t.Fatalf("raw %s", l.Raw)
	}
	if r := srv.Requests(); r[len(r)-1].Method != "GET" || r[len(r)-1].Path != "/levels" {
		t.Fatalf("request %+v", r[len(r)-1])
	}
}

func TestLevelReadsFake(t *testing.T) {
	srv := clienttest.New(map[string]string{"/hum/pub/a.md": "a\n", "/hum/int/b.md": "b\n", "/hum/secret/s.md": "s\n"})
	defer srv.Close()
	srv.SetLevel("/hum/pub/", clienttest.LevelPublic)
	srv.SetLevel("/hum/secret/", clienttest.LevelRestricted)
	srv.MaxLevel = clienttest.LevelPublic
	srv.SetLevel("/hum/int/", clienttest.LevelInternal)
	c, _ := newClient(t, srv)
	ctx := context.Background()

	f, err := c.ReadFile(ctx, client.ReadFileRequest{Path: "/hum/pub/a.md"})
	if err != nil || f.Level == nil || *f.Level != 0 {
		t.Fatalf("pub: %v %+v", err, f)
	}

	// Level without conceal: 403 with need_level and path_level.
	_, err = c.ReadFile(ctx, client.ReadFileRequest{Path: "/hum/int/b.md"})
	e, ok := client.AsError(err)
	if !ok || e.Code != apierr.PathForbidden || e.Status != 403 {
		t.Fatalf("int: %v", err)
	}
	d, ok := e.Forbidden()
	if !ok || d.Need != "read" || d.Path != "/hum/int/b.md" || *d.NeedLevel != 1 || *d.PathLevel != 1 {
		t.Fatalf("details %+v %s", d, e.Details)
	}

	// Concealed: the same error as a missing file.
	_, errS := c.ReadFile(ctx, client.ReadFileRequest{Path: "/hum/secret/s.md"})
	_, errX := c.ReadFile(ctx, client.ReadFileRequest{Path: "/hum/secret/x.md"})
	es, _ := client.AsError(errS)
	ex, _ := client.AsError(errX)
	if es == nil || ex == nil || es.Code != apierr.NotFound ||
		string(es.Raw) != strings.ReplaceAll(string(ex.Raw), "x.md", "s.md") {
		t.Fatalf("concealed %v / missing %v", errS, errX)
	}
	if _, ok := es.Forbidden(); ok {
		t.Error("Forbidden() is ok on NOT_FOUND")
	}
	b, err := c.BatchGetFiles(ctx, client.BatchGetRequest{Files: []client.BatchFile{{Path: "/hum/secret/s.md"}, {Path: "/hum/pub/a.md"}}})
	if err != nil || b.Files[0].Exists || b.Files[0].Level != nil || !b.Files[1].Exists {
		t.Fatalf("batch: %v %+v", err, b)
	}
	tr, err := c.Tree(ctx, client.TreeRequest{Path: "/hum/"})
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range tr.Entries {
		names = append(names, e.Name)
	}
	if !slices.Equal(names, []string{"int", "pub"}) {
		t.Errorf("tree %v", names)
	}
}

func TestHiddenChangesetFake(t *testing.T) {
	srv := clienttest.New(nil)
	defer srv.Close()
	c, _ := newClient(t, srv)
	ctx := context.Background()
	d, err := c.OpenDraft(ctx, client.OpenDraftRequest{Title: "t", Paths: []string{"/hum/secret/"}}, "")
	if err != nil {
		t.Fatal(err)
	}
	content := "s\n"
	rev, err := c.WriteChanges(ctx, d.DraftID, client.ChangesRequest{ExpectedRev: d.Rev, Changes: []client.Change{
		{Path: "/hum/secret/s.md", Op: "add", ContentB64: b64(content)}}}, "")
	if err != nil {
		t.Fatal(err)
	}
	m, err := c.Merge(ctx, d.DraftID, rev.Rev, "")
	if err != nil {
		t.Fatal(err)
	}
	cs, err := c.Changeset(ctx, m.Seq, "")
	if err != nil || cs.Hidden || len(cs.Files) != 1 {
		t.Fatalf("visible: %v %+v", err, cs)
	}
	srv.SetLevel("/hum/secret/", clienttest.LevelRestricted)
	cs, err = c.Changeset(ctx, m.Seq, "")
	if err != nil || !cs.Hidden || cs.Seq != m.Seq || cs.Ref != "main" || cs.Message != "" || cs.Files != nil {
		t.Fatalf("hidden: %v %+v", err, cs)
	}
}

func TestIssueKeyMaxLevelFake(t *testing.T) {
	srv := clienttest.New(nil)
	defer srv.Close()
	c, _ := newClient(t, srv)
	ctx := context.Background()
	req := client.IssueKeyRequest{Kind: "service", Paths: []string{"/hum/"}, Ops: []string{"read"}}

	k, err := c.IssueKey(ctx, req, "")
	if err != nil || k.Key.MaxLevel == nil || *k.Key.MaxLevel != 1 {
		t.Fatalf("default: %v %+v", err, k)
	}
	if !strings.Contains(srv.Requests()[0].Body, `"kind"`) || strings.Contains(srv.Requests()[0].Body, "max_level") {
		t.Errorf("omitted max_level was sent: %s", srv.Requests()[0].Body)
	}
	zero := 0
	req.MaxLevel = &zero
	k, err = c.IssueKey(ctx, req, "")
	if err != nil || *k.Key.MaxLevel != 0 {
		t.Fatalf("level 0: %v %+v", err, k)
	}
	if body := srv.Requests()[1].Body; !strings.Contains(body, `"max_level":0`) {
		t.Errorf("level 0 not sent: %s", body)
	}
	two := 2
	req.MaxLevel = &two
	_, err = c.IssueKey(ctx, req, "")
	e, ok := client.AsError(err)
	if !ok || e.Code != apierr.PathForbidden {
		t.Fatalf("above caller: %v", err)
	}
	if d, ok := e.Forbidden(); !ok || d.Need != "issue" || *d.NeedLevel != 2 || d.PathLevel != nil {
		t.Errorf("details %s", e.Details)
	}
	who, err := c.Whoami(ctx)
	if err != nil || who.MaxLevel == nil || *who.MaxLevel != 1 {
		t.Errorf("whoami: %v %+v", err, who)
	}
}

func TestReclassificationsFake(t *testing.T) {
	srv := clienttest.New(nil)
	defer srv.Close()
	srv.SetLevel("/hum/secret/", clienttest.LevelRestricted)
	for i, p := range []string{"/hum/a/", "/hum/secret/", "/hum/b/", "/hum/a/x/"} {
		srv.AddReclassifyJob(clienttest.ReclassifyJob{JobID: "j_0" + strings.Repeat("A", 24) + string(rune('A'+i)), Prefix: p,
			From: 1, To: 0, SourceSeq: int64(i + 2), State: []string{"done", "running", "failed", "pending"}[i], LastError: map[bool]string{true: "boom"}[i == 2]})
	}
	c, _ := newClient(t, srv)
	ctx := context.Background()

	l, err := c.ListReclassifications(ctx, client.ReclassifyQuery{})
	if err != nil {
		t.Fatal(err)
	}
	var prefixes []string
	for _, j := range l.Jobs {
		prefixes = append(prefixes, j.Prefix)
	}
	// Newest first; the concealed prefix is not listed.
	if !slices.Equal(prefixes, []string{"/hum/a/x/", "/hum/b/", "/hum/a/"}) || l.NextCursor != nil {
		t.Fatalf("jobs %v %s", prefixes, l.Raw)
	}
	if j := l.Jobs[1]; j.State != "failed" || j.LastError == nil || *j.LastError != "boom" || j.FinishedAt != nil {
		t.Errorf("failed job %+v", j)
	}

	l, err = c.ListReclassifications(ctx, client.ReclassifyQuery{Prefix: "/hum/a/", State: "done"})
	if err != nil || len(l.Jobs) != 1 || l.Jobs[0].Prefix != "/hum/a/" {
		t.Fatalf("filtered: %v %s", err, l.Raw)
	}
	if q := srv.Requests()[len(srv.Requests())-1].Query; q != "prefix=%2Fhum%2Fa%2F&state=done" {
		t.Errorf("query %q", q)
	}

	var seen []string
	q := client.ReclassifyQuery{Limit: 2}
	for range 5 {
		p, err := c.ListReclassifications(ctx, q)
		if err != nil {
			t.Fatal(err)
		}
		for _, j := range p.Jobs {
			seen = append(seen, j.Prefix)
		}
		if p.NextCursor == nil {
			break
		}
		q.Cursor = *p.NextCursor
	}
	if !slices.Equal(seen, []string{"/hum/a/x/", "/hum/b/", "/hum/a/"}) {
		t.Errorf("paged %v", seen)
	}

	if _, err := c.ListReclassifications(ctx, client.ReclassifyQuery{State: "nope"}); err == nil {
		t.Error("bad state accepted")
	}
	srv.NoAdmin = true
	_, err = c.ListReclassifications(ctx, client.ReclassifyQuery{})
	if e, ok := client.AsError(err); !ok || e.Code != apierr.OpForbidden {
		t.Errorf("no admin: %v", err)
	}
}

func TestPolicyEventsFake(t *testing.T) {
	srv := clienttest.New(nil)
	defer srv.Close()
	srv.SetLevel("/hum/secret/", clienttest.LevelRestricted)
	srv.PushEvent(client.EventPolicyChanged, map[string]any{"repo": "hum", "source_seq": 7, "changed_prefixes": []string{"/hum/docs/"}})
	srv.PushEvent(client.EventReclassifyDone, map[string]any{"job_id": "j_01JFR3ZB8W1V2Q6X7Y8Z9A0B1C", "prefix": "/hum/docs/", "to": 0})
	srv.PushEvent(client.EventReclassifyDone, map[string]any{"job_id": "j_01JFR3ZB8W1V2Q6X7Y8Z9A0B2D", "prefix": "/hum/secret/", "to": 2})
	c, _ := newClient(t, srv)
	ctx := context.Background()

	l, err := c.ListEvents(ctx, client.EventQuery{Types: []string{client.EventPolicyChanged, client.EventReclassifyDone}})
	if err != nil {
		t.Fatal(err)
	}
	if len(l.Events) != 2 || l.NextAfter != 3 {
		t.Fatalf("events (the restricted one left out): %s", l.Raw)
	}
	pc, err := l.Events[0].PolicyChanged()
	if err != nil || pc.Repo != "hum" || pc.SourceSeq != 7 || !slices.Equal(pc.ChangedPrefixes, []string{"/hum/docs/"}) {
		t.Fatalf("policy.changed %+v %v", pc, err)
	}
	rd, err := l.Events[1].ReclassifyDone()
	if err != nil || rd.Prefix != "/hum/docs/" || rd.To != 0 || rd.JobID != "j_01JFR3ZB8W1V2Q6X7Y8Z9A0B1C" {
		t.Fatalf("reclassify.done %+v %v", rd, err)
	}
	if _, err := l.Events[0].ReclassifyDone(); err == nil {
		t.Error("ReclassifyDone decoded a policy.changed event")
	}
	l, err = c.ListEvents(ctx, client.EventQuery{Types: []string{client.EventReclassifyDone}, Prefix: "/hum/docs/"})
	if err != nil || len(l.Events) != 1 {
		t.Fatalf("by prefix: %v %s", err, l.Raw)
	}
	// Webhooks take the new types too.
	if _, err := c.CreateWebhook(ctx, client.CreateWebhookRequest{URL: "https://example.test/h", Types: []string{client.EventPolicyChanged}}, ""); err != nil {
		t.Fatal(err)
	}
}

func b64(s string) *string {
	v := base64.StdEncoding.EncodeToString([]byte(s))
	return &v
}

// LevelList.Lookup and Name, as hum key create --max-level and -H output
// use them: names and configured ids resolve, anything else lists the
// names.
func TestLevelListLookup(t *testing.T) {
	l := &client.LevelList{Levels: []client.LevelDef{{ID: 0, Name: "public"}, {ID: 1, Name: "internal"}, {ID: 5, Name: "vault", Conceal: true}}}
	for in, want := range map[string]int{"public": 0, "vault": 5, "1": 1, "5": 5} {
		if got, err := l.Lookup(in); err != nil || got != want {
			t.Errorf("Lookup(%q) = %d, %v; want %d", in, got, err, want)
		}
	}
	for _, in := range []string{"restricted", "2", "-1", "", "Public"} {
		if _, err := l.Lookup(in); err == nil || !strings.Contains(err.Error(), "public, internal, vault") {
			t.Errorf("Lookup(%q): %v", in, err)
		}
	}
	if l.Name(5) != "vault" || l.Name(2) != "2" {
		t.Errorf("Name: %q %q", l.Name(5), l.Name(2))
	}
}

// IssueKeyRequest.Labels: nil is left out (the key inherits), an empty map
// is sent as {} (no labels), others as given (13.3, D43).
func TestIssueKeyRequestLabelsJSON(t *testing.T) {
	base := client.IssueKeyRequest{Kind: "service", Paths: []string{"/hum/"}, Ops: []string{"read"}}
	for _, c := range []struct {
		labels map[string]string
		want   string // "" = no labels key
	}{
		{nil, ""},
		{map[string]string{}, `"labels":{}`},
		{map[string]string{"team": "a"}, `"labels":{"team":"a"}`},
	} {
		r := base
		r.Labels = c.labels
		b, err := json.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		got := string(b)
		if c.want == "" && strings.Contains(got, "labels") || c.want != "" && strings.Count(got, `"labels"`) != 1 ||
			!strings.Contains(got, c.want) || !strings.Contains(got, `"kind":"service"`) {
			t.Errorf("labels %v: %s", c.labels, got)
		}
	}
}
