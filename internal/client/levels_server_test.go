package client_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/client"
	"github.com/airingursb/hum/internal/core"
	"github.com/airingursb/hum/internal/testserver"
)

// The client against the real HTTP layer and pgcore (internal/testserver)
// for confidentiality levels (#118 I-6, D43): GET /levels, max_level on
// keys, PATH_FORBIDDEN with need_level, concealed paths answering exactly
// like missing ones, HiddenChangeset, levels on reads, GET
// /admin/reclassifications and policy.changed.

// levelWorld is repo kb with
//
//	main@A: pub/a.md, int/b.md, secret/s.md
//	main@B: secret/s2.md only
//	main@P: .hum/policy.yaml: kb public, /kb/int/ internal, /kb/secret/ restricted
//
// and keys on /kb/: top (all ops, max_level 2), r0 (read, 0), r1 (read and
// issue, 1).
type levelWorld struct {
	t            *testing.T
	ctx          context.Context
	srv          *testserver.Server
	admin        *client.Client // bootstrap key, max_level 1
	top, r0, r1  *client.Client
	seqA, seqB   int64
	seqP         int64
	r1ID, adminK string
}

const levelPolicy = `classification: public
rules:
  - prefix: /kb/int/
    classification: internal
  - prefix: /kb/secret/
    classification: restricted
`

