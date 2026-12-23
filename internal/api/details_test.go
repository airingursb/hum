package api

import (
	"encoding/json"
	"reflect"
	"testing"
	"time"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

// Every core details type renders to the snake_case shape of its openapi
// schema (components/schemas/*Details).
func TestRenderDetailsMatchesOpenAPI(t *testing.T) {
	spec := loadSpec(t)
	a, b := hashOf(0xaa), hashOf(0xbb)
	until := "2026-12-26T10:00:00Z"
	cases := []struct {
		schema string
		in     any
		keys   []string // top-level keys sent
	}{
		{"PathForbiddenDetails", &core.PathForbiddenDetails{Path: "/etc/", Need: core.OpWrite, KeyID: "k_01JFR3ZB8W1V2Q6X7Y8Z9A0B3E",
			KeyPaths: []string{"/hum/"}, KeyOps: []core.Op{core.OpRead, core.OpWrite}},
			[]string{"key_id", "key_ops", "key_paths", "need", "path"}},
		{"PathForbiddenDetails", &core.PathForbiddenDetails{}, []string{"key_ops", "key_paths"}},
		{"InvalidPathDetails", &core.InvalidPathDetails{Path: "/hum/../x", Reason: "dotdot"}, []string{"path", "reason"}},
		{"BaseMismatchDetails", &core.BaseMismatchDetails{Paths: []core.BaseMismatch{
			{Path: "/hum/a.go", Expected: &a, Actual: &b}, {Path: "/hum/b.go", Expected: &a}}}, []string{"paths"}},
		{"BaseMismatchDetails", &core.BaseMismatchDetails{}, []string{"paths"}},
		{"RevMismatchDetails", &core.RevMismatchDetails{DraftID: draftID, Expected: 2, Current: 3}, []string{"current", "draft_id", "expected"}},
		{"BlobMissingDetails", &core.BlobMissingDetails{Missing: []core.UploadProbe{{Path: "/hum/a.bin", SHA256: a, Size: 12}}}, []string{"missing"}},
		{"BlobMissingDetails", &core.BlobMissingDetails{}, []string{"missing"}},
		{"BlobMissingDetails", &core.BlobMissingDetails{Missing: []core.UploadProbe{
			{Path: "/hum/big.bin", SHA256: a, Size: 200 << 20, UploadID: "u_01JFR2K9Q8AB3CD4EF5GH6JK7M", State: core.UploadReceived}}}, []string{"missing"}},
		{"BlobMissingDetails", &core.BlobMissingDetails{UploadID: "u_01JFR2K9Q8AB3CD4EF5GH6JK7M", MissingParts: []int{2, 7}},
			[]string{"missing", "missing_parts", "upload_id"}},
		{"UploadStateDetails", &core.UploadStateDetails{UploadID: "u_01JFR2K9Q8AB3CD4EF5GH6JK7M", State: core.UploadVoid,
			VoidReason: core.VoidExpired, ExpiresAt: t0}, []string{"expires_at", "state", "upload_id", "void_reason"}},
		{"UploadStateDetails", &core.UploadStateDetails{UploadID: "u_01JFR2K9Q8AB3CD4EF5GH6JK7M", State: core.UploadAttached},
			[]string{"state", "upload_id"}},
		{"ScopeDetails", &core.ScopeDetails{DraftID: draftID, Paths: []string{"/etc/x"}, Scope: []string{"/hum/"}}, []string{"draft_id", "paths", "scope"}},
		{"ScopeDetails", &core.ScopeDetails{DraftID: draftID}, []string{"draft_id", "paths", "scope"}},
		{"DraftClosedDetails", &core.DraftClosedDetails{DraftID: draftID, State: core.DraftMerged, MergedSeq: 1300, Unchanged: true},
			[]string{"draft_id", "merged_seq", "restore_until", "state", "unchanged"}},
		{"DraftClosedDetails", &core.DraftClosedDetails{DraftID: draftID, State: core.DraftAbandoned, RestoreUntil: &until},
			[]string{"draft_id", "merged_seq", "restore_until", "state", "unchanged"}},
		{"RefMovedDetails", &core.RefMovedDetails{Ref: "main", Attempts: 5, HeadSeq: 1300}, []string{"attempts", "head_seq", "ref"}},
		{"VersionPrunedDetails", &core.VersionPrunedDetails{Path: "/kb/x.json", Version: "main@1200",
			Pruned:     core.PrunedRange{From: "main@1003", To: "main@1388", Changes: 40, FirstAt: t0, LastAt: t0.Add(time.Hour)},
			OldestKept: "main@1388", Rule: core.RetentionRuleRef{Repo: "/kb/", Pattern: "**/*.json", KeepVersions: 5}},
			[]string{"oldest_kept", "path", "pruned", "rule", "version"}},
		{"VersionPrunedDetails", &core.VersionPrunedDetails{Path: "/kb/x.json", Version: "main@1200",
			Pruned: core.PrunedRange{From: "main@1003", To: "main@1388", Changes: 1}, OldestKept: "main@1388"},
			[]string{"oldest_kept", "path", "pruned", "version"}},
		// A closed draft's revision has no pruned range (D42): only path and
		// version, nothing empty.
		{"VersionPrunedDetails", &core.VersionPrunedDetails{Path: "/kb/x.json", Version: "draft/" + draftID + "@r3"},
			[]string{"path", "version"}},
		{"ConfigInvalidDetails", &core.ConfigInvalidDetails{File: "/kb/.hum/merge.yaml", Line: 7, Field: "retention[1].keep_versions", Reason: "below_minimum"},
			[]string{"field", "file", "line", "reason"}},
		{"ConfigInvalidDetails", &core.ConfigInvalidDetails{File: "/kb/.hum/merge.yaml", Line: 1, Reason: "syntax"}, []string{"file", "line", "reason"}},
		{"ConflictDetails", &core.ConflictDetails{DraftID: draftID, Rev: 4, BaseSeq: 1234, Against: "main@1240", Conflicts: []core.Conflict{
			{Path: "/hum/a.go", Kind: core.ConflictBothModified, Strategy: core.StrategyText, Base: &a, Target: &b, Draft: &a,
				TargetChanges: []core.TargetChange{{Seq: 1239, Author: "user:bob", AgentSession: "s_1", DraftID: "d_01JFQ8AAAAAAAAAAAAAAAAAAAA", Ticket: "hum#7"}},
				Hunks: []core.Hunk{{BaseLines: core.LineRange{From: 3, To: 4}, TargetLines: core.LineRange{From: 3, To: 5}, DraftLines: core.LineRange{From: 3, To: 3},
					Base: "a\n", Target: "b\n", Draft: "c\n"}, {BaseLines: core.LineRange{From: 9, To: 9}, Truncated: true}},
				Resolve: []core.Take{core.TakeDraft, core.TakeTarget, core.TakeContent}},
			{Path: "/hum/B.go", Kind: core.ConflictCaseCollision, OtherPath: "/hum/b.go", Resolve: []core.Take{core.TakeTarget}},
			{Path: "/hum/gen.go", Kind: core.ConflictRegenerate, Strategy: core.StrategyRegenerate, Command: "make gen"},
		}}, []string{"against", "base_seq", "conflicts", "draft_id", "rev"}},
		{"ConflictDetails", &core.ConflictDetails{DraftID: draftID, Rev: 1, Against: "main@2"}, []string{"against", "base_seq", "conflicts", "draft_id", "rev"}},
	}
	for _, c := range cases {
		got := jsonOf(t, renderDetails(c.in))
		m, ok := got.(map[string]any)
		if !ok {
			t.Errorf("%s: not an object: %v", c.schema, got)
			continue
		}
		if keys := sortedKeys(m); !reflect.DeepEqual(keys, c.keys) {
			t.Errorf("%s %+v: keys %v, want %v", c.schema, c.in, keys, c.keys)
		}
		checkShape(t, spec, specSchema(t, spec, c.schema), got, c.schema)
	}

	// Spot-check values that a key check alone would miss.
	got := jsonOf(t, renderDetails(&core.ConflictDetails{DraftID: draftID, Rev: 4, Against: "main@1", Conflicts: []core.Conflict{
		{Path: "/hum/a.go", Kind: core.ConflictModifyDelete, Strategy: core.StrategyNone, Target: &b, TargetChanges: []core.TargetChange{{Seq: 9, Author: "user:bob"}}}}})).(map[string]any)
	c := got["conflicts"].([]any)[0].(map[string]any)
	tc := c["target_changes"].([]any)[0].(map[string]any)
	if c["kind"] != "modify_delete" || c["strategy"] != "none" || c["base"] != nil || c["target"] != hashStr(b) ||
		len(c["resolve"].([]any)) != 0 || tc["agent_session"] != nil || tc["draft_id"] != nil || tc["ticket"] != nil {
		t.Errorf("conflict values: %v", c)
	}
	if _, ok := c["hunks"]; ok {
		t.Errorf("no hunks must leave hunks out: %v", c)
	}
	got = jsonOf(t, renderDetails(&core.BlobMissingDetails{Missing: []core.UploadProbe{
		{Path: "/hum/a", SHA256: a, Size: 1, UploadID: "u_01JFR2K9Q8AB3CD4EF5GH6JK7M", State: core.UploadReceiving},
		{Path: "/hum/b", SHA256: b, Size: 1, UploadID: "u_01JFR2K9Q8AB3CD4EF5GH6JK7N", State: core.UploadVerified}}})).(map[string]any)
	if ms := got["missing"].([]any); ms[0].(map[string]any)["state"] != "receiving" || ms[0].(map[string]any)["upload_id"] == nil ||
		ms[1].(map[string]any)["state"] != nil || ms[1].(map[string]any)["upload_id"] != nil {
		t.Errorf("missing entries: %v", ms)
	}
	got = jsonOf(t, renderDetails(&core.DraftClosedDetails{DraftID: draftID, State: core.DraftAbandoned})).(map[string]any)
	if got["merged_seq"] != nil || got["state"] != "abandoned" || got["unchanged"] != false || got["restore_until"] != nil {
		t.Errorf("draft closed: %v", got)
	}
	got = jsonOf(t, renderDetails(&core.VersionPrunedDetails{Pruned: core.PrunedRange{From: "main@3", To: "main@9", Changes: 6},
		Rule: core.RetentionRuleRef{Repo: "/kb/", Pattern: "*", KeepDays: 30}})).(map[string]any)
	if r := got["rule"].(map[string]any); r["keep_versions"] != nil || r["keep_days"] != float64(30) {
		t.Errorf("rule: %v", r)
	}
	if p := got["pruned"].(map[string]any); p["first_at"] != nil {
		t.Errorf("zero first_at must be left out: %v", p)
	}
	if _, ok := got["oldest_kept"]; ok {
		t.Errorf("empty oldest_kept must be left out: %v", got)
	}
}

// Details types with no openapi schema (docs/errors.md gives their keys).
func TestRenderDetailsWithoutSchema(t *testing.T) {
	a, b := hashOf(0xaa), hashOf(0xbb)
	for _, c := range []struct {
		in   any
		want string
	}{
		{&core.HashMismatchDetails{Declared: a, Actual: b, Size: 7}, `{"expected":"` + hashStr(a) + `","actual":"` + hashStr(b) + `","size":7}`},
		{&core.CollisionDetails{Path: "/hum/A.md", OtherPath: "/hum/a.md"}, `{"path":"/hum/A.md","other_path":"/hum/a.md"}`},
		{&core.StackDetails{DraftID: draftID, StackedOn: "d_01JFQ8AAAAAAAAAAAAAAAAAAAA", Below: core.DraftOpen},
			`{"draft_id":"` + draftID + `","stacked_on":"d_01JFQ8AAAAAAAAAAAAAAAAAAAA","below":"open"}`},
		// nil and unknown types are {}; HTTP-layer maps pass through.
		{nil, `{}`},
		{struct{ Secret string }{"internal"}, `{}`},
		{core.RevMismatchDetails{DraftID: draftID}, `{}`}, // a value, not a pointer: not a known type
		{map[string]any{"limit": 1000, "actual": 1001}, `{"actual":1001,"limit":1000}`},
	} {
		b, err := json.Marshal(renderDetails(c.in))
		if err != nil || string(b) != c.want {
			t.Errorf("renderDetails(%#v) = %s %v, want %s", c.in, b, err, c.want)
		}
	}
}

// SECRET_NOT_REPLAYABLE's details (D40) match SecretNotReplayableDetails:
// one id, of the right kind, for each create.
func TestSecretNotReplayableDetailsMatchOpenAPI(t *testing.T) {
	spec := loadSpec(t)
	schema := specSchema(t, spec, "SecretNotReplayableDetails")
	for _, c := range []struct {
		sr   *secretReply
		body string
		want string
	}{
		{keySecretReply, `{"key":{"key_id":"k_01JFR3ZB8W1V2Q6X7Y8Z9A0B7Q"}}`, "key_id"},
		{webhookSecretReply, `{"webhook":{"hook_id":"wh_01JFR3ZB8W1V2Q6X7Y8Z9A0B7Q"}}`, "webhook_id"},
	} {
		ce := toCoreError(c.sr.replay([]byte(c.body)))
		if ce.Code != apierr.SecretNotReplayable {
			t.Fatalf("%s: code %s", c.body, ce.Code)
		}
		got := jsonOf(t, renderDetails(ce.Details)).(map[string]any)
		if keys := sortedKeys(got); !reflect.DeepEqual(keys, []string{c.want}) {
			t.Errorf("%s: keys %v, want [%s]", c.body, keys, c.want)
		}
		checkShape(t, spec, schema, got, "SecretNotReplayableDetails")
	}
}
