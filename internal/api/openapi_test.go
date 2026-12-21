package api

import (
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"

	"gopkg.in/yaml.v3"
)

// Helpers that read api/openapi.yaml so tests can hold the server to the
// contract.

const specPath = "../../api/openapi.yaml"

var (
	specOnce sync.Once
	specDoc  map[string]any
	specErr  error
)

// loadSpec parses api/openapi.yaml once; it skips the test when the file is
// not there (the package copied out of the repo).
func loadSpec(t *testing.T) map[string]any {
	t.Helper()
	specOnce.Do(func() {
		b, err := os.ReadFile(specPath)
		if err != nil {
			specErr = err
			return
		}
		specErr = yaml.Unmarshal(b, &specDoc)
	})
	if os.IsNotExist(specErr) {
		t.Skip("openapi.yaml not found:", specErr)
	}
	if specErr != nil {
		t.Fatalf("parse openapi.yaml: %v", specErr)
	}
	return specDoc
}

func asMap(v any) map[string]any { m, _ := v.(map[string]any); return m }

// specSchema returns components/schemas/<name>.
func specSchema(t *testing.T, spec map[string]any, name string) map[string]any {
	t.Helper()
	s := asMap(asMap(asMap(spec["components"])["schemas"])[name])
	if s == nil {
		t.Fatalf("openapi has no components/schemas/%s", name)
	}
	return s
}

// deref follows $ref (only local #/components/schemas/ refs are used).
func deref(t *testing.T, spec map[string]any, s map[string]any) map[string]any {
	t.Helper()
	for s != nil {
		ref, ok := s["$ref"].(string)
		if !ok {
			return s
		}
		name, ok := strings.CutPrefix(ref, "#/components/schemas/")
		if !ok {
			t.Fatalf("unexpected $ref %q", ref)
		}
		s = specSchema(t, spec, name)
	}
	return s
}

// nonNull picks the non-null branch of oneOf [X, {type: null}].
func nonNull(t *testing.T, spec map[string]any, s map[string]any) map[string]any {
	t.Helper()
	s = deref(t, spec, s)
	if one, ok := s["oneOf"].([]any); ok {
		for _, o := range one {
			if om := asMap(o); om["type"] != "null" {
				return deref(t, spec, om)
			}
		}
	}
	return s
}

// specEnum returns the enum of schema name, or of property prop of it.
func specEnum(t *testing.T, spec map[string]any, name string, prop ...string) []string {
	t.Helper()
	s := specSchema(t, spec, name)
	for _, p := range prop {
		s = nonNull(t, spec, asMap(asMap(s["properties"])[p]))
		if s == nil {
			t.Fatalf("openapi %s has no property %s", name, p)
		}
	}
	s = nonNull(t, spec, s)
	raw, ok := s["enum"].([]any)
	if !ok {
		t.Fatalf("openapi %s %v has no enum", name, prop)
	}
	out := make([]string, len(raw))
	for i, v := range raw {
		out[i] = fmt.Sprint(v)
	}
	return out
}

// checkShape checks a JSON value (decoded into any) against schema s: every
// object key is a declared property, required keys are there, enums and
// patterns hold. Unknown constructs (allOf, additionalProperties) are not
// checked.
func checkShape(t *testing.T, spec map[string]any, s map[string]any, v any, where string) {
	t.Helper()
	s = deref(t, spec, s)
	if s == nil {
		return
	}
	if _, ok := s["oneOf"].([]any); ok {
		if v == nil {
			return
		}
		checkShape(t, spec, nonNull(t, spec, s), v, where)
		return
	}
	switch x := v.(type) {
	case nil:
		return
	case map[string]any:
		props := asMap(s["properties"])
		if props == nil {
			return
		}
		for k, val := range x {
			ps, ok := props[k]
			if !ok {
				t.Errorf("%s: key %q is not in the openapi schema", where, k)
				continue
			}
			checkShape(t, spec, asMap(ps), val, where+"."+k)
		}
		req, _ := s["required"].([]any)
		for _, r := range req {
			if _, ok := x[fmt.Sprint(r)]; !ok {
				t.Errorf("%s: required key %q missing", where, r)
			}
		}
	case []any:
		for i, e := range x {
			checkShape(t, spec, asMap(s["items"]), e, fmt.Sprintf("%s[%d]", where, i))
		}
	case string:
		if enum, ok := s["enum"].([]any); ok && !slices.ContainsFunc(enum, func(e any) bool { return fmt.Sprint(e) == x }) {
			t.Errorf("%s: %q is not one of %v", where, x, enum)
		}
		if p, ok := s["pattern"].(string); ok {
			if re, err := regexp.Compile(p); err == nil && !re.MatchString(x) {
				t.Errorf("%s: %q does not match %s", where, x, p)
			}
		}
	}
}

// jsonOf round-trips v through JSON so checkShape sees what clients see.
func jsonOf(t *testing.T, v any) any {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var out any
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func sortedKeys(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
