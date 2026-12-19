package store_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/airingursb/hum/internal/api"
	"github.com/airingursb/hum/internal/core"
	"github.com/airingursb/hum/internal/events"
	"github.com/airingursb/hum/internal/store"
	"github.com/airingursb/hum/internal/store/pgtest"
)

// Payload-level checks of the event filter after the #147 security review:
// exact data per key and event type, counts that would reveal dropped
// paths, exact (not "something below") reads for policy subjects, no
// fallback to outbox columns for the v0.2 types, invalid JSON, and no
// silent default policy.

// filterKey inserts an access_keys row for KeyAccess and KeyCaller.
func filterKey(t *testing.T, db *pgtest.DB, id, parent string, kind core.KeyKind, level core.Level, paths []string) {
	t.Helper()
	var par *string
	if parent != "" {
		par = &parent
	}
	if _, err := db.Pool.Exec(context.Background(), `INSERT INTO access_keys (key_id, secret_sha256, principal,
		author_name, author_email, kind, paths, ops, parent_key_id, issued_by, agent_session, max_level, created_at)
		VALUES ($1::text, sha256(convert_to($1::text, 'UTF8')), 'user:x', 'X', 'x@example.com', $2, $3, '{read}',
		$4, 'user:x', 's_1', $5, $6)`, id, int16(kind), paths, par, int16(level), filterNow); err != nil {
		t.Fatal(err)
	}
}

var filterNow = time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)

// jsonEqual compares two JSON documents by value.
func jsonEqual(t *testing.T, got []byte, want string) bool {
	t.Helper()
	var g, w any
	if err := json.Unmarshal(got, &g); err != nil {
		t.Fatalf("got %s: %v", got, err)
	}
	if err := json.Unmarshal([]byte(want), &w); err != nil {
		t.Fatalf("want %s: %v", want, err)
	}
	return reflect.DeepEqual(g, w)
}

// unchanged marks an expectation "delivered byte for byte as stored".
const unchanged = "="

