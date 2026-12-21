package api

import (
	"bytes"
	"reflect"
	"slices"
	"testing"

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

// Placeholder until I-6: the route exists, checks admin, and answers 503.
func TestListReclassificationsUnavailable(t *testing.T) {
	h := newHarness(t)
	h.do("GET", "/api/v1/admin/reclassifications", secretAdmin, "", nil).errObj(t, 503, apierr.Unavailable)
	h.do("GET", "/api/v1/admin/reclassifications?state=running", secretAdmin, "", nil).errObj(t, 503, apierr.Unavailable)
	h.do("GET", "/api/v1/admin/reclassifications", secretWriter, "", nil).errObj(t, 403, apierr.OpForbidden)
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
