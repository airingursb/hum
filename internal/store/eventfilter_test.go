package store_test

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/airingursb/hum/internal/api"
	"github.com/airingursb/hum/internal/core"
	"github.com/airingursb/hum/internal/core/policy"
	"github.com/airingursb/hum/internal/events"
	"github.com/airingursb/hum/internal/store"
	"github.com/airingursb/hum/internal/store/pgtest"
)

// Level filtering of GET /events and webhook delivery (#147, #130 S-2).
//
// Levels: 0 public, 1 internal, 2 confidential (not concealed), 3 restricted
// (concealed). Repo kb: default internal; /kb/conf/ confidential;
// /kb/secret/ restricted; /kb/agents/ agent_read deny; /kb/labelled/
// agent_read labels {account: compliant}.

const (
	lvInternal     core.Level = 1
	lvConfidential core.Level = 2
	lvRestricted   core.Level = 3
)

func filterLevels() core.LevelConfig {
	return core.LevelConfig{
		Levels: []core.LevelDef{
			{ID: 0, Name: "public"},
			{ID: 1, Name: "internal"},
			{ID: 2, Name: "confidential"},
			{ID: 3, Name: "restricted", Conceal: true},
		},
		Default: 1, KeyDefault: 1,
	}
}

type fakePolicy struct {
	snap core.PolicySnapshot
	lc   core.LevelConfig
	err  error
}

func (f *fakePolicy) Policy(context.Context) (core.PolicySnapshot, error) { return f.snap, f.err }
func (f *fakePolicy) Levels() core.LevelConfig                            { return f.lc }

