package api_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"reflect"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/airingursb/hum/internal/core"
	"github.com/airingursb/hum/internal/testserver"
)

// The 410 bodies R3's core produces, through R7's mapping, on a real humd
// (review of #161): content a closed draft's revision names, reclaimed by
// retention, has no pruned range, so its details are exactly path and
// version (openapi VersionPrunedDetails, required: [path, version]), with no
// empty pruned or oldest_kept; a draft write on a base where the path is
// pruned is a range on main and carries it whole, with version the draft's
// main base (D50).
func TestVersionPrunedWireFromCore(t *testing.T) {
	dsn := os.Getenv("HUM_TEST_PG_DSN")
	if dsn == "" {
		t.Skip("HUM_TEST_PG_DSN not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	srv, err := testserver.Start(ctx, testserver.Options{DSN: dsn, JobPoll: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	c, a := srv.Core, srv.Admin
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	_, err = c.CreateRepo(ctx, a, core.CreateRepoRequest{Name: "kb"})
	must(err)
	sum := func(s string) core.Hash { return sha256.Sum256([]byte(s)) }
	put := func(p, s string) core.Change { return core.Change{Path: p, Op: core.OpAdd, Content: []byte(s)} }
	modify := func(p, from, to string) core.Change {
		b := sum(from)
		return core.Change{Path: p, Op: core.OpModify, BaseBlob: &b, Content: []byte(to)}
	}
	commit := func(ch ...core.Change) int64 {
		t.Helper()
		d, err := c.OpenDraft(ctx, a, core.OpenDraftRequest{Title: "commit"})
		must(err)
		w, err := c.WriteChanges(ctx, a, core.WriteChangesRequest{DraftID: d.Draft.ID, Changes: ch})
		must(err)
		m, err := c.Merge(ctx, a, core.MergeRequest{DraftID: d.Draft.ID, Rev: w.Rev})
		must(err)
		return m.Seq
	}
	do := func(method, path, idem string, body any) (int, map[string]any) {
		t.Helper()
		var rd io.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rd = bytes.NewReader(b)
		}
		req, _ := http.NewRequestWithContext(ctx, method, srv.URL+"/api/v1"+path, rd)
		req.Header.Set("Authorization", "Bearer "+srv.AdminKey)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if idem != "" {
			req.Header.Set("Idempotency-Key", idem)
		}
		resp, err := http.DefaultClient.Do(req)
		must(err)
		defer resp.Body.Close()
		var out map[string]any
		must(json.NewDecoder(resp.Body).Decode(&out))
		return resp.StatusCode, out
	}
	keys := func(m map[string]any) []string {
		var out []string
		for k := range m {
			out = append(out, k)
		}
		slices.Sort(out)
		return out
	}
	// details of a 410 body, checked for the code
	gone := func(status int, body map[string]any) map[string]any {
		t.Helper()
		e, _ := body["error"].(map[string]any)
		if status != http.StatusGone || e == nil || e["code"] != "VERSION_PRUNED" {
			t.Fatalf("status %d body %v, want 410 VERSION_PRUNED", status, body)
		}
		d, _ := e["details"].(map[string]any)
		return d
	}

	// A closed draft's r1 content, reclaimed (Q2, G9).
	d, err := c.OpenDraft(ctx, a, core.OpenDraftRequest{Title: "tmp"})
	must(err)
	_, err = c.WriteChanges(ctx, a, core.WriteChangesRequest{DraftID: d.Draft.ID, Changes: []core.Change{put("/kb/x.md", "first draft\n")}})
	must(err)
	w, err := c.WriteChanges(ctx, a, core.WriteChangesRequest{DraftID: d.Draft.ID, ExpectedRev: 1, Changes: []core.Change{modify("/kb/x.md", "first draft\n", "final\n")}})
	must(err)
	_, err = c.Merge(ctx, a, core.MergeRequest{DraftID: d.Draft.ID, Rev: w.Rev})
	must(err)
	h := sum("first draft\n")
	_, err = srv.Pool.Exec(ctx, `UPDATE blobs SET reclaim_after = now(), reclaimed_at = now() WHERE sha256 = $1`, h[:])
	must(err)
	r1 := "draft/" + d.Draft.ID + "@r1"
	want := map[string]any{"path": "/kb/x.md", "version": r1}

	if det := gone(do("GET", "/files?path=/kb/x.md&ref="+r1, "", nil)); !reflect.DeepEqual(det, want) {
		t.Fatalf("GET /files details %v, want exactly %v", det, want)
	}
	status, body := do("POST", "/files:batchGet", "", map[string]any{"ref": r1, "files": []map[string]any{{"path": "/kb/x.md"}}})
	files, _ := body["files"].([]any)
	if status != http.StatusOK || len(files) != 1 {
		t.Fatalf("batchGet %d %v", status, body)
	}
	if p, _ := files[0].(map[string]any)["pruned"].(map[string]any); !reflect.DeepEqual(p, want) {
		t.Fatalf("batchGet pruned %v, want exactly %v", p, want)
	}
	d2, err := c.OpenDraft(ctx, a, core.OpenDraftRequest{Title: "copy"})
	must(err)
	det := gone(do("POST", "/drafts/"+d2.Draft.ID+"/changes", "copy-1", map[string]any{"expected_rev": 0, "changes": []map[string]any{
		{"path": "/kb/y.md", "op": "add", "copy_from": map[string]any{"path": "/kb/x.md", "version": r1}}}}))
	if !reflect.DeepEqual(det, want) {
		t.Fatalf("copy_from details %v, want exactly %v", det, want)
	}

	// A draft opened on a base where the path is pruned on main: the range,
	// the oldest kept version and the rule are all there.
	ruleSeq := commit(put("/kb/.hum/merge.yaml", "retention:\n  - paths: [\"state/**\"]\n    keep_versions: 1\n"))
	s1 := commit(put("/kb/state/a.json", "v1\n"))
	s2 := commit(modify("/kb/state/a.json", "v1\n", "v2\n"))
	commit(modify("/kb/state/a.json", "v2\n", "v3\n"))
	var id int64
	must(srv.Pool.QueryRow(ctx, `SELECT path_id FROM paths WHERE path = '/kb/state/a.json' AND NOT is_dir`).Scan(&id))
	_, err = srv.Pool.Exec(ctx, `DELETE FROM path_versions WHERE ref_id = 1 AND path_id = $1 AND from_seq >= $2 AND to_seq <= $3`, id, s1, s2)
	must(err)
	_, err = srv.Pool.Exec(ctx, `INSERT INTO pruned_ranges (ref_id, path_id, from_seq, to_seq, parent_id, name_fold, change_count, first_at, last_at, rule_set_seq, pruned_at)
	  SELECT 1, p.path_id, $2, $3, p.parent_id, p.name_fold, 1, now(), now(), $4, now() FROM paths p WHERE p.path_id = $1`, id, s1, s2, ruleSeq)
	must(err)
	at := func(s int64) string { return "main@" + strconv.FormatInt(s, 10) }
	d3, err := c.OpenDraft(ctx, a, core.OpenDraftRequest{Title: "old", Base: at(s1)})
	must(err)
	det = gone(do("POST", "/drafts/"+d3.Draft.ID+"/changes", "base-1", map[string]any{"expected_rev": 0, "changes": []map[string]any{
		{"path": "/kb/state/a.json", "op": "add", "content_b64": "bmV3Cg=="}}}))
	if got := keys(det); !slices.Equal(got, []string{"oldest_kept", "path", "pruned", "rule", "version"}) {
		t.Fatalf("pruned base details %v", det)
	}
	pr, _ := det["pruned"].(map[string]any)
	// version is the main version the draft is based on, not draft/<id>@r0
	// (D50): version, pruned and oldest_kept all name versions on main
	if det["path"] != "/kb/state/a.json" || det["version"] != at(s1) || det["oldest_kept"] != at(s2) ||
		pr["from"] != at(s1) || pr["to"] != at(s2) || pr["changes"] != float64(1) {
		t.Fatalf("pruned base details %v", det)
	}
	// the same details as reading main at the draft's base
	if main := gone(do("GET", "/files?path=/kb/state/a.json&ref="+at(s1), "", nil)); !reflect.DeepEqual(det, main) {
		t.Fatalf("draft base details %v, want the main read's %v", det, main)
	}
}
