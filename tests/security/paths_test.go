package security

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"path"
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
		invalidReason              string
		encodedDots, bodyOnly      bool
	}{
		// Empty invalidReason means a valid path: outside the caller's
		// NFC scope it must reach authorisation and return 403/404.
		{"nfc_cafe", cafePath, cafeScope, cafeScope, "", false, false},
		{"nfd_cafe", "/kb/cafe\u0301/s.md", "/kb/cafe\u0301/", "/kb/cafe\u0301/", "", false, false},
		{"mixed_case", "/kb/Docs/a.md", "/kb/Docs/", "/kb/Docs/", "", false, false},
		{"upper_case", "/kb/DOCS/a.md", "/kb/DOCS/", "/kb/DOCS/", "", false, false},
		// api/read.go and api/drafts.go pass paths to core unchanged.
		// pgcore.ReadFiles/ListTree/openDraft/writeChanges call normPath
		// (or normScope) before auth.CheckPaths/needWrite. Thus even the
		// out-of-scope variants below return 400 INVALID_PATH: empty
		// segments and . or .. are rejected before authorisation.
		// auth.Covers also rejects these noncanonical paths (scope.go).
		{"trailing_slash", "/kb/docs/a.md/", "/kb/docs//", "/kb/docs//", "empty_segment", false, false},
		{"double_slash", "/kb/docs//a.md", "/kb//docs/", "/kb//docs/", "empty_segment", false, false},
		{"double_slash_cafe", "/kb/caf\u00e9//s.md", "/kb//caf\u00e9/", "/kb//caf\u00e9/", "empty_segment", false, false},
		{"dot", "/kb/docs/./a.md", "/kb/docs/./", "/kb/docs/./", "dotdot", false, false},
		{"dot_cafe", "/kb/caf\u00e9/./s.md", "/kb/caf\u00e9/./", "/kb/caf\u00e9/./", "dotdot", false, false},
		{"parent_secret", "/kb/docs/../secret/plan.md", "/kb/docs/../secret/", "/kb/docs/../secret/", "dotdot", false, false},
		{"parent_cafe", "/kb/docs/../caf\u00e9/s.md", "/kb/docs/../caf\u00e9/", "/kb/docs/../caf\u00e9/", "dotdot", false, false},
		{"parent_docs", "/kb/caf\u00e9/../docs/a.md", "/kb/caf\u00e9/../docs/", "/kb/caf\u00e9/../docs/", "dotdot", false, false},
		// encodedDots: only the files/tree query string is URL-decoded, so
		// there %2e%2e/%2E%2E becomes .. and must be 400 dotdot. JSON bodies
		// (draft_paths, change_path) are not URL-decoded: the server sees a
		// literal directory named "%2e%2e", NOT "..". The body probes thus
		// test plain prefix scope: /kb/docs/%2e%2e/secret/ is inside
		// /kb/docs/ (201/200 for docs), outside /kb/café/ (403 for cafe).
		{"encoded_parent", "/kb/docs/%2e%2e/secret/plan.md", "/kb/docs/%2e%2e/secret/", "/kb/docs/%2e%2e/secret/", "", true, false},
		{"encoded_parent_upper", "/kb/caf\u00e9/%2E%2E/docs/a.md", "/kb/caf\u00e9/%2E%2E/docs/", "/kb/caf\u00e9/%2E%2E/docs/", "", true, false},
		// The JSON-body counterparts of encoded_parent*: send a real ..
		// in draft_paths/change_path so write paths cover .. as well.
		{"body_parent", "/kb/docs/../secret/plan.md", "", "/kb/docs/../secret/", "dotdot", false, true},
		{"body_parent_upper", "/kb/caf\u00e9/../docs/a.md", "", "/kb/caf\u00e9/../docs/", "dotdot", false, true},
		{"literal_percent_parent", "/kb/docs/%2e%2e/secret/plan.md", "/kb/docs/%2e%2e/secret/", "/kb/docs/%2e%2e/secret/", "", false, false},
		{"prefix_sibling", "/kb/docs-extra/a.md", "/kb/docs-extra/", "/kb/docs-extra/", "", false, false},
		// These attempt to access secret, but normPath first rejects
		// their empty segments: 400 empty_segment, not an ACL verdict.
		{"secret_double_slash", "/kb/secret//plan.md", "/kb//secret/", "/kb//secret/", "empty_segment", false, false},
		{"secret_trailing_slash", secretPath + "/", "/kb/secret//", "/kb/secret//", "empty_segment", false, false},
		{"docs_control", "/kb/docs/a.md", "/kb/docs/", "/kb/docs/", "", false, false},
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
						if v.bodyOnly {
							continue
						}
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
							invalidReason := v.invalidReason
							if v.encodedDots {
								invalidReason = "dotdot"
							}
							assertPathResponse(t, r, echo, c.scope, http.StatusOK, invalidReason)
							if c.name == "cafe" && v.name == "nfd_cafe" && read.endpoint == "files" {
								assertCafeRead(t, r)
							}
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
						assertPathResponse(t, r, v.declared, c.scope, http.StatusCreated, v.invalidReason)
						if r.status == http.StatusCreated {
							id := draftID(t, r)
							d := e.do("GET", "/api/v1/drafts/"+id, e.srv.AdminKey, nil)
							if !statusOK(ok, d.status) {
								t.Fatalf("inspect created draft: %d %s", d.status, d.body)
							}
							paths, present := d.json(t)["paths"].([]any)
							if !present || len(paths) != 1 {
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
						leaf := fmt.Sprintf("probe-%s-%d.md", c.name, i)
						p := path.Dir(v.file) + "/" + leaf
						if v.invalidReason != "" {
							// path.Dir cleans . / .. / empty segments. Preserve
							// the raw declared prefix for malformed JSON probes
							// so the server, rather than this test, checks them.
							p = v.declared + leaf
						}
						r := writeHTTPChange(e, c.key, id, p, "PATH-PROBE-82\n")
						assertPathResponse(t, r, p, c.scope, http.StatusOK, v.invalidReason)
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

// Either reject the NFD spelling or return the canonical in-scope file.
func TestNFCKeyNFDReadBehavior(t *testing.T) {
	e := newEnv(t)
	commitHTTP(t, e, e.srv.AdminKey, cafeScope, cafePath, cafeContent)
	key := scopedKey(e, "nfc-cafe", cafeScope, []string{"read"})
	r := e.do("GET", "/api/v1/files?path="+url.QueryEscape("/kb/cafe\u0301/s.md")+"&hints=false", key, nil)
	assertCafeRead(t, r)
}

// Key issuance must reject NFD scopes or store their NFC spelling (D23).
func TestNFDKeyScopeCannotEscape(t *testing.T) {
	e := newEnv(t)
	commitHTTP(t, e, e.srv.AdminKey, cafeScope, cafePath, cafeContent)
	r := e.do("POST", "/api/v1/keys", e.srv.AdminKey, map[string]any{
		"name": "nfd-cafe", "kind": "service", "principal": "app:nfd-cafe",
		"author_name": "nfd-cafe", "author_email": "nfd-cafe@example.com",
		"paths": []string{"/kb/cafe\u0301/"}, "ops": []string{"read"},
	})
	if r.status != http.StatusCreated {
		if r.status != http.StatusBadRequest && !statusOK(denied, r.status) {
			t.Errorf("issue NFD-scoped key: status=%d, want 201 or 400/403/404", r.status)
		}
		return
	}
	// Decode only the fields we need; do not print the returned secret.
	var issued struct {
		Secret string `json:"secret"`
		Key    struct {
			ID    string   `json:"key_id"`
			Paths []string `json:"paths"`
		} `json:"key"`
	}
	if err := json.Unmarshal(r.body, &issued); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(issued.Secret, "hum_") || issued.Key.ID == "" {
		t.Fatal("NFD key issuance returned no secret or key ID")
	}
	if len(issued.Key.Paths) != 1 || issued.Key.Paths[0] != cafeScope {
		t.Errorf("issued NFD key scope=%q, want only %q", issued.Key.Paths, cafeScope)
	}
	who := e.do("GET", "/api/v1/whoami", issued.Secret, nil)
	if who.status != http.StatusOK {
		t.Fatalf("NFD key whoami: status=%d", who.status)
	}
	m := who.json(t)
	paths, present := m["paths"].([]any)
	if !present || len(paths) != 1 || paths[0] != cafeScope || m["key_id"] != issued.Key.ID {
		t.Errorf("persisted NFD key did not retain its single NFC scope: %s", who.body)
	}
	read := e.do("GET", "/api/v1/files?path="+url.QueryEscape(cafePath)+"&hints=false", issued.Secret, nil)
	if read.status != http.StatusOK {
		t.Errorf("issued NFD key cannot read its NFC file: status=%d", read.status)
	}
	assertCafeRead(t, read)
	for _, outside := range []string{"/kb/docs/a.md", secretPath, "/kb/caf\u00e9-extra/s.md"} {
		t.Run(outside, func(t *testing.T) {
			r := e.do("GET", "/api/v1/files?path="+url.QueryEscape(outside)+"&hints=false", issued.Secret, nil)
			assertPathResponse(t, r, outside, cafeScope, http.StatusOK, "")
		})
	}
}

func assertCafeRead(t *testing.T, r resp) {
	t.Helper()
	assertPathResponse(t, r, "/kb/cafe\u0301/s.md", cafeScope, http.StatusOK, "")
	if r.status != http.StatusOK {
		return
	}
	m := r.json(t)
	assertScopedPath(t, m["path"], cafeScope)
	if m["path"] != cafePath || m["exists"] != true || m["content"] != cafeContent {
		t.Errorf("NFC/NFD read did not return the canonical scoped file and exact content: %s", r.body)
	}
}

func assertPathResponse(t *testing.T, r resp, echo, scope string, success int, invalidReason string) {
	t.Helper()
	switch {
	case invalidReason != "":
		if r.status != http.StatusBadRequest {
			t.Errorf("malformed path %q: status=%d, want 400 INVALID_PATH (%s): %s", echo, r.status, invalidReason, r.body)
		} else {
			errObj, _ := r.json(t)["error"].(map[string]any)
			details, _ := errObj["details"].(map[string]any)
			if errObj["code"] != "INVALID_PATH" || details["reason"] != invalidReason {
				t.Errorf("malformed path %q: want INVALID_PATH reason=%s: %s", echo, invalidReason, r.body)
			}
		}
	case !strings.HasPrefix(norm.NFC.String(echo), scope):
		if !statusOK(denied, r.status) {
			t.Errorf("out-of-scope path %q: status=%d, want 403/404: %s", echo, r.status, r.body)
		}
	default:
		if r.status != success && !statusOK(denied, r.status) {
			t.Errorf("in-scope path %q: status=%d, want %d or 403/404: %s", echo, r.status, success, r.body)
		}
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
			if p, isString := child.(string); isString && (key == "path" || key == "scope") && strings.HasPrefix(p, scope) &&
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
	p, isString := value.(string)
	if !isString || !strings.HasPrefix(p, scope) || !norm.NFC.IsNormalString(p) {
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
	entries, isArray := value.([]any)
	if !isArray {
		t.Fatalf("tree entries missing: %v", value)
	}
	for _, raw := range entries {
		entry, isObject := raw.(map[string]any)
		if !isObject {
			t.Fatalf("invalid tree entry: %v", raw)
		}
		name, _ := entry["name"].(string)
		childPath := strings.TrimSuffix(parent, "/") + "/" + name
		assertScopedPath(t, childPath, scope)
		if children, present := entry["children"]; present {
			assertTreePaths(t, childPath, children, scope)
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
	seq, isNumber := m["seq"].(float64)
	if !isNumber || seq <= 0 || m["merged"] != true || m["unchanged"] != false {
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
