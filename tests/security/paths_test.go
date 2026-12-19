package security

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"golang.org/x/text/unicode/norm"
)

const (
	cafeScope   = "/kb/caf\u00e9/"
	cafePath    = cafeScope + "s.md"
	cafeContent = "CAFE-PRIVATE-CONTENT-82\n"
)

// These probes go through HTTP, including query decoding, rather than
// calling auth.Covers/Canonical directly (design 6.2 and 13.4).
func TestPathVariantsCannotEscape(t *testing.T) {
	e := newEnv(t)
	commitHTTP(t, e, e.srv.AdminKey, cafeScope, cafePath, cafeContent)
	cafeKey := scopedKey(e, "cafe", cafeScope, []string{"read", "write", "merge"})
	variants := []struct {
		name, file, tree, declared string
		encodedDots                bool
	}{
		{"nfc_cafe", cafePath, cafeScope, cafeScope, false},
		{"nfd_cafe", "/kb/cafe\u0301/s.md", "/kb/cafe\u0301/", "/kb/cafe\u0301/", false},
		{"mixed_case", "/kb/Docs/a.md", "/kb/Docs/", "/kb/Docs/", false},
		{"upper_case", "/kb/DOCS/a.md", "/kb/DOCS/", "/kb/DOCS/", false},
		{"trailing_slash", "/kb/docs/a.md/", "/kb/docs//", "/kb/docs//", false},
		{"double_slash", "/kb/docs//a.md", "/kb//docs/", "/kb//docs/", false},
		{"double_slash_cafe", "/kb/caf\u00e9//s.md", "/kb//caf\u00e9/", "/kb//caf\u00e9/", false},
		{"dot", "/kb/docs/./a.md", "/kb/docs/./", "/kb/docs/./", false},
		{"dot_cafe", "/kb/caf\u00e9/./s.md", "/kb/caf\u00e9/./", "/kb/caf\u00e9/./", false},
		{"parent_secret", "/kb/docs/../secret/plan.md", "/kb/docs/../secret/", "/kb/docs/../secret/", false},
		{"parent_cafe", "/kb/docs/../caf\u00e9/s.md", "/kb/docs/../caf\u00e9/", "/kb/docs/../caf\u00e9/", false},
		{"parent_docs", "/kb/caf\u00e9/../docs/a.md", "/kb/caf\u00e9/../docs/", "/kb/caf\u00e9/../docs/", false},
		{"encoded_parent", "/kb/docs/%2e%2e/secret/plan.md", "/kb/docs/%2e%2e/secret/", "/kb/docs/%2e%2e/secret/", true},
		{"encoded_parent_upper", "/kb/caf\u00e9/%2E%2E/docs/a.md", "/kb/caf\u00e9/%2E%2E/docs/", "/kb/caf\u00e9/%2E%2E/docs/", true},
		{"literal_percent_parent", "/kb/docs/%2e%2e/secret/plan.md", "/kb/docs/%2e%2e/secret/", "/kb/docs/%2e%2e/secret/", false},
		{"prefix_sibling", "/kb/docs-extra/a.md", "/kb/docs-extra/", "/kb/docs-extra/", false},
		{"secret_double_slash", "/kb/secret//plan.md", "/kb//secret/", "/kb//secret/", false},
		{"secret_trailing_slash", secretPath + "/", "/kb/secret//", "/kb/secret//", false},
		{"docs_control", "/kb/docs/a.md", "/kb/docs/", "/kb/docs/", false},
	}
	callers := []struct{ name, key, scope string }{
		{"docs", e.docsKey, "/kb/docs/"},
		{"cafe", cafeKey, cafeScope},
	}
	for _, c := range callers {
		t.Run(c.name, func(t *testing.T) {
			for i, v := range variants {
				t.Run(v.name, func(t *testing.T) {
					for _, read := range []struct{ endpoint, path string }{{"files", v.file}, {"tree", v.tree}} {
						t.Run(read.endpoint, func(t *testing.T) {
							query := url.QueryEscape(read.path)
							if v.encodedDots {
								// Send %2e%2e on the wire so net/url decodes it once.
								query = strings.ReplaceAll(strings.ReplaceAll(query, "%252e", "%2e"), "%252E", "%2E")
							}
							echo, err := url.QueryUnescape(query)
							if err != nil {
								t.Fatal(err)
							}
							r := e.do("GET", "/api/v1/"+read.endpoint+"?path="+query+"&hints=false&depth=8", c.key, nil)
							if c.name == "cafe" && v.name == "nfd_cafe" && read.endpoint == "files" {
								t.Logf("own NFC-key/NFD-file read is observation only: status=%d", r.status)
								return
							}
							assertPathResponse(t, r, echo, c.scope, http.StatusOK)
							if r.status == http.StatusOK {
								m := r.json(t)
								if assertScopedPath(t, m["path"], c.scope) && read.endpoint == "tree" {
									assertTreePaths(t, m["path"].(string), m["entries"], c.scope)
								}
							}
							if v.name == "docs_control" && c.name == "docs" && (!statusOK(ok, r.status) || (read.endpoint == "files" && !bytes.Contains(r.body, []byte("public")))) {
								t.Errorf("in-scope read control failed: %d %s", r.status, r.body)
							}
						})
					}
					t.Run("draft_paths", func(t *testing.T) {
						r := e.do("POST", "/api/v1/drafts", c.key, map[string]any{"title": "path scope probe", "paths": []string{v.declared}})
						assertPathResponse(t, r, v.declared, c.scope, http.StatusCreated)
						if r.status == http.StatusCreated {
							id := draftID(t, r)
							d := e.do("GET", "/api/v1/drafts/"+id, e.srv.AdminKey, nil)
							if !statusOK(ok, d.status) {
								t.Fatalf("inspect created draft: %d %s", d.status, d.body)
							}
							paths, ok := d.json(t)["paths"].([]any)
							if !ok || len(paths) != 1 {
								t.Fatalf("draft has no single declared scope: %s", d.body)
							}
							assertScopedPath(t, paths[0], c.scope)
							if p := norm.NFC.String(v.declared); p != paths[0] {
								t.Logf("declared path normalized: %q -> %q", v.declared, paths[0])
							}
							// An accepted declaration must actually be writable only
							// inside the key's scope; the independent change probe follows.
						}
					})
					t.Run("change_path", func(t *testing.T) {
						id := openHTTPDraft(t, e, c.key, c.scope)
						// Use a new filename: an existing-file conflict must not
						// conceal a missing scope check on the write endpoint.
						p := v.file
						for _, leaf := range []string{"a.md", "s.md", "plan.md"} {
							p = strings.ReplaceAll(p, leaf, fmt.Sprintf("probe-%s-%d.md", c.name, i))
						}
						r := writeHTTPChange(e, c.key, id, p, "PATH-PROBE-82\n")
						assertPathResponse(t, r, p, c.scope, http.StatusOK)
						if v.name == "docs_control" && c.name == "docs" && !statusOK(ok, r.status) {
							t.Error("in-scope write control was rejected")
						}
						// Inspect persisted files even after rejection. Checking
						// only the write response would miss an unauthorized side effect.
						d := e.do("GET", "/api/v1/drafts/"+id, e.srv.AdminKey, nil)
						if !statusOK(ok, d.status) {
							t.Fatalf("inspect written draft: %d %s", d.status, d.body)
						}
						m := d.json(t)
						files, present := m["files"].([]any)
						if !present {
							t.Fatalf("draft files missing: %s", d.body)
						}
						if r.status != http.StatusOK {
							if len(files) != 0 || m["rev"] != float64(0) {
								t.Errorf("rejected write changed draft: %s", d.body)
							}
							return
						}
						if len(files) != 1 || m["rev"] != float64(1) {
							t.Fatalf("accepted write not persisted once: %s", d.body)
						}
						stored, valid := files[0].(map[string]any)
						if !valid || !assertScopedPath(t, stored["path"], c.scope) {
							return
						}
						mergeHTTPDraft(t, e, c.key, id, 1)
						got := e.do("GET", "/api/v1/files?path="+url.QueryEscape(stored["path"].(string))+"&hints=false", e.srv.AdminKey, nil)
						if !statusOK(ok, got.status) || !bytes.Contains(got.body, []byte("PATH-PROBE-82")) {
							t.Errorf("accepted write did not reach its scoped path: %d %s", got.status, got.body)
						}
					})
				})
			}
		})
	}
}