func newLevelWorld(t *testing.T) *levelWorld {
	t.Helper()
	dsn := os.Getenv("HUM_TEST_PG_DSN")
	if dsn == "" {
		t.Skip("HUM_TEST_PG_DSN not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	t.Cleanup(cancel)
	srv, err := testserver.Start(ctx, testserver.Options{DSN: dsn, JobPoll: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Close)
	if _, err := srv.Core.CreateRepo(ctx, srv.Admin, core.CreateRepoRequest{Name: "kb"}); err != nil {
		t.Fatal(err)
	}
	w := &levelWorld{t: t, ctx: ctx, srv: srv, admin: client.New(srv.URL, srv.AdminKey), adminK: srv.Admin.KeyID}
	// IssueKey does not take max_level on this base (see
	// TestServerIssueKeyMaxLevel), so the levels are set in the table, the
	// way the pgcore tests do.
	w.top = w.key("top", []string{"read", "write", "merge", "admin", "issue"}, 2)
	w.r0 = w.key("r0", []string{"read"}, 0)
	w.r1 = w.key("r1", []string{"read", "issue"}, 1)

	w.seqA = w.commit(map[string]string{"/kb/pub/a.md": "a\n", "/kb/int/b.md": "b\n", "/kb/secret/s.md": "s\n"})
	w.seqB = w.commit(map[string]string{"/kb/secret/s2.md": "s2\n"})
	w.seqP = w.commit(map[string]string{"/kb/.hum/policy.yaml": levelPolicy})
	return w
}

// key issues a key on /kb/ from the bootstrap admin and sets its max_level.
func (w *levelWorld) key(name string, ops []string, level int) *client.Client {
	w.t.Helper()
	k, err := w.admin.IssueKey(w.ctx, client.IssueKeyRequest{Name: name, Kind: "service", Paths: []string{"/kb/"}, Ops: ops}, "")
	if err != nil {
		w.t.Fatalf("issue %s: %v", name, err)
	}
	if _, err := w.srv.Pool.Exec(w.ctx, `UPDATE access_keys SET max_level = $2 WHERE key_id = $1`, k.Key.KeyID, int16(level)); err != nil {
		w.t.Fatal(err)
	}
	if name == "r1" {
		w.r1ID = k.Key.KeyID
	}
	return client.New(w.srv.URL, k.Secret)
}

// commit merges files (all new) with top and returns the new main seq.
func (w *levelWorld) commit(files map[string]string) int64 {
	w.t.Helper()
	d, err := w.top.OpenDraft(w.ctx, client.OpenDraftRequest{Title: "levels", Paths: []string{"/kb/"}}, "")
	if err != nil {
		w.t.Fatal(err)
	}
	var ch []client.Change
	for p, c := range files {
		b := base64.StdEncoding.EncodeToString([]byte(c))
		ch = append(ch, client.Change{Path: p, Op: "add", ContentB64: &b})
	}
	rev, err := w.top.WriteChanges(w.ctx, d.DraftID, client.ChangesRequest{ExpectedRev: d.Rev, Changes: ch}, "")
	if err != nil {
		w.t.Fatal(err)
	}
	m, err := w.top.Merge(w.ctx, d.DraftID, rev.Rev, "")
	if err != nil {
		w.t.Fatalf("merge %v: %v", ch, err)
	}
	return m.Seq
}

// raw sends a request with key c and returns status and body, unparsed.
func (w *levelWorld) raw(c *client.Client, method, path string, body any) (int, []byte) {
	w.t.Helper()
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(w.ctx, method, w.srv.URL+"/api/v1"+path, rd)
	if err != nil {
		w.t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+c.Key)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		w.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, b
}

var reqIDRE = regexp.MustCompile(`"request_id":"[^"]*"`)

func blankID(b []byte) string { return reqIDRE.ReplaceAllString(string(b), `"request_id":""`) }

func wantAPIError(t *testing.T, err error, status int, code apierr.Code) *client.Error {
	t.Helper()
	e, ok := client.AsError(err)
	if !ok || e.Status != status || e.Code != code {
		t.Fatalf("got %v, want %d %s", err, status, code)
	}
	return e
}

func TestServerLevels(t *testing.T) {
	w := newLevelWorld(t)
	ctx := w.ctx

	t.Run("levels", func(t *testing.T) {
		l, err := w.r0.Levels(ctx)
		if err != nil {
			t.Fatal(err)
		}
		want := []client.LevelDef{{ID: 0, Name: "public"}, {ID: 1, Name: "internal"}, {ID: 2, Name: "restricted", Conceal: true}}
		if !slices.Equal(l.Levels, want) || l.Default != 1 || l.KeyDefault != 1 {
			t.Fatalf("levels %+v", l)
		}
		if n, err := l.Lookup("restricted"); err != nil || n != 2 {
			t.Errorf("lookup restricted: %d %v", n, err)
		}
		if n, err := l.Lookup("1"); err != nil || n != 1 {
			t.Errorf("lookup 1: %d %v", n, err)
		}
		if _, err := l.Lookup("vault"); err == nil {
			t.Error("lookup vault: no error")
		}
		if l.Name(2) != "restricted" || l.Name(9) != "9" {
			t.Errorf("names %q %q", l.Name(2), l.Name(9))
		}
	})

	t.Run("whoami max_level", func(t *testing.T) {
		for _, c := range []struct {
			cl   *client.Client
			want int
		}{{w.r0, 0}, {w.r1, 1}, {w.top, 2}, {w.admin, 1}} {
			k, err := c.cl.Whoami(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if k.MaxLevel == nil || *k.MaxLevel != c.want {
				t.Errorf("%s max_level %v, want %d: %s", k.KeyID, k.MaxLevel, c.want, k.Raw)
			}
		}
		k, err := w.r1.GetKey(ctx, w.r1ID)
		if err != nil || k.MaxLevel == nil || *k.MaxLevel != 1 {
			t.Errorf("GET /keys/{id}: %v %+v", err, k)
		}
	})

	t.Run("levels on reads", func(t *testing.T) {
		f, err := w.top.ReadFile(ctx, client.ReadFileRequest{Path: "/kb/secret/s.md"})
		if err != nil || f.Level == nil || *f.Level != 2 {
			t.Fatalf("top reads secret: %v %+v", err, f)
		}
		f, err = w.r0.ReadFile(ctx, client.ReadFileRequest{Path: "/kb/pub/a.md"})
		if err != nil || f.Level == nil || *f.Level != 0 {
			t.Fatalf("r0 reads pub: %v %+v", err, f)
		}
		tr, err := w.top.Tree(ctx, client.TreeRequest{Path: "/kb/", Depth: 2})
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]int{}
		for _, e := range tr.Entries {
			if e.Level == nil {
				t.Fatalf("entry %s has no level: %s", e.Name, tr.Raw)
			}
			got[e.Name] = *e.Level
			for _, c := range e.Children {
				if c.Level == nil {
					t.Fatalf("entry %s/%s has no level", e.Name, c.Name)
				}
				got[e.Name+"/"+c.Name] = *c.Level
			}
		}
		for name, l := range map[string]int{"pub": 0, "pub/a.md": 0, "int": 1, "int/b.md": 1, "secret": 2, "secret/s.md": 2} {
			if g, ok := got[name]; !ok || g != l {
				t.Errorf("tree %s level %d (listed %v), want %d", name, g, ok, l)
			}
		}
		b, err := w.r1.BatchGetFiles(ctx, client.BatchGetRequest{Files: []client.BatchFile{{Path: "/kb/int/b.md"}, {Path: "/kb/pub/a.md"}}})
		if err != nil || *b.Files[0].Level != 1 || *b.Files[1].Level != 0 {
			t.Fatalf("batch levels: %v %s", err, b.Raw)
		}
	})

	t.Run("level without conceal is 403 with need_level", func(t *testing.T) {
		_, err := w.r0.ReadFile(ctx, client.ReadFileRequest{Path: "/kb/int/b.md"})
		e := wantAPIError(t, err, 403, apierr.PathForbidden)
		d, ok := e.Forbidden()
		if !ok || d.Path != "/kb/int/b.md" || d.Need != "read" || d.NeedLevel == nil || *d.NeedLevel != 1 || d.PathLevel == nil || *d.PathLevel != 1 {
			t.Fatalf("details %s", e.Details)
		}
		// History says the same.
		_, err = w.r0.History(ctx, client.HistoryRequest{Path: "/kb/int/b.md"})
		e = wantAPIError(t, err, 403, apierr.PathForbidden)
		if d, _ := e.Forbidden(); d.NeedLevel == nil || *d.NeedLevel != 1 {
			t.Errorf("history details %s", e.Details)
		}
		// A batch with one such path fails as a whole.
		_, err = w.r0.BatchGetFiles(ctx, client.BatchGetRequest{Files: []client.BatchFile{{Path: "/kb/pub/a.md"}, {Path: "/kb/int/b.md"}}})
		e = wantAPIError(t, err, 403, apierr.PathForbidden)
		if d, _ := e.Forbidden(); d.Path != "/kb/int/b.md" || d.NeedLevel == nil || *d.NeedLevel != 1 {
			t.Errorf("batch details %s", e.Details)
		}
		// Outside the key's paths: 403 without levels, whatever the level.
		_, err = w.r0.ReadFile(ctx, client.ReadFileRequest{Path: "/ops/x.md"})
		e = wantAPIError(t, err, 403, apierr.PathForbidden)
		if d, _ := e.Forbidden(); d.NeedLevel != nil || d.PathLevel != nil {
			t.Errorf("outside paths carries levels: %s", e.Details)
		}
	})

	t.Run("concealed answers like missing", func(t *testing.T) {
		// Same-length paths, so the replies may differ only in the path
		// and the request id.
		const hidden, missing = "/kb/secret/s.md", "/kb/secret/x.md"
		same := func(what string, sh int, bh []byte, sm int, bm []byte) {
			t.Helper()
			x := blankID(bh)
			y := strings.ReplaceAll(blankID(bm), missing, hidden)
			if sh != sm || x != y {
				t.Errorf("%s: concealed and missing differ\nconcealed %d %s\nmissing   %d %s", what, sh, x, sm, y)
			}
		}
		sh, bh := w.raw(w.r1, "GET", "/files?path="+hidden, nil)
		sm, bm := w.raw(w.r1, "GET", "/files?path="+missing, nil)
		if sh != 404 {
			t.Fatalf("concealed read: %d %s", sh, bh)
		}
		same("GET /files", sh, bh, sm, bm)
		// Old versions too: the level is the current one.
		sh, bh = w.raw(w.r1, "GET", "/files?path="+hidden+"&ref=main@"+itoa(w.seqA), nil)
		sm, bm = w.raw(w.r1, "GET", "/files?path="+missing+"&ref=main@"+itoa(w.seqA), nil)
		same("GET /files old version", sh, bh, sm, bm)
		sh, bh = w.raw(w.r1, "GET", "/history?path="+hidden, nil)
		sm, bm = w.raw(w.r1, "GET", "/history?path="+missing, nil)
		if sh != 404 {
			t.Errorf("concealed history: %d %s", sh, bh)
		}
		same("GET /history", sh, bh, sm, bm)
		// A concealed directory lists like a missing one (both an empty
		// 200 listing in pgcore ListTree).
		sh, bh = w.raw(w.r1, "GET", "/tree?path=/kb/secret/", nil)
		sm, bm = w.raw(w.r1, "GET", "/tree?path=/kb/secrex/", nil)
		if x, y := blankID(bh), strings.ReplaceAll(blankID(bm), "/kb/secrex/", "/kb/secret/"); sh != sm || x != y {
			t.Errorf("GET /tree: concealed and missing differ\n%s\n%s", x, y)
		}
		// Batch: exists:false, the same item as a missing file.
		b, err := w.r1.BatchGetFiles(ctx, client.BatchGetRequest{Files: []client.BatchFile{{Path: hidden}, {Path: missing}}})
		if err != nil {
			t.Fatal(err)
		}
		var items struct {
			Files []json.RawMessage `json:"files"`
		}
		_ = json.Unmarshal(b.Raw, &items)
		if len(items.Files) != 2 || string(items.Files[0]) != strings.ReplaceAll(string(items.Files[1]), missing, hidden) ||
			b.Files[0].Exists {
			t.Errorf("batch items differ: %s", b.Raw)
		}
		// Listings leave it out.
		tr, err := w.r1.Tree(ctx, client.TreeRequest{Path: "/kb/"})
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range tr.Entries {
			if e.Name == "secret" {
				t.Errorf("tree lists the concealed directory: %s", tr.Raw)
			}
		}
	})

	t.Run("hidden changeset", func(t *testing.T) {
		cs, err := w.r1.Changeset(ctx, w.seqB, "")
		if err != nil {
			t.Fatal(err)
		}
		var m map[string]any
		_ = json.Unmarshal(cs.Raw, &m)
		if !cs.Hidden || cs.Seq != w.seqB || cs.Ref != "main" || cs.CreatedAt == "" || len(m) != 4 {
			t.Fatalf("hidden changeset: %s", cs.Raw)
		}
		// main@A has readable files: the secret one is left out.
		cs, err = w.r1.Changeset(ctx, w.seqA, "")
		if err != nil {
			t.Fatal(err)
		}
		if cs.Hidden || len(cs.Files) != 2 {
			t.Fatalf("partly visible changeset: %s", cs.Raw)
		}
		for _, f := range cs.Files {
			if strings.HasPrefix(f.Path, "/kb/secret/") {
				t.Errorf("changeset shows %s", f.Path)
			}
		}
		// top sees it whole.
		cs, err = w.top.Changeset(ctx, w.seqB, "")
		if err != nil || cs.Hidden || len(cs.Files) != 1 {
			t.Fatalf("top: %v %s", err, cs.Raw)
		}
	})

	t.Run("reclassifications", func(t *testing.T) {
		all, err := w.top.ListReclassifications(ctx, client.ReclassifyQuery{})
		if err != nil {
			t.Fatal(err)
		}
		var secret *client.ReclassifyJob
		for i, j := range all.Jobs {
			if j.Prefix == "/kb/secret/" {
				secret = &all.Jobs[i]
			}
			if j.SourceSeq != w.seqP || !strings.HasPrefix(j.JobID, "j_") {
				t.Errorf("job %+v", j)
			}
		}
		if secret == nil || secret.From != 1 || secret.To != 2 {
			t.Fatalf("no /kb/secret/ 1->2 job: %s", all.Raw)
		}
		one, err := w.top.ListReclassifications(ctx, client.ReclassifyQuery{Prefix: "/kb/secret/", State: secret.State})
		if err != nil || len(one.Jobs) != 1 || one.Jobs[0].JobID != secret.JobID {
			t.Fatalf("filtered: %v %s", err, one.Raw)
		}
		// Paging walks every job once with the opaque cursor.
		var seen []string
		q := client.ReclassifyQuery{Limit: 1}
		for range 20 {
			p, err := w.top.ListReclassifications(ctx, q)
			if err != nil {
				t.Fatal(err)
			}
			for _, j := range p.Jobs {
				seen = append(seen, j.JobID)
			}
			if p.NextCursor == nil {
				break
			}
			q.Cursor = *p.NextCursor
		}
		var want []string
		for _, j := range all.Jobs {
			want = append(want, j.JobID)
		}
		if !slices.Equal(seen, want) {
			t.Errorf("paged %v, want %v", seen, want)
		}
		// The bootstrap admin is at level 1: admin does not lift the level,
		// so the restricted prefix's job is not listed (D43 Q4).
		adm, err := w.admin.ListReclassifications(ctx, client.ReclassifyQuery{})
		if err != nil {
			t.Fatal(err)
		}
		for _, j := range adm.Jobs {
			if strings.HasPrefix(j.Prefix, "/kb/secret/") {
				t.Errorf("level-1 admin sees %s", j.Prefix)
			}
		}
		_, err = w.r1.ListReclassifications(ctx, client.ReclassifyQuery{})
		wantAPIError(t, err, 403, apierr.OpForbidden)
		_, err = w.top.ListReclassifications(ctx, client.ReclassifyQuery{State: "nope"})
		wantAPIError(t, err, 400, apierr.InvalidArgument)
		_, err = w.top.ListReclassifications(ctx, client.ReclassifyQuery{Cursor: "not-a-cursor"})
		wantAPIError(t, err, 400, apierr.InvalidArgument)
	})

	t.Run("events by level", func(t *testing.T) {
		ev, err := w.top.ListEvents(ctx, client.EventQuery{Types: []string{client.EventPolicyChanged}})
		if err != nil {
			t.Fatal(err)
		}
		if len(ev.Events) != 1 {
			t.Fatalf("policy.changed events: %s", ev.Raw)
		}
		d, err := ev.Events[0].PolicyChanged()
		if err != nil || d.Repo != "kb" || d.SourceSeq != w.seqP || !slices.Contains(d.ChangedPrefixes, "/kb/secret/") {
			t.Fatalf("data %+v %v: %s", d, err, ev.Events[0].Data)
		}
		// r1 may not read /kb/secret/: the prefix is not listed to it (D38).
		ev, err = w.r1.ListEvents(ctx, client.EventQuery{Types: []string{client.EventPolicyChanged}})
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range ev.Events {
			d, err := e.PolicyChanged()
			if err != nil {
				t.Fatal(err)
			}
			if slices.Contains(d.ChangedPrefixes, "/kb/secret/") {
				t.Errorf("r1 sees the concealed prefix: %s", e.Data)
			}
		}
		// main@B touched only /kb/secret/: its changeset.merged is not
		// sent to r1 at all (events are filtered by level like reads).
		ev, err = w.r1.ListEvents(ctx, client.EventQuery{Types: []string{client.EventChangesetMerged}})
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range ev.Events {
			if strings.Contains(string(e.Data), "/kb/secret/") {
				t.Errorf("r1 gets an event naming a concealed path: %s", e.Data)
			}
		}
	})
}

// POST /keys with max_level against pgcore (D43, openapi issueKey): the
// API passes it through; the outcome is core's.
func TestServerIssueKeyMaxLevel(t *testing.T) {
	w := newLevelWorld(t)
	ctx := w.ctx
	two, one := 2, 1

	// Omitted: min(caller's, key_default) = 1 for r1.
	k, err := w.r1.IssueKey(ctx, client.IssueKeyRequest{Kind: "service", Paths: []string{"/kb/"}, Ops: []string{"read"}}, "")
	if err != nil || k.Key.MaxLevel == nil || *k.Key.MaxLevel != 1 {
		t.Fatalf("default: %v %+v", err, k)
	}

	// Above the parent: 403 PATH_FORBIDDEN, need issue, need_level only.
	_, err = w.r1.IssueKey(ctx, client.IssueKeyRequest{Kind: "service", Paths: []string{"/kb/"}, Ops: []string{"read"}, MaxLevel: &two}, "")
	e, ok := client.AsError(err)
	if !ok || e.Status != 403 || e.Code != apierr.PathForbidden {
		t.Errorf("above the parent: got %v, want 403 PATH_FORBIDDEN", err)
	} else if d, _ := e.Forbidden(); d.Need != "issue" || d.NeedLevel == nil || *d.NeedLevel != 2 || d.PathLevel != nil {
		t.Errorf("above the parent details %s", e.Details)
	}

	// At the parent's level: issued with it.
	k, err = w.r1.IssueKey(ctx, client.IssueKeyRequest{Kind: "service", Paths: []string{"/kb/"}, Ops: []string{"read"}, MaxLevel: &one}, "")
	if err != nil || k.Key.MaxLevel == nil || *k.Key.MaxLevel != 1 {
		t.Errorf("at the parent's level: %v %+v", err, k)
	}

	// Admin exception: the level-1 bootstrap admin may issue up to the
	// highest configured level.
	k, err = w.admin.IssueKey(ctx, client.IssueKeyRequest{Kind: "service", Paths: []string{"/kb/"}, Ops: []string{"read"}, MaxLevel: &two}, "")
	if err != nil || k.Key.MaxLevel == nil || *k.Key.MaxLevel != 2 {
		t.Errorf("admin exception: %v %+v", err, k)
	} else {
		c := client.New(w.srv.URL, k.Secret)
		if f, err := c.ReadFile(ctx, client.ReadFileRequest{Path: "/kb/secret/s.md"}); err != nil || *f.Level != 2 {
			t.Errorf("the level-2 key cannot read restricted: %v", err)
		}
	}

	// Above the highest configured level: 400.
	nine := 9
	_, err = w.admin.IssueKey(ctx, client.IssueKeyRequest{Kind: "service", Paths: []string{"/kb/"}, Ops: []string{"read"}, MaxLevel: &nine}, "")
	if e, ok := client.AsError(err); !ok || e.Status != 400 || e.Code != apierr.InvalidArgument {
		t.Errorf("above the highest level: %v", err)
	}
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

// Labels on POST /keys against pgcore (13.3, D43): left out, the child
// inherits the parent's; {} gives none; more than the parent's is 403
// OP_FORBIDDEN, need admin.
func TestServerIssueKeyLabels(t *testing.T) {
	w := newLevelWorld(t)
	ctx := w.ctx
	p, err := w.admin.IssueKey(ctx, client.IssueKeyRequest{Kind: "service", Paths: []string{"/kb/"}, Ops: []string{"read", "issue"},
		Labels: map[string]string{"team": "a"}}, "")
	if err != nil || p.Key.Labels["team"] != "a" {
		t.Fatalf("parent: %v %+v", err, p)
	}
	parent := client.New(w.srv.URL, p.Secret)
	req := client.IssueKeyRequest{Kind: "service", Paths: []string{"/kb/"}, Ops: []string{"read"}}

	k, err := parent.IssueKey(ctx, req, "")
	if err != nil || len(k.Key.Labels) != 1 || k.Key.Labels["team"] != "a" {
		t.Errorf("omitted: %v %s", err, k.Raw)
	}
	req.Labels = map[string]string{}
	k, err = parent.IssueKey(ctx, req, "")
	if err != nil || len(k.Key.Labels) != 0 {
		t.Errorf("{}: %v %s", err, k.Raw)
	}
	req.Labels = map[string]string{"team": "b"}
	_, err = parent.IssueKey(ctx, req, "")
	if e := wantAPIError(t, err, 403, apierr.OpForbidden); e != nil {
		if d, _ := e.Forbidden(); d.Need != "admin" {
			t.Errorf("not a subset: details %s", e.Details)
		}
	}
}