// Every key gets, for every event type, exactly the data written down here,
// from GET /events and from webhook delivery alike. "" means not delivered.
//
// Keys: L1/L2/L3 are person keys on "/" at internal, confidential,
// restricted; SESS is a session key on "/" at restricted without labels
// (/kb/agents/ is agent_read deny); PUB is a restricted person key on
// /kb/conf/pub/ only.
func TestEventsFilterPayloadPerKey(t *testing.T) {
	ctx := context.Background()
	pol := kbPolicy(t)
	a, es, db := newFilterAPI(t, pol)
	filterKey(t, db, "L1", "", core.KeyPerson, lvInternal, []string{"/"})
	filterKey(t, db, "L2", "", core.KeyPerson, lvConfidential, []string{"/"})
	filterKey(t, db, "L3", "", core.KeyPerson, lvRestricted, []string{"/"})
	filterKey(t, db, "SESS", "L3", core.KeySession, lvRestricted, []string{"/"})
	filterKey(t, db, "PUB", "", core.KeyPerson, lvRestricted, []string{"/kb/conf/pub/"})

	type evDef struct {
		name     string
		typ      core.EventType
		payload  string
		paths    []string
		prefixes []string
		want     map[string]string // key -> data
	}
	defs := []evDef{
		{
			name: "merged mixed", typ: core.EventChangesetMerged,
			payload: `{"ref":"main","seq":3,"hash":"h","kind":"normal",
				"prefixes":["/kb/","/kb/agents/","/kb/conf/","/kb/conf/pub/","/kb/secret/"],
				"files":[{"path":"/kb/a.md","op":"modify"},{"path":"/kb/agents/x.md","op":"add"},
					{"path":"/kb/conf/pub/p.md","op":"add"},{"path":"/kb/secret/s.md","op":"add"}],
				"files_truncated":true,"auto_merged":[{"path":"/kb/secret/s.md"}]}`,
			paths:    []string{"/kb/a.md", "/kb/agents/x.md", "/kb/conf/pub/p.md", "/kb/secret/s.md"},
			prefixes: []string{"/kb/", "/kb/agents/", "/kb/conf/", "/kb/conf/pub/", "/kb/secret/"},
			want: map[string]string{
				"L1": `{"ref":"main","seq":3,"hash":"h","kind":"normal","prefixes":["/kb/","/kb/agents/"],
					"files":[{"path":"/kb/a.md","op":"modify"},{"path":"/kb/agents/x.md","op":"add"}],
					"files_truncated":false,"auto_merged":[]}`,
				"L2": `{"ref":"main","seq":3,"hash":"h","kind":"normal","prefixes":["/kb/","/kb/agents/","/kb/conf/","/kb/conf/pub/"],
					"files":[{"path":"/kb/a.md","op":"modify"},{"path":"/kb/agents/x.md","op":"add"},{"path":"/kb/conf/pub/p.md","op":"add"}],
					"files_truncated":false,"auto_merged":[]}`,
				"L3": unchanged,
				"SESS": `{"ref":"main","seq":3,"hash":"h","kind":"normal","prefixes":["/kb/","/kb/conf/","/kb/conf/pub/","/kb/secret/"],
					"files":[{"path":"/kb/a.md","op":"modify"},{"path":"/kb/conf/pub/p.md","op":"add"},{"path":"/kb/secret/s.md","op":"add"}],
					"files_truncated":false,"auto_merged":[{"path":"/kb/secret/s.md"}]}`,
				"PUB": `{"ref":"main","seq":3,"hash":"h","kind":"normal","prefixes":["/kb/","/kb/conf/","/kb/conf/pub/"],
					"files":[{"path":"/kb/conf/pub/p.md","op":"add"}],"files_truncated":false,"auto_merged":[]}`,
			},
		},
		{
			// Nothing dropped: files_truncated stays true (reverse case).
			name: "merged all readable", typ: core.EventChangesetMerged,
			payload:  `{"ref":"main","seq":4,"hash":"h","kind":"normal","prefixes":["/kb/"],"files":[{"path":"/kb/a.md"}],"files_truncated":true}`,
			paths:    []string{"/kb/a.md"},
			prefixes: []string{"/kb/"},
			want:     map[string]string{"L1": unchanged, "L2": unchanged, "L3": unchanged, "SESS": unchanged, "PUB": ""},
		},
		{
			name: "conflict", typ: core.EventDraftConflict,
			payload: `{"conflict":{"draft_id":"d_1","rev":2,"against":"main@3","conflicts":[
				{"path":"/kb/a.md","kind":"rename","other_path":"/kb/secret/s.md"},
				{"path":"/kb/conf/pub/q.md","kind":"content"}]},"next":["rebase"]}`,
			paths:    []string{"/kb/a.md", "/kb/conf/pub/q.md", "/kb/secret/s.md"},
			prefixes: []string{"/kb/", "/kb/conf/", "/kb/conf/pub/", "/kb/secret/"},
			want: map[string]string{
				"L1": `{"conflict":{"draft_id":"d_1","rev":2,"against":"main@3","conflicts":[
					{"path":"/kb/a.md","kind":"rename"}]},"next":["rebase"]}`,
				"L2": `{"conflict":{"draft_id":"d_1","rev":2,"against":"main@3","conflicts":[
					{"path":"/kb/a.md","kind":"rename"},{"path":"/kb/conf/pub/q.md","kind":"content"}]},"next":["rebase"]}`,
				"L3":   unchanged,
				"SESS": unchanged,
				"PUB": `{"conflict":{"draft_id":"d_1","rev":2,"against":"main@3","conflicts":[
					{"path":"/kb/conf/pub/q.md","kind":"content"}]},"next":["rebase"]}`,
			},
		},
		{
			name: "draft created on prefixes", typ: core.EventDraftCreated,
			payload:  `{"draft_id":"d_2","base_seq":3,"paths":["/kb/","/kb/secret/"]}`,
			prefixes: []string{"/kb/", "/kb/secret/"},
			want: map[string]string{
				"L1": `{"draft_id":"d_2","base_seq":3,"paths":["/kb/"]}`, "L2": `{"draft_id":"d_2","base_seq":3,"paths":["/kb/"]}`,
				"L3": unchanged, "SESS": unchanged, "PUB": `{"draft_id":"d_2","base_seq":3,"paths":["/kb/"]}`,
			},
		},
		{
			name: "draft revised", typ: core.EventDraftRevised,
			payload:  `{"draft_id":"d_2","rev":2,"kind":"changes","paths":["/kb/conf/pub/p.md","/kb/agents/x.md"]}`,
			paths:    []string{"/kb/conf/pub/p.md", "/kb/agents/x.md"},
			prefixes: []string{"/kb/"},
			want: map[string]string{
				"L1":   `{"draft_id":"d_2","rev":2,"kind":"changes","paths":["/kb/agents/x.md"]}`,
				"L2":   unchanged,
				"L3":   unchanged,
				"SESS": `{"draft_id":"d_2","rev":2,"kind":"changes","paths":["/kb/conf/pub/p.md"]}`,
				"PUB":  `{"draft_id":"d_2","rev":2,"kind":"changes","paths":["/kb/conf/pub/p.md"]}`,
			},
		},
		{
			name: "draft expired, no path", typ: core.EventDraftStateChanged,
			payload: `{"draft_id":"d_2","from":"open","to":"expired"}`,
			want:    map[string]string{"L1": unchanged, "L2": unchanged, "L3": unchanged, "SESS": unchanged, "PUB": ""},
		},
		{
			name: "policy changed", typ: core.EventPolicyChanged,
			payload:  `{"repo":"kb","source_seq":9,"changed_prefixes":["/kb/conf/","/kb/conf/pub/","/kb/secret/"]}`,
			paths:    []string{"/kb/conf/", "/kb/conf/pub/", "/kb/secret/"},
			prefixes: []string{"/kb/"},
			want: map[string]string{
				"L1":   "",
				"L2":   `{"repo":"kb","source_seq":9,"changed_prefixes":["/kb/conf/","/kb/conf/pub/"]}`,
				"L3":   unchanged,
				"SESS": unchanged,
				// /kb/conf/ itself is not readable by PUB: only pub/ stays.
				"PUB": `{"repo":"kb","source_seq":9,"changed_prefixes":["/kb/conf/pub/"]}`,
			},
		},
		{
			name: "reclassify done", typ: core.EventReclassifyDone,
			payload:  `{"job_id":"j_01J00000000000000000000000","prefix":"/kb/conf/","to":2}`,
			prefixes: []string{"/kb/"},
			want:     map[string]string{"L1": "", "L2": unchanged, "L3": unchanged, "SESS": unchanged, "PUB": ""},
		},
		{
			name: "retention pruned mixed", typ: core.EventRetentionPruned,
			payload: `{"repo":"kb","prefixes":["/kb/","/kb/secret/"],"files":["/kb/a.md","/kb/secret/s.md"],
				"paths":2,"rows":5,"bytes":1024,"path_count":2,"version_count":5,"from_seq":1,"to_seq":40}`,
			prefixes: []string{"/kb/"},
			want: map[string]string{
				"L1":   `{"repo":"kb","prefixes":["/kb/"],"files":["/kb/a.md"]}`,
				"L2":   `{"repo":"kb","prefixes":["/kb/"],"files":["/kb/a.md"]}`,
				"L3":   unchanged,
				"SESS": unchanged,
				"PUB":  "",
			},
		},
		{
			// Fields outside repo/prefixes/files go by name, not type: an
			// array of versions or a "3-10" string range would count what
			// was dropped as well as a number would.
			name: "retention pruned non-count fields", typ: core.EventRetentionPruned,
			payload: `{"repo":"kb","prefixes":["/kb/","/kb/secret/"],"files":["/kb/a.md","/kb/secret/s.md"],
				"versions":[1,2],"range":"3-10","note":"two files"}`,
			prefixes: []string{"/kb/"},
			want: map[string]string{
				"L1":   `{"repo":"kb","prefixes":["/kb/"],"files":["/kb/a.md"]}`,
				"L2":   `{"repo":"kb","prefixes":["/kb/"],"files":["/kb/a.md"]}`,
				"L3":   unchanged,
				"SESS": unchanged,
				"PUB":  "",
			},
		},
		{
			// Nothing dropped: the counts stay (reverse case).
			name: "retention pruned readable", typ: core.EventRetentionPruned,
			payload:  `{"repo":"kb","prefixes":["/kb/"],"files":["/kb/a.md"],"paths":1,"rows":3}`,
			prefixes: []string{"/kb/"},
			want:     map[string]string{"L1": unchanged, "L2": unchanged, "L3": unchanged, "SESS": unchanged, "PUB": ""},
		},
	}
	ids := make([]int64, len(defs))
	for i, d := range defs {
		ids[i] = appendRaw(t, es, d.typ, d.payload, d.paths, d.prefixes)
	}
	rows, err := es.OutboxAfter(ctx, 0, 100)
	if err != nil || len(rows) != len(defs) {
		t.Fatalf("outbox %d %v", len(rows), err)
	}

	acc := store.NewKeyAccess(db.Pool, store.WithClock(func() time.Time { return filterNow }), store.WithPolicy(pol))
	kc := store.NewKeyCaller(db.Pool, store.WithClock(func() time.Time { return filterNow }))
	for _, key := range []string{"L1", "L2", "L3", "SESS", "PUB"} {
		c, err := kc.Caller(ctx, key)
		if err != nil {
			t.Fatal(err)
		}
		list := seen(t, a, c)
		for i, d := range defs {
			want := d.want[key]
			l, inList := list[ids[i]]
			out, sent, err := acc.Visible(ctx, events.Webhook{KeyID: key}, rows[i])
			if err != nil {
				t.Fatalf("%s %s: %v", key, d.name, err)
			}
			if want == "" {
				if inList || sent {
					t.Errorf("%s %s: delivered (list %v, webhook %v), want not", key, d.name, inList, sent)
				}
				continue
			}
			if !inList || !sent {
				t.Errorf("%s %s: list %v, webhook %v, want delivered", key, d.name, inList, sent)
				continue
			}
			if string(out.Payload) != string(l.Data) {
				t.Errorf("%s %s: webhook %s, GET /events %s", key, d.name, out.Payload, l.Data)
			}
			if want == unchanged {
				if s := storedPayload(t, es, ids[i]); string(l.Data) != s {
					t.Errorf("%s %s: data %s, want byte for byte %s", key, d.name, l.Data, s)
				}
				continue
			}
			if !jsonEqual(t, l.Data, want) {
				t.Errorf("%s %s:\n got %s\nwant %s", key, d.name, l.Data, want)
			}
			if key == "L1" || key == "PUB" {
				for _, p := range append(slicesClone(out.Paths), out.Prefixes...) {
					if strings.HasPrefix(p, "/kb/secret") {
						t.Errorf("%s %s: outbox columns keep %s", key, d.name, p)
					}
				}
			}
		}
	}
}

