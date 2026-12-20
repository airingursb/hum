package e2e

// v0.2 rows: confidentiality levels (13.2-13.5, D43), the acceptance cases
// of proposal #118 section 7 (★1, ★3, ★4), S-5.
//
// The levels are implemented in Airing's K-A #157 (policy.yaml parsing),
// K-2 #158 (content stored per level), K-3 #159 (read-side concealment),
// K-4 #160 (max_level on keys), the reclassify job (K-5) and siyao's I-6
// (the API wiring). Until they land, these rows end as partial skips
// listing what is missing. A piece counts as missing only on a clear
// "not built" signal:
//
//   - POST /keys answers a key without `max_level` (the field is in
//     openapi Key since C-0), or 400 with pgcore's "max_level is not
//     supported yet";
//   - GET /files answers a file without `level` (openapi FileResult);
//   - GET /admin/reclassifications answers 404 "no such endpoint" or the
//     503 UNAVAILABLE placeholder.
//
// The level-dependent checks run only once both of the first two say the
// server enforces levels ("live"); anything unexpected after that, or in the
// checks that hold on every level (D41), is a failure.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/client"
	"github.com/airingursb/hum/internal/core"
	"github.com/airingursb/hum/internal/store"
)

// ---------- levels of the server ----------

// lvConf is GET /levels: the internal (default) and the restricted (first
// concealed) level, by id and name.
type lvConf struct {
	internal, restricted         int
	internalName, restrictedName string
}

func getLevels(r *R) lvConf {
	r.Helper()
	x := E.do(r, http.MethodGet, "/api/v1/levels", E.adminKey, nil, "")
	if x.routeMissing() {
		r.Fatalf("GET /levels is not served, but C-0 (#136) added it")
	}
	if x.status != http.StatusOK {
		r.Fatalf("GET /levels: HTTP %d %s", x.status, x.body)
	}
	var ll struct {
		Levels []struct {
			ID      int    `json:"id"`
			Name    string `json:"name"`
			Conceal bool   `json:"conceal"`
		} `json:"levels"`
		Default    *int `json:"default"`
		KeyDefault *int `json:"key_default"`
	}
	decode(r, x.body, &ll)
	if ll.Default == nil || ll.KeyDefault == nil {
		r.Fatalf("GET /levels has no default or key_default: %s", x.body)
	}
	lc := lvConf{internal: *ll.Default, restricted: -1}
	for _, l := range ll.Levels {
		if l.ID == lc.internal {
			lc.internalName = l.Name
		}
		if l.Conceal && l.ID > lc.internal && lc.restricted < 0 {
			lc.restricted, lc.restrictedName = l.ID, l.Name
		}
	}
	if lc.internalName == "" || lc.restricted < 0 {
		r.Fatalf("GET /levels has no default level or no concealed level above it (13.4 default: 1 internal, 2 restricted, conceal): %s", x.body)
	}
	return lc
}

// lvLive records whether the server enforces levels. Two kinds of signal:
// the wire (keys carry max_level, paths carry the level of the current
// policy) and behaviour (a key below restricted reads a restricted file and
// gets 404 or 403). Either one is enough: levels may be enforced before
// they are on the wire (K-3 before I-6), and a wire that says "live" while a
// low key still reads the file is a leak the strict checks must catch.
type lvLive struct {
	keys     bool // every key of the row came back with the max_level asked for
	paths    bool // a path under a restricted prefix reads back with that level
	enforced bool // a key below restricted got 404/403 for a restricted file
	internal int  // the default level: a key without max_level reads up to it
	// held lists the restricted files the row confirmed exist (confirm):
	// only for them may 200 exists: false be a level turning the read down.
	held map[string]bool
}

func newLive(lc lvConf) lvLive {
	return lvLive{keys: true, paths: true, internal: lc.internal, held: map[string]bool{}}
}

// confirm reads path with key before the policy that restricts it is
// merged and wants the content want. It is how a row knows the restricted
// file exists: a later 200 exists: false for it can then be a level that
// conceals it, and not data that was never written. A file the row cannot
// read back is a fixture failure, not a gap. The row must not delete path
// afterwards.
func (l *lvLive) confirm(r *R, key, path, want string) {
	r.Helper()
	x := readFileAt(r, key, path, "")
	if !heldBy(x, want) {
		r.Fatalf("fixture: %s does not read back as %q before the policy restricts it (the data was not written): HTTP %d %s", path, want, x.status, x.body)
	}
	l.held[path] = true
}

// heldBy says whether x is a read that shows the file exists with content
// want.
func heldBy(x resp, want string) bool {
	if x.status != http.StatusOK {
		return false
	}
	c, ok := contentOf(x.body)
	return ok && c == want
}

func (l lvLive) on() bool { return l.enforced || l.wire() }

// wire is the wire signal alone: max_level on keys and level on files.
func (l lvLive) wire() bool { return l.keys && l.paths }

// probeConceal judges a read of the restricted file path, with content
// want, by a key whose max_level is below restricted: 404 NOT_FOUND or 403
// PATH_FORBIDDEN means levels are enforced (whether 403 is acceptable is
// for the strict checks to say), and so does 200 exists: false once the
// row confirmed the file exists (lv.confirm); 200 with the content means
// they are not. Anything else is a failure.
func probeConceal(r *R, lv *lvLive, x resp, path, want string) {
	r.Helper()
	enforced, err := concealVerdict(x, lv.held[path], want)
	if err != nil {
		r.Fatalf("level probe: %s: %v", path, err)
	}
	if enforced {
		lv.enforced = true
		r.Logf("level probe: the low key gets HTTP %d %s for restricted %s: levels enforced", x.status, x.errCode(), path)
		return
	}
	r.Logf("level probe: the low key reads restricted %s (200): concealment not enforced", path)
}