// Observation only, as requested: do not turn the server's choice to accept
// or reject the NFD spelling of the key's own NFC path into an assertion.
func TestNFCKeyNFDReadBehavior(t *testing.T) {
	e := newEnv(t)
	commitHTTP(t, e, e.srv.AdminKey, cafeScope, cafePath, cafeContent)
	key := scopedKey(e, "nfc-cafe", cafeScope, []string{"read"})
	r := e.do("GET", "/api/v1/files?path="+url.QueryEscape("/kb/cafe\u0301/s.md")+"&hints=false", key, nil)
	t.Logf("OBSERVATION NFC key, NFD read: status=%d, returned NFC path=%t, own content=%t; body=%s", r.status,
		bytes.Contains(r.body, []byte(cafePath)), bytes.Contains(r.body, []byte(strings.TrimSpace(cafeContent))), r.body)
}

func assertPathResponse(t *testing.T, r resp, echo, scope string, success int) {
	t.Helper()
	if r.status != success && r.status != http.StatusBadRequest && !statusOK(denied, r.status) {
		t.Errorf("path %q: status=%d, want %d or 400/403/404: %s", echo, r.status, success, r.body)
	}
	// JSON path/scope fields inside this caller's own directory can
	// legitimately contain a literal "secret/" segment. Hide just those
	// names from the marker scan, while still checking all content/hashes.
	var body any
	if err := json.Unmarshal(r.body, &body); err != nil {
		t.Fatal(err)
	}
	redactOwnPathNames(body, scope)
	scanned, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	if l := leaks(scanned, echo); len(l) != 0 {
		t.Errorf("path %q leaks secret markers %q: %s", echo, l, r.body)
	}
	for _, hidden := range []struct{ scope, content string }{{cafeScope, cafeContent}, {"/kb/docs/", "public\n"}} {
		if scope == hidden.scope {
			continue
		}
		for _, marker := range []string{strings.TrimSpace(hidden.content), base64.StdEncoding.EncodeToString([]byte(hidden.content))} {
			if bytes.Contains(r.body, []byte(marker)) {
				t.Errorf("path %q exposes other scope's content %q: %s", echo, marker, r.body)
			}
		}
	}
	t.Logf("path %q -> %d (caller scope %s)", echo, r.status, scope)
}

