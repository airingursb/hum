package pgcore

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"reflect"
	"strings"
	"testing"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
	"github.com/airingursb/hum/internal/merge"
)

// jsonEnv is newEnv wired like humd: the real merger and config parser
// (internal/merge), so strategy json and array_keys reach the three-way step.
func jsonEnv(t *testing.T) (*env, core.Caller) {
	t.Helper()
	e := newEnv(t)
	e.svc.merger = merge.Merger{}
	e.svc.parser = merge.ConfigParser{}
	e.repo("kb")
	a := e.agent("/kb/")
	cfg := "rules:\n" +
		"  - paths: [\"topics/*/owners.json\"]\n" +
		"    strategy: json\n" +
		"    array_keys: { scopes: id }\n" +
		"  - paths: [\"plain/*.json\"]\n" +
		"    strategy: json\n"
	e.commit(a, put("/kb/.hum/merge.yaml", cfg))
	return e, a
}

const ownersBase = `{
  "name": "x",
  "owner": "a",
  "scopes": [
    {"id": "s1", "level": 1},
    {"id": "s2", "level": 1}
  ]
}
`

// twoDrafts opens two drafts on the same main version, writes target into
// the first and draft into the second, and merges the first.
func (e *env) twoDrafts(c core.Caller, path, base, target, draft string) (core.MergeResult, string, int) {
	e.t.Helper()
	da := e.open(c, "a")
	db := e.open(c, "b")
	wa := e.write(c, da.Draft.ID, 0, modify(path, h(base), target))
	wb := e.write(c, db.Draft.ID, 0, modify(path, h(base), draft))
	m, err := e.svc.Merge(e.ctx, c, core.MergeRequest{DraftID: da.Draft.ID, Rev: wa.Rev})
	if err != nil {
		e.t.Fatalf("merge first draft: %v", err)
	}
	return m, db.Draft.ID, wb.Rev
}

func decodeJSON(t *testing.T, b []byte) any {
	t.Helper()
	var v any
	if err := json.Unmarshal(b, &v); err != nil {
		t.Fatalf("merged content is not JSON: %v\n%s", err, b)
	}
	return v
}

func TestJSONMergeRuleOptionsStored(t *testing.T) {
	e, _ := jsonEnv(t)
	rows, err := e.pool.Query(e.ctx, `SELECT pattern, strategy, options FROM merge_rules WHERE repo_id = 1 ORDER BY ord`)
	must(t, err)
	defer rows.Close()
	type row struct {
		pattern  string
		strategy int16
		options  []byte
	}
	var got []row
	for rows.Next() {
		var r row
		must(t, rows.Scan(&r.pattern, &r.strategy, &r.options))
		got = append(got, r)
	}
	must(t, rows.Err())
	if len(got) != 2 || got[0].pattern != "topics/*/owners.json" || got[1].pattern != "plain/*.json" ||
		got[0].strategy != int16(core.StrategyJSON) || got[1].strategy != int16(core.StrategyJSON) {
		t.Fatalf("rules %+v", got)
	}
	var o map[string]any
	must(t, json.Unmarshal(got[0].options, &o))
	if !reflect.DeepEqual(o, map[string]any{"array_keys": map[string]any{"scopes": "id"}}) {
		t.Fatalf("options %s", got[0].options)
	}
	if got[1].options != nil {
		t.Fatalf("plain rule options %s, want NULL", got[1].options)
	}
	rules, err := e.svc.rulesFor(e.ctx, e.pool)
	must(t, err)
	if r := rules[1]; len(r) != 2 || !reflect.DeepEqual(r[0].arrayKeys, map[string]string{"scopes": "id"}) || r[1].arrayKeys != nil {
		t.Fatalf("rulesFor %+v", r)
	}
}