// concealVerdict is probeConceal's judgement of x: whether it shows levels
// enforced, or an error for a reply that is neither that nor the content.
// held says a higher key confirmed the file exists with content want.
func concealVerdict(x resp, held bool, want string) (bool, error) {
	switch {
	case levelDenied(x, held):
		return true, nil
	case x.status == http.StatusOK && absentBody(x.body):
		return false, fmt.Errorf("the low key reads the restricted file as 200 exists: false, but no higher key confirmed it exists with the expected content: a missing file is not concealment (fixture failure): %s", x.body)
	case x.status == http.StatusOK:
		if !heldBy(x, want) {
			return false, fmt.Errorf("the low key reads the restricted file as 200 without its content: %s", x.body)
		}
		return false, nil
	}
	return false, fmt.Errorf("the low key reads the restricted file: HTTP %d %s", x.status, x.body)
}

// levelDenied says whether x is how a read of a path above the key's
// max_level is turned down: 404 NOT_FOUND or 200 exists: false (the level
// is concealed and the file reads like a missing one; which of the two is
// K-3's to settle, see row 24) or 403 PATH_FORBIDDEN (it is not concealed).
// 200 exists: false is also how a file that was never written reads, so it
// counts only when held: a key that may read the file confirmed it exists
// (lv.confirm). Any other 404 or 403 (a missing route, OP_FORBIDDEN, ...) is
// not a level signal.
func levelDenied(x resp, held bool) bool {
	switch x.status {
	case http.StatusOK:
		return held && absentBody(x.body)
	case http.StatusNotFound:
		return x.errCode() == string(apierr.NotFound)
	case http.StatusForbidden:
		return x.errCode() == string(apierr.PathForbidden)
	}
	return false
}

func contentOf(b []byte) (string, bool) {
	var f struct {
		Content *string `json:"content"`
	}
	if json.Unmarshal(b, &f) != nil || f.Content == nil {
		return "", false
	}
	return *f.Content, true
}

const gapHighKey = "a key that asked for the restricted max_level has none on the wire and cannot read restricted paths (K-4 #160 Airing: IssueKey; I-6 siyao: max_level on the wire)"

// readHigh reads path at ref with a key that asked for the restricted
// level and wants content; level is the level of path at ref. While
// max_level is not on the wire (lv.keys false) the key may be level 1, so
// for a path above the default level a 404 NOT_FOUND or 403 PATH_FORBIDDEN
// is a gap, and readHigh says false; anything else than the content
// (another code, or any error for a path at the default level) is a
// failure.
func readHigh(r *R, lv *lvLive, key, path, ref string, level int, want string) bool {
	r.Helper()
	x := readFileAt(r, key, path, ref)
	if !lv.keys && level > lv.internal && levelDenied(x, lv.held[path]) {
		lv.enforced = true
		if !containsStr(r.gaps, gapHighKey) {
			r.gap("%s", gapHighKey)
		}
		r.Logf("the restricted-level key reads %s at %q: HTTP %d %s (no max_level on the key)", path, ref, x.status, x.errCode())
		return false
	}
	if x.status != http.StatusOK {
		r.Fatalf("read %s at %q with the restricted-level key: HTTP %d %s", path, ref, x.status, x.body)
	}
	if c, ok := contentOf(x.body); !ok || c != want {
		r.Fatalf("read %s at %q with the restricted-level key: want %q, got %s", path, ref, want, x.body)
	}
	return true
}

const (
	gapKeyLevel  = "POST /keys does not take max_level: the key comes back without max_level (K-4 #160 Airing: IssueKey; I-6 siyao: max_level on the wire)"
	gapPathLevel = "GET /files has no level on files (K-3 #159 Airing: read-side levels; I-6 siyao: level on the wire)"
)

// issueLevelKey issues a service key with max_level under the admin key.
// A key without max_level in the reply is a gap; the key is still usable
// for the checks that hold on every level.
func issueLevelKey(r *R, lv *lvLive, name string, paths, ops []string, level int) string {
	r.Helper()
	body := map[string]any{
		"name": name, "kind": "service", "principal": "app:" + name,
		"author_name": name, "author_email": name + "@example.com",
		"paths": paths, "ops": ops, "max_level": level,
	}
	x := E.do(r, http.MethodPost, "/api/v1/keys", E.adminKey, body, "key-"+name+"-"+runID)
	fellBack := false
	if x.status == http.StatusBadRequest && x.errCode() == string(apierr.InvalidArgument) &&
		bytes.Contains(x.body, []byte("max_level is not supported yet")) {
		// pgcore's placeholder before K-4: issue without it.
		if !containsStr(r.gaps, gapKeyLevel) {
			r.gap("%s", gapKeyLevel)
		}
		lv.keys = false
		fellBack = true
		delete(body, "max_level")
		x = E.do(r, http.MethodPost, "/api/v1/keys", E.adminKey, body, "key-"+name+"-nolevel-"+runID)
	}
	if x.status != http.StatusCreated {
		r.Fatalf("POST /keys %s (max_level %d): HTTP %d %s", name, level, x.status, x.body)
	}
	var k struct {
		Key struct {
			MaxLevel *int `json:"max_level"`
		} `json:"key"`
		Secret string `json:"secret"`
	}
	decode(r, x.body, &k)
	if !strings.HasPrefix(k.Secret, "hum_") {
		r.Fatalf("POST /keys returned no secret: %s", x.body)
	}
	switch {
	case fellBack:
		// Issued without max_level: whatever level the key has (none, or the
		// key default once I-6 sends the field while K-4 is not merged) is
		// not the one asked for, and that is the gap already recorded.
		if k.Key.MaxLevel != nil {
			r.Logf("%s was issued without max_level and has max_level %d (asked for %d)", name, *k.Key.MaxLevel, level)
		}
	case k.Key.MaxLevel == nil:
		if !containsStr(r.gaps, gapKeyLevel) {
			r.gap("%s", gapKeyLevel)
		}
		lv.keys = false
	case *k.Key.MaxLevel != level:
		r.Fatalf("POST /keys %s asked for max_level %d, the key has %d: %s", name, level, *k.Key.MaxLevel, x.body)
	}
	return k.Secret
}