func kbPolicy(t *testing.T) *fakePolicy {
	t.Helper()
	lv := func(l core.Level) *core.Level { return &l }
	lc := filterLevels()
	snap, err := policy.Compile(lc, 7, []core.HumPolicy{{Repo: "kb", Default: lv(lvInternal), Rules: []core.PolicyRule{
		{Prefix: "/kb/conf/", Level: lv(lvConfidential)},
		{Prefix: "/kb/secret/", Level: lv(lvRestricted)},
		{Prefix: "/kb/agents/", AgentRead: core.AgentDeny},
		{Prefix: "/kb/labelled/", AgentRead: core.AgentLabels, AgentLabels: map[string]string{"account": "compliant"}},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	return &fakePolicy{snap: snap, lc: lc}
}

func newFilterAPI(t *testing.T, pol core.PolicyReader) (*store.EventsAPI, *store.EventStore, *pgtest.DB) {
	t.Helper()
	db := pgtest.New(t)
	es := store.NewEventStore(db.Pool)
	a, err := store.NewEventsAPI(store.EventsAPIConfig{Store: es, Secrets: xorBox{}, Poll: 50 * time.Millisecond, Policy: pol})
	if err != nil {
		t.Fatal(err)
	}
	return a, es, db
}

// appendRaw writes an outbox row with exactly the given paths and prefixes.
func appendRaw(t *testing.T, es *store.EventStore, typ core.EventType, payload string, paths, prefixes []string) int64 {
	t.Helper()
	ev, err := es.Append(context.Background(), events.OutboxEvent{Type: typ, Paths: paths, Prefixes: prefixes,
		Actor: json.RawMessage(`{"principal":"user:a"}`), Payload: json.RawMessage(payload)})
	if err != nil {
		t.Fatal(err)
	}
	return ev.EventID
}

func keyAt(paths []string, l core.Level) core.Caller {
	return core.Caller{KeyID: "k_t", Principal: "user:t", Kind: core.KeyPerson, Paths: paths, Ops: []core.Op{core.OpRead}, MaxLevel: l}
}

// seen lists the events c gets, by id.
func seen(t *testing.T, a *store.EventsAPI, c core.Caller) map[int64]api.Event {
	t.Helper()
	page, err := a.ListEvents(context.Background(), c, api.EventQuery{Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	out := map[int64]api.Event{}
	for _, e := range page.Events {
		out[e.ID] = e
	}
	return out
}

func dataField(t *testing.T, e api.Event, field string) []string {
	t.Helper()
	var m map[string]json.RawMessage
	if err := json.Unmarshal(e.Data, &m); err != nil {
		t.Fatal(err)
	}
	var raw []json.RawMessage
	if err := json.Unmarshal(m[field], &raw); err != nil {
		t.Fatalf("%s in %s: %v", field, e.Data, err)
	}
	var out []string
	for _, r := range raw {
		var s string
		if json.Unmarshal(r, &s) == nil {
			out = append(out, s)
			continue
		}
		var o struct{ Path string }
		if err := json.Unmarshal(r, &o); err != nil {
			t.Fatal(err)
		}
		out = append(out, o.Path)
	}
	return out
}

func sameStrings(got []string, want ...string) bool {
	return slices.Equal(slices.Sorted(slices.Values(got)), slices.Sorted(slices.Values(want)))
}

const mixedMerge = `{"seq":3,"files":[{"path":"/kb/a.md"},{"path":"/kb/conf/c.md"},{"path":"/kb/secret/s.md"}],` +
	`"prefixes":["/kb/","/kb/conf/","/kb/secret/"]}`

// A key below a path's level never sees that path: a concealed level
// (restricted) and a plain one (confidential) alike. An event with nothing
// readable is not delivered; a key at the top level gets it byte for byte.
func TestEventsFilterByKeyLevel(t *testing.T) {
	a, es, _ := newFilterAPI(t, kbPolicy(t))
	e1 := appendEv(t, es, core.EventChangesetMerged, mixedMerge, "/kb/a.md", "/kb/conf/c.md", "/kb/secret/s.md")
	e2 := appendEv(t, es, core.EventChangesetMerged, `{"files":[{"path":"/kb/secret/only.md"}]}`, "/kb/secret/only.md")
	e3 := appendEv(t, es, core.EventChangesetMerged, `{"files":[{"path":"/kb/conf/only.md"}]}`, "/kb/conf/only.md")
	e4 := appendEv(t, es, core.EventDraftCreated, `{"paths":["/kb/secret/"]}`, "/kb/secret/")
	// Only a restricted file and a file in another repo: the /kb/ prefix
	// must not tell an internal key that something under /kb/ changed.
	e5 := appendRaw(t, es, core.EventChangesetMerged,
		`{"files":[{"path":"/kb/secret/x.md"},{"path":"/o/y.md"}],"prefixes":["/kb/","/kb/secret/","/o/"]}`,
		[]string{"/kb/secret/x.md", "/o/y.md"}, []string{"/kb/", "/kb/secret/", "/o/"})

	l1 := seen(t, a, keyAt([]string{"/"}, lvInternal))
	if len(l1) != 2 || l1[e1].ID == 0 || l1[e5].ID == 0 {
		t.Fatalf("internal key sees %v, want [%d %d]", keys(l1), e1, e5)
	}
	if f := dataField(t, l1[e1], "files"); !sameStrings(f, "/kb/a.md") {
		t.Errorf("internal files %v", f)
	}
	if p := dataField(t, l1[e1], "prefixes"); !sameStrings(p, "/kb/") {
		t.Errorf("internal prefixes %v", p)
	}
	if p := dataField(t, l1[e5], "prefixes"); !sameStrings(p, "/o/") {
		t.Errorf("internal prefixes of e5 %v, want [/o/]", p)
	}
	for _, e := range l1 {
		if s := string(e.Data); strings.Contains(s, "/kb/secret") || strings.Contains(s, "/kb/conf") {
			t.Errorf("internal key sees a higher-level path: %s", s)
		}
	}

	l2 := seen(t, a, keyAt([]string{"/"}, lvConfidential))
	if len(l2) != 3 || l2[e1].ID == 0 || l2[e3].ID == 0 || l2[e5].ID == 0 {
		t.Fatalf("confidential key sees %v, want [%d %d %d]", keys(l2), e1, e3, e5)
	}
	if f := dataField(t, l2[e1], "files"); !sameStrings(f, "/kb/a.md", "/kb/conf/c.md") {
		t.Errorf("confidential files %v", f)
	}
	if p := dataField(t, l2[e1], "prefixes"); !sameStrings(p, "/kb/", "/kb/conf/") {
		t.Errorf("confidential prefixes %v", p)
	}

	l3 := seen(t, a, keyAt([]string{"/"}, lvRestricted))
	if len(l3) != 5 || l3[e2].ID == 0 || l3[e4].ID == 0 {
		t.Fatalf("restricted key sees %v, want all 5", keys(l3))
	}
	if string(l3[e1].Data) != storedPayload(t, es, e1) {
		t.Errorf("restricted key: data changed to %s", l3[e1].Data)
	}

	// Paths still count: a restricted key on /kb/conf/ only.
	conf := seen(t, a, keyAt([]string{"/kb/conf/"}, lvRestricted))
	if len(conf) != 2 || conf[e1].ID == 0 || conf[e3].ID == 0 {
		t.Fatalf("/kb/conf/ key sees %v", keys(conf))
	}
	if f := dataField(t, conf[e1], "files"); !sameStrings(f, "/kb/conf/c.md") {
		t.Errorf("/kb/conf/ files %v", f)
	}
}

// storedPayload is the outbox row's payload as PostgreSQL returns it.
func storedPayload(t *testing.T, es *store.EventStore, id int64) string {
	t.Helper()
	rows, err := es.OutboxAfter(context.Background(), id-1, 1)
	if err != nil || len(rows) != 1 || rows[0].EventID != id {
		t.Fatalf("outbox row %d: %v %v", id, rows, err)
	}
	return string(rows[0].Payload)
}

func keys(m map[int64]api.Event) []int64 {
	out := make([]int64, 0, len(m))
	for id := range m {
		out = append(out, id)
	}
	slices.Sort(out)
	return out
}

// Agent conditions apply to session keys only: deny hides the path, labels
// need every pair.
func TestEventsFilterAgentCondition(t *testing.T) {
	a, es, _ := newFilterAPI(t, kbPolicy(t))
	payload := `{"files":[{"path":"/kb/a.md"},{"path":"/kb/agents/x.md"},{"path":"/kb/labelled/y.md"}]}`
	e1 := appendEv(t, es, core.EventChangesetMerged, payload, "/kb/a.md", "/kb/agents/x.md", "/kb/labelled/y.md")
	e2 := appendEv(t, es, core.EventChangesetMerged, `{"files":[{"path":"/kb/agents/z.md"}]}`, "/kb/agents/z.md")

	session := keyAt([]string{"/"}, lvRestricted)
	session.Kind, session.AgentSession = core.KeySession, "s_1"
	got := seen(t, a, session)
	if len(got) != 1 || got[e1].ID == 0 {
		t.Fatalf("session sees %v, want [%d]", keys(got), e1)
	}
	if f := dataField(t, got[e1], "files"); !sameStrings(f, "/kb/a.md") {
		t.Errorf("session without labels: files %v", f)
	}

	session.Labels = map[string]string{"account": "compliant"}
	got = seen(t, a, session)
	if f := dataField(t, got[e1], "files"); len(got) != 1 || !sameStrings(f, "/kb/a.md", "/kb/labelled/y.md") {
		t.Errorf("session with labels: %v files %v", keys(got), f)
	}
	session.Labels = map[string]string{"account": "other"}
	if f := dataField(t, seen(t, a, session)[e1], "files"); !sameStrings(f, "/kb/a.md") {
		t.Errorf("session with a wrong label: files %v", f)
	}

	person := keyAt([]string{"/"}, lvRestricted)
	got = seen(t, a, person)
	if len(got) != 2 || got[e2].ID == 0 || string(got[e1].Data) != storedPayload(t, es, e1) {
		t.Errorf("person key: %v %s", keys(got), got[e1].Data)
	}
}

// Events that carry prefixes only, and the v0.2 types whose subject is in
// their data (policy.changed, reclassify.done, retention.pruned).
func TestEventsFilterPrefixAndNewTypes(t *testing.T) {
	a, es, _ := newFilterAPI(t, kbPolicy(t))
	onlySecret := appendRaw(t, es, core.EventDraftCreated, `{"paths":["/kb/secret/"]}`, nil, []string{"/kb/secret/"})
	mixed := appendRaw(t, es, core.EventDraftCreated, `{"paths":["/kb/","/kb/secret/"]}`, nil, []string{"/kb/", "/kb/secret/"})

	pc := appendRaw(t, es, core.EventPolicyChanged, `{"repo":"kb","source_seq":9,"changed_prefixes":["/kb/conf/","/kb/secret/"]}`,
		[]string{"/kb/conf/", "/kb/secret/"}, []string{"/kb/", "/kb/conf/", "/kb/secret/"})
	// A producer that only fills outbox.prefixes with the repo: the subject
	// in data still decides.
	pcRepo := appendRaw(t, es, core.EventPolicyChanged, `{"repo":"kb","source_seq":10,"changed_prefixes":["/kb/secret/"]}`,
		nil, []string{"/kb/"})
	rd := appendRaw(t, es, core.EventReclassifyDone, `{"job_id":"j_01J00000000000000000000000","prefix":"/kb/secret/","to":3}`,
		nil, []string{"/kb/"})
	rp := appendRaw(t, es, core.EventRetentionPruned,
		`{"repo":"kb","prefixes":["/kb/","/kb/secret/"],"files":["/kb/a.md","/kb/secret/s.md"],"paths":2,"rows":5}`,
		nil, []string{"/kb/", "/kb/secret/"})
	rpSecret := appendRaw(t, es, core.EventRetentionPruned, `{"repo":"kb","files":["/kb/secret/t.md"],"paths":1,"rows":1}`,
		nil, []string{"/kb/"})

	l1 := seen(t, a, keyAt([]string{"/"}, lvInternal))
	if want := []int64{mixed, rp}; !slices.Equal(keys(l1), want) {
		t.Fatalf("internal key sees %v, want %v", keys(l1), want)
	}
	if p := dataField(t, l1[mixed], "paths"); !sameStrings(p, "/kb/") {
		t.Errorf("internal draft.created paths %v", p)
	}
	var pruned map[string]json.RawMessage
	if err := json.Unmarshal(l1[rp].Data, &pruned); err != nil {
		t.Fatal(err)
	}
	if !sameStrings(dataField(t, l1[rp], "files"), "/kb/a.md") || !sameStrings(dataField(t, l1[rp], "prefixes"), "/kb/") {
		t.Errorf("internal retention.pruned %s: files and prefixes not cut", l1[rp].Data)
	}
	// The batch's counts would tell how much unreadable was pruned: gone.
	if _, ok := pruned["paths"]; ok {
		t.Errorf("internal retention.pruned %s keeps the batch's paths count", l1[rp].Data)
	}
	if _, ok := pruned["rows"]; ok {
		t.Errorf("internal retention.pruned %s keeps the batch's rows count", l1[rp].Data)
	}

	l2 := seen(t, a, keyAt([]string{"/"}, lvConfidential))
	if want := []int64{mixed, pc, rp}; !slices.Equal(keys(l2), want) {
		t.Fatalf("confidential key sees %v, want %v", keys(l2), want)
	}
	if p := dataField(t, l2[pc], "changed_prefixes"); !sameStrings(p, "/kb/conf/") {
		t.Errorf("confidential policy.changed %v", p)
	}

	l3 := seen(t, a, keyAt([]string{"/"}, lvRestricted))
	for _, id := range []int64{onlySecret, mixed, pc, pcRepo, rd, rp, rpSecret} {
		if l3[id].ID == 0 {
			t.Errorf("restricted key misses %d (sees %v)", id, keys(l3))
		}
	}
}

// A level the config does not know is never readable, whatever max_level
// says; a policy that cannot be read fails the request instead of passing
// events unfiltered.
func TestEventsFilterFailsClosed(t *testing.T) {
	pol := &fakePolicy{snap: oddSnapshot{}, lc: filterLevels()}
	a, es, _ := newFilterAPI(t, pol)
	e1 := appendEv(t, es, core.EventChangesetMerged, `{"files":[{"path":"/kb/a.md"},{"path":"/kb/odd/x.md"}]}`, "/kb/a.md", "/kb/odd/x.md")
	appendEv(t, es, core.EventChangesetMerged, `{"files":[{"path":"/kb/odd/y.md"}]}`, "/kb/odd/y.md")

	got := seen(t, a, keyAt([]string{"/"}, 9))
	if len(got) != 1 || got[e1].ID == 0 {
		t.Fatalf("key at 9 sees %v, want [%d]", keys(got), e1)
	}
	if f := dataField(t, got[e1], "files"); !sameStrings(f, "/kb/a.md") {
		t.Errorf("unknown level leaked: %v", f)
	}

	pol.err = errors.New("policy_head unreachable")
	if _, err := a.ListEvents(context.Background(), keyAt([]string{"/"}, lvRestricted), api.EventQuery{Limit: 10}); err == nil {
		t.Fatal("ListEvents with a failing policy: no error")
	}
}

// oddSnapshot puts /kb/odd/ at level 5, which the config lacks.
type oddSnapshot struct{}

func (oddSnapshot) LevelOf(p string) core.Level {
	if strings.HasPrefix(p, "/kb/odd/") {
		return 5
	}
	return 1
}
func (oddSnapshot) AgentRule(string) (core.AgentRead, map[string]string) { return core.AgentAllow, nil }
func (oddSnapshot) Version() int64                                       { return 1 }

// An event that names no path (a draft expiring) still reaches only keys
// covering "/" (D38).
func TestEventsFilterNoPathEvent(t *testing.T) {
	a, es, _ := newFilterAPI(t, kbPolicy(t))
	e := appendEv(t, es, core.EventDraftStateChanged, `{"draft_id":"d_1","from":"open","to":"expired"}`)
	if got := seen(t, a, keyAt([]string{"/"}, lvInternal)); got[e].ID == 0 {
		t.Errorf("/ key misses the expiry event")
	}
	if got := seen(t, a, keyAt([]string{"/kb/"}, lvRestricted)); len(got) != 0 {
		t.Errorf("/kb/ key sees %v", keys(got))
	}
}

// Webhook delivery (KeyAccess.Visible) gives each key exactly what
// GET /events gives the same key: same events, same data bytes. Keys are
// read from access_keys, so max_level, kind and labels come from the row.
func TestEventsFilterWebhookMatchesList(t *testing.T) {
	ctx := context.Background()
	pol := kbPolicy(t)
	a, es, db := newFilterAPI(t, pol)
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	insert := func(id, parent string, kind core.KeyKind, level core.Level, labels string, revoked bool) {
		t.Helper()
		var par, lab *string
		if parent != "" {
			par = &parent
		}
		if labels != "" {
			lab = &labels
		}
		var rev *time.Time
		if revoked {
			rev = &now
		}
		if _, err := db.Pool.Exec(ctx, `INSERT INTO access_keys (key_id, secret_sha256, principal, author_name, author_email,
			kind, paths, ops, parent_key_id, issued_by, agent_session, labels, max_level, revoked_at, created_at)
			VALUES ($1::text, sha256(convert_to($1::text, 'UTF8')), 'user:x', 'X', 'x@example.com', $2, '{/}', '{read,admin}',
			$3, 'user:x', 's_1', $4::jsonb, $5, $6, $7)`, id, int16(kind), par, lab, int16(level), rev, now); err != nil {
			t.Fatal(err)
		}
	}
	insert("k_l1", "", core.KeyPerson, lvInternal, "", false)
	insert("k_l2", "", core.KeyPerson, lvConfidential, "", false)
	insert("k_l3", "", core.KeyPerson, lvRestricted, "", false)
	insert("k_sess", "k_l3", core.KeySession, lvRestricted, "", false)
	insert("k_sess_lab", "k_l3", core.KeySession, lvRestricted, `{"account":"compliant"}`, false)
	insert("k_gone", "", core.KeyPerson, lvRestricted, "", true)
	insert("k_orphan", "k_gone", core.KeyPerson, lvRestricted, "", false)

	appendEv(t, es, core.EventChangesetMerged, mixedMerge, "/kb/a.md", "/kb/conf/c.md", "/kb/secret/s.md")
	appendEv(t, es, core.EventChangesetMerged, `{"files":[{"path":"/kb/secret/only.md"}]}`, "/kb/secret/only.md")
	appendEv(t, es, core.EventChangesetMerged, `{"files":[{"path":"/kb/a.md"},{"path":"/kb/agents/x.md"},{"path":"/kb/labelled/y.md"}]}`,
		"/kb/a.md", "/kb/agents/x.md", "/kb/labelled/y.md")
	appendRaw(t, es, core.EventPolicyChanged, `{"repo":"kb","source_seq":9,"changed_prefixes":["/kb/conf/","/kb/secret/"]}`,
		[]string{"/kb/conf/", "/kb/secret/"}, []string{"/kb/"})
	appendRaw(t, es, core.EventRetentionPruned, `{"files":["/kb/a.md","/kb/secret/s.md"],"paths":2}`, nil, []string{"/kb/"})
	appendEv(t, es, core.EventDraftStateChanged, `{"draft_id":"d_1"}`)
	rows, err := es.OutboxAfter(ctx, 0, 100)
	if err != nil || len(rows) != 6 {
		t.Fatalf("outbox %d %v", len(rows), err)
	}

	acc := store.NewKeyAccess(db.Pool, store.WithClock(func() time.Time { return now }), store.WithPolicy(pol))
	kc := store.NewKeyCaller(db.Pool, store.WithClock(func() time.Time { return now }))
	counts := map[string]int{}
	for _, id := range []string{"k_l1", "k_l2", "k_l3", "k_sess", "k_sess_lab"} {
		c, err := kc.Caller(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		list := seen(t, a, c)
		for _, ev := range rows {
			out, ok, err := acc.Visible(ctx, events.Webhook{KeyID: id}, ev)
			if err != nil {
				t.Fatalf("%s event %d: %v", id, ev.EventID, err)
			}
			l, inList := list[ev.EventID]
			if ok != inList {
				t.Errorf("%s event %d: webhook %v, GET /events %v", id, ev.EventID, ok, inList)
				continue
			}
			if ok {
				counts[id]++
				if string(out.Payload) != string(l.Data) {
					t.Errorf("%s event %d: webhook %s, GET /events %s", id, ev.EventID, out.Payload, l.Data)
				}
				for _, p := range out.Paths {
					if strings.Contains(p, "/kb/secret") && c.MaxLevel < lvRestricted {
						t.Errorf("%s event %d: outbox paths keep %s", id, ev.EventID, p)
					}
				}
			}
		}
	}
	want := map[string]int{"k_l1": 4, "k_l2": 5, "k_l3": 6, "k_sess": 6, "k_sess_lab": 6}
	for id, n := range want {
		if counts[id] != n {
			t.Errorf("%s got %d events, want %d (all: %v)", id, counts[id], n, counts)
		}
	}
	for _, id := range []string{"k_gone", "k_orphan", "k_none"} {
		if _, _, err := acc.Visible(ctx, events.Webhook{KeyID: id}, rows[0]); !errors.Is(err, events.ErrKeyInactive) {
			t.Errorf("%s: %v, want ErrKeyInactive", id, err)
		}
	}
	pol.err = errors.New("policy_head unreachable")
	if _, _, err := acc.Visible(ctx, events.Webhook{KeyID: "k_l3"}, rows[0]); err == nil || errors.Is(err, events.ErrKeyInactive) {
		t.Errorf("failing policy: %v, want a plain error (retry, not pause)", err)
	}
}