// Two drafts change different keys: the second merge is a clean json merge.
func TestJSONMergeDifferentKeys(t *testing.T) {
	e, a := jsonEnv(t)
	p := "/kb/topics/t1/owners.json"
	e.commit(a, put(p, ownersBase))
	target := `{
  "name": "renamed",
  "owner": "a",
  "scopes": [
    {"id": "s1", "level": 1},
    {"id": "s2", "level": 1}
  ]
}
`
	draft := `{
  "name": "x",
  "owner": "b",
  "scopes": [
    {"id": "s1", "level": 1},
    {"id": "s2", "level": 1}
  ]
}
`
	first, id, rev := e.twoDrafts(a, p, ownersBase, target, draft)
	m, err := e.svc.Merge(e.ctx, a, core.MergeRequest{DraftID: id, Rev: rev})
	must(t, err)
	if len(m.AutoMerged) != 1 || m.AutoMerged[0].Path != p || m.AutoMerged[0].Strategy != core.StrategyJSON || m.AutoMerged[0].WithSeq != first.Seq {
		t.Fatalf("auto merged %+v", m.AutoMerged)
	}
	f := e.read(a, "", p)
	want := map[string]any{"name": "renamed", "owner": "b", "scopes": []any{
		map[string]any{"id": "s1", "level": 1.0}, map[string]any{"id": "s2", "level": 1.0}}}
	if got := decodeJSON(t, f.Content); !reflect.DeepEqual(got, want) {
		t.Fatalf("merged\n%s", f.Content)
	}
	// Untouched bytes stay as written: only the two changed lines differ.
	wantText := `{
  "name": "renamed",
  "owner": "b",
  "scopes": [
    {"id": "s1", "level": 1},
    {"id": "s2", "level": 1}
  ]
}
`
	if string(f.Content) != wantText {
		t.Fatalf("merged bytes\n%s\nwant\n%s", f.Content, wantText)
	}
	var kind int16
	must(t, e.pool.QueryRow(e.ctx, `SELECT merge_kind FROM changeset_files WHERE ref_id = 1 AND seq = $1`, m.Seq).Scan(&kind))
	if core.MergeKind(kind) != core.MergeDiff3 {
		t.Fatalf("merge kind %d", kind)
	}
}

// The same key changed to different values on the two sides conflicts.
func TestJSONMergeSameKeyConflicts(t *testing.T) {
	e, a := jsonEnv(t)
	p := "/kb/topics/t1/owners.json"
	e.commit(a, put(p, ownersBase))
	target := `{
  "name": "x",
  "owner": "b",
  "scopes": [
    {"id": "s1", "level": 1},
    {"id": "s2", "level": 1}
  ]
}
`
	draft := `{
  "name": "x",
  "owner": "c",
  "scopes": [
    {"id": "s1", "level": 1},
    {"id": "s2", "level": 1}
  ]
}
`
	_, id, rev := e.twoDrafts(a, p, ownersBase, target, draft)
	_, err := e.svc.Merge(e.ctx, a, core.MergeRequest{DraftID: id, Rev: rev})
	ce := wantCode(t, err, apierr.MergeConflict)
	det := ce.Details.(*core.ConflictDetails)
	if len(det.Conflicts) != 1 {
		t.Fatalf("conflicts %+v", det.Conflicts)
	}
	c := det.Conflicts[0]
	if c.Path != p || c.Kind != core.ConflictBothModified || c.Strategy != core.StrategyJSON || len(c.Hunks) != 1 {
		t.Fatalf("conflict %+v", c)
	}
	hk := c.Hunks[0]
	// The hunk points at the "owner" line (line 3) on every side.
	if hk.BaseLines.From != 3 || hk.TargetLines.From != 3 || hk.DraftLines.From != 3 {
		t.Fatalf("hunk %+v", hk)
	}
}

