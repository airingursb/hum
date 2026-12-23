package store_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/airingursb/hum/internal/api"
	"github.com/airingursb/hum/internal/core"
	"github.com/airingursb/hum/internal/core/pgcore"
	"github.com/airingursb/hum/internal/events"
	"github.com/airingursb/hum/internal/merge"
	"github.com/airingursb/hum/internal/store"
	"github.com/airingursb/hum/internal/store/pgtest"
)

// #173: draft.created carries active_changes, hints about other drafts with
// their title, owner and session. A hint's path is the file another draft
// changed ("modified") or the directory that was asked about ("declared"),
// so a key that hears the event because something below the draft's scope
// is readable must still get only the hints on paths it can read itself.

// hintPaths is data.active_changes as "how path" strings, and the raw
// entries for further checks.
func hintPaths(t *testing.T, data []byte) ([]string, []map[string]any) {
	t.Helper()
	var m struct {
		ActiveChanges []map[string]any `json:"active_changes"`
	}
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatalf("data %s: %v", data, err)
	}
	var out []string
	for _, a := range m.ActiveChanges {
		p, _ := a["path"].(string)
		how, _ := a["how"].(string)
		out = append(out, how+" "+p)
	}
	return out, m.ActiveChanges
}

// The three steps of the #173 report, through pgcore, GET /events and
// webhook delivery.
func TestEventsFilterActiveChangesScope(t *testing.T) {
	ctx := context.Background()
	db := pgtest.New(t)
	objects, err := store.NewFSStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	svc, err := pgcore.New(pgcore.Config{Pool: db.Pool, Objects: objects, Merger: merge.Merger{}})
	if err != nil {
		t.Fatal(err)
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	root0, err := svc.Bootstrap(ctx, core.BootstrapRequest{Principal: "user:root", AuthorName: "Root", AuthorEmail: "root@example.com", Name: "root"})
	must(err)
	root, err := svc.Authenticate(ctx, root0.Secret)
	must(err)
	_, err = svc.CreateRepo(ctx, root, core.CreateRepoRequest{Name: "r"})
	must(err)
	issue := func(name string, ops []core.Op, paths ...string) (core.Caller, string) {
		t.Helper()
		k, err := svc.IssueKey(ctx, root, core.IssueKeyRequest{Name: name, Kind: core.KeyService, Paths: paths, Ops: ops})
		must(err)
		c, err := svc.Authenticate(ctx, k.Secret)
		must(err)
		return c, k.Info.KeyID
	}
	rw := []core.Op{core.OpRead, core.OpWrite, core.OpMerge}
	keyA, idA := issue("a", rw, "/r/")
	keyB, idB := issue("b", []core.Op{core.OpRead}, "/r/pub/")
	keyP, _ := issue("p", rw, "/r/pub/")

	// 1. A opens a draft titled t5-secret on /r/vault-x/ and writes a file
	//    there, without merging. P does the same under /r/pub/, which B
	//    may read: that hint must survive.
	open := func(c core.Caller, title string, scope []string, file string) {
		t.Helper()
		d, err := svc.OpenDraft(ctx, c, core.OpenDraftRequest{Title: title, Paths: scope})
		must(err)
		_, err = svc.WriteChanges(ctx, c, core.WriteChangesRequest{DraftID: d.Draft.ID, ExpectedRev: 0,
			Changes: []core.Change{{Path: file, Op: core.OpAdd, Content: []byte("x\n")}}})
		must(err)
	}
	open(keyA, "t5-secret", []string{"/r/vault-x/"}, "/r/vault-x/draft-x.md")
	open(keyP, "pub-ok", []string{"/r/pub/"}, "/r/pub/p.md")

	// 2. A opens another draft on /r/; its hints name both drafts.
	d2, err := svc.OpenDraft(ctx, keyA, core.OpenDraftRequest{Title: "second", Paths: []string{"/r/"}})
	must(err)
	if len(d2.Active) < 3 {
		t.Fatalf("setup: active_changes %+v, want hints on both drafts", d2.Active)
	}

	es := store.NewEventStore(db.Pool)
	rows, err := es.OutboxAfter(ctx, 0, 100)
	must(err)
	var created events.OutboxEvent
	for _, ev := range rows {
		var p struct {
			DraftID string `json:"draft_id"`
		}
		if ev.Type == core.EventDraftCreated && json.Unmarshal(ev.Payload, &p) == nil && p.DraftID == d2.Draft.ID {
			created = ev
		}
	}
	if created.EventID == 0 {
		t.Fatalf("no draft.created for %s in %d outbox rows", d2.Draft.ID, len(rows))
	}
	stored, _ := hintPaths(t, created.Payload)
	if !sameStrings(stored, "modified /r/vault-x/draft-x.md", "modified /r/pub/p.md", "declared /r/", "declared /r/") {
		t.Fatalf("setup: stored hints %v", stored)
	}

	a, err := store.NewEventsAPI(store.EventsAPIConfig{Store: es, Secrets: xorBox{}, Poll: 50 * time.Millisecond, Policy: svc})
	must(err)
	acc := store.NewKeyAccess(db.Pool, store.WithPolicy(svc))
	deliver := func(c core.Caller, id string) (pulled api.Event, hooked events.OutboxEvent) {
		t.Helper()
		list := seen(t, a, c)
		e, ok := list[created.EventID]
		if !ok {
			t.Fatalf("%s: GET /events does not deliver draft.created (delivery must not change)", id)
		}
		out, ok, err := acc.Visible(ctx, events.Webhook{KeyID: id}, created)
		must(err)
		if !ok {
			t.Fatalf("%s: webhook does not deliver draft.created (delivery must not change)", id)
		}
		if string(out.Payload) != string(e.Data) {
			t.Errorf("%s: webhook %s, GET /events %s", id, out.Payload, e.Data)
		}
		return e, out
	}

	// 3. B (/r/pub/ only) hears the event, but sees only the /r/pub/ hint.
	pulled, hooked := deliver(keyB, idB)
	for name, data := range map[string][]byte{"GET /events": pulled.Data, "webhook": hooked.Payload} {
		got, entries := hintPaths(t, data)
		if !sameStrings(got, "modified /r/pub/p.md") {
			t.Errorf("B %s: active_changes %v, want only the /r/pub/ hint", name, got)
		}
		for _, leak := range []string{"vault-x", "t5-secret"} {
			if strings.Contains(string(data), leak) {
				t.Errorf("B %s: data leaks %q: %s", name, leak, data)
			}
		}
		for _, e := range entries {
			if e["title"] != "pub-ok" {
				t.Errorf("B %s: kept hint %v, want the pub-ok draft's", name, e)
			}
		}
		var m map[string]json.RawMessage
		must(json.Unmarshal(data, &m))
		if string(m["paths"]) != `["/r/"]` {
			t.Errorf("B %s: paths %s, want the draft's own scope", name, m["paths"])
		}
	}

	// A reads all of /r/: full list, byte for byte as stored.
	pulled, hooked = deliver(keyA, idA)
	if string(pulled.Data) != string(created.Payload) || string(hooked.Payload) != string(created.Payload) {
		t.Errorf("A: data changed\n got %s\nwant %s", pulled.Data, created.Payload)
	}
}

// Hints are judged with the level and agent condition too, not only the
// key's paths; a hint without a path is dropped (fail closed). A declared
// hint names the directory asked about (/kb/), while the draft behind it
// works below it (d_s in /kb/secret/, d_x in /kb/agents/): it stays only
// for a key that reads all of /kb/, else the draft's title and id leak to a
// key that cannot read where it works.
func TestEventsFilterActiveChangesLevels(t *testing.T) {
	a, es, db := newFilterAPI(t, kbPolicy(t))
	filterKey(t, db, "L1", "", core.KeyPerson, lvInternal, []string{"/"})
	filterKey(t, db, "L3", "", core.KeyPerson, lvRestricted, []string{"/"})
	filterKey(t, db, "SESS", "L3", core.KeySession, lvRestricted, []string{"/"})
	filterKey(t, db, "PUB", "", core.KeyPerson, lvRestricted, []string{"/kb/conf/pub/"})
	payload := `{"draft_id":"d_2","base_seq":1,"stacked_on":null,"paths":["/kb/"],"active_changes":[` +
		`{"path":"/kb/a.md","draft_id":"d_a","title":"plain","how":"modified"},` +
		`{"path":"/kb/secret/s.md","draft_id":"d_s","title":"secret-title","how":"modified"},` +
		`{"path":"/kb/agents/x.md","draft_id":"d_x","title":"agents-title","how":"modified"},` +
		`{"path":"/kb/conf/pub/p.md","draft_id":"d_p","title":"pub-title","how":"modified"},` +
		`{"path":"/kb/","draft_id":"d_s","title":"secret-title","how":"declared"},` +
		`{"path":"/kb/","draft_id":"d_x","title":"agents-title","how":"declared"},` +
		`{"draft_id":"d_n","title":"no-path","how":"declared"}]}`
	id := appendRaw(t, es, core.EventDraftCreated, payload, []string{"/kb/"}, nil)
	rows, err := es.OutboxAfter(context.Background(), 0, 10)
	if err != nil || len(rows) != 1 {
		t.Fatalf("outbox %d %v", len(rows), err)
	}
	acc := store.NewKeyAccess(db.Pool, store.WithClock(func() time.Time { return filterNow }), store.WithPolicy(kbPolicy(t)))
	kc := store.NewKeyCaller(db.Pool, store.WithClock(func() time.Time { return filterNow }))
	want := map[string][]string{
		// L1 reads /kb/ itself, but not /kb/conf/ or /kb/secret/.
		"L1": {"modified /kb/a.md", "modified /kb/agents/x.md"},
		// L3 reads everything below /kb/: both declared hints stay.
		"L3": {"modified /kb/a.md", "modified /kb/secret/s.md", "modified /kb/agents/x.md", "modified /kb/conf/pub/p.md", "declared /kb/", "declared /kb/"},
		// SESS cannot read /kb/agents/.
		"SESS": {"modified /kb/a.md", "modified /kb/secret/s.md", "modified /kb/conf/pub/p.md"},
		"PUB":  {"modified /kb/conf/pub/p.md"},
	}
	// What each key must not learn at all: a draft working where it cannot
	// read, by title and by id. SESS may read /kb/secret/, so d_s is no
	// secret to it (its modified hint is kept); d_x in /kb/agents/ is.
	never := map[string][]string{
		"L1":   {"secret-title", `"d_s"`},
		"SESS": {"agents-title", `"d_x"`},
		"PUB":  {"secret-title", `"d_s"`, "agents-title", `"d_x"`},
	}
	for key, w := range want {
		c, err := kc.Caller(context.Background(), key)
		if err != nil {
			t.Fatal(err)
		}
		e, ok := seen(t, a, c)[id]
		if !ok {
			t.Errorf("%s: event not delivered", key)
			continue
		}
		got, _ := hintPaths(t, e.Data)
		if !sameStrings(got, w...) {
			t.Errorf("%s: active_changes %v, want %v", key, got, w)
		}
		if strings.Contains(string(e.Data), "no-path") {
			t.Errorf("%s: hint without a path kept: %s", key, e.Data)
		}
		for _, leak := range never[key] {
			if strings.Contains(string(e.Data), leak) {
				t.Errorf("%s: data leaks %s: %s", key, leak, e.Data)
			}
		}
		out, ok, err := acc.Visible(context.Background(), events.Webhook{KeyID: key}, rows[0])
		if err != nil || !ok || string(out.Payload) != string(e.Data) {
			t.Errorf("%s: webhook %v %v %s, GET /events %s", key, ok, err, out.Payload, e.Data)
		}
	}
}

// An active_changes value that is not an array is not the 7.9 shape: the
// filter cannot tell which parts are hints, so the whole key goes. null is
// left as it is.
func TestEventsFilterActiveChangesNotArray(t *testing.T) {
	a, es, db := newFilterAPI(t, kbPolicy(t))
	filterKey(t, db, "L1", "", core.KeyPerson, lvInternal, []string{"/"})
	values := map[string]string{
		"object": `{"path":"/kb/secret/s.md","draft_id":"d_s","title":"secret-title","how":"modified"}`,
		"nested": `{"list":[{"path":"/kb/","draft_id":"d_s","title":"secret-title","how":"declared"}]}`,
		"string": `"secret-title d_s"`,
	}
	ids := map[string]int64{}
	for name, v := range values {
		ids[name] = appendRaw(t, es, core.EventDraftCreated,
			`{"draft_id":"d_2","paths":["/kb/"],"active_changes":`+v+`}`, []string{"/kb/"}, nil)
	}
	const nullData = `{"draft_id":"d_2","paths":["/kb/"],"active_changes":null}`
	nullID := appendRaw(t, es, core.EventDraftCreated, nullData, []string{"/kb/"}, nil)
	c, err := store.NewKeyCaller(db.Pool, store.WithClock(func() time.Time { return filterNow })).Caller(context.Background(), "L1")
	if err != nil {
		t.Fatal(err)
	}
	got := seen(t, a, c)
	for name, id := range ids {
		e, ok := got[id]
		if !ok {
			t.Errorf("%s: event not delivered", name)
			continue
		}
		var m map[string]json.RawMessage
		if err := json.Unmarshal(e.Data, &m); err != nil {
			t.Fatal(err)
		}
		if _, has := m["active_changes"]; has || strings.Contains(string(e.Data), "secret-title") {
			t.Errorf("%s: active_changes kept: %s", name, e.Data)
		}
		if string(m["draft_id"]) != `"d_2"` {
			t.Errorf("%s: rest of data lost: %s", name, e.Data)
		}
	}
	var m map[string]json.RawMessage
	if e := got[nullID]; json.Unmarshal(e.Data, &m) != nil || string(m["active_changes"]) != "null" {
		t.Errorf("null: data %s, want active_changes kept as null", e.Data)
	}
}

// Two cases the level and file checks of canReadSubtree must keep (review of
// #213): a declared hint on "/" needs the highest level in the config, not
// the default one, and a declared hint whose path is a file is kept only
// when the key reads that file.
func TestEventsFilterActiveChangesRootAndFile(t *testing.T) {
	a, es, db := newFilterAPI(t, kbPolicy(t))
	filterKey(t, db, "L1", "", core.KeyPerson, lvInternal, []string{"/"})
	filterKey(t, db, "L3", "", core.KeyPerson, lvRestricted, []string{"/"})
	payload := `{"draft_id":"d_2","base_seq":1,"stacked_on":null,"paths":["/kb/"],"active_changes":[` +
		`{"path":"/","draft_id":"d_r","title":"root-title","how":"declared"},` +
		`{"path":"/kb/secret/s.md","draft_id":"d_f","title":"file-title","how":"declared"}]}`
	id := appendRaw(t, es, core.EventDraftCreated, payload, []string{"/kb/"}, nil)
	kc := store.NewKeyCaller(db.Pool, store.WithClock(func() time.Time { return filterNow }))
	want := map[string][]string{
		// "/" can hold the restricted /kb/secret/: a level 1 key gets
		// neither hint, the file one being restricted too.
		"L1": nil,
		"L3": {"declared /", "declared /kb/secret/s.md"},
	}
	for key, w := range want {
		c, err := kc.Caller(context.Background(), key)
		if err != nil {
			t.Fatal(err)
		}
		e, ok := seen(t, a, c)[id]
		if !ok {
			t.Errorf("%s: event not delivered", key)
			continue
		}
		got, _ := hintPaths(t, e.Data)
		if !sameStrings(got, w...) {
			t.Errorf("%s: active_changes %v, want %v", key, got, w)
		}
		if key == "L1" && (strings.Contains(string(e.Data), "root-title") || strings.Contains(string(e.Data), "file-title")) {
			t.Errorf("L1: data leaks a hint: %s", e.Data)
		}
	}
}

// #218: the declared hint check is exact. A level 1 key gets the declared
// hint on /kb/docs/, where nothing is above level 1, though the repo has a
// restricted directory elsewhere; a session key gets it too, as no
// agent_read rule sits below /kb/docs/. Neither gets /kb/, which holds
// /kb/secret/ (restricted) and /kb/agents/ (agent_read: deny).
func TestEventsFilterActiveChangesSubtreeExact(t *testing.T) {
	a, es, db := newFilterAPI(t, kbPolicy(t))
	filterKey(t, db, "L1", "", core.KeyPerson, lvInternal, []string{"/"})
	filterKey(t, db, "L3", "", core.KeyPerson, lvRestricted, []string{"/"})
	filterKey(t, db, "SESS", "L3", core.KeySession, lvRestricted, []string{"/"})
	filterKey(t, db, "DOCS", "", core.KeyPerson, lvRestricted, []string{"/kb/docs/"})
	payload := `{"draft_id":"d_2","base_seq":1,"stacked_on":null,"paths":["/kb/"],"active_changes":[` +
		`{"path":"/kb/docs/","draft_id":"d_d","title":"docs-title","how":"declared"},` +
		`{"path":"/kb/","draft_id":"d_k","title":"kb-title","how":"declared"},` +
		`{"path":"/","draft_id":"d_r","title":"root-title","how":"declared"}]}`
	id := appendRaw(t, es, core.EventDraftCreated, payload, []string{"/kb/"}, nil)
	kc := store.NewKeyCaller(db.Pool, store.WithClock(func() time.Time { return filterNow }))
	want := map[string][]string{
		"L1":   {"declared /kb/docs/"},
		"L3":   {"declared /kb/docs/", "declared /kb/", "declared /"},
		"SESS": {"declared /kb/docs/"},
		// A key on /kb/docs/ only gets the hint on that directory, never on
		// /kb/ or /, which hold what it cannot read.
		"DOCS": {"declared /kb/docs/"},
	}
	for key, w := range want {
		c, err := kc.Caller(context.Background(), key)
		if err != nil {
			t.Fatal(err)
		}
		e, ok := seen(t, a, c)[id]
		if !ok {
			t.Errorf("%s: event not delivered", key)
			continue
		}
		got, _ := hintPaths(t, e.Data)
		if !sameStrings(got, w...) {
			t.Errorf("%s: active_changes %v, want %v", key, got, w)
		}
	}
}