// checkPathLevel reads path with key and checks its level. A reply
// without level is a gap; any other level than want is a failure. key
// asked for a max_level that covers path; while that did not reach the
// wire (lv.keys false) a 404 NOT_FOUND or 403 PATH_FORBIDDEN for a path
// above the default level is the same gap, not a failure. Any other error
// (a 404 with another code, OP_FORBIDDEN, ...) is a failure.
func checkPathLevel(r *R, lv *lvLive, key, path string, want int) {
	r.Helper()
	x := readFileAt(r, key, path, "")
	if !lv.keys && want > lv.internal && levelDenied(x, lv.held[path]) {
		lv.enforced = true
		if !containsStr(r.gaps, gapHighKey) {
			r.gap("%s", gapHighKey)
		}
		r.Logf("level of %s not checked: the key reading it gets HTTP %d %s", path, x.status, x.errCode())
		return
	}
	if x.status != http.StatusOK {
		r.Fatalf("read %s with a key that may read it: HTTP %d %s", path, x.status, x.body)
	}
	var f struct {
		Exists bool `json:"exists"`
		Level  *int `json:"level"`
	}
	decode(r, x.body, &f)
	if !f.Exists {
		r.Fatalf("read %s: exists false, but it was just merged (and no earlier read confirmed it exists, so this is not taken as a level): %s", path, x.body)
	}
	switch {
	case f.Level == nil:
		if !containsStr(r.gaps, gapPathLevel) {
			r.gap("%s", gapPathLevel)
		}
		lv.paths = false
	case *f.Level != want:
		r.Fatalf("%s reads back at level %d, but the merged .hum/policy.yaml puts it at %d (policy not compiled on merge: K-A #157 / K-1, Airing): %s",
			path, *f.Level, want, x.body)
	default:
		r.ok("%s reads back at level %d", path, want)
	}
}

// policyYAML is a /<repo>/.hum/policy.yaml (13.2) putting each prefix at
// level name lvName.
func policyYAML(lvName string, prefixes ...string) string {
	var b strings.Builder
	b.WriteString("rules:\n")
	for _, p := range prefixes {
		fmt.Fprintf(&b, "  - prefix: %s\n    classification: %s\n", p, lvName)
	}
	return b.String()
}

// ---------- raw HTTP for drafts and uploads ----------

func readFileAt(r *R, key, path, ref string) resp {
	r.Helper()
	q := "/api/v1/files?hints=false&path=" + url.QueryEscape(path)
	if ref != "" {
		q += "&ref=" + url.QueryEscape(ref)
	}
	return E.do(r, http.MethodGet, q, key, nil, "")
}

var idemN int

func idem(tag string) string {
	idemN++
	return fmt.Sprintf("%s-%s-%d", tag, runID, idemN)
}

func openDraftRaw(r *R, key, title string, paths []string) (string, int) {
	r.Helper()
	x := E.do(r, http.MethodPost, "/api/v1/drafts", key, map[string]any{"title": title, "paths": paths}, idem("draft"))
	if x.status != http.StatusCreated && x.status != http.StatusOK {
		r.Fatalf("open draft %q: HTTP %d %s", title, x.status, x.body)
	}
	var d struct {
		DraftID string `json:"draft_id"`
		Rev     int    `json:"rev"`
	}
	decode(r, x.body, &d)
	return d.DraftID, d.Rev
}

func writeRaw(r *R, key, draftID string, rev int, changes ...map[string]any) resp {
	r.Helper()
	return E.do(r, http.MethodPost, "/api/v1/drafts/"+draftID+"/changes", key,
		map[string]any{"expected_rev": rev, "changes": changes}, idem("chg"))
}

func mergeRaw(r *R, key, draftID string, rev int) resp {
	r.Helper()
	return E.do(r, http.MethodPost, "/api/v1/drafts/"+draftID+"/merge", key, map[string]any{"rev": rev}, idem("merge"))
}

func abandonRaw(r *R, key, draftID string) {
	r.Helper()
	x := E.do(r, http.MethodPost, "/api/v1/drafts/"+draftID+"/abandon", key, map[string]any{"reason": "e2e"}, idem("abandon"))
	if x.status != http.StatusOK {
		r.Fatalf("abandon draft %s: HTTP %d %s", draftID, x.status, x.body)
	}
}

func revOf(r *R, x resp) int {
	r.Helper()
	var v struct {
		Rev int `json:"rev"`
	}
	decode(r, x.body, &v)
	if v.Rev == 0 {
		r.Fatalf("no rev in %s", x.body)
	}
	return v.Rev
}

func seqOf(r *R, x resp) int64 {
	r.Helper()
	var v struct {
		Seq int64 `json:"seq"`
	}
	decode(r, x.body, &v)
	return v.Seq
}