// With array_keys, elements of the keyed array are matched by id: changes to
// different elements merge.
func TestJSONMergeArrayByKey(t *testing.T) {
	e, a := jsonEnv(t)
	p := "/kb/topics/t1/owners.json"
	e.commit(a, put(p, ownersBase))
	target := `{
  "name": "x",
  "owner": "a",
  "scopes": [
    {"id": "s1", "level": 2},
    {"id": "s2", "level": 1}
  ]
}
`
	draft := `{
  "name": "x",
  "owner": "a",
  "scopes": [
    {"id": "s1", "level": 1},
    {"id": "s2", "level": 3},
    {"id": "s3", "level": 1}
  ]
}
`
	_, id, rev := e.twoDrafts(a, p, ownersBase, target, draft)
	m, err := e.svc.Merge(e.ctx, a, core.MergeRequest{DraftID: id, Rev: rev})
	must(t, err)
	if len(m.AutoMerged) != 1 || m.AutoMerged[0].Strategy != core.StrategyJSON {
		t.Fatalf("auto merged %+v", m.AutoMerged)
	}
	f := e.read(a, "", p)
	want := map[string]any{"name": "x", "owner": "a", "scopes": []any{
		map[string]any{"id": "s1", "level": 2.0},
		map[string]any{"id": "s2", "level": 3.0},
		map[string]any{"id": "s3", "level": 1.0}}}
	if got := decodeJSON(t, f.Content); !reflect.DeepEqual(got, want) {
		t.Fatalf("merged\n%s", f.Content)
	}
	// The same element changed differently still conflicts.
	base2 := string(f.Content)
	t2 := `{"name": "x", "owner": "a", "scopes": [{"id": "s1", "level": 7}, {"id": "s2", "level": 3}, {"id": "s3", "level": 1}]}`
	d2 := `{"name": "x", "owner": "a", "scopes": [{"id": "s1", "level": 8}, {"id": "s2", "level": 3}, {"id": "s3", "level": 1}]}`
	_, id2, rev2 := e.twoDrafts(a, p, base2, t2, d2)
	_, err = e.svc.Merge(e.ctx, a, core.MergeRequest{DraftID: id2, Rev: rev2})
	ce := wantCode(t, err, apierr.MergeConflict)
	if cs := ce.Details.(*core.ConflictDetails).Conflicts; len(cs) != 1 || cs[0].Strategy != core.StrategyJSON || len(cs[0].Hunks) == 0 {
		t.Fatalf("conflicts %+v", cs)
	}
}

// Without array_keys an array is one value: changes to different elements
// on the two sides conflict, while other keys still merge.
func TestJSONMergeArrayWithoutKeys(t *testing.T) {
	e, a := jsonEnv(t)
	p := "/kb/plain/x.json"
	base := `{
  "name": "x",
  "scopes": [
    {"id": "s1", "level": 1},
    {"id": "s2", "level": 1}
  ]
}
`
	e.commit(a, put(p, base))
	target := `{
  "name": "x",
  "scopes": [
    {"id": "s1", "level": 2},
    {"id": "s2", "level": 1}
  ]
}
`
	draft := `{
  "name": "x",
  "scopes": [
    {"id": "s1", "level": 1},
    {"id": "s2", "level": 3}
  ]
}
`
	_, id, rev := e.twoDrafts(a, p, base, target, draft)
	_, err := e.svc.Merge(e.ctx, a, core.MergeRequest{DraftID: id, Rev: rev})
	ce := wantCode(t, err, apierr.MergeConflict)
	cs := ce.Details.(*core.ConflictDetails).Conflicts
	if len(cs) != 1 || cs[0].Path != p || cs[0].Kind != core.ConflictBothModified || cs[0].Strategy != core.StrategyJSON || len(cs[0].Hunks) != 1 {
		t.Fatalf("conflicts %+v", cs)
	}

	// Same file, one side renames and the other changes the array: clean.
	q := "/kb/plain/y.json"
	e.commit(a, put(q, base))
	t3 := `{
  "name": "y",
  "scopes": [
    {"id": "s1", "level": 1},
    {"id": "s2", "level": 1}
  ]
}
`
	_, id3, rev3 := e.twoDrafts(a, q, base, t3, draft)
	m, err := e.svc.Merge(e.ctx, a, core.MergeRequest{DraftID: id3, Rev: rev3})
	must(t, err)
	if len(m.AutoMerged) != 1 || m.AutoMerged[0].Strategy != core.StrategyJSON {
		t.Fatalf("auto merged %+v", m.AutoMerged)
	}
	want := map[string]any{"name": "y", "scopes": []any{
		map[string]any{"id": "s1", "level": 1.0}, map[string]any{"id": "s2", "level": 3.0}}}
	if got := decodeJSON(t, e.read(a, "", q).Content); !reflect.DeepEqual(got, want) {
		t.Fatalf("merged %v", got)
	}
}