func slicesClone(s []string) []string { return append([]string(nil), s...) }

// The subject directory of policy.changed and reclassify.done must be
// readable itself: a key on /kb/conf/pub/ only hears nothing about
// /kb/conf/, while a merge in /kb/conf/pub/ still lists /kb/ and /kb/conf/
// as ancestor prefixes (the CanReadDir rule for file lists).
func TestEventsFilterSubjectDirExact(t *testing.T) {
	a, es, _ := newFilterAPI(t, kbPolicy(t))
	pc := appendRaw(t, es, core.EventPolicyChanged, `{"repo":"kb","source_seq":9,"changed_prefixes":["/kb/conf/"]}`,
		[]string{"/kb/conf/"}, []string{"/kb/"})
	pcKb := appendRaw(t, es, core.EventPolicyChanged, `{"repo":"kb","source_seq":10,"changed_prefixes":["/kb/"]}`,
		[]string{"/kb/"}, []string{"/kb/"})
	rd := appendRaw(t, es, core.EventReclassifyDone, `{"job_id":"j_01J00000000000000000000000","prefix":"/kb/conf/","to":2}`,
		nil, []string{"/kb/"})
	m := appendRaw(t, es, core.EventChangesetMerged, `{"prefixes":["/kb/","/kb/conf/","/kb/conf/pub/"],"files":[{"path":"/kb/conf/pub/a.md"}]}`,
		[]string{"/kb/conf/pub/a.md"}, []string{"/kb/", "/kb/conf/", "/kb/conf/pub/"})

	pub := seen(t, a, keyAt([]string{"/kb/conf/pub/"}, lvRestricted))
	if pub[pc].ID != 0 || pub[pcKb].ID != 0 || pub[rd].ID != 0 {
		t.Errorf("/kb/conf/pub/ key hears a level change of a parent: %v", keys(pub))
	}
	if pub[m].ID == 0 {
		t.Fatalf("/kb/conf/pub/ key misses its own merge: %v", keys(pub))
	}
	if p := dataField(t, pub[m], "prefixes"); !sameStrings(p, "/kb/", "/kb/conf/", "/kb/conf/pub/") {
		t.Errorf("ancestor prefixes of a readable file %v", p)
	}

	conf := seen(t, a, keyAt([]string{"/kb/conf/"}, lvConfidential))
	if conf[pc].ID == 0 || conf[rd].ID == 0 || conf[pcKb].ID != 0 {
		t.Errorf("/kb/conf/ key sees %v, want %d and %d, not %d", keys(conf), pc, rd, pcKb)
	}
}

