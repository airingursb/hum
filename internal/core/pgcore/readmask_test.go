package pgcore

import (
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

// Read-side masking by level (#118 4.5, K-3; DECISIONS D43). Merging
// .hum/policy.yaml into policy_sets / policy_rules is K-1, so these tests
// write the tables directly, the way that merge will.

func lv(n int) *core.Level {
	l := core.Level(n)
	return &l
}

// setPolicy writes a policy set for repo at seq, like a merge of its
// .hum/policy.yaml; bump moves policy_head.version to seq. A nil def and no
// rules is a removed policy file.
func (e *env) setPolicy(repo string, seq int64, bump bool, def *core.Level, rules ...core.PolicyRule) {
	e.t.Helper()
	var dl *int16
	if def != nil {
		v := int16(*def)
		dl = &v
	}
	_, err := e.pool.Exec(e.ctx, `INSERT INTO policy_sets (repo_id, source_seq, default_level, rule_count, created_at)
	  SELECT repo_id, $2, $3, $4, now() FROM repos WHERE name = $1`, repo, seq, dl, len(rules))
	must(e.t, err)
	for i, r := range rules {
		var l *int16
		if r.Level != nil {
			v := int16(*r.Level)
			l = &v
		}
		var labels []byte
		if r.AgentLabels != nil {
			labels, err = json.Marshal(r.AgentLabels)
			must(e.t, err)
		}
		_, err := e.pool.Exec(e.ctx, `INSERT INTO policy_rules (repo_id, source_seq, ord, prefix, level, agent_read, agent_labels)
		  SELECT repo_id, $2, $3, $4, $5, $6, $7 FROM repos WHERE name = $1`, repo, seq, i, r.Prefix, l, int16(r.AgentRead), labels)
		must(e.t, err)
	}
	if bump {
		e.bumpPolicy(seq)
	}
}

func (e *env) bumpPolicy(version int64) {
	e.t.Helper()
	_, err := e.pool.Exec(e.ctx, `UPDATE policy_head SET version = $1, updated_at = now()`, version)
	must(e.t, err)
}

// leveled issues a child of the admin key and sets its max_level in the
// table (IssueKey does not take max_level until K-4).
func (e *env) leveled(level core.Level, req core.IssueKeyRequest) core.Caller {
	e.t.Helper()
	c, k := e.key(req)
	_, err := e.pool.Exec(e.ctx, `UPDATE access_keys SET max_level = $2 WHERE key_id = $1`, c.KeyID, int16(level))
	must(e.t, err)
	c, err = e.svc.Authenticate(e.ctx, k.Secret)
	must(e.t, err)
	if c.MaxLevel != level {
		e.t.Fatalf("max_level %d, want %d", c.MaxLevel, level)
	}
	return c
}

// adminAt is the bootstrap admin key with its max_level set to level.
func (e *env) adminAt(level core.Level) core.Caller {
	e.t.Helper()
	_, err := e.pool.Exec(e.ctx, `UPDATE access_keys SET max_level = $2 WHERE key_id = $1`, e.admin.KeyID, int16(level))
	must(e.t, err)
	c := e.admin
	c.MaxLevel = level
	return c
}

type maskFix struct {
	*env
	r0, r1, r2 core.Caller // /kb/ read, max_level 0, 1, 2
	sess       core.Caller // session key on /kb/, max_level 1
	other      core.Caller // /ops/ only
	m1, m2     core.Caller // /kb/ read+merge, max_level 1, 2
	secretD    string      // admin's draft writing /kb/secret/n.md, scope /kb/secret/
	pubD       string      // admin's draft writing /kb/pub/n.md, scope /kb/pub/
}

// newMaskFix builds repo kb:
//
//	main@1: README.md, pub/a.md, int/b.md, secret/s.md, agent/x.md
//	main@2: secret/s2.md only
//	main@3: int/b.md modified
//
// and then the policy: repo default 0 (public), /kb/int/ 1, /kb/secret/ 2
// (restricted, concealed), /kb/agent/ agent_read: deny.
func newMaskFix(t *testing.T) *maskFix {
	e := newEnv(t)
	e.repo("kb")
	e.repo("ops")
	e.commit(e.admin, put("/kb/README.md", "readme\n"), put("/kb/pub/a.md", "a\n"), put("/kb/int/b.md", "b\n"),
		put("/kb/secret/s.md", "s\n"), put("/kb/agent/x.md", "x\n"))
	e.commit(e.admin, put("/kb/secret/s2.md", "s2\n"))
	e.commit(e.admin, modify("/kb/int/b.md", h("b\n"), "b2\n"))
	f := &maskFix{env: e}
	// Drafts are written before the policy exists: write checks by level
	// are K-1/K-2, and these tests are about reads only.
	d := e.open(e.admin, "secret work", "/kb/secret/")
	e.write(e.admin, d.Draft.ID, 0, put("/kb/secret/n.md", "n\n"))
	f.secretD = d.Draft.ID
	d = e.open(e.admin, "public work", "/kb/pub/")
	e.write(e.admin, d.Draft.ID, 0, put("/kb/pub/n.md", "n\n"))
	f.pubD = d.Draft.ID

	e.setPolicy("kb", 3, true, lv(0),
		core.PolicyRule{Prefix: "/kb/int/", Level: lv(1)},
		core.PolicyRule{Prefix: "/kb/secret/", Level: lv(2)},
		core.PolicyRule{Prefix: "/kb/agent/", AgentRead: core.AgentDeny},
	)
	read := []core.Op{core.OpRead}
	merge := []core.Op{core.OpRead, core.OpWrite, core.OpMerge}
	f.r0 = e.leveled(0, core.IssueKeyRequest{Paths: []string{"/kb/"}, Ops: read})
	f.r1 = e.leveled(1, core.IssueKeyRequest{Paths: []string{"/kb/"}, Ops: read})
	f.r2 = e.leveled(2, core.IssueKeyRequest{Paths: []string{"/kb/"}, Ops: read})
	f.m1 = e.leveled(1, core.IssueKeyRequest{Paths: []string{"/kb/"}, Ops: merge})
	f.m2 = e.leveled(2, core.IssueKeyRequest{Paths: []string{"/kb/"}, Ops: merge})
	f.other = e.leveled(2, core.IssueKeyRequest{Paths: []string{"/ops/"}, Ops: read})
	f.sess = e.leveled(1, core.IssueKeyRequest{Kind: core.KeySession, AgentSession: "s_1", ExpiresIn: time.Hour,
		Paths: []string{"/kb/"}, Ops: read})
	return f
}

// wantForbidden checks 403 PATH_FORBIDDEN on path; level != nil also
// checks need_level and path_level, level == nil checks they are absent.
func wantForbidden(t *testing.T, err error, path string, level *core.Level) {
	t.Helper()
	ce := wantCode(t, err, apierr.PathForbidden)
	d, ok := ce.Details.(*core.PathForbiddenDetails)
	if !ok {
		t.Fatalf("details %T, want *PathForbiddenDetails", ce.Details)
	}
	if d.Path != path || d.Need != core.OpRead {
		t.Fatalf("details path %q need %q, want %q read", d.Path, d.Need, path)
	}
	switch {
	case level == nil && (d.NeedLevel != nil || d.PathLevel != nil):
		t.Fatalf("details carry levels %v/%v, want none", d.NeedLevel, d.PathLevel)
	case level != nil && (d.NeedLevel == nil || d.PathLevel == nil || *d.NeedLevel != *level || *d.PathLevel != *level):
		t.Fatalf("details levels %v/%v, want %d", d.NeedLevel, d.PathLevel, *level)
	}
}

// wantNotFound checks 404 without details (concealed: same as missing).
func wantNotFound(t *testing.T, err error) {
	t.Helper()
	ce := wantCode(t, err, apierr.NotFound)
	if ce.Details != nil {
		t.Fatalf("NOT_FOUND carries details %+v", ce.Details)
	}
}

func (f *maskFix) readOne(c core.Caller, version, path string) (core.FileResult, error) {
	r, err := f.svc.ReadFiles(f.ctx, c, core.ReadFilesRequest{Version: version, Files: []core.FileReadSpec{{Path: path}}})
	if err != nil {
		return core.FileResult{}, err
	}
	return r.Files[0], nil
}

func TestReadFilesByLevel(t *testing.T) {
	f := newMaskFix(t)

	// allowed, with the path's current level
	for _, c := range []struct {
		who   core.Caller
		path  string
		level core.Level
	}{{f.r2, "/kb/secret/s.md", 2}, {f.r1, "/kb/int/b.md", 1}, {f.r0, "/kb/pub/a.md", 0}, {f.r0, "/kb/README.md", 0}, {f.r1, "/kb/agent/x.md", 0}} {
		r, err := f.readOne(c.who, "main", c.path)
		must(t, err)
		if !r.Exists || r.Level != c.level || len(r.Content) == 0 {
			t.Fatalf("%s: exists %v level %d content %q, want level %d", c.path, r.Exists, r.Level, r.Content, c.level)
		}
	}

	// concealed: exactly like a missing path, also for old versions (the
	// current policy decides) and in a batch
	missing, err := f.svc.ReadFiles(f.ctx, f.r1, core.ReadFilesRequest{Files: []core.FileReadSpec{{Path: "/kb/secret/none.md"}}})
	must(t, err)
	for _, version := range []string{"", "main@1", "main@3"} {
		got, err := f.svc.ReadFiles(f.ctx, f.r1, core.ReadFilesRequest{Version: version, Files: []core.FileReadSpec{{Path: "/kb/secret/s.md"}}})
		must(t, err)
		if got.Files[0].Exists {
			t.Fatalf("%s: concealed file exists for a level-1 key", version)
		}
		got.Files[0].Path = "/kb/secret/none.md"
		if version == "" && !reflect.DeepEqual(got, missing) {
			t.Fatalf("concealed %+v\nmissing   %+v", got, missing)
		}
	}
	batch, err := f.svc.ReadFiles(f.ctx, f.r1, core.ReadFilesRequest{Hints: true, Files: []core.FileReadSpec{
		{Path: "/kb/int/b.md"}, {Path: "/kb/secret/s.md"}, {Path: "/kb/secret/n.md"}}})
	must(t, err)
	if !batch.Files[0].Exists || batch.Files[1].Exists || batch.Files[2].Exists {
		t.Fatalf("batch %+v", batch.Files)
	}
	for _, a := range batch.Active {
		if a.DraftID == f.secretD {
			t.Fatalf("hint about the concealed draft: %+v", a)
		}
	}

	// not concealed: 403 with the levels when the level is the reason
	_, err = f.readOne(f.r0, "main", "/kb/int/b.md")
	wantForbidden(t, err, "/kb/int/b.md", lv(1))
	_, err = f.svc.ReadFiles(f.ctx, f.r0, core.ReadFilesRequest{Files: []core.FileReadSpec{{Path: "/kb/pub/a.md"}, {Path: "/kb/int/b.md"}}})
	wantForbidden(t, err, "/kb/int/b.md", lv(1))
	// agent condition: 403 without levels
	_, err = f.readOne(f.sess, "main", "/kb/agent/x.md")
	wantForbidden(t, err, "/kb/agent/x.md", nil)
	// outside the key's paths: 403 whatever the level, never 404
	_, err = f.readOne(f.other, "main", "/kb/secret/s.md")
	wantForbidden(t, err, "/kb/secret/s.md", nil)
	// admin does not raise the level
	r, err := f.readOne(f.admin, "main", "/kb/secret/s.md")
	must(t, err)
	if r.Exists {
		t.Fatal("level-1 admin reads a level-2 file")
	}
	// draft versions: the policy applies to the overlay too
	r, err = f.readOne(f.adminAt(2), "draft/"+f.secretD, "/kb/secret/n.md")
	must(t, err)
	if !r.Exists || r.Level != 2 {
		t.Fatalf("level-2 admin reads its draft: %+v", r)
	}
}

func treeNames(t *testing.T, f *maskFix, c core.Caller, dir string, depth, limit int) []string {
	t.Helper()
	var out []string
	cursor := ""
	for {
		p, err := f.svc.ListTree(f.ctx, c, core.ListTreeRequest{Path: dir, Depth: depth, Page: core.Page{Limit: limit, Cursor: cursor}})
		must(t, err)
		var walk func(prefix string, es []core.TreeEntry)
		walk = func(prefix string, es []core.TreeEntry) {
			for _, e := range es {
				out = append(out, prefix+e.Name)
				walk(prefix+e.Name+"/", e.Children)
			}
		}
		walk("", p.Entries)
		if p.NextCursor == "" {
			return out
		}
		cursor = p.NextCursor
	}
}

func TestListTreeByLevel(t *testing.T) {
	f := newMaskFix(t)
	for _, c := range []struct {
		name string
		who  core.Caller
		want []string
	}{
		{"r2", f.r2, []string{"README.md", "agent", "int", "pub", "secret"}},
		{"r1", f.r1, []string{"README.md", "agent", "int", "pub"}},
		{"r0", f.r0, []string{"README.md", "agent", "pub"}},
		{"session", f.sess, []string{"README.md", "int", "pub"}},
	} {
		for _, limit := range []int{1, 2, 100} { // the paged walk (treepage.go)
			if got := treeNames(t, f, c.who, "/kb/", 1, limit); !slices.Equal(got, c.want) {
				t.Fatalf("%s limit %d: %v, want %v", c.name, limit, got, c.want)
			}
		}
	}
	// depth > 1 goes through listDir
	if got, want := treeNames(t, f, f.r1, "/kb/", 2, 100), []string{"README.md", "agent", "agent/x.md", "int", "int/b.md", "pub", "pub/a.md"}; !slices.Equal(got, want) {
		t.Fatalf("depth 2: %v, want %v", got, want)
	}

	// every entry carries its current level
	p, err := f.svc.ListTree(f.ctx, f.r2, core.ListTreeRequest{Path: "/kb/"})
	must(t, err)
	levels := map[string]core.Level{}
	for _, e := range p.Entries {
		levels[e.Name] = e.Level
	}
	if want := map[string]core.Level{"README.md": 0, "agent": 0, "int": 1, "pub": 0, "secret": 2}; !reflect.DeepEqual(levels, want) {
		t.Fatalf("levels %v, want %v", levels, want)
	}
	root, err := f.svc.ListTree(f.ctx, f.admin, core.ListTreeRequest{Path: "/"})
	must(t, err)
	if len(root.Entries) != 1 || root.Entries[0].Name != "kb" || root.Entries[0].Level != 0 {
		t.Fatalf("root %+v", root.Entries)
	}

	// a concealed directory lists like one that does not exist
	hidden, err := f.svc.ListTree(f.ctx, f.r1, core.ListTreeRequest{Path: "/kb/secret/"})
	must(t, err)
	missing, err := f.svc.ListTree(f.ctx, f.r1, core.ListTreeRequest{Path: "/kb/nothere/"})
	must(t, err)
	hidden.Path = missing.Path
	if len(hidden.Entries) != 0 || !reflect.DeepEqual(hidden, missing) {
		t.Fatalf("concealed dir %+v\nmissing dir %+v", hidden, missing)
	}
	// not concealed: 403 with levels; agent condition without; paths 403
	_, err = f.svc.ListTree(f.ctx, f.r0, core.ListTreeRequest{Path: "/kb/int/"})
	wantForbidden(t, err, "/kb/int/", lv(1))
	_, err = f.svc.ListTree(f.ctx, f.sess, core.ListTreeRequest{Path: "/kb/agent/"})
	wantForbidden(t, err, "/kb/agent/", nil)
	_, err = f.svc.ListTree(f.ctx, f.other, core.ListTreeRequest{Path: "/kb/secret/"})
	wantForbidden(t, err, "/kb/secret/", nil)
}

func TestHistoryByLevel(t *testing.T) {
	f := newMaskFix(t)
	h2, err := f.svc.History(f.ctx, f.r2, core.HistoryRequest{Path: "/kb/secret/s.md"})
	must(t, err)
	if len(h2.Entries) != 1 {
		t.Fatalf("level-2 history %+v", h2.Entries)
	}
	// concealed answers exactly like a path never written (D48)
	missing, err := f.svc.History(f.ctx, f.r1, core.HistoryRequest{Path: "/kb/pub/none.md"})
	must(t, err)
	for _, p := range []string{"/kb/secret/s.md", "/kb/secret/none.md"} {
		got, err := f.svc.History(f.ctx, f.r1, core.HistoryRequest{Path: p})
		must(t, err)
		if !reflect.DeepEqual(got, missing) || got.Entries == nil || len(got.Entries) != 0 {
			t.Fatalf("%s: %+v, want what a missing path gets: %+v", p, got, missing)
		}
	}
	// the version and cursor are still checked
	_, err = f.svc.History(f.ctx, f.r1, core.HistoryRequest{Path: "/kb/secret/s.md", Page: core.Page{Cursor: "x"}})
	wantCode(t, err, apierr.InvalidArgument)
	_, err = f.svc.History(f.ctx, f.r0, core.HistoryRequest{Path: "/kb/int/b.md"})
	wantForbidden(t, err, "/kb/int/b.md", lv(1))
	_, err = f.svc.History(f.ctx, f.sess, core.HistoryRequest{Path: "/kb/agent/x.md"})
	wantForbidden(t, err, "/kb/agent/x.md", nil)
	_, err = f.svc.History(f.ctx, f.other, core.HistoryRequest{Path: "/kb/secret/s.md"})
	wantForbidden(t, err, "/kb/secret/s.md", nil)
	h1, err := f.svc.History(f.ctx, f.r1, core.HistoryRequest{Path: "/kb/int/b.md"})
	must(t, err)
	if len(h1.Entries) != 2 {
		t.Fatalf("level-1 history %+v", h1.Entries)
	}
}

func changesetPaths(cs core.Changeset) []string {
	var out []string
	for _, f := range cs.Files {
		out = append(out, f.Path)
	}
	slices.Sort(out)
	return out
}

func TestChangesetByLevel(t *testing.T) {
	f := newMaskFix(t)
	cs, err := f.svc.Changeset(f.ctx, f.r1, "main", 1)
	must(t, err)
	if got, want := changesetPaths(cs), []string{"/kb/README.md", "/kb/agent/x.md", "/kb/int/b.md", "/kb/pub/a.md"}; cs.Hidden || !slices.Equal(got, want) {
		t.Fatalf("level 1 sees %v (hidden %v), want %v", got, cs.Hidden, want)
	}
	cs, err = f.svc.Changeset(f.ctx, f.sess, "main", 1)
	must(t, err)
	if got, want := changesetPaths(cs), []string{"/kb/README.md", "/kb/int/b.md", "/kb/pub/a.md"}; !slices.Equal(got, want) {
		t.Fatalf("session key sees %v, want %v", got, want)
	}
	cs, err = f.svc.Changeset(f.ctx, f.r2, "main", 2)
	must(t, err)
	if cs.Hidden || cs.Message == "" || !slices.Equal(changesetPaths(cs), []string{"/kb/secret/s2.md"}) {
		t.Fatalf("level 2 on main@2: %+v", cs)
	}
	// none of its files readable: a placeholder with ref, seq and time only
	for _, who := range []core.Caller{f.r1, f.other, f.admin} {
		cs, err = f.svc.Changeset(f.ctx, who, "main", 2)
		must(t, err)
		want := core.Changeset{Hidden: true, Ref: "main", Seq: 2, CreatedAt: cs.CreatedAt}
		if !reflect.DeepEqual(cs, want) || cs.CreatedAt.IsZero() {
			t.Fatalf("hidden changeset %+v", cs)
		}
	}
}

func diffPaths(d core.DiffResult) []string {
	var out []string
	for _, e := range d.Entries {
		out = append(out, e.Path)
	}
	return out
}

func TestDiffByLevel(t *testing.T) {
	f := newMaskFix(t)
	for _, c := range []struct {
		name string
		who  core.Caller
		want []string
	}{
		{"r2", f.r2, []string{"/kb/README.md", "/kb/agent/x.md", "/kb/int/b.md", "/kb/pub/a.md", "/kb/secret/s.md", "/kb/secret/s2.md"}},
		{"r1", f.r1, []string{"/kb/README.md", "/kb/agent/x.md", "/kb/int/b.md", "/kb/pub/a.md"}},
		{"r0", f.r0, []string{"/kb/README.md", "/kb/agent/x.md", "/kb/pub/a.md"}},
		{"session", f.sess, []string{"/kb/README.md", "/kb/int/b.md", "/kb/pub/a.md"}},
	} {
		d, err := f.svc.Diff(f.ctx, c.who, core.DiffRequest{From: "main@0", To: "main@3", Prefix: "/kb/"})
		must(t, err)
		if got := diffPaths(d); !slices.Equal(got, c.want) {
			t.Fatalf("%s: %v, want %v", c.name, got, c.want)
		}
	}
	d, err := f.svc.Diff(f.ctx, f.r1, core.DiffRequest{From: "main@1", To: "main@2", Prefix: "/kb/secret/"})
	must(t, err)
	if len(d.Entries) != 0 {
		t.Fatalf("level 1 diff under the concealed prefix: %v", diffPaths(d))
	}
	// draft diff: a level-2 admin sees its secret draft's change, and the
	// same diff path drops what the caller cannot read
	dd, err := f.svc.DraftDiff(f.ctx, f.adminAt(2), core.DraftDiffRequest{DraftID: f.secretD})
	must(t, err)
	if !slices.Equal(diffPaths(dd), []string{"/kb/secret/n.md"}) {
		t.Fatalf("draft diff %v", diffPaths(dd))
	}
}

func TestActiveChangesByLevel(t *testing.T) {
	f := newMaskFix(t)
	drafts := func(c core.Caller, paths ...string) map[string]string {
		t.Helper()
		as, err := f.svc.ActiveChanges(f.ctx, c, paths, "")
		must(t, err)
		out := map[string]string{}
		for _, a := range as {
			out[a.DraftID+" "+a.How] = a.Path + " " + a.Scope
		}
		return out
	}
	all := drafts(f.r2, "/kb/")
	if len(all) != 4 { // each draft modified one file and declared one scope
		t.Fatalf("level 2 hints %v", all)
	}
	for _, c := range []struct {
		name string
		who  core.Caller
	}{{"r1", f.r1}, {"r0", f.r0}} {
		got := drafts(c.who, "/kb/", "/kb/secret/s.md")
		for k := range got {
			if k[:len(f.secretD)] == f.secretD {
				t.Fatalf("%s sees the concealed draft: %v", c.name, got)
			}
		}
		if _, ok := got[f.pubD+" modified"]; !ok {
			t.Fatalf("%s misses the public draft: %v", c.name, got)
		}
	}
	if got := drafts(f.other, "/"); len(got) != 0 {
		t.Fatalf("key on /ops/ sees %v", got)
	}
}

func TestDraftsByLevel(t *testing.T) {
	f := newMaskFix(t)
	// the owner itself (admin, level 1): the draft is not found
	_, err := f.svc.GetDraft(f.ctx, f.admin, f.secretD)
	wantNotFound(t, err)
	_, err = f.readOne(f.admin, "draft/"+f.secretD, "/kb/pub/a.md")
	wantNotFound(t, err)
	_, err = f.svc.DraftDiff(f.ctx, f.admin, core.DraftDiffRequest{DraftID: f.secretD})
	wantNotFound(t, err)
	page, err := f.svc.ListDrafts(f.ctx, f.admin, core.ListDraftsRequest{States: []core.DraftState{core.DraftOpen}})
	must(t, err)
	var ids []string
	for _, d := range page.Drafts {
		ids = append(ids, d.ID)
	}
	if !slices.Equal(ids, []string{f.pubD}) {
		t.Fatalf("admin lists %v, want only %s", ids, f.pubD)
	}
	// a merge key on /kb/ sees it at level 2, not at level 1
	_, err = f.svc.GetDraft(f.ctx, f.m1, f.secretD)
	wantNotFound(t, err)
	d, err := f.svc.GetDraft(f.ctx, f.m2, f.secretD)
	must(t, err)
	if d.Title != "secret work" {
		t.Fatalf("draft %+v", d)
	}
	// the owner at level 2 sees it again
	if _, err := f.svc.GetDraft(f.ctx, f.adminAt(2), f.secretD); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.GetDraft(f.ctx, f.m1, f.pubD); err != nil {
		t.Fatal(err)
	}
}

func repoNames(rs []core.Repo) []string {
	var out []string
	for _, r := range rs {
		out = append(out, r.Name)
	}
	return out
}

func TestReposAndResolveByLevel(t *testing.T) {
	e := newEnv(t)
	e.importChain() // repo kb with git_map rows
	e.repo("vault")
	e.repo("ops")
	e.setPolicy("vault", 1, true, lv(2))
	all1 := e.leveled(1, core.IssueKeyRequest{Paths: []string{"/"}, Ops: []core.Op{core.OpRead}})
	all2 := e.leveled(2, core.IssueKeyRequest{Paths: []string{"/"}, Ops: []core.Op{core.OpRead}})
	vault1 := e.leveled(1, core.IssueKeyRequest{Paths: []string{"/vault/x/"}, Ops: []core.Op{core.OpRead}})
	for _, c := range []struct {
		name string
		who  core.Caller
		want []string
	}{
		{"level 1", all1, []string{"kb", "ops"}},
		{"level 2", all2, []string{"kb", "ops", "vault"}},
		{"admin level 1", e.admin, []string{"kb", "ops"}},
		{"key inside vault, level 1", vault1, nil},
	} {
		rs, err := e.svc.ListRepos(e.ctx, c.who)
		must(t, err)
		if got := repoNames(rs); !slices.Equal(got, c.want) {
			t.Fatalf("%s: %v, want %v", c.name, got, c.want)
		}
	}
	rs, err := e.svc.ListRepos(e.ctx, e.adminAt(2))
	must(t, err)
	if got := repoNames(rs); !slices.Equal(got, []string{"kb", "ops", "vault"}) {
		t.Fatalf("admin level 2: %v", got)
	}
	e.adminAt(1)

	sha := shaHex(fakeSHA("c2"))[:9]
	if _, err := e.svc.ResolveGit(e.ctx, all1, "kb", sha); err != nil {
		t.Fatal(err)
	}
	e.setPolicy("kb", 2, true, lv(2))
	for _, who := range []core.Caller{all1, e.admin} {
		_, err := e.svc.ResolveGit(e.ctx, who, "kb", sha)
		wantNotFound(t, err)
	}
	if _, err := e.svc.ResolveGit(e.ctx, all2, "kb", sha); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.ResolveGit(e.ctx, e.adminAt(2), "kb", sha); err != nil {
		t.Fatal(err)
	}
}

func TestRetentionByLevel(t *testing.T) {
	f := newMaskFix(t)
	info, err := f.svc.Retention(f.ctx, f.r1, "/kb/int/b.md", "")
	must(t, err)
	if info.Path != "/kb/int/b.md" {
		t.Fatalf("retention %+v", info)
	}
	if _, err := f.svc.Retention(f.ctx, f.r2, "/kb/secret/s.md", ""); err != nil {
		t.Fatal(err)
	}
	// anything the caller may not read is 404 here, on every level (13.11)
	for _, c := range []struct {
		who  core.Caller
		path string
	}{{f.r1, "/kb/secret/s.md"}, {f.r0, "/kb/int/b.md"}, {f.sess, "/kb/agent/x.md"}, {f.other, "/kb/pub/a.md"}} {
		_, err := f.svc.Retention(f.ctx, c.who, c.path, "")
		wantNotFound(t, err)
	}
}

// 4.6: every request compares policy_head.version with the cached snapshot;
// the snapshot is reloaded when, and only when, it moved.
func TestPolicyFollowsHead(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	e.commit(e.admin, put("/kb/s/x.md", "x\n"), put("/kb/s/sub/y.md", "y\n"))
	r1 := e.leveled(1, core.IssueKeyRequest{Paths: []string{"/kb/"}, Ops: []core.Op{core.OpRead}})
	exists := func(svc *Service, path string) bool {
		t.Helper()
		r, err := svc.ReadFiles(e.ctx, r1, core.ReadFilesRequest{Files: []core.FileReadSpec{{Path: path}}})
		must(t, err)
		return r.Files[0].Exists
	}
	if !exists(e.svc, "/kb/s/x.md") {
		t.Fatal("no policy: level-1 key cannot read")
	}
	snap, err := e.svc.Policy(e.ctx)
	must(t, err)
	if snap.Version() != 0 {
		t.Fatalf("version %d before any policy", snap.Version())
	}

	// rules written but the head not moved: the cached snapshot stands
	e.setPolicy("kb", 5, false, nil, core.PolicyRule{Prefix: "/kb/s/", Level: lv(2)})
	if !exists(e.svc, "/kb/s/x.md") {
		t.Fatal("snapshot reloaded without a head change")
	}
	// the head moves: the next request decides on the new rules, on this
	// instance and on another one sharing the database
	e.bumpPolicy(5)
	if exists(e.svc, "/kb/s/x.md") {
		t.Fatal("old snapshot used after the head moved")
	}
	other, err := New(Config{Pool: e.pool, Objects: e.obj, Merger: &testMerger{}})
	must(t, err)
	if exists(other, "/kb/s/sub/y.md") {
		t.Fatal("second instance reads under the old policy")
	}
	snap, err = e.svc.Policy(e.ctx)
	must(t, err)
	if snap.Version() != 5 || snap.LevelOf("/kb/s/x.md") != 2 || snap.LevelOf("/kb/other.md") != 1 {
		t.Fatalf("snapshot version %d", snap.Version())
	}

	// a newer set replaces the older one entirely; agent_read 0 in the table
	// stays "inherit", so a child that only sets a level keeps the deny
	e.setPolicy("kb", 6, true, nil,
		core.PolicyRule{Prefix: "/kb/s/", AgentRead: core.AgentDeny},
		core.PolicyRule{Prefix: "/kb/s/sub/", Level: lv(1)},
		core.PolicyRule{Prefix: "/kb/l/", AgentRead: core.AgentLabels, AgentLabels: map[string]string{"team": "x"}})
	if !exists(e.svc, "/kb/s/x.md") || !exists(other, "/kb/s/sub/y.md") {
		t.Fatal("set 6 does not replace set 5")
	}
	sess := e.leveled(1, core.IssueKeyRequest{Kind: core.KeySession, AgentSession: "s_9", ExpiresIn: time.Hour,
		Paths: []string{"/kb/"}, Ops: []core.Op{core.OpRead}})
	for _, p := range []string{"/kb/s/x.md", "/kb/s/sub/y.md", "/kb/l/z.md"} {
		_, err := e.svc.ReadFiles(e.ctx, sess, core.ReadFilesRequest{Files: []core.FileReadSpec{{Path: p}}})
		wantForbidden(t, err, p, nil)
	}
	snap, err = e.svc.Policy(e.ctx)
	must(t, err)
	if rule, labels := snap.AgentRule("/kb/l/z.md"); rule != core.AgentLabels || labels["team"] != "x" {
		t.Fatalf("labels rule %v %v", rule, labels)
	}

	// the policy file removed (no rules, no default): back to the defaults
	e.setPolicy("kb", 7, true, nil)
	if _, err := e.svc.ReadFiles(e.ctx, sess, core.ReadFilesRequest{Files: []core.FileReadSpec{{Path: "/kb/s/x.md"}}}); err != nil {
		t.Fatal(err)
	}
	snap, err = other.Policy(e.ctx)
	must(t, err)
	if snap.Version() != 7 || snap.LevelOf("/kb/s/x.md") != 1 {
		t.Fatalf("after removal: version %d level %d", snap.Version(), snap.LevelOf("/kb/s/x.md"))
	}
}

// A stored policy that does not compile (damaged tables) fails reads closed
// instead of deciding without it.
func TestDamagedPolicyFailsClosed(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	e.commit(e.admin, put("/kb/a.md", "a\n"))
	e.setPolicy("kb", 1, true, lv(2), core.PolicyRule{Prefix: "/kb/low/", Level: lv(1)}) // below its parent
	_, err := e.svc.ReadFiles(e.ctx, e.admin, core.ReadFilesRequest{Files: []core.FileReadSpec{{Path: "/kb/a.md"}}})
	wantCode(t, err, apierr.Internal)
	_, err = e.svc.ListTree(e.ctx, e.admin, core.ListTreeRequest{Path: "/kb/"})
	wantCode(t, err, apierr.Internal)
}

// copy_from reads its source like GET /files: a concealed source is a
// missing one (and nothing is copied), another level is 403 with the
// levels. Both writes and conflict resolutions take it (#159 review).
func TestCopyFromByLevel(t *testing.T) {
	f := newMaskFix(t)
	merge := []core.Op{core.OpRead, core.OpWrite, core.OpMerge}
	m0 := f.leveled(0, core.IssueKeyRequest{Paths: []string{"/kb/"}, Ops: merge})
	copyTo := func(c core.Caller, id string, rev int, dst, src string) (core.WriteChangesResult, error) {
		return f.svc.WriteChanges(f.ctx, c, core.WriteChangesRequest{DraftID: id, ExpectedRev: rev, Changes: []core.Change{
			{Path: dst, Op: core.OpAdd, CopyFrom: &core.CopySource{Path: src, Version: "main"}}}})
	}
	d1 := f.open(f.m1, "copies")
	_, errHidden := copyTo(f.m1, d1.Draft.ID, 0, "/kb/pub/c.md", "/kb/secret/s.md")
	wantNotFound(t, errHidden)
	_, errMissing := copyTo(f.m1, d1.Draft.ID, 0, "/kb/pub/c.md", "/kb/secret/none.md")
	wantNotFound(t, errMissing)
	if got, want := errHidden.Error(), strings.ReplaceAll(errMissing.Error(), "none.md", "s.md"); got != want {
		t.Fatalf("concealed source %q, missing source %q", got, want)
	}
	// nothing was written
	g, err := f.svc.GetDraft(f.ctx, f.m1, d1.Draft.ID)
	must(t, err)
	if g.Rev != 0 {
		t.Fatalf("draft at rev %d after refused copies", g.Rev)
	}
	// a draft version as the source is decided the same way
	_, err = f.svc.WriteChanges(f.ctx, f.m1, core.WriteChangesRequest{DraftID: d1.Draft.ID, Changes: []core.Change{
		{Path: "/kb/pub/c.md", Op: core.OpAdd, CopyFrom: &core.CopySource{Path: "/kb/pub/a.md", Version: "draft/" + f.secretD}}}})
	wantNotFound(t, err)

	// not concealed: 403 with the levels
	d0 := f.open(m0, "copies")
	_, err = copyTo(m0, d0.Draft.ID, 0, "/kb/pub/c.md", "/kb/int/b.md")
	wantForbidden(t, err, "/kb/int/b.md", lv(1))
	// allowed at the key's level, into a path at the source's level (a copy
	// down a level is refused, K-1: TestCopyFromDownRefused)
	_, err = copyTo(f.m1, d1.Draft.ID, 0, "/kb/int/c.md", "/kb/int/b.md")
	must(t, err)
	if r := f.read(f.m1, "draft/"+d1.Draft.ID, "/kb/int/c.md"); string(r.Content) != "b2\n" {
		t.Fatalf("copied %q", r.Content)
	}
	d2 := f.open(f.m2, "copies")
	if _, err := copyTo(f.m2, d2.Draft.ID, 0, "/kb/secret/c.md", "/kb/secret/s.md"); err != nil {
		t.Fatal(err)
	}

	// resolve take=content with copy_from goes through the same check
	conflicted := func(c core.Caller, path, base string) (string, int) {
		t.Helper()
		d := f.open(c, "conflict on "+path)
		w := f.write(c, d.Draft.ID, 0, modify(path, h(base), "mine\n"))
		f.commit(f.admin, modify(path, h(base), "theirs\n"))
		_, err := f.svc.Merge(f.ctx, c, core.MergeRequest{DraftID: d.Draft.ID, Rev: w.Rev})
		wantCode(t, err, apierr.MergeConflict)
		return d.Draft.ID, w.Rev
	}
	resolveCopy := func(c core.Caller, id string, rev int, path, src string) error {
		_, err := f.svc.Resolve(f.ctx, c, core.ResolveRequest{DraftID: id, ExpectedRev: rev, Resolutions: []core.Resolution{
			{Path: path, Take: core.TakeContent, CopyFrom: &core.CopySource{Path: src, Version: "main"}}}})
		return err
	}
	id1, rev1 := conflicted(f.m1, "/kb/int/b.md", "b2\n")
	wantNotFound(t, resolveCopy(f.m1, id1, rev1, "/kb/int/b.md", "/kb/secret/s.md"))
	id0, rev0 := conflicted(m0, "/kb/README.md", "readme\n")
	wantForbidden(t, resolveCopy(m0, id0, rev0, "/kb/README.md", "/kb/int/b.md"), "/kb/int/b.md", lv(1))
	must(t, resolveCopy(f.m1, id1, rev1, "/kb/int/b.md", "/kb/pub/a.md"))
}

// A changeset that mixes readable and concealed files lists the readable
// ones, and its counts leave the concealed ones out; a file denied without
// concealment still counts ("N of M shown") (#159 review).
func TestChangesetCountsByLevel(t *testing.T) {
	f := newMaskFix(t)
	a2 := f.adminAt(2) // drafts touching /kb/secret/ are visible to their owner at level 2 only
	d := f.open(a2, "mixed")
	w := f.write(a2, d.Draft.ID, 0,
		modify("/kb/secret/s.md", h("s\n"), "s\nA\n"), modify("/kb/pub/a.md", h("a\n"), "a\nA\n"), put("/kb/int/c.md", "c\n"))
	f.commit(a2, modify("/kb/secret/s.md", h("s\n"), "s\nB\n"), modify("/kb/pub/a.md", h("a\n"), "a\nB\n")) // main@4
	m, err := f.svc.Merge(f.ctx, a2, core.MergeRequest{DraftID: d.Draft.ID, Rev: w.Rev})
	must(t, err)
	if m.Seq != 5 || len(m.AutoMerged) != 2 {
		t.Fatalf("merge %+v", m)
	}
	for _, c := range []struct {
		name        string
		who         core.Caller
		files       []string
		count, auto int
	}{
		{"r2", f.r2, []string{"/kb/int/c.md", "/kb/pub/a.md", "/kb/secret/s.md"}, 3, 2},
		{"r1", f.r1, []string{"/kb/int/c.md", "/kb/pub/a.md"}, 2, 1},
		{"r0", f.r0, []string{"/kb/pub/a.md"}, 2, 1}, // int/c.md: level 1, not concealed
	} {
		cs, err := f.svc.Changeset(f.ctx, c.who, "main", 5)
		must(t, err)
		if got := changesetPaths(cs); cs.Hidden || !slices.Equal(got, c.files) || cs.FileCount != c.count || cs.AutoMergedFiles != c.auto {
			t.Fatalf("%s: files %v count %d auto %d, want %v %d %d", c.name, got, cs.FileCount, cs.AutoMergedFiles, c.files, c.count, c.auto)
		}
	}
}

// git:<sha> of a commit whose files are all concealed from the caller is not
// known to it, and such a commit does not make a short sha ambiguous
// (#159 review).
func TestResolveGitConcealedCommit(t *testing.T) {
	e := newEnv(t)
	e.importChain() // legacy/kb@1..3
	// amb20553 and amb27785 share the sha1 prefix ba617e3
	for i, st := range []core.ImportedChangeset{
		e.imported("amb20553", []string{"c3"}, addFile("/kb/vault/x.md", e.blob("x\n"), core.ModeFile)),
		e.imported("amb27785", []string{"amb20553"}, addFile("/kb/pub/y.md", e.blob("y\n"), core.ModeFile)),
	} {
		r, err := e.svc.AppendImported(e.ctx, e.admin, st)
		must(t, err)
		if r.Seq != int64(4+i) {
			t.Fatalf("append %+v", r)
		}
	}
	e.setPolicy("kb", 1, true, lv(0), core.PolicyRule{Prefix: "/kb/vault/", Level: lv(2)})
	all1 := e.leveled(1, core.IssueKeyRequest{Paths: []string{"/"}, Ops: []core.Op{core.OpRead}})
	all2 := e.leveled(2, core.IssueKeyRequest{Paths: []string{"/"}, Ops: []core.Op{core.OpRead}})
	hidden, public := shaHex(fakeSHA("amb20553")), shaHex(fakeSHA("amb27785"))
	if hidden[:7] != "ba617e3" || public[:7] != "ba617e3" {
		t.Fatalf("fixture shas %s %s", hidden, public)
	}

	_, err := e.svc.ResolveGit(e.ctx, all1, "kb", hidden)
	wantNotFound(t, err)
	_, err = e.svc.ResolveGit(e.ctx, e.admin, "kb", hidden) // admin does not raise the level
	wantNotFound(t, err)
	r, err := e.svc.ResolveGit(e.ctx, all2, "kb", hidden)
	must(t, err)
	if r.Seq != 4 {
		t.Fatalf("level 2 resolves %+v", r)
	}
	// the short sha: one visible commit for level 1, ambiguous for level 2
	r, err = e.svc.ResolveGit(e.ctx, all1, "kb", "ba617e3")
	must(t, err)
	if r.Seq != 5 || shaHex(r.GitSHA) != public {
		t.Fatalf("level 1 resolves the short sha to %+v", r)
	}
	_, err = e.svc.ResolveGit(e.ctx, all2, "kb", "ba617e3")
	wantCode(t, err, apierr.InvalidArgument)
	// a commit with a readable file still resolves
	if _, err := e.svc.ResolveGit(e.ctx, all1, "kb", shaHex(fakeSHA("c2"))); err != nil {
		t.Fatal(err)
	}
}

// Hidden drafts are skipped while a page is filled: every page but the last
// is full, the last is not empty, and the walk returns exactly the drafts
// the caller may see (#159 review).
func TestListDraftsPagingSkipsHidden(t *testing.T) {
	f := newMaskFix(t)
	want := []string{f.pubD}
	// drafts on /kb/secret/ are opened by a level-2 key (K-1: a key may
	// not open a draft on a level it cannot write) and hidden from the
	// level-1 admin listing them
	a2 := f.admin
	a2.MaxLevel = 2
	for i := 0; i < 3; i++ {
		f.open(a2, "secret", "/kb/secret/")
		f.open(a2, "secret too", "/kb/secret/x/")
		want = append(want, f.open(f.admin, "public", "/kb/pub/").Draft.ID)
	}
	f.open(a2, "secret last", "/kb/secret/") // the newest is hidden
	slices.Reverse(want)                     // newest first
	all, err := f.svc.ListDrafts(f.ctx, f.admin, core.ListDraftsRequest{Page: core.Page{Limit: 100}})
	must(t, err)
	var ids []string
	for _, d := range all.Drafts {
		ids = append(ids, d.ID)
	}
	if !slices.Equal(ids, want) || all.NextCursor != "" {
		t.Fatalf("one page: %v (cursor %q), want %v", ids, all.NextCursor, want)
	}
	for _, limit := range []int{1, 2, 3, 4} {
		var got []string
		cursor := ""
		for {
			p, err := f.svc.ListDrafts(f.ctx, f.admin, core.ListDraftsRequest{Page: core.Page{Limit: limit, Cursor: cursor}})
			must(t, err)
			if len(p.Drafts) == 0 || (p.NextCursor != "" && len(p.Drafts) != limit) {
				t.Fatalf("limit %d: page of %d with cursor %q", limit, len(p.Drafts), p.NextCursor)
			}
			for _, d := range p.Drafts {
				got = append(got, d.ID)
			}
			if p.NextCursor == "" {
				break
			}
			cursor = p.NextCursor
		}
		if !slices.Equal(got, want) {
			t.Fatalf("limit %d: %v, want %v", limit, got, want)
		}
	}
}

// GET /diff decides its prefix like GET /tree and GET /files: concealed is
// missing (no entries), anything else the caller may not read is 403
// (#159 review).
func TestDiffPrefixByLevel(t *testing.T) {
	f := newMaskFix(t)
	diff := func(c core.Caller, prefix string) (core.DiffResult, error) {
		return f.svc.Diff(f.ctx, c, core.DiffRequest{From: "main@0", To: "main@3", Prefix: prefix})
	}
	_, err := diff(f.r0, "/kb/int/")
	wantForbidden(t, err, "/kb/int/", lv(1))
	_, err = diff(f.r0, "/kb/int/b.md")
	wantForbidden(t, err, "/kb/int/b.md", lv(1))
	_, err = diff(f.sess, "/kb/agent/")
	wantForbidden(t, err, "/kb/agent/", nil)
	_, err = diff(f.other, "/kb/pub/")
	wantForbidden(t, err, "/kb/pub/", nil)

	for _, p := range []string{"/kb/secret/", "/kb/secret/s.md"} {
		hidden, err := diff(f.r1, p)
		must(t, err)
		missing, err := diff(f.r1, strings.Replace(p, "secret", "nothere", 1))
		must(t, err)
		if len(hidden.Entries) != 0 || !reflect.DeepEqual(hidden, missing) {
			t.Fatalf("%s: concealed %+v, missing %+v", p, hidden, missing)
		}
	}
	d, err := diff(f.r1, "/kb/int/")
	must(t, err)
	if !slices.Equal(diffPaths(d), []string{"/kb/int/b.md"}) {
		t.Fatalf("level 1 diff of /kb/int/: %v", diffPaths(d))
	}
}

// A draft that works on a visible file and a concealed one is left out of
// the hints whole, as canSeeDraft hides it whole (#159 review): its title,
// rev and activity would move with the concealed file.
func TestActiveChangesHideMixedDraft(t *testing.T) {
	f := newMaskFix(t)
	d := f.open(f.m2, "mixed", "/kb/pub/", "/kb/secret/")
	f.write(f.m2, d.Draft.ID, 0, put("/kb/pub/m.md", "m\n"), put("/kb/secret/m.md", "m\n"))
	has := func(c core.Caller) bool {
		t.Helper()
		as, err := f.svc.ActiveChanges(f.ctx, c, []string{"/kb/pub/m.md", "/kb/pub/"}, "")
		must(t, err)
		for _, a := range as {
			if a.DraftID == d.Draft.ID {
				return true
			}
		}
		return false
	}
	if has(f.r1) || has(f.r0) {
		t.Fatal("a key below the secret level sees the mixed draft in hints")
	}
	if !has(f.r2) {
		t.Fatal("level 2 misses the mixed draft")
	}
}

// Filling a page past hidden drafts reads at most maxDraftScanBatches
// batches; past that the page comes back short with a cursor, and paging
// on still lists every visible draft once (#159 review).
func TestListDraftsScanIsBounded(t *testing.T) {
	f := newMaskFix(t)
	// opened at level 2 (K-1 write check), listed by the level-1 admin
	a2 := f.admin
	a2.MaxLevel = 2
	for i := 0; i < 2*maxDraftScanBatches+5; i++ {
		f.open(a2, "secret", "/kb/secret/")
	}
	p, err := f.svc.ListDrafts(f.ctx, f.admin, core.ListDraftsRequest{Page: core.Page{Limit: 1}})
	must(t, err)
	if len(p.Drafts) != 0 || p.NextCursor == "" {
		t.Fatalf("first page %d drafts, cursor %q: want a short page with a cursor", len(p.Drafts), p.NextCursor)
	}
	var got []string
	cursor := ""
	for i := 0; i < 50; i++ {
		p, err := f.svc.ListDrafts(f.ctx, f.admin, core.ListDraftsRequest{Page: core.Page{Limit: 1, Cursor: cursor}})
		must(t, err)
		for _, d := range p.Drafts {
			got = append(got, d.ID)
		}
		if p.NextCursor == "" {
			break
		}
		cursor = p.NextCursor
	}
	if !slices.Equal(got, []string{f.pubD}) {
		t.Fatalf("paged %v, want only %s", got, f.pubD)
	}
}