// Rebase goes through the same step: a draft rebased over a change to
// another key is merged with strategy json.
func TestJSONRebase(t *testing.T) {
	e, a := jsonEnv(t)
	p := "/kb/topics/t1/owners.json"
	e.commit(a, put(p, ownersBase))
	target := `{
  "name": "renamed",
  "owner": "a",
  "scopes": [
    {"id": "s1", "level": 1},
    {"id": "s2", "level": 1}
  ]
}
`
	draft := `{
  "name": "x",
  "owner": "a",
  "scopes": [
    {"id": "s1", "level": 1},
    {"id": "s2", "level": 5}
  ]
}
`
	_, id, rev := e.twoDrafts(a, p, ownersBase, target, draft)
	r, err := e.svc.Rebase(e.ctx, a, core.RebaseRequest{DraftID: id, ExpectedRev: rev})
	must(t, err)
	if len(r.AutoMerged) != 1 || r.AutoMerged[0].Strategy != core.StrategyJSON || r.State != core.DraftOpen {
		t.Fatalf("rebase %+v", r)
	}
	f := e.read(a, "draft/"+id, p)
	want := map[string]any{"name": "renamed", "owner": "a", "scopes": []any{
		map[string]any{"id": "s1", "level": 1.0}, map[string]any{"id": "s2", "level": 5.0}}}
	if got := decodeJSON(t, f.Content); !reflect.DeepEqual(got, want) {
		t.Fatalf("rebased\n%s", f.Content)
	}
}

// A merger without Merge3ArrayKeys still gets json paths through Merge3.
func TestJSONMergePlainMerger(t *testing.T) {
	e := newEnv(t) // testMerger: no Merge3ArrayKeys; built-in config parser
	e.repo("kb")
	a := e.agent("/kb/")
	e.commit(a, put("/kb/.hum/merge.yaml", "rules:\n  - paths: [\"*.json\"]\n    strategy: json\n"))
	p := "/kb/log.json"
	base := "[1,\n"
	e.commit(a, put(p, base))
	_, id, rev := e.twoDrafts(a, p, base, base+"2,\n", base+"3,\n")
	m, err := e.svc.Merge(e.ctx, a, core.MergeRequest{DraftID: id, Rev: rev})
	must(t, err)
	if len(m.AutoMerged) != 1 || m.AutoMerged[0].Strategy != core.StrategyJSON {
		t.Fatalf("auto merged %+v", m.AutoMerged)
	}
	if got := string(e.read(a, "", p).Content); got != "[1,\n2,\n3,\n" {
		t.Fatalf("merged %q", got)
	}
}

// options that do not decode are ignored with a warning: the rule runs json
// without array_keys and merges on the server keep working.
func TestJSONMergeBadOptionsIgnored(t *testing.T) {
	e, a := jsonEnv(t)
	// Valid jsonb, but not the shape OptionsJSON writes.
	if _, err := e.pool.Exec(e.ctx, `UPDATE merge_rules SET options = '{"array_keys": ["scopes"]}'::jsonb WHERE repo_id = 1 AND pattern = 'topics/*/owners.json'`); err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	rules, err := e.svc.rulesFor(e.ctx, e.pool)
	must(t, err)
	if r := rules[1]; len(r) != 2 || r[0].Pattern != "topics/*/owners.json" || r[0].Strategy != core.StrategyJSON || r[0].arrayKeys != nil {
		t.Fatalf("rulesFor %+v", r)
	}
	if s := logs.String(); !strings.Contains(s, "level=WARN") || !strings.Contains(s, "topics/*/owners.json") {
		t.Fatalf("want a warning naming the rule, got %q", s)
	}

	p := "/kb/topics/t1/owners.json"
	e.commit(a, put(p, ownersBase))
	// Different keys still merge with strategy json.
	target := strings.Replace(ownersBase, `"name": "x"`, `"name": "renamed"`, 1)
	draft := strings.Replace(ownersBase, `"owner": "a"`, `"owner": "b"`, 1)
	_, id, rev := e.twoDrafts(a, p, ownersBase, target, draft)
	m, err := e.svc.Merge(e.ctx, a, core.MergeRequest{DraftID: id, Rev: rev})
	must(t, err)
	if len(m.AutoMerged) != 1 || m.AutoMerged[0].Strategy != core.StrategyJSON {
		t.Fatalf("auto merged %+v", m.AutoMerged)
	}
	// Without array_keys the scopes array is one value: changes to different
	// elements conflict instead of merging by id.
	base2 := string(e.read(a, "", p).Content)
	t2 := strings.Replace(base2, `{"id": "s1", "level": 1}`, `{"id": "s1", "level": 2}`, 1)
	d2 := strings.Replace(base2, `{"id": "s2", "level": 1}`, `{"id": "s2", "level": 3}`, 1)
	if t2 == base2 || d2 == base2 {
		t.Fatalf("test edits did not apply to\n%s", base2)
	}
	_, id2, rev2 := e.twoDrafts(a, p, base2, t2, d2)
	_, err = e.svc.Merge(e.ctx, a, core.MergeRequest{DraftID: id2, Rev: rev2})
	ce := wantCode(t, err, apierr.MergeConflict)
	if cs := ce.Details.(*core.ConflictDetails).Conflicts; len(cs) != 1 || cs[0].Path != p || cs[0].Strategy != core.StrategyJSON {
		t.Fatalf("conflicts %+v", cs)
	}
}