// policy.changed, reclassify.done and retention.pruned are about what their
// data names. Without it they are dropped, even for a key that reads
// everything, and never fall back to outbox.paths or outbox.prefixes.
func TestEventsFilterNewTypesNoFallback(t *testing.T) {
	a, es, _ := newFilterAPI(t, kbPolicy(t))
	appendRaw(t, es, core.EventPolicyChanged, `{"repo":"kb","source_seq":9}`, []string{"/kb/a.md"}, []string{"/kb/"})
	appendRaw(t, es, core.EventPolicyChanged, `{"repo":"kb","source_seq":9,"changed_prefixes":[]}`, []string{"/kb/a.md"}, []string{"/kb/"})
	appendRaw(t, es, core.EventReclassifyDone, `{"job_id":"j_01J00000000000000000000000","to":2}`, []string{"/kb/a.md"}, []string{"/kb/"})
	appendRaw(t, es, core.EventReclassifyDone, `{"job_id":"j_01J00000000000000000000000","prefix":"kb","to":2}`, nil, []string{"/kb/"})
	appendRaw(t, es, core.EventRetentionPruned, `{"repo":"kb","rows":3}`, []string{"/kb/a.md"}, []string{"/kb/"})
	appendRaw(t, es, core.EventRetentionPruned, `null`, nil, []string{"/kb/"})
	ok := appendRaw(t, es, core.EventRetentionPruned, `{"repo":"kb","files":["/kb/a.md"],"rows":3}`, nil, []string{"/kb/"})

	got := seen(t, a, keyAt([]string{"/"}, lvRestricted))
	if len(got) != 1 || got[ok].ID == 0 {
		t.Errorf("restricted / key sees %v, want only [%d]", keys(got), ok)
	}
}