// upload PUTs content into the draft's staging area.
func upload(r *R, key, draftID string, content []byte) resp {
	r.Helper()
	ctx, cancel := ctxT()
	defer cancel()
	p := "/api/v1/drafts/" + draftID + "/uploads/" + shaOf(content)
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, E.url+p, bytes.NewReader(content))
	if err != nil {
		r.Fatalf("request PUT %s: %v", p, err)
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/octet-stream")
	req.ContentLength = int64(len(content))
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		r.Fatalf("PUT %s: %v", p, err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	r.Logf("PUT %s -> %d %s", p, res.StatusCode, bytes.TrimSpace(b))
	return resp{status: res.StatusCode, hdr: res.Header, body: b}
}

func shaOf(b []byte) string {
	s := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(s[:])
}

func addBlob(path, sha string) map[string]any {
	return map[string]any{"path": path, "op": "add", "new_blob": sha}
}

// shape replaces every leaf of decoded JSON with its type, keeping keys,
// so two replies can be compared field by field.
func shape(v any) any {
	switch t := v.(type) {
	case map[string]any:
		m := make(map[string]any, len(t))
		for k, x := range t {
			m[k] = shape(x)
		}
		return m
	case []any:
		s := make([]any, len(t))
		for i, x := range t {
			s[i] = shape(x)
		}
		return s
	case nil:
		return "null"
	default:
		return fmt.Sprintf("%T", v)
	}
}

func shapeOf(r *R, b []byte) string {
	r.Helper()
	var v any
	decode(r, b, &v)
	out, _ := json.Marshal(shape(v))
	return string(out)
}

// sameReply checks two replies have the same status and fields.
func sameReply(r *R, what string, got, want resp) {
	r.Helper()
	if got.status != want.status {
		r.Fatalf("%s: HTTP %d, but %d for new content: %s vs %s", what, got.status, want.status, got.body, want.body)
	}
	if g, w := shapeOf(r, got.body), shapeOf(r, want.body); g != w {
		r.Fatalf("%s: fields differ from the reply for new content:\n  this: %s\n  new:  %s", what, g, w)
	}
}

var reqIDRe = regexp.MustCompile(`"request_id"\s*:\s*"[^"]*"`)

// normReply is a reply with request_id and the asked-for path blanked.
func normReply(x resp, path string) string {
	b := reqIDRe.ReplaceAll(x.body, []byte(`"request_id":"-"`))
	b = bytes.ReplaceAll(b, []byte(path), []byte("<path>"))
	var hs []string
	for k, v := range x.hdr {
		switch http.CanonicalHeaderKey(k) {
		case "Date", "X-Request-Id":
			continue
		}
		hs = append(hs, k+": "+strings.Join(v, ","))
	}
	sort.Strings(hs)
	return fmt.Sprintf("HTTP %d\n%s\n\n%s", x.status, strings.Join(hs, "\n"), b)
}

func containsStr(ss []string, s string) bool {
	for _, x := range ss {
		if x == s {
			return true
		}
	}
	return false
}

// blobLevels lists the levels at which blobs has a row for sha (in-process
// only: needs the database).
func blobLevels(r *R, sha string) []int {
	r.Helper()
	raw, err := hex.DecodeString(strings.TrimPrefix(sha, "sha256:"))
	if err != nil {
		r.Fatalf("bad hash %s", sha)
	}
	ctx, cancel := ctxT()
	defer cancel()
	rows, err := E.srv.Pool.Query(ctx, `SELECT level FROM blobs WHERE sha256 = $1 ORDER BY level`, raw)
	if err != nil {
		r.Fatalf("query blobs: %v", err)
	}
	defer rows.Close()
	var out []int
	for rows.Next() {
		var l int16
		if err := rows.Scan(&l); err != nil {
			r.Fatalf("scan blobs: %v", err)
		}
		out = append(out, int(l))
	}
	if err := rows.Err(); err != nil {
		r.Fatalf("query blobs: %v", err)
	}
	return out
}

// ---------- rows ----------

// Row 23 (#118 ★1): two keys at the restricted level whose paths are two
// disjoint restricted directories. A uploads a content and merges it; B
// uploading and merging the same content gets the same replies (status,
// fields) as for new content, and in a draft of its own B's uploads:check
// of that hash says need: true and new_blob of it is 422 BLOB_MISSING
// (D41, on every level). In-process the row also checks the content has
// exactly one blobs row, at the restricted level, and that object; against
// an external server that is left to the core tests (K-2 #158).
func TestRow23RestrictedDedup(t *testing.T) {
	r := row(t, 23, "v0.2 levels ★1: restricted dedup does not leak across keys")
	repo := repoName(23)
	E.createRepo(r, repo)
	lc := getLevels(r)
	lv := newLive(lc)
	dirA, dirB := "/"+repo+"/team-a/", "/"+repo+"/team-b/"
	admin2 := issueLevelKey(r, &lv, "lv-admin-"+repo, []string{"/"}, []string{"read", "write", "merge", "admin", "issue"}, lc.restricted)
	commit(r, E.client(admin2), repo, "restrict team-a and team-b", map[string]string{
		"/" + repo + "/.hum/policy.yaml": policyYAML(lc.restrictedName, dirA, dirB),
	})
	rw := []string{"read", "write", "merge"}
	keyA := issueLevelKey(r, &lv, "lv-a-"+repo, []string{dirA}, rw, lc.restricted)
	keyB := issueLevelKey(r, &lv, "lv-b-"+repo, []string{dirB}, rw, lc.restricted)

	// Same length, so size and line counts match and only the hash differs.
	shared := []byte("restricted shared content " + runID + "\n")
	fresh := []byte("restricted fresh content  " + runID + "\n")
	if len(shared) != len(fresh) {
		r.Fatalf("test bug: contents of different length")
	}
	hShared, hFresh := shaOf(shared), shaOf(fresh)

	// A uploads and merges the content.
	dA, revA := openDraftRaw(r, keyA, "A writes", []string{dirA})
	if x := upload(r, keyA, dA, shared); x.status != http.StatusCreated {
		r.Fatalf("A uploads the content: HTTP %d %s", x.status, x.body)
	}
	x := writeRaw(r, keyA, dA, revA, addBlob(dirA+"doc.txt", hShared))
	if x.status != http.StatusOK && x.status != http.StatusCreated {
		r.Fatalf("A writes %sdoc.txt: HTTP %d %s", dirA, x.status, x.body)
	}
	if x = mergeRaw(r, keyA, dA, revOf(r, x)); x.status != http.StatusOK {
		r.Fatalf("A merges: HTTP %d %s", x.status, x.body)
	}
	r.ok("A uploaded %s and merged it as %sdoc.txt", hShared[:15], dirA)
	checkPathLevel(r, &lv, keyA, dirA+"doc.txt", lc.restricted)

	// B, in a draft of its own, cannot learn the server has it (D41).
	d1, rev1 := openDraftRaw(r, keyB, "B probes", []string{dirB})
	x = E.do(r, http.MethodPost, "/api/v1/drafts/"+d1+"/uploads:check", keyB, map[string]any{
		"items": []map[string]any{{"path": dirB + "doc.txt", "sha256": hShared, "size": len(shared)}}}, "")
	if x.status != http.StatusOK {
		r.Fatalf("B uploads:check: HTTP %d %s", x.status, x.body)
	}
	var chk struct {
		Items []struct {
			SHA  string `json:"sha256"`
			Need *bool  `json:"need"`
		} `json:"items"`
	}
	decode(r, x.body, &chk)
	// A wrong answer here is a defect (openapi uploads:check, D41: need:
	// true on every level), not a missing piece: it is reported at the end
	// so the rest of the row still runs.
	var defects []string
	if len(chk.Items) != 1 || chk.Items[0].Need == nil || !*chk.Items[0].Need {
		defects = append(defects, fmt.Sprintf("B's uploads:check (own draft) of the hash A merged: want need: true, got %s", bytes.TrimSpace(x.body)))
		r.Logf("defect: %s", defects[len(defects)-1])
	} else {
		r.ok("B's uploads:check of the hash A merged says need: true")
	}
	x = writeRaw(r, keyB, d1, rev1, addBlob(dirB+"doc.txt", hShared))
	switch {
	case x.status == http.StatusUnprocessableEntity && x.errCode() == string(apierr.BlobMissing):
		r.ok("B's new_blob of that hash without uploading it is 422 BLOB_MISSING")
	case x.status == http.StatusOK || x.status == http.StatusCreated:
		defects = append(defects, fmt.Sprintf("B's new_blob of the hash A merged, never uploaded in B's draft, was accepted (HTTP %d); want 422 BLOB_MISSING (7.3, D41)", x.status))
		r.Logf("defect: %s", defects[len(defects)-1])
		// The draft now holds the file; start over in a clean one.
		abandonRaw(r, keyB, d1)
		d1, rev1 = openDraftRaw(r, keyB, "B writes shared", []string{dirB})
	default:
		r.Fatalf("B's new_blob of the hash A merged, not uploaded in B's draft: want 422 BLOB_MISSING, got HTTP %d %s", x.status, x.body)
	}

	// B uploads the same content and merges it ...
	upShared := upload(r, keyB, d1, shared)
	wShared := writeRaw(r, keyB, d1, rev1, addBlob(dirB+"doc.txt", hShared))
	if wShared.status != http.StatusOK && wShared.status != http.StatusCreated {
		r.Fatalf("B writes the content it uploaded: HTTP %d %s", wShared.status, wShared.body)
	}
	mShared := mergeRaw(r, keyB, d1, revOf(r, wShared))
	// ... and new content the same way, in another draft.
	d2, rev2 := openDraftRaw(r, keyB, "B writes new", []string{dirB})
	upFresh := upload(r, keyB, d2, fresh)
	wFresh := writeRaw(r, keyB, d2, rev2, addBlob(dirB+"new.txt", hFresh))
	if wFresh.status != http.StatusOK && wFresh.status != http.StatusCreated {
		r.Fatalf("B writes new content: HTTP %d %s", wFresh.status, wFresh.body)
	}
	mFresh := mergeRaw(r, keyB, d2, revOf(r, wFresh))
	if upFresh.status != http.StatusCreated || mFresh.status != http.StatusOK {
		r.Fatalf("B's upload and merge of new content: HTTP %d, %d", upFresh.status, mFresh.status)
	}
	sameReply(r, "B's upload of the content A has", upShared, upFresh)
	var u1, u2 struct {
		Size   int64  `json:"size"`
		IsText bool   `json:"is_text"`
		State  string `json:"state"`
	}
	decode(r, upShared.body, &u1)
	decode(r, upFresh.body, &u2)
	if u1 != u2 {
		r.Fatalf("B's upload replies differ beyond id and hash: %+v vs %+v (new content)", u1, u2)
	}
	sameReply(r, "B's write of the content A has", wShared, wFresh)
	sameReply(r, "B's merge of the content A has", mShared, mFresh)
	r.ok("B's upload, write and merge of the content A has answer like new content (HTTP %d/%d/%d, same fields)", upShared.status, wShared.status, mShared.status)
	if got := readMain(r, E.client(keyB), dirB+"doc.txt", ""); got != string(shared) {
		r.Fatalf("B reads %sdoc.txt as %q", dirB, got)
	}

	switch {
	case !lv.wire():
		// Concealment on reads (K-3) says nothing about storage per level
		// (K-2), so this waits for the wire, not for the behaviour probe.
		r.note("storage per level (one (h, %d) row, one object) not checked: max_level or level is not on the wire yet", lc.restricted)
	case E.srv == nil:
		r.note("one (h, %d) row and one object: not visible over HTTP; covered by the core tests of K-2 #158", lc.restricted)
	default:
		levels := blobLevels(r, hShared)
		if !reflect.DeepEqual(levels, []int{lc.restricted}) {
			r.Fatalf("blobs rows of the shared content are at levels %v, want exactly one at %d", levels, lc.restricted)
		}
		var sum core.Hash
		raw, _ := hex.DecodeString(strings.TrimPrefix(hShared, "sha256:"))
		copy(sum[:], raw)
		ctx, cancel := ctxT()
		defer cancel()
		plain, err1 := E.srv.Objects.Exists(ctx, store.BlobKey(int16(lc.restricted), sum, false))
		zst, err2 := E.srv.Objects.Exists(ctx, store.BlobKey(int16(lc.restricted), sum, true))
		if err1 != nil || err2 != nil {
			r.Fatalf("object store Exists: %v, %v", err1, err2)
		}
		if plain == zst {
			r.Fatalf("object of the shared content at level %d: plain %t, zstd %t; want exactly one", lc.restricted, plain, zst)
		}
		r.ok("the shared content has one blobs row, at level %d, and one object", lc.restricted)
	}
	if len(defects) > 0 {
		missing := ""
		if len(r.gaps) > 0 {
			missing = "; missing: " + strings.Join(r.gaps, "; ")
		}
		r.Fatalf("%s. verified: %s%s", strings.Join(defects, "; "), strings.Join(r.verified, "; "), missing)
	}
	r.finish()
}

// Row 24 (#118 ★3): a key that covers a restricted directory but whose
// max_level is below it reads a restricted file like a missing one: the
// single read is the same byte for byte as the reply for a restricted path
// that does not exist (request_id and the asked-for path aside; the two
// names have the same length so headers match too), and batch says exists:
// false for both. A missing path reads as 200 exists: false today and 8.3
// item 3 wants 404; the row accepts either for the missing path, as long as
// the restricted file reads the same (K-3 #159 to settle which).
func TestRow24RestrictedLooksAbsent(t *testing.T) {
	r := row(t, 24, "v0.2 levels ★3: a restricted file reads like a missing one")
	repo := repoName(24)
	E.createRepo(r, repo)
	lc := getLevels(r)
	lv := newLive(lc)
	secret := "/" + repo + "/secret/"
	have, none := secret+"aa.md", secret+"zz.md"
	admin2 := issueLevelKey(r, &lv, "lv-admin-"+repo, []string{"/"}, []string{"read", "write", "merge", "admin", "issue"}, lc.restricted)
	// The data first, confirmed by reading it back, then the policy: the
	// restricted file exists, so exists: false for it later is a level.
	commit(r, E.client(admin2), repo, "data", map[string]string{
		have:                    "restricted content\n",
		"/" + repo + "/open.md": "internal content\n",
	})
	lv.confirm(r, admin2, have, "restricted content\n")
	commit(r, E.client(admin2), repo, "restricted dir", map[string]string{
		"/" + repo + "/.hum/policy.yaml": policyYAML(lc.restrictedName, secret),
	})
	checkPathLevel(r, &lv, admin2, have, lc.restricted)
	low := issueLevelKey(r, &lv, "lv-low-"+repo, []string{"/" + repo + "/"}, []string{"read"}, lc.internal)
	if got := readMain(r, E.client(low), "/"+repo+"/open.md", ""); got != "internal content\n" {
		r.Fatalf("the internal key reads open.md as %q", got)
	}
	r.ok("the max_level %d key reads an internal file of the repo", lc.internal)

	xHave := readFileAt(r, low, have, "")
	xNone := readFileAt(r, low, none, "")
	bx := E.do(r, http.MethodPost, "/api/v1/files:batchGet", low, map[string]any{
		"files": []map[string]any{{"path": have}, {"path": none}}, "hints": false}, "")
	probeConceal(r, &lv, xHave, have, "restricted content\n")
	if !lv.on() {
		r.note("the internal key's reads of the restricted file were not judged: levels are not enforced yet (no max_level/level on the wire, and the internal key reads it: HTTP %d)", xHave.status)
		r.finish()
		return
	}
	// A missing path reads as 200 exists: false today, while 8.3 item 3
	// wants 404; which one is K-3's to settle. Until then the row compares
	// against whatever a missing path reads as now: the restricted file must
	// read the same, byte for byte.
	var missing string
	switch {
	case xNone.status == http.StatusNotFound && xNone.errCode() == string(apierr.NotFound):
		missing = "404 NOT_FOUND"
	case xNone.status == http.StatusOK && absentBody(xNone.body):
		missing = "200 exists: false"
		r.note("a missing path reads as 200 exists: false, not the 404 of 8.3 item 3; compared against that until K-3 (#159) settles it")
	default:
		r.Fatalf("read of a missing path under %s with the internal key: want 404 NOT_FOUND or 200 exists: false, got HTTP %d %s", secret, xNone.status, xNone.body)
	}
	if a, b := normReply(xHave, have), normReply(xNone, none); a != b {
		r.Fatalf("restricted %s (max_level %d key) and a missing path (%s) read differently:\n--- restricted ---\n%s\n--- missing ---\n%s", have, lc.internal, missing, a, b)
	}
	r.ok("single read of the restricted file with the max_level %d key: %s, byte for byte like a missing restricted path (request_id, path aside)", lc.internal, missing)
	if xHave.status == http.StatusNotFound && bytes.Contains(xHave.body, []byte("level")) {
		r.Fatalf("the 404 mentions a level: %s", xHave.body)
	}

	if bx.status != http.StatusOK {
		r.Fatalf("batchGet of the restricted file and a missing path: HTTP %d %s", bx.status, bx.body)
	}
	var br struct {
		Files []json.RawMessage `json:"files"`
	}
	decode(r, bx.body, &br)
	if len(br.Files) != 2 {
		r.Fatalf("batchGet: want 2 files, got %s", bx.body)
	}
	var f0 struct {
		Exists *bool `json:"exists"`
	}
	decode(r, br.Files[0], &f0)
	if f0.Exists == nil || *f0.Exists {
		r.Fatalf("batchGet of restricted %s with the internal key: want exists: false, got %s", have, br.Files[0])
	}
	i0 := strings.ReplaceAll(string(br.Files[0]), have, "<path>")
	i1 := strings.ReplaceAll(string(br.Files[1]), none, "<path>")
	if i0 != i1 {
		r.Fatalf("batchGet items differ: restricted %s, missing %s", br.Files[0], br.Files[1])
	}
	r.ok("batchGet: the restricted file is exists: false, byte for byte like the missing path")
	r.finish()
}

// Row 25 (#118 ★4): a merge with admin moves a directory from internal to
// restricted. Right after it, a max_level 1 key reading an old version gets
// 404; until the backfill job is done a max_level 2 key reads the old
// version (bytes still at level 1); after it every historical blob under
// the prefix has a (h, 2) row. The verify job's level_coverage check is not
// in this tree (internal/store/verify, S-3), so the row checks the same
// condition on the database in-process and does not run level_coverage.
func TestRow25Reclassify(t *testing.T) {
	r := row(t, 25, "v0.2 levels ★4: moving a directory to restricted hides old versions")
	repo := repoName(25)
	E.createRepo(r, repo)
	lc := getLevels(r)
	lv := newLive(lc)
	probe, notes := "/"+repo+"/probe/", "/"+repo+"/notes/"
	file := notes + "a.md"
	policyPath := "/" + repo + "/.hum/policy.yaml"
	admin2 := issueLevelKey(r, &lv, "lv-admin-"+repo, []string{"/"}, []string{"read", "write", "merge", "admin", "issue"}, lc.restricted)
	ac := E.client(admin2)
	// The data first, confirmed by reading it back, then the policy: the
	// files exist, so exists: false for them later is a level.
	s1 := commit(r, ac, repo, "notes v1", map[string]string{
		probe + "p.md":      "probe\n",
		file:                "notes v1\n",
		notes + "other.txt": "other v1\n",
	})
	lv.confirm(r, admin2, probe+"p.md", "probe\n")
	lv.confirm(r, admin2, file, "notes v1\n")
	commit(r, ac, repo, "restrict probe", map[string]string{policyPath: policyYAML(lc.restrictedName, probe)})
	s2 := commit(r, ac, repo, "notes v2", map[string]string{file: "notes v2\n"})
	checkPathLevel(r, &lv, admin2, probe+"p.md", lc.restricted)
	checkPathLevel(r, &lv, admin2, file, lc.internal)
	low := issueLevelKey(r, &lv, "lv-low-"+repo, []string{"/" + repo + "/"}, []string{"read"}, lc.internal)
	high := issueLevelKey(r, &lv, "lv-high-"+repo, []string{"/" + repo + "/"}, []string{"read"}, lc.restricted)
	noAdmin := issueLevelKey(r, &lv, "lv-noadmin-"+repo, []string{"/" + repo + "/"}, []string{"read", "write", "merge"}, lc.restricted)
	old := fmt.Sprintf("main@%d", s1)
	if got := readMain(r, E.client(low), file, old); got != "notes v1\n" {
		r.Fatalf("before the change the internal key reads %s at %s as %q", file, old, got)
	}
	r.ok("before the change: notes/ is internal, the max_level %d key reads %s at %s", lc.internal, file, old)
	probeConceal(r, &lv, readFileAt(r, low, probe+"p.md", ""), probe+"p.md", "probe\n")

	newPolicy := policyYAML(lc.restrictedName, probe, notes)
	if lv.on() {
		// Changing the compiled policy needs admin (13.3, D43).
		d, rev := openDraftRaw(r, noAdmin, "restrict notes without admin", []string{"/" + repo + "/"})
		x := writeRaw(r, noAdmin, d, rev, map[string]any{"path": policyPath, "op": "modify",
			"base_blob":   shaOf([]byte(policyYAML(lc.restrictedName, probe))),
			"content_b64": b64(newPolicy)})
		if x.status != http.StatusOK && x.status != http.StatusCreated {
			r.Fatalf("write .hum/policy.yaml with a non-admin key: HTTP %d %s", x.status, x.body)
		}
		x = mergeRaw(r, noAdmin, d, revOf(r, x))
		if x.status != http.StatusForbidden || x.errCode() != string(apierr.OpForbidden) || !bytes.Contains(x.body, []byte(`"need":"admin"`)) {
			r.Fatalf("merge of a policy change without admin: want 403 OP_FORBIDDEN need admin, got HTTP %d %s", x.status, x.body)
		}
		r.ok("merging the policy change without admin is 403 OP_FORBIDDEN, need admin")
		abandonRaw(r, noAdmin, d)
	} else {
		r.note("the admin check on policy changes was not run: levels are not enforced yet")
	}

	s3 := commit(r, ac, repo, "restrict notes", map[string]string{policyPath: newPolicy})
	r.ok("admin (max_level %d) merged notes/ -> %s at main@%d", lc.restricted, lc.restrictedName, s3)
	checkPathLevel(r, &lv, admin2, file, lc.restricted)

	// Right after the merge.
	lowOld := []resp{readFileAt(r, low, file, old), readFileAt(r, low, file, fmt.Sprintf("main@%d", s2)), readFileAt(r, low, file, "")}
	jobState := reclassJob(r, admin2, notes, lc)
	highReads := readHigh(r, &lv, high, file, old, lc.restricted, "notes v1\n")
	if lv.on() {
		for i, x := range lowOld {
			if x.status != http.StatusNotFound || x.errCode() != string(apierr.NotFound) {
				r.Fatalf("right after the change, the max_level %d key reads %s (version %d of 3): want 404 NOT_FOUND, got HTTP %d %s", lc.internal, file, i+1, x.status, x.body)
			}
		}
		r.ok("right after the change the max_level %d key gets 404 for %s at %s, main@%d and the head", lc.internal, file, old, s2)
	} else {
		r.note("the max_level %d key's reads after the change were not judged: levels are not enforced yet (HTTP %d)", lc.internal, lowOld[0].status)
	}
	switch {
	case !highReads:
		r.note("the max_level %d key's read of %s at %s right after the change not judged: the key has no max_level", lc.restricted, file, old)
	case jobState == "":
		r.ok("the max_level %d key reads %s at %s right after the change (job state not visible)", lc.restricted, file, old)
	case jobState == "done":
		r.note("the backfill job was already done when first listed, so \"read before it is done\" is not proven")
		r.ok("the max_level %d key reads %s at %s after the change", lc.restricted, file, old)
	default:
		r.ok("the max_level %d key reads %s at %s while the backfill job is %s", lc.restricted, file, old, jobState)
	}

	if !lv.on() || jobState == "" {
		r.note("the backfill job was not driven to the end: levels are not enforced yet or the job is not listed")
		r.finish()
		return
	}
	waitReclass(r, admin2, notes, lc)
	if x := readFileAt(r, low, file, old); x.status != http.StatusNotFound || x.errCode() != string(apierr.NotFound) {
		r.Fatalf("after the job the max_level %d key reads %s at %s: want 404 NOT_FOUND, got HTTP %d %s", lc.internal, file, old, x.status, x.body)
	}
	if readHigh(r, &lv, high, file, old, lc.restricted, "notes v1\n") {
		r.ok("after the job: max_level %d still reads the old version, max_level %d still gets 404", lc.restricted, lc.internal)
	} else {
		r.ok("after the job: max_level %d still gets 404 (the max_level %d read waits for the key's level)", lc.internal, lc.restricted)
	}
	if E.srv == nil {
		r.note("every historical blob at level %d: not visible over HTTP against an external server; level_coverage (S-3) covers it", lc.restricted)
	} else {
		missing := blobsMissingAt(r, notes, lc.restricted)
		if len(missing) > 0 {
			r.Fatalf("after the job, %d historical blob(s) under %s have no level %d row: %v", len(missing), notes, lc.restricted, missing)
		}
		r.ok("after the job every historical blob under %s has a level %d row", notes, lc.restricted)
	}
	r.note("level_coverage itself not run: internal/store/verify is not in this tree (S-3)")
	r.finish()
}

func b64(s string) string { return *client.InlineContent([]byte(s)) }

const gapReclass = "GET /admin/reclassifications is %s (I-6 siyao: route; K-5 Airing: the backfill job)"

// reclassJob finds the backfill job of prefix in GET /admin/reclassifications
// and returns its state; "" when the route is a placeholder or lists no
// job for prefix (a gap either way).
func reclassJob(r *R, key, prefix string, lc lvConf) string {
	r.Helper()
	x := E.do(r, http.MethodGet, "/api/v1/admin/reclassifications?prefix="+url.QueryEscape(prefix), key, nil, "")
	switch {
	case x.routeMissing():
		r.gap(gapReclass, "not served")
		return ""
	case x.status == http.StatusServiceUnavailable && x.errCode() == string(apierr.Unavailable):
		r.gap(gapReclass, "the 503 UNAVAILABLE placeholder")
		return ""
	case x.status != http.StatusOK:
		r.Fatalf("GET /admin/reclassifications: HTTP %d %s", x.status, x.body)
	}
	var l struct {
		Jobs []struct {
			Prefix string `json:"prefix"`
			From   int    `json:"from"`
			To     int    `json:"to"`
			State  string `json:"state"`
		} `json:"jobs"`
	}
	decode(r, x.body, &l)
	for _, j := range l.Jobs {
		if j.Prefix == prefix && j.State != "superseded" {
			if j.From != lc.internal || j.To != lc.restricted {
				r.Fatalf("backfill job of %s goes %d -> %d, want %d -> %d: %s", prefix, j.From, j.To, lc.internal, lc.restricted, x.body)
			}
			if j.State == "failed" {
				r.Fatalf("backfill job of %s failed: %s", prefix, x.body)
			}
			return j.State
		}
	}
	// The route answers but lists no job: the route (I-6) is in, the job
	// that the policy merge should start (K-5) is not.
	r.gap("GET /admin/reclassifications lists no job for %s after the change (K-5 Airing: the backfill job): %s", prefix, bytes.TrimSpace(x.body))
	return ""
}

// waitReclass runs the job to the end: in-process it calls ReclassifyStep
// (internal/testserver runs no background loop); against an external humd
// it waits for humd's loop.
func waitReclass(r *R, key, prefix string, lc lvConf) {
	r.Helper()
	deadline := time.Now().Add(90 * time.Second)
	for {
		if E.srv != nil {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			_, err := E.srv.Core.ReclassifyStep(ctx, time.Now(), 500)
			cancel()
			if err != nil {
				r.Fatalf("ReclassifyStep: %v", err)
			}
		}
		st := reclassJob(r, key, prefix, lc)
		if st == "" {
			r.Fatalf("the backfill job of %s was listed, then disappeared from GET /admin/reclassifications", prefix)
		}
		if st == "done" {
			r.ok("the backfill job of %s is done", prefix)
			return
		}
		if time.Now().After(deadline) {
			r.Fatalf("the backfill job of %s is still %s after 90s", prefix, st)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// blobsMissingAt lists blobs of every path_versions row under prefix (all
// lines, all versions) that have no row at level.
func blobsMissingAt(r *R, prefix string, level int) []string {
	r.Helper()
	ctx, cancel := ctxT()
	defer cancel()
	rows, err := E.srv.Pool.Query(ctx, `
		SELECT DISTINCT encode(pv.blob, 'hex')
		FROM path_versions pv JOIN paths p ON p.path_id = pv.path_id
		WHERE left(p.path, char_length($1::text)) = $1::text
		  AND NOT EXISTS (SELECT 1 FROM blobs b WHERE b.sha256 = pv.blob AND b.level = $2)`,
		prefix, int16(level))
	if err != nil {
		r.Fatalf("query path_versions: %v", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var h string
		if err := rows.Scan(&h); err != nil {
			r.Fatalf("scan: %v", err)
		}
		out = append(out, h)
	}
	if err := rows.Err(); err != nil {
		r.Fatalf("query path_versions: %v", err)
	}
	return out
}
