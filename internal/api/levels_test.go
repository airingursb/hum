package api

import (
	"bytes"
	"encoding/json"
	"fmt"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

func TestListLevels(t *testing.T) {
	spec := loadSpec(t)
	h := newHarness(t)
	h.core.levels = func() core.LevelConfig {
		return core.LevelConfig{
			// Out of order on purpose: the reply is sorted by id.
			Levels: []core.LevelDef{
				{ID: 5, Name: "secret", Conceal: true, ConstantTimeArchive: true},
				{ID: 0, Name: "public"},
				{ID: 2, Name: "internal"},
			},
			Default:    2,
			KeyDefault: 0,
		}
	}
	// Any key with read may list the levels, whatever its paths.
	r := h.do("GET", "/api/v1/levels", secretReadOnly, "", nil)
	if r.status != 200 {
		t.Fatalf("levels: %d %s", r.status, r.body)
	}
	m := r.json(t)
	checkShape(t, spec, specSchema(t, spec, "LevelList"), any(m), "LevelList")
	if keys := sortedKeys(m); !reflect.DeepEqual(keys, []string{"default", "key_default", "levels"}) {
		t.Errorf("keys %v", keys)
	}
	if m["default"] != float64(2) || m["key_default"] != float64(0) {
		t.Errorf("default/key_default: %s", r.body)
	}
	levels := m["levels"].([]any)
	want := []map[string]any{
		{"id": float64(0), "name": "public", "conceal": false},
		{"id": float64(2), "name": "internal", "conceal": false},
		{"id": float64(5), "name": "secret", "conceal": true},
	}
	if len(levels) != len(want) {
		t.Fatalf("levels: %s", r.body)
	}
	for i, w := range want {
		// Only id, name and conceal: constant_time_archive is not shown.
		if got := levels[i].(map[string]any); !reflect.DeepEqual(got, w) {
			t.Errorf("levels[%d] = %v, want %v", i, got, w)
		}
	}

	// The default config renders exactly as the openapi example.
	h.core.levels = nil
	r = h.do("GET", "/api/v1/levels", secretWriter, "", nil)
	const example = `{"levels":[{"id":0,"name":"public","conceal":false},{"id":1,"name":"internal","conceal":false},` +
		`{"id":2,"name":"restricted","conceal":true}],"default":1,"key_default":1}`
	if got := string(bytes.TrimSpace(r.body)); r.status != 200 || got != example {
		t.Errorf("default config: %d %s", r.status, got)
	}

	// An empty config still sends levels as an array, not null.
	h.core.levels = func() core.LevelConfig { return core.LevelConfig{} }
	r = h.do("GET", "/api/v1/levels", secretReadOnly, "", nil)
	if l, ok := r.json(t)["levels"].([]any); r.status != 200 || !ok || len(l) != 0 {
		t.Errorf("empty config: %d %s", r.status, r.body)
	}

	calls := h.core.count("Levels")
	h.do("GET", "/api/v1/levels", secretNoRead, "", nil).errObj(t, 403, apierr.OpForbidden)
	h.do("GET", "/api/v1/levels", "", "", nil).errObj(t, 401, apierr.Unauthenticated)
	h.do("GET", "/api/v1/levels", secretExpired, "", nil).errObj(t, 401, apierr.KeyExpired)
	if h.core.count("Levels") != calls {
		t.Fatal("rejected requests reached the core")
	}
}

// GET /admin/reclassifications passes the query to core.ListReclassify and
// renders ReclassifyJob; the cursor goes both ways untouched.
func TestListReclassifications(t *testing.T) {
	spec := loadSpec(t)
	h := newHarness(t)
	fin := t0.Add(time.Minute)
	var got []core.ListReclassifyRequest
	h.core.listReclass = func(c core.Caller, req core.ListReclassifyRequest) (core.ReclassifyPage, error) {
		got = append(got, req)
		if c.KeyID != callers[secretAdmin].KeyID {
			t.Errorf("caller %s", c.KeyID)
		}
		return core.ReclassifyPage{NextCursor: "opaque/+cursor==", Jobs: []core.ReclassifyJob{
			{JobID: "j_01JFR3ZB8W1V2Q6X7Y8Z9A0B1C", Prefix: "/kb/secret/", From: 1, To: 2, SourceSeq: 12, State: core.ReclassifyRunning,
				Copied: 3, CreatedAt: t0},
			{JobID: "j_01JFR3ZB8W1V2Q6X7Y8Z9A0B0B", Prefix: "/kb/pub/", From: 1, To: 0, SourceSeq: 9, State: core.ReclassifyDone,
				Copied: 0, Skipped: 7, CreatedAt: t0, FinishedAt: &fin},
			{JobID: "j_01JFR3ZB8W1V2Q6X7Y8Z9A0A9A", Prefix: "/kb/x/", From: 2, To: 1, SourceSeq: 5, State: core.ReclassifyFailed,
				LastError: "object store unavailable", CreatedAt: t0, FinishedAt: &fin},
		}}, nil
	}
	r := h.do("GET", "/api/v1/admin/reclassifications?prefix=/kb/&state=running&cursor=opaque/%2Bc%3D%3D&limit=3", secretAdmin, "", nil)
	if r.status != 200 {
		t.Fatalf("list: %d %s", r.status, r.body)
	}
	want := core.ListReclassifyRequest{Prefix: "/kb/", State: core.ReclassifyRunning, Page: core.Page{Cursor: "opaque/+c==", Limit: 3}}
	if len(got) != 1 || got[0] != want {
		t.Fatalf("core got %+v, want %+v", got, want)
	}
	m := r.json(t)
	checkShape(t, spec, specSchema(t, spec, "ReclassifyList"), any(m), "ReclassifyList")
	const wantBody = `{"jobs":[` +
		`{"job_id":"j_01JFR3ZB8W1V2Q6X7Y8Z9A0B1C","prefix":"/kb/secret/","from":1,"to":2,"source_seq":12,"state":"running","copied":3,"skipped":0,"last_error":null,"created_at":"2026-12-19T10:00:00Z","finished_at":null},` +
		`{"job_id":"j_01JFR3ZB8W1V2Q6X7Y8Z9A0B0B","prefix":"/kb/pub/","from":1,"to":0,"source_seq":9,"state":"done","copied":0,"skipped":7,"last_error":null,"created_at":"2026-12-19T10:00:00Z","finished_at":"2026-12-19T10:01:00Z"},` +
		`{"job_id":"j_01JFR3ZB8W1V2Q6X7Y8Z9A0A9A","prefix":"/kb/x/","from":2,"to":1,"source_seq":5,"state":"failed","copied":0,"skipped":0,"last_error":"object store unavailable","created_at":"2026-12-19T10:00:00Z","finished_at":"2026-12-19T10:01:00Z"}` +
		`],"next_cursor":"opaque/+cursor=="}`
	if b := string(bytes.TrimSpace(r.body)); b != wantBody {
		t.Errorf("body\n got %s\nwant %s", b, wantBody)
	}

	// No filters: zero values reach core; an empty page is jobs:[] and a
	// null cursor.
	h.core.listReclass = func(c core.Caller, req core.ListReclassifyRequest) (core.ReclassifyPage, error) {
		got = append(got, req)
		return core.ReclassifyPage{}, nil
	}
	r = h.do("GET", "/api/v1/admin/reclassifications", secretAdmin, "", nil)
	if b := string(bytes.TrimSpace(r.body)); r.status != 200 || b != `{"jobs":[],"next_cursor":null}` {
		t.Fatalf("empty: %d %s", r.status, b)
	}
	if w := (core.ListReclassifyRequest{Page: core.Page{Limit: core.DefaultPageLimit}}); got[1] != w {
		t.Fatalf("no filters: %+v", got[1])
	}
	for _, st := range []string{"pending", "running", "done", "superseded", "failed"} {
		if h.do("GET", "/api/v1/admin/reclassifications?state="+st, secretAdmin, "", nil).status != 200 {
			t.Errorf("state=%s rejected", st)
		}
	}

	// Core errors pass through (a bad cursor is core's to judge).
	h.core.listReclass = func(core.Caller, core.ListReclassifyRequest) (core.ReclassifyPage, error) {
		return core.ReclassifyPage{}, &core.Error{Code: apierr.InvalidArgument, Message: "bad cursor"}
	}
	if e := h.do("GET", "/api/v1/admin/reclassifications?cursor=zz", secretAdmin, "", nil).errObj(t, 400, apierr.InvalidArgument); e["message"] != "bad cursor" {
		t.Errorf("core error: %v", e)
	}

	// Bad queries and keys without admin never reach core.
	calls := h.core.count("ListReclassify")
	for _, q := range []string{"state=RUNNING", "state=3", "state=", "prefix=kb/", "prefix=/kb", "prefix=/kb/a.md",
		"prefix=/" + strings.Repeat("a/", 2048), "limit=0", "limit=1001", "limit=x"} {
		if q == "state=" {
			continue // empty = any state
		}
		h.do("GET", "/api/v1/admin/reclassifications?"+q, secretAdmin, "", nil).errObj(t, 400, apierr.InvalidArgument)
	}
	h.do("GET", "/api/v1/admin/reclassifications", secretWriter, "", nil).errObj(t, 403, apierr.OpForbidden)
	h.do("GET", "/api/v1/admin/reclassifications", secretReadOnly, "", nil).errObj(t, 403, apierr.OpForbidden)
	h.do("GET", "/api/v1/admin/reclassifications", "", "", nil).errObj(t, 401, apierr.Unauthenticated)
	if h.core.count("ListReclassify") != calls {
		t.Fatal("rejected requests reached core")
	}
}

// reclassifyStates is exactly the openapi ReclassifyState enum.
func TestReclassifyStatesMatchOpenAPI(t *testing.T) {
	spec := loadSpec(t)
	want := specEnum(t, spec, "ReclassifyState")
	var got []string
	for _, e := range reclassifyStates {
		got = append(got, e.n)
		if s, err := parseReclassifyState(e.n); err != nil || s != e.s || reclassifyStateStr(e.s) != e.n {
			t.Errorf("%s does not round-trip", e.n)
		}
	}
	if !slices.Equal(got, want) {
		t.Errorf("states %v, openapi %v", got, want)
	}
}

// Every PATH_FORBIDDEN shape core can produce (D43, Q8 option A: no new
// code), rendered with need_level/path_level exactly when core set them.
func TestPathForbiddenLevelDetails(t *testing.T) {
	spec := loadSpec(t)
	keyPaths := []string{"/kb/"}
	keyOps := []core.Op{core.OpRead, core.OpIssue}
	cases := []struct {
		name       string
		det        core.PathForbiddenDetails
		wantDetail string // JSON of details
	}{
		{"read, level without conceal", core.PathForbiddenDetails{Path: "/kb/int/b.md", Need: core.OpRead, KeyID: "k_01JFR3ZB8W1V2Q6X7Y8Z9A0B1C", KeyPaths: keyPaths, KeyOps: keyOps,
			NeedLevel: lvl(1), PathLevel: lvl(1)},
			`{"path":"/kb/int/b.md","need":"read","key_id":"k_01JFR3ZB8W1V2Q6X7Y8Z9A0B1C","key_paths":["/kb/"],"key_ops":["read","issue"],"need_level":1,"path_level":1}`},
		{"write, level without conceal", core.PathForbiddenDetails{Path: "/kb/int/b.md", Need: core.OpWrite, KeyID: "k_01JFR3ZB8W1V2Q6X7Y8Z9A0B1C", KeyPaths: keyPaths, KeyOps: keyOps,
			NeedLevel: lvl(3), PathLevel: lvl(3)},
			`{"path":"/kb/int/b.md","need":"write","key_id":"k_01JFR3ZB8W1V2Q6X7Y8Z9A0B1C","key_paths":["/kb/"],"key_ops":["read","issue"],"need_level":3,"path_level":3}`},
		{"write on a concealed level: no levels", core.PathForbiddenDetails{Path: "/kb/secret/s.md", Need: core.OpWrite, KeyID: "k_01JFR3ZB8W1V2Q6X7Y8Z9A0B1C", KeyPaths: keyPaths, KeyOps: keyOps},
			`{"path":"/kb/secret/s.md","need":"write","key_id":"k_01JFR3ZB8W1V2Q6X7Y8Z9A0B1C","key_paths":["/kb/"],"key_ops":["read","issue"]}`},
		{"agent condition: no levels", core.PathForbiddenDetails{Path: "/kb/agent/x.md", Need: core.OpRead, KeyID: "k_01JFR3ZB8W1V2Q6X7Y8Z9A0B1C", KeyPaths: keyPaths, KeyOps: keyOps},
			`{"path":"/kb/agent/x.md","need":"read","key_id":"k_01JFR3ZB8W1V2Q6X7Y8Z9A0B1C","key_paths":["/kb/"],"key_ops":["read","issue"]}`},
		{"paths do not cover: no levels", core.PathForbiddenDetails{Path: "/ops/a.md", Need: core.OpRead, KeyID: "k_01JFR3ZB8W1V2Q6X7Y8Z9A0B1C", KeyPaths: keyPaths, KeyOps: keyOps},
			`{"path":"/ops/a.md","need":"read","key_id":"k_01JFR3ZB8W1V2Q6X7Y8Z9A0B1C","key_paths":["/kb/"],"key_ops":["read","issue"]}`},
		{"issuing above the caller: need_level only", core.PathForbiddenDetails{Need: core.OpIssue, KeyID: "k_01JFR3ZB8W1V2Q6X7Y8Z9A0B1C", KeyPaths: keyPaths, KeyOps: keyOps,
			NeedLevel: lvl(2)},
			`{"need":"issue","key_id":"k_01JFR3ZB8W1V2Q6X7Y8Z9A0B1C","key_paths":["/kb/"],"key_ops":["read","issue"],"need_level":2}`},
		{"level 0 is sent, not dropped", core.PathForbiddenDetails{Path: "/kb/a.md", Need: core.OpRead, KeyID: "k_01JFR3ZB8W1V2Q6X7Y8Z9A0B1C", KeyPaths: keyPaths, KeyOps: keyOps,
			NeedLevel: lvl(0), PathLevel: lvl(0)},
			`{"path":"/kb/a.md","need":"read","key_id":"k_01JFR3ZB8W1V2Q6X7Y8Z9A0B1C","key_paths":["/kb/"],"key_ops":["read","issue"],"need_level":0,"path_level":0}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			det := tc.det
			h.core.readFiles = func(core.Caller, core.ReadFilesRequest) (core.ReadFilesResult, error) {
				return core.ReadFilesResult{}, &core.Error{Code: apierr.PathForbidden, Message: "no", Details: &det}
			}
			e := h.do("GET", "/api/v1/files?path=/kb/int/b.md", secretAdmin, "", nil).errObj(t, 403, apierr.PathForbidden)
			checkShape(t, spec, specSchema(t, spec, "PathForbiddenDetails"), e["details"], "PathForbiddenDetails")
			b, err := json.Marshal(e["details"])
			if err != nil {
				t.Fatal(err)
			}
			if !jsonEqual(t, b, []byte(tc.wantDetail)) {
				t.Errorf("details\n got %s\nwant %s", b, tc.wantDetail)
			}
		})
	}
}

// A path on a concealed level answers exactly like a missing one. Core
// gives both as exists:false (pgcore ReadFiles); GET /files turns that into
// 404 NOT_FOUND without details, batch reads keep exists:false, and the
// HTTP layer adds nothing of its own (no level on a missing file).
func TestConcealedReadsLikeMissing(t *testing.T) {
	h := newHarness(t)
	h.core.readFiles = func(c core.Caller, req core.ReadFilesRequest) (core.ReadFilesResult, error) {
		res := core.ReadFilesResult{Version: core.ResolvedVersion{Kind: core.VersionRefHead, Ref: "main", Seq: 9}}
		for _, f := range req.Files {
			switch f.Path {
			case "/kb/secret/s.md":
				// Even if core left the level of a concealed file in the
				// result, the reply must not show it.
				res.Files = append(res.Files, core.FileResult{Path: f.Path, Exists: false, Level: 2})
			case "/kb/secret/x.md":
				res.Files = append(res.Files, core.FileResult{Path: f.Path, Exists: false})
			default:
				res.Files = append(res.Files, core.FileResult{Path: f.Path, Exists: true, Blob: hashOf(1), Mode: core.ModeFile, Size: 2,
					IsText: true, TotalLines: 1, Content: []byte("a\n"), Level: 1})
			}
		}
		return res, nil
	}
	a := h.do("GET", "/api/v1/files?path=/kb/secret/s.md", secretAdmin, "", nil)
	b := h.do("GET", "/api/v1/files?path=/kb/secret/x.md", secretAdmin, "", nil)
	e := a.errObj(t, 404, apierr.NotFound)
	if e["message"] != "/kb/secret/s.md does not exist at main@9" || len(e["details"].(map[string]any)) != 0 {
		t.Errorf("404: %s", a.body)
	}
	if a.header.Get("X-Hum-Seq") != "" {
		t.Errorf("404 carries X-Hum-Seq %q", a.header.Get("X-Hum-Seq"))
	}
	x := withoutRequestID(t, a.body)
	y := strings.ReplaceAll(withoutRequestID(t, b.body), "/kb/secret/x.md", "/kb/secret/s.md")
	if a.status != b.status || x != y {
		t.Errorf("concealed and missing differ:\n%s\n%s", x, y)
	}
	// Core errors (a concealed path in history, a missing version) pass
	// through unchanged.
	h.core.readFiles = func(core.Caller, core.ReadFilesRequest) (core.ReadFilesResult, error) {
		return core.ReadFilesResult{}, &core.Error{Code: apierr.NotFound, Message: "version main@99 not found"}
	}
	if e := h.do("GET", "/api/v1/files?path=/kb/a.md&ref=main@99", secretAdmin, "", nil).errObj(t, 404, apierr.NotFound); e["message"] != "version main@99 not found" {
		t.Errorf("core 404: %v", e)
	}
	h.core.readFiles = func(c core.Caller, req core.ReadFilesRequest) (core.ReadFilesResult, error) {
		res := core.ReadFilesResult{Version: core.ResolvedVersion{Kind: core.VersionRefHead, Ref: "main", Seq: 9}}
		for _, f := range req.Files {
			switch f.Path {
			case "/kb/secret/s.md":
				res.Files = append(res.Files, core.FileResult{Path: f.Path, Exists: false, Level: 2})
			case "/kb/missing.md":
				res.Files = append(res.Files, core.FileResult{Path: f.Path, Exists: false})
			default:
				res.Files = append(res.Files, core.FileResult{Path: f.Path, Exists: true, Blob: hashOf(1), Mode: core.ModeFile, Size: 2,
					IsText: true, TotalLines: 1, Content: []byte("a\n"), Level: 1})
			}
		}
		return res, nil
	}

	r := h.do("POST", "/api/v1/files:batchGet", secretAdmin, "", map[string]any{"files": []map[string]string{
		{"path": "/kb/secret/s.md"}, {"path": "/kb/missing.md"}, {"path": "/kb/a.md"}}})
	if r.status != 200 {
		t.Fatalf("batch: %d %s", r.status, r.body)
	}
	var batch struct {
		Files []json.RawMessage `json:"files"`
	}
	if err := json.Unmarshal(r.body, &batch); err != nil {
		t.Fatal(err)
	}
	if got := string(batch.Files[0]); got != `{"path":"/kb/secret/s.md","exists":false}` {
		t.Errorf("concealed item %s", got)
	}
	if got := string(batch.Files[1]); got != `{"path":"/kb/missing.md","exists":false}` {
		t.Errorf("missing item %s", got)
	}
	var f map[string]any
	_ = json.Unmarshal(batch.Files[2], &f)
	if f["level"] != float64(1) {
		t.Errorf("readable item has no level: %s", batch.Files[2])
	}
}

// GET /files carries the file's current level; a file whose version was
// pruned still has one (it exists).
func TestReadFileLevel(t *testing.T) {
	spec := loadSpec(t)
	h := newHarness(t)
	var level core.Level
	h.core.readFiles = func(c core.Caller, req core.ReadFilesRequest) (core.ReadFilesResult, error) {
		return core.ReadFilesResult{Version: core.ResolvedVersion{Kind: core.VersionRefHead, Ref: "main", Seq: 9}, Files: []core.FileResult{{
			Path: req.Files[0].Path, Exists: true, Blob: hashOf(1), Mode: core.ModeFile, Size: 2, IsText: true, TotalLines: 1,
			Content: []byte("a\n"), Level: level}}}, nil
	}
	for _, l := range []core.Level{0, 1, 2, 7} {
		level = l
		r := h.do("GET", "/api/v1/files?path=/kb/a.md", secretAdmin, "", nil)
		m := r.json(t)
		if r.status != 200 || m["level"] != float64(l) {
			t.Errorf("level %d: %d %s", l, r.status, r.body)
		}
		// FileResponse is allOf FileResult + ref/seq/draft_rev/active_changes.
		for _, k := range []string{"ref", "seq", "draft_rev", "active_changes"} {
			delete(m, k)
		}
		checkShape(t, spec, specSchema(t, spec, "FileResult"), any(m), "FileResult")
	}
	pr := toFileResult(core.FileResult{Path: "/kb/x", Exists: true, Level: 2, Pruned: &core.VersionPrunedDetails{Path: "/kb/x"}}, false)
	if pr.Level == nil || *pr.Level != 2 {
		t.Errorf("pruned file level %v", pr.Level)
	}
}

// Nested tree entries carry their level too.
func TestTreeEntryLevels(t *testing.T) {
	out := jsonOf(t, toTreeEntries([]core.TreeEntry{{Name: "secret", Type: core.EntryDir, Level: 2, Children: []core.TreeEntry{
		{Name: "s.md", Type: core.EntryFile, Mode: core.ModeFile, Blob: hashOf(1), Size: 2, Level: 2}}}}))
	spec := loadSpec(t)
	for i, e := range out.([]any) {
		checkShape(t, spec, specSchema(t, spec, "TreeEntry"), e, fmt.Sprintf("entries[%d]", i))
	}
	dir := out.([]any)[0].(map[string]any)
	if dir["level"] != float64(2) || dir["children"].([]any)[0].(map[string]any)["level"] != float64(2) {
		t.Errorf("levels: %v", dir)
	}
}

// POST /keys: max_level is a Level id; the HTTP layer checks the range and
// passes it on, core decides against the caller and the config.
func TestIssueKeyMaxLevel(t *testing.T) {
	spec := loadSpec(t)
	h := newHarness(t)
	var got []*core.Level
	h.core.issueKey = func(c core.Caller, req core.IssueKeyRequest) (core.IssuedKey, error) {
		got = append(got, req.MaxLevel)
		ml := core.Level(1)
		if req.MaxLevel != nil {
			ml = *req.MaxLevel
		}
		if ml > 2 {
			return core.IssuedKey{}, &core.Error{Code: apierr.PathForbidden, Message: "max_level above the caller's",
				Details: &core.PathForbiddenDetails{Need: core.OpIssue, KeyID: c.KeyID, KeyPaths: c.Paths, KeyOps: c.Ops, NeedLevel: &ml}}
		}
		return core.IssuedKey{Secret: "hum_" + strings.Repeat("Z", 42) + "A", Info: core.KeyInfo{KeyID: "k_01JFR3ZB8W1V2Q6X7Y8Z9A0B9Z",
			Kind: req.Kind, Principal: c.Principal, Paths: req.Paths, Ops: req.Ops, MaxLevel: ml, CreatedAt: t0}}, nil
	}
	body := func(extra string) string {
		return `{"kind":"service","paths":["/hum/"],"ops":["read"]` + extra + `}`
	}
	n := 0
	issue := func(extra string) resp {
		n++
		return h.do("POST", "/api/v1/keys", secretAdmin, fmt.Sprintf("idem-max-level-%d", n), body(extra))
	}
	cases := []struct {
		extra string
		want  *core.Level // what core gets
		reply int         // max_level in the reply
	}{
		{"", nil, 1},
		{`,"max_level":null`, nil, 1},
		{`,"max_level":0`, lvl(0), 0},
		{`,"max_level":2`, lvl(2), 2},
	}
	for _, tc := range cases {
		got = nil
		r := issue(tc.extra)
		if r.status != 201 {
			t.Fatalf("%q: %d %s", tc.extra, r.status, r.body)
		}
		if len(got) != 1 || (got[0] == nil) != (tc.want == nil) || (got[0] != nil && *got[0] != *tc.want) {
			t.Errorf("%q: core got %v", tc.extra, got)
		}
		k := r.json(t)["key"].(map[string]any)
		checkShape(t, spec, specSchema(t, spec, "Key"), any(k), "Key")
		if k["max_level"] != float64(tc.reply) {
			t.Errorf("%q: reply max_level %v", tc.extra, k["max_level"])
		}
	}

	// Above the caller's: 403 PATH_FORBIDDEN, need issue, need_level only.
	e := issue(`,"max_level":3`).errObj(t, 403, apierr.PathForbidden)
	d := e["details"].(map[string]any)
	checkShape(t, spec, specSchema(t, spec, "PathForbiddenDetails"), any(d), "PathForbiddenDetails")
	if d["need"] != "issue" || d["need_level"] != float64(3) || d["path_level"] != nil || d["path"] != nil {
		t.Errorf("details %v", d)
	}

	// Not a Level: 400 before core.
	calls := h.core.count("IssueKey")
	for _, extra := range []string{`,"max_level":-1`, `,"max_level":32768`, `,"max_level":"restricted"`, `,"max_level":1.5`, `,"max_level":true`} {
		if e := issue(extra).errObj(t, 400, apierr.InvalidArgument); !strings.Contains(e["message"].(string), "max_level") {
			t.Errorf("%q: message %v", extra, e["message"])
		}
	}
	if h.core.count("IssueKey") != calls {
		t.Fatal("bad max_level reached core")
	}
}

// GET /whoami, GET /keys/{id}, GET /keys and DELETE /keys/{id} all send
// max_level, also when it is 0.
func TestKeyMaxLevelOnReads(t *testing.T) {
	h := newHarness(t)
	r := h.do("GET", "/api/v1/whoami", secretAdmin, "", nil)
	if m := r.json(t); r.status != 200 || m["max_level"] != float64(callers[secretAdmin].MaxLevel) {
		t.Errorf("whoami: %s", r.body)
	}
	r = h.do("GET", "/api/v1/whoami", secretReadOnly, "", nil)
	if m := r.json(t); r.status != 200 || m["max_level"] != float64(0) {
		t.Errorf("whoami level 0: %s", r.body)
	}
	w := jsonOf(t, toKey(core.KeyInfo{KeyID: "k_x", MaxLevel: 5, CreatedAt: t0})).(map[string]any)
	if w["max_level"] != float64(5) {
		t.Errorf("toKey: %v", w)
	}
	l := jsonOf(t, toKeyList(core.KeyPage{Keys: []core.KeyInfo{{KeyID: "k_x", MaxLevel: 2, CreatedAt: t0}}})).(map[string]any)
	if l["keys"].([]any)[0].(map[string]any)["max_level"] != float64(2) {
		t.Errorf("toKeyList: %v", l)
	}
}

// A changeset the key can read none of is the HiddenChangeset placeholder:
// only hidden, ref, seq and created_at, whatever else core left set.
func TestHiddenChangeset(t *testing.T) {
	spec := loadSpec(t)
	h := newHarness(t)
	hidden := true
	h.core.changeset = func(c core.Caller, ref string, seq int64) (core.Changeset, error) {
		nb := hashOf(2)
		return core.Changeset{Hidden: hidden, Ref: ref, Seq: seq, Hash: hashOf(3), ParentHash: hashOf(4), Kind: core.ChangesetNormal,
			Message: "secret plans", By: core.Provenance{Author: "user:alice"}, DraftID: draftID, DraftRev: 2, FileCount: 1,
			Files: []core.ChangesetFile{{Path: "/kb/secret/s.md", Op: core.OpAdd, NewBlob: &nb, NewMode: core.ModeFile}}, CreatedAt: t0}, nil
	}
	r := h.do("GET", "/api/v1/changesets/42", secretReadOnly, "", nil)
	const want = `{"hidden":true,"ref":"main","seq":42,"created_at":"2026-12-19T10:00:00Z"}`
	if b := string(bytes.TrimSpace(r.body)); r.status != 200 || b != want {
		t.Fatalf("hidden: %d %s", r.status, b)
	}
	checkShape(t, spec, specSchema(t, spec, "HiddenChangeset"), any(r.json(t)), "HiddenChangeset")
	r = h.do("GET", "/api/v1/changesets/42?ref=legacy/kb", secretReadOnly, "", nil)
	if m := r.json(t); m["ref"] != "legacy/kb" || m["hidden"] != true || len(m) != 4 {
		t.Fatalf("hidden legacy: %s", r.body)
	}

	// Not hidden: the full Changeset, with no hidden key.
	hidden = false
	r = h.do("GET", "/api/v1/changesets/42", secretReadOnly, "", nil)
	m := r.json(t)
	checkShape(t, spec, specSchema(t, spec, "Changeset"), any(m), "Changeset")
	if _, ok := m["hidden"]; ok || m["message"] != "secret plans" || r.status != 200 {
		t.Fatalf("visible: %s", r.body)
	}
}

func lvl(n int) *core.Level {
	l := core.Level(n)
	return &l
}

// withoutRequestID is an error body with its request_id blanked, so two
// replies can be compared byte for byte.
func withoutRequestID(t *testing.T, body []byte) string {
	t.Helper()
	return requestIDRE.ReplaceAllString(string(body), `"request_id":""`)
}

var requestIDRE = regexp.MustCompile(`"request_id":"[^"]*"`)

func jsonEqual(t *testing.T, a, b []byte) bool {
	t.Helper()
	var x, y any
	if err := json.Unmarshal(a, &x); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &y); err != nil {
		t.Fatal(err)
	}
	return reflect.DeepEqual(x, y)
}

// eventTypes is exactly the openapi EventType enum.
func TestEventTypesMatchOpenAPI(t *testing.T) {
	spec := loadSpec(t)
	want := specEnum(t, spec, "EventType")
	got := make([]string, len(eventTypes))
	for i, e := range eventTypes {
		got[i] = string(e)
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("eventTypes %v, openapi EventType %v", got, want)
	}
	for _, s := range []string{"policy.changed", "reclassify.done"} {
		if _, err := parseEventTypes("types", []string{s}); err != nil {
			t.Errorf("%s: %v", s, err)
		}
	}
	if _, err := parseEventTypes("types", []string{"no.such_type"}); err == nil {
		t.Error("no.such_type was accepted")
	}
}