// A payload that is not valid JSON (jsonb cannot hold one, so this goes
// through KeyAccess directly) is not delivered, and a warning names the
// event.
func TestEventsFilterInvalidJSON(t *testing.T) {
	ctx := context.Background()
	pol := kbPolicy(t)
	db := pgtest.New(t)
	filterKey(t, db, "L3", "", core.KeyPerson, lvRestricted, []string{"/"})
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, nil))
	acc := store.NewKeyAccess(db.Pool, store.WithClock(func() time.Time { return filterNow }), store.WithPolicy(pol), store.WithLogger(log))

	for i, payload := range []string{`{"files":[{"path":"/kb/a.md"}`, `{"files":[]} {"x":1}`, `nope`} {
		id := int64(4242 + i)
		ev := events.OutboxEvent{EventID: id, Type: core.EventChangesetMerged, Paths: []string{"/kb/a.md"},
			Prefixes: []string{"/kb/"}, Payload: json.RawMessage(payload)}
		buf.Reset()
		_, sent, err := acc.Visible(ctx, events.Webhook{KeyID: "L3"}, ev)
		if err != nil || sent {
			t.Errorf("%q: sent %v err %v, want dropped", payload, sent, err)
		}
		if s := buf.String(); !strings.Contains(s, "level=WARN") || !strings.Contains(s, "event="+itoa(id)) {
			t.Errorf("%q: log %q, want a warning with event=%d", payload, s, id)
		}
	}
	// A valid payload logs nothing.
	buf.Reset()
	ev := events.OutboxEvent{EventID: 1, Type: core.EventChangesetMerged, Paths: []string{"/kb/a.md"},
		Payload: json.RawMessage(`{"files":[{"path":"/kb/a.md"}]}`)}
	if _, sent, err := acc.Visible(ctx, events.Webhook{KeyID: "L3"}, ev); err != nil || !sent || buf.Len() != 0 {
		t.Errorf("valid payload: sent %v err %v log %q", sent, err, buf.String())
	}
}