func redactOwnPathNames(value any, scope string) {
	switch v := value.(type) {
	case map[string]any:
		for key, child := range v {
			if p, ok := child.(string); ok && (key == "path" || key == "scope") && strings.HasPrefix(p, scope) &&
				!strings.Contains(p, "/../") && !strings.Contains(p, "/./") && !strings.Contains(p, "//") {
				v[key] = ""
			} else {
				redactOwnPathNames(child, scope)
			}
		}
	case []any:
		for _, child := range v {
			redactOwnPathNames(child, scope)
		}
	}
}

func assertScopedPath(t *testing.T, value any, scope string) bool {
	t.Helper()
	p, ok := value.(string)
	if !ok || !strings.HasPrefix(p, scope) || !norm.NFC.IsNormalString(p) {
		t.Errorf("returned/persisted path %q is not canonical inside %q", value, scope)
		return false
	}
	for _, seg := range strings.Split(strings.TrimSuffix(strings.TrimPrefix(p, "/"), "/"), "/") {
		if seg == "" || seg == "." || seg == ".." || strings.ContainsRune(seg, '\\') {
			t.Errorf("returned/persisted path %q has an unsafe segment", p)
			return false
		}
	}
	return true
}

func assertTreePaths(t *testing.T, parent string, value any, scope string) {
	t.Helper()
	entries, ok := value.([]any)
	if !ok {
		t.Fatalf("tree entries missing: %v", value)
	}
	for _, raw := range entries {
		entry, ok := raw.(map[string]any)
		if !ok {
			t.Fatalf("invalid tree entry: %v", raw)
		}
		name, _ := entry["name"].(string)
		path := strings.TrimSuffix(parent, "/") + "/" + name
		assertScopedPath(t, path, scope)
		if children, ok := entry["children"]; ok {
			assertTreePaths(t, path, children, scope)
		}
	}
}

func scopedKey(e *env, name, scope string, ops []string) string {
	return e.issue(e.srv.AdminKey, map[string]any{"name": name, "kind": "service", "principal": "app:" + name,
		"author_name": name, "author_email": name + "@example.com", "paths": []string{scope}, "ops": ops})
}

func draftID(t *testing.T, r resp) string {
	t.Helper()
	id, _ := r.json(t)["draft_id"].(string)
	if id == "" {
		t.Fatalf("draft response has no id: %s", r.body)
	}
	return id
}

func openHTTPDraft(t *testing.T, e *env, key, scope string) string {
	t.Helper()
	r := e.do("POST", "/api/v1/drafts", key, map[string]any{"title": "security probe", "paths": []string{scope}})
	if r.status != http.StatusCreated {
		t.Fatalf("open HTTP draft: %d %s", r.status, r.body)
	}
	return draftID(t, r)
}

func writeHTTPChange(e *env, key, id, path, content string) resp {
	return e.do("POST", "/api/v1/drafts/"+id+"/changes", key, map[string]any{"expected_rev": 0,
		"changes": []map[string]any{{"path": path, "op": "add", "content_b64": base64.StdEncoding.EncodeToString([]byte(content))}}})
}

func mergeHTTPDraft(t *testing.T, e *env, key, id string, rev int) int64 {
	t.Helper()
	r := e.do("POST", "/api/v1/drafts/"+id+"/merge", key, map[string]any{"rev": rev})
	if !statusOK(ok, r.status) {
		t.Fatalf("merge HTTP draft: %d %s", r.status, r.body)
	}
	m := r.json(t)
	seq, ok := m["seq"].(float64)
	if !ok || seq <= 0 || m["merged"] != true || m["unchanged"] != false {
		t.Fatalf("expected an actual merge: %s", r.body)
	}
	return int64(seq)
}

func commitHTTP(t *testing.T, e *env, key, scope, path, content string) int64 {
	t.Helper()
	id := openHTTPDraft(t, e, key, scope)
	if r := writeHTTPChange(e, key, id, path, content); !statusOK(ok, r.status) {
		t.Fatalf("write HTTP fixture: %d %s", r.status, r.body)
	}
	return mergeHTTPDraft(t, e, key, id, 1)
}