// An import snapshot recompiles .hum/merge.yaml like a merge, options
// included: merge_rules.options carries array_keys and merges use them.
func TestJSONImportSnapshotOptions(t *testing.T) {
	e := newEnv(t)
	e.svc.merger = merge.Merger{}
	e.svc.parser = merge.ConfigParser{}
	e.importChain()
	cfg := "rules:\n" +
		"  - paths: [\"topics/*/owners.json\"]\n" +
		"    strategy: json\n" +
		"    array_keys: { scopes: id }\n" +
		"  - paths: [\"plain/*.json\"]\n" +
		"    strategy: json\n"
	p := "/kb/topics/t1/owners.json"
	_, err := e.svc.AppendImported(e.ctx, e.admin, e.imported("c4", []string{"c3"},
		addFile("/kb/.hum/merge.yaml", e.blob(cfg), core.ModeFile),
		addFile(p, e.blob(ownersBase), core.ModeFile)))
	must(t, err)
	snap, err := e.svc.SnapshotToMain(e.ctx, e.admin, "kb", fakeSHA("c4"), core.ImportSource{})
	must(t, err)

	var opts []byte
	var src int64
	must(t, e.pool.QueryRow(e.ctx, `SELECT options, source_seq FROM merge_rules WHERE repo_id = 1 AND ord = 1`).Scan(&opts, &src))
	var o map[string]any
	must(t, json.Unmarshal(opts, &o))
	if !reflect.DeepEqual(o, map[string]any{"array_keys": map[string]any{"scopes": "id"}}) || src != snap.Seq {
		t.Fatalf("options %s source_seq %d, snapshot %d", opts, src, snap.Seq)
	}
	var plain []byte
	must(t, e.pool.QueryRow(e.ctx, `SELECT options FROM merge_rules WHERE repo_id = 1 AND ord = 2`).Scan(&plain))
	if plain != nil {
		t.Fatalf("plain rule options %s, want NULL", plain)
	}
	rules, err := e.svc.rulesFor(e.ctx, e.pool)
	must(t, err)
	if r := rules[1]; len(r) != 2 || !reflect.DeepEqual(r[0].arrayKeys, map[string]string{"scopes": "id"}) || r[1].arrayKeys != nil {
		t.Fatalf("rulesFor %+v", r)
	}

	// The keys reach the merge: changes to different elements merge by id.
	a := e.agent("/kb/")
	target := strings.Replace(ownersBase, `{"id": "s1", "level": 1}`, `{"id": "s1", "level": 2}`, 1)
	draft := strings.Replace(ownersBase, `{"id": "s2", "level": 1}`, `{"id": "s2", "level": 3}`, 1)
	_, id, rev := e.twoDrafts(a, p, ownersBase, target, draft)
	m, err := e.svc.Merge(e.ctx, a, core.MergeRequest{DraftID: id, Rev: rev})
	must(t, err)
	if len(m.AutoMerged) != 1 || m.AutoMerged[0].Strategy != core.StrategyJSON {
		t.Fatalf("auto merged %+v", m.AutoMerged)
	}
	want := map[string]any{"name": "x", "owner": "a", "scopes": []any{
		map[string]any{"id": "s1", "level": 2.0}, map[string]any{"id": "s2", "level": 3.0}}}
	if got := decodeJSON(t, e.read(a, "", p).Content); !reflect.DeepEqual(got, want) {
		t.Fatalf("merged %v", got)
	}
}