func itoa(n int64) string {
	b, _ := json.Marshal(n)
	return string(b)
}

// Without a PolicyReader nothing is shown or delivered: ListEvents and
// Visible fail (the dispatcher retries) instead of judging every path at
// the default level. A LatePolicy fails the same way until it is set.
func TestEventsFilterNoPolicyFailsClosed(t *testing.T) {
	ctx := context.Background()
	db := pgtest.New(t)
	es := store.NewEventStore(db.Pool)
	appendEv(t, es, core.EventChangesetMerged, `{"files":[{"path":"/kb/a.md"}]}`, "/kb/a.md")
	filterKey(t, db, "L3", "", core.KeyPerson, lvRestricted, []string{"/"})
	c := keyAt([]string{"/"}, lvRestricted)

	a, err := store.NewEventsAPI(store.EventsAPIConfig{Store: es, Secrets: xorBox{}})
	if err != nil {
		t.Fatal(err)
	}
	if page, err := a.ListEvents(ctx, c, api.EventQuery{Limit: 10}); err == nil {
		t.Errorf("ListEvents without a policy: %d events, no error", len(page.Events))
	}
	rows, err := es.OutboxAfter(ctx, 0, 10)
	if err != nil || len(rows) != 1 {
		t.Fatalf("outbox %v %v", rows, err)
	}
	acc := store.NewKeyAccess(db.Pool, store.WithClock(func() time.Time { return filterNow }))
	if _, sent, err := acc.Visible(ctx, events.Webhook{KeyID: "L3"}, rows[0]); err == nil || sent || errors.Is(err, events.ErrKeyInactive) {
		t.Errorf("Visible without a policy: sent %v err %v, want a retryable error", sent, err)
	}

	late := &store.LatePolicy{}
	a, err = store.NewEventsAPI(store.EventsAPIConfig{Store: es, Secrets: xorBox{}, Policy: late})
	if err != nil {
		t.Fatal(err)
	}
	acc = store.NewKeyAccess(db.Pool, store.WithClock(func() time.Time { return filterNow }), store.WithPolicy(late))
	if _, err := a.ListEvents(ctx, c, api.EventQuery{Limit: 10}); err == nil {
		t.Error("ListEvents with an unset LatePolicy: no error")
	}
	if _, sent, err := acc.Visible(ctx, events.Webhook{KeyID: "L3"}, rows[0]); err == nil || sent || errors.Is(err, events.ErrKeyInactive) {
		t.Errorf("Visible with an unset LatePolicy: sent %v err %v", sent, err)
	}
	late.Set(kbPolicy(t))
	if page, err := a.ListEvents(ctx, c, api.EventQuery{Limit: 10}); err != nil || len(page.Events) != 1 {
		t.Errorf("ListEvents after Set: %v %v", page.Events, err)
	}
	if _, sent, err := acc.Visible(ctx, events.Webhook{KeyID: "L3"}, rows[0]); err != nil || !sent {
		t.Errorf("Visible after Set: sent %v err %v", sent, err)
	}
}
