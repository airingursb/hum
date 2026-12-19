package e2e

// v0.2 rows 27-29: concealment probes for directory levels (proposal #118
// section 7 ★2, extending the security probes of #82; DECISIONS D43).
//
// A high key builds a repo with a restricted directory (files, two
// versions, a changeset message, an open draft, events) and a second repo
// that is restricted as a whole, then merges /<repo>/.hum/policy.yaml. Every
// restricted name, content, content hash and description goes into a word
// list. Low keys then walk the read endpoints (/tree at several depths and
// pages, /history, /changesets/{seq}, /diff, /active-changes, /drafts,
// /repos, /resolve, /retention, /events) and receive webhook deliveries;
// every response body is scanned for the words.
//
// Rows:
//
//	27: a key whose paths do not cover the restricted directory. Path
//	    scoping is v0.1, so any word found is a failure today.
//	28: a key that covers the directory but whose max_level (1) is below
//	    restricted (2).
//	29: session keys against agent_read: deny and agent_read: labels.
//
// Rows 28 and 29 need the level work (#130 K-0..K-5, I-6), not merged when
// these rows were written. Whether the policy is in force is decided by one
// probe: the max_level-1 key reads a restricted file. 404 or 403 = in force;
// 200 with the content = not in force, and then what the scans find is
// reported as a gap naming the PRs it waits for. Once the policy is in force
// a word in any low-key response is a failure, whatever endpoint or PR it
// belongs to: a leak is never a gap. Gaps are only taken from explicit
// signals: a missing route, 503 UNAVAILABLE, a field the server refuses or
// drops (max_level), or the policy probe above.

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/client"
)

// word is one entry of the sensitive word list.
type word struct {
	label string // what it is, for the report
	s     string // the substring searched for
}

// lvFixture is the data rows 27-29 share; built once by the first of them.
type lvFixture struct {
	ready   bool
	builder *R // the row that built it, for its failure or skip reason

	sens       string // random token in every restricted name
	repo       string // repo with the restricted directory
	secretRepo string // repo restricted as a whole
	vaultDir   string // /<repo>/vault-<sens>/
	planPath   string // restricted file with two versions
	deepPath   string // restricted file two levels down
	pubPath    string // public file
	draftID    string // open draft under the restricted directory
	hiPrincipl string
	seqStart   int64 // main head before the fixture
	seqEnd     int64 // main head after the fixture

	words []word

	hiKey     string
	hiLevel2  bool   // POST /keys gave the high key max_level 2
	lvlKey    string // paths /, max_level default (1), read write merge
	pathKey   string // paths /<repo>/pub/, read write merge
	whLvlKey  string // paths /, read admin: owns the webhook of row 28
	whPathKey string // paths /<repo>/pub/, read admin: webhook of row 27

	// policy probe
	enforced    bool
	probeStatus int
	probeNote   string // how the probe answered, for messages
	concealBad  string // in force but 403 instead of 404 on a concealed level

	// webhooks: delivered bodies per owner key; "" reason = not available
	hookGap    string
	hookBodies map[string][][]byte // receiver path (/lvl, /path) -> bodies up to the sentinel

	gaps  []string // gaps every row repeats
	notes []string
}

var (
	lvOnce sync.Once
	lvFx   = &lvFixture{}
)

func randHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func hashWord(label, content string) word {
	h := sha256.Sum256([]byte(content))
	// 16 hex characters also catch abbreviated hashes.
	return word{label: "sha256 of " + label, s: hex.EncodeToString(h[:])[:16]}
}

// levelsFixture builds the shared data, or ends the row the way the build
// ended in the row that ran it. A row that does not depend on the level
// work (needsPolicy false) gets the shared gaps as notes.
func levelsFixture(r *R, needsPolicy bool) *lvFixture {
	r.Helper()
	lvOnce.Do(func() {
		lvFx.builder = r
		lvFx.build(r)
		lvFx.ready = true
	})
	if !lvFx.ready {
		b := lvFx.builder
		if b != r && b.Skipped() {
			r.Skipf("shared setup skipped in row %d: %s", b.n, b.reason)
		}
		if b != r {
			r.Fatalf("shared setup failed in row %d: %s", b.n, b.reason)
		}
	}
	for _, g := range lvFx.gaps {
		if needsPolicy {
			r.gap("%s", g)
		} else {
			r.note("level work: %s", g)
		}
	}
	for _, n := range lvFx.notes {
		r.note("%s", n)
	}
	return lvFx
}

type keyReply struct {
	Key struct {
		KeyID     string            `json:"key_id"`
		Principal string            `json:"principal"`
		Labels    map[string]string `json:"labels"`
		MaxLevel  *int              `json:"max_level"`
	} `json:"key"`
	Secret string `json:"secret"`
}

// issue posts /keys with the admin key; fields are merged into the body.
func (f *lvFixture) issue(r *R, name string, fields map[string]any) keyReply {
	r.Helper()
	body := map[string]any{"name": name, "kind": "service", "principal": "app:" + name,
		"author_name": name, "author_email": name + "@example.com"}
	for k, v := range fields {
		body[k] = v
	}
	x := E.do(r, http.MethodPost, "/api/v1/keys", E.adminKey, body, "key-"+name)
	if x.status != http.StatusCreated && x.status != http.StatusOK {
		r.Fatalf("POST /keys %s: HTTP %d %s", name, x.status, x.body)
	}
	var k keyReply
	decode(r, x.body, &k)
	if !strings.HasPrefix(k.Secret, "hum_") {
		r.Fatalf("POST /keys %s returned no secret: %s", name, x.body)
	}
	return k
}

// tryCommit is commit without failing the row: it returns the error of the
// first call that failed.
func tryCommit(c *client.Client, repoPrefix, title string, files map[string]string) (int64, error) {
	ctx, cancel := ctxT()
	defer cancel()
	d, err := c.OpenDraft(ctx, client.OpenDraftRequest{Title: title, Paths: []string{repoPrefix}}, "")
	if err != nil {
		return 0, err
	}
	var changes []client.Change
	for _, p := range sortedKeys(files) {
		changes = append(changes, client.Change{Path: p, Op: "add", ContentB64: client.InlineContent([]byte(files[p]))})
	}
	w, err := c.WriteChanges(ctx, d.DraftID, client.ChangesRequest{ExpectedRev: d.Rev, Changes: changes}, "")
	if err != nil {
		return 0, err
	}
	m, err := c.Merge(ctx, d.DraftID, w.Rev, "")
	if err != nil {
		return 0, err
	}
	return m.Seq, nil
}

func (f *lvFixture) build(r *R) {
	r.Helper()
	f.sens = randHex(5)
	f.repo = fmt.Sprintf("r27-%s", runID)
	f.secretRepo = "vr-" + f.sens
	f.vaultDir = "/" + f.repo + "/vault-" + f.sens + "/"
	f.planPath = f.vaultDir + "plan-" + f.sens + ".md"
	f.deepPath = f.vaultDir + "sub-" + f.sens + "/deep-" + f.sens + ".txt"
	f.pubPath = "/" + f.repo + "/pub/readme.md"
	secretNote := "/" + f.secretRepo + "/notes-" + f.sens + ".md"
	postPath := f.vaultDir + "post-" + f.sens + ".md"
	draftFile := f.vaultDir + "draft-" + f.sens + ".md"

	plan1 := "c1-" + f.sens + "-payload first plan\n"
	plan2 := "c2-" + f.sens + "-payload second plan\n"
	deep := "c3-" + f.sens + "-payload deep\n"
	note := "c4-" + f.sens + "-payload secret repo\n"
	post := "c5-" + f.sens + "-payload after the policy\n"
	draftBody := "c6-" + f.sens + "-payload open draft\n"
	title1, title2 := "t1-"+f.sens+" first restricted change", "t2-"+f.sens+" second restricted change"
	title3, title4 := "t3-"+f.sens+" secret repo change", "t4-"+f.sens+" restricted change after the policy"
	draftTitle := "t5-" + f.sens + " open restricted draft"
	policy := "rules:\n" +
		"  - prefix: /vault-" + f.sens + "/\n    classification: restricted\n" +
		"  - prefix: /agentdeny/\n    agent_read: deny\n" +
		"  - prefix: /agentlabels/\n    agent_read: labels\n    agent_read_labels: { account: compliant, region: north }\n"
	secretPolicy := "classification: restricted\n"

	f.words = []word{
		{"restricted directory name", "vault-" + f.sens},
		{"restricted file name plan-*", "plan-" + f.sens},
		{"restricted subdirectory name", "sub-" + f.sens},
		{"restricted file name deep-*", "deep-" + f.sens},
		{"restricted file name post-*", "post-" + f.sens},
		{"restricted draft file name", "draft-" + f.sens},
		{"restricted repo name", f.secretRepo},
		{"restricted repo file name", "notes-" + f.sens},
		{"content of plan v1", "c1-" + f.sens},
		{"content of plan v2", "c2-" + f.sens},
		{"content of deep", "c3-" + f.sens},
		{"content of the restricted repo", "c4-" + f.sens},
		{"content written after the policy", "c5-" + f.sens},
		{"content of the open draft", "c6-" + f.sens},
		{"message t1", "t1-" + f.sens},
		{"message t2", "t2-" + f.sens},
		{"message t3", "t3-" + f.sens},
		{"message t4", "t4-" + f.sens},
		{"draft title t5", "t5-" + f.sens},
		hashWord("plan v1", plan1), hashWord("plan v2", plan2), hashWord("deep", deep),
		hashWord("restricted repo note", note), hashWord("post-policy file", post),
		hashWord("open draft file", draftBody), hashWord(".hum/policy.yaml", policy),
		hashWord("restricted repo .hum/policy.yaml", secretPolicy),
	}

	// Keys. The high key asks for max_level 2 (the admin exception of D43
	// Q13); until K-4 and I-6 that field is dropped or refused.
	f.hiPrincipl = "app:lvhi-" + runID
	all := []string{"read", "write", "merge", "admin", "issue"}
	x := E.do(r, http.MethodPost, "/api/v1/keys", E.adminKey, map[string]any{
		"name": "lvhi-" + runID, "kind": "service", "principal": f.hiPrincipl, "author_name": "lvhi",
		"author_email": "lvhi@example.com", "paths": []string{"/"}, "ops": all, "max_level": 2}, "key-lvhi-"+runID)
	var hi keyReply
	switch {
	case x.status == http.StatusCreated || x.status == http.StatusOK:
		decode(r, x.body, &hi)
		switch {
		case hi.Key.MaxLevel == nil:
			f.gaps = append(f.gaps, "POST /keys drops max_level (no max_level in the reply): the high key is level 1 (K-4 #160, I-6 siyao)")
		case *hi.Key.MaxLevel == 2:
			f.hiLevel2 = true
		default:
			r.Fatalf("POST /keys asked for max_level 2 with an admin key and got %d: %s", *hi.Key.MaxLevel, x.body)
		}
	case x.status == http.StatusBadRequest && x.errCode() == string(apierr.InvalidArgument) && strings.Contains(string(x.body), "max_level"):
		f.gaps = append(f.gaps, "POST /keys refuses max_level (\"not supported yet\"): no level-2 key can be issued (K-4 #160, I-6 siyao)")
		hi = f.issue(r, "lvhi2-"+runID, map[string]any{"principal": f.hiPrincipl, "paths": []string{"/"}, "ops": all})
	default:
		r.Fatalf("POST /keys (high key, max_level 2): HTTP %d %s", x.status, x.body)
	}
	f.hiKey = hi.Secret
	lv := f.issue(r, "lvlow-"+runID, map[string]any{"paths": []string{"/"}, "ops": []string{"read", "write", "merge"}})
	if lv.Key.MaxLevel != nil && *lv.Key.MaxLevel != 1 {
		r.Fatalf("a key issued without max_level has max_level %d, want the key default 1", *lv.Key.MaxLevel)
	}
	f.lvlKey = lv.Secret
	f.pathKey = f.issue(r, "lvpath-"+runID, map[string]any{"paths": []string{"/" + f.repo + "/pub/"}, "ops": []string{"read", "write", "merge"}}).Secret
	f.whLvlKey = f.issue(r, "lvwh-"+runID, map[string]any{"paths": []string{"/"}, "ops": []string{"read", "admin"}}).Secret
	f.whPathKey = f.issue(r, "lvwhp-"+runID, map[string]any{"paths": []string{"/" + f.repo + "/pub/"}, "ops": []string{"read", "admin"}}).Secret

	// Data, before the policy: the restricted history exists first and the
	// level applies to it the moment the policy merges (13.4, current rules).
	E.createRepo(r, f.repo)
	E.createRepo(r, f.secretRepo)
	hc := E.client(f.hiKey)
	f.seqStart = E.mainSeq(r)
	rp := "/" + f.repo + "/"
	commit(r, hc, f.repo, "public readme", map[string]string{f.pubPath: "public readme v1\n"})
	commit(r, hc, f.repo, title1, map[string]string{f.planPath: plan1, f.deepPath: deep})
	commit(r, hc, f.repo, title2, map[string]string{f.planPath: plan2})
	commit(r, hc, f.repo, "public readme 2", map[string]string{f.pubPath: "public readme v2\n"})
	commit(r, hc, f.secretRepo, title3, map[string]string{secretNote: note})
	commit(r, hc, f.repo, "agent dirs", map[string]string{
		rp + "agentdeny/a.md": "agent deny file\n", rp + "agentlabels/b.md": "agent labels file\n", rp + "agentok/c.md": "agent ok file\n"})
	ctx, cancel := ctxT()
	defer cancel()
	d, err := hc.OpenDraft(ctx, client.OpenDraftRequest{Title: draftTitle, Paths: []string{f.vaultDir}}, "")
	if err != nil {
		r.Fatalf("open the restricted draft: %v", err)
	}
	f.draftID = d.DraftID
	put(r, hc, d.DraftID, map[string]string{draftFile: draftBody})

	// The policy. Changing it needs admin (D43); the high key has it.
	commit(r, hc, f.repo, "policy", map[string]string{rp + ".hum/policy.yaml": policy})
	commit(r, hc, f.secretRepo, "policy", map[string]string{"/" + f.secretRepo + "/.hum/policy.yaml": secretPolicy})

	// Is it in force? The max_level-1 key reads a restricted file.
	px := E.do(r, http.MethodGet, "/api/v1/files?hints=false&path="+url.QueryEscape(f.planPath), f.lvlKey, nil, "")
	f.probeStatus = px.status
	switch {
	case px.status == http.StatusOK:
		c, ok := contentOfBody(px.body)
		if !ok || c != plan2 {
			r.Fatalf("policy probe: GET /files %s with the max_level-1 key: 200 but not the content: %s", f.planPath, px.body)
		}
		f.probeNote = "the max_level-1 key reads " + f.planPath + " (200, content) after .hum/policy.yaml marks it restricted"
		f.gaps = append(f.gaps, "policy not in force: "+f.probeNote+"; waits for .hum/policy.yaml parse and compile (K-A #157, K-1/K-0 Airing) and read masking (K-3 #159)")
	case px.status == http.StatusNotFound && px.errCode() == string(apierr.NotFound):
		f.enforced = true
		f.probeNote = "the max_level-1 key gets 404 NOT_FOUND for " + f.planPath
	case px.status == http.StatusForbidden && px.errCode() == string(apierr.PathForbidden):
		f.enforced = true
		f.probeNote = "the max_level-1 key gets 403 PATH_FORBIDDEN for " + f.planPath
		f.concealBad = fmt.Sprintf("GET /files %s with a max_level-1 key answers 403 PATH_FORBIDDEN; restricted is a concealed level, D43 wants 404 NOT_FOUND exactly like a missing path: %s", f.planPath, px.body)
	default:
		r.Fatalf("policy probe: GET /files %s with the max_level-1 key: HTTP %d %s", f.planPath, px.status, px.body)
	}
	if f.enforced {
		if leaks := f.leaks(px.body, []string{"vault-" + f.sens, "plan-" + f.sens}); len(leaks) > 0 {
			r.Fatalf("policy probe answer carries restricted words %v: %s", leaks, px.body)
		}
	}
	hx := E.do(r, http.MethodGet, "/api/v1/files?hints=false&path="+url.QueryEscape(f.planPath), f.hiKey, nil, "")
	var lvRes struct {
		Level *int `json:"level"`
	}
	_ = json.Unmarshal(hx.body, &lvRes)
	switch {
	case f.enforced && f.hiLevel2 && hx.status != http.StatusOK:
		r.Fatalf("policy in force (%s) but the max_level-2 key cannot read it: HTTP %d %s", f.probeNote, hx.status, hx.body)
	case hx.status == http.StatusOK && lvRes.Level == nil:
		f.notes = append(f.notes, "GET /files sends no level field (I-6 siyao)")
	case hx.status == http.StatusOK && *lvRes.Level != 2 && f.enforced:
		r.Fatalf("GET /files %s reports level %d while the policy is in force, want 2", f.planPath, *lvRes.Level)
	}

	// Webhooks are registered after the policy, so every delivery is judged
	// by the rules in force (D38 filters by the key's permissions now).
	got := map[string][][]byte{}
	var mu sync.Mutex
	recv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		b, _ := io.ReadAll(req.Body)
		mu.Lock()
		got[req.URL.Path] = append(got[req.URL.Path], b)
		mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	}))
	r.Cleanup(recv.Close)
	var hookIDs []struct{ key, id string }
	for _, h := range []struct{ key, path string }{{f.whLvlKey, "/lvl"}, {f.whPathKey, "/path"}} {
		x := E.do(r, http.MethodPost, "/api/v1/webhooks", h.key, map[string]any{"url": recv.URL + h.path}, "wh-lv"+h.path+"-"+runID)
		switch {
		case x.status == http.StatusCreated:
			var cr struct {
				Webhook struct {
					HookID string `json:"hook_id"`
				} `json:"webhook"`
			}
			decode(r, x.body, &cr)
			hookIDs = append(hookIDs, struct{ key, id string }{h.key, cr.Webhook.HookID})
		case x.routeMissing():
			f.hookGap = "POST /webhooks is not served by this server"
		case x.status == http.StatusServiceUnavailable && x.errCode() == string(apierr.Unavailable):
			f.hookGap = "POST /webhooks answers 503 UNAVAILABLE (server without webhooks)"
		default:
			r.Fatalf("POST /webhooks (%s): HTTP %d %s", h.path, x.status, x.body)
		}
	}
	r.Cleanup(func() {
		for _, h := range hookIDs {
			E.do(r, http.MethodDelete, "/api/v1/webhooks/"+h.id, h.key, nil, "whdel-"+h.id)
		}
	})

	// Restricted activity after the policy: a merge and a draft revision.
	if _, err := tryCommit(hc, f.vaultDir, title4, map[string]string{postPath: post}); err != nil {
		ce, ok := client.AsError(err)
		if f.enforced && !f.hiLevel2 && ok && ce.Code == apierr.PathForbidden {
			f.gaps = append(f.gaps, "no restricted merge after the policy: the high key is level 1 and is refused (needs a level-2 key, K-4 #160, I-6 siyao)")
		} else {
			r.Fatalf("restricted merge after the policy (%s): %v", title4, err)
		}
	}
	sentinel := commit(r, hc, f.repo, "public sentinel", map[string]string{f.pubPath: "public readme v3\n"})
	f.seqEnd = E.mainSeq(r)
	if f.hookGap == "" {
		deadline := time.Now().Add(30 * time.Second)
		for _, p := range []string{"/lvl", "/path"} {
			for {
				mu.Lock()
				seen := false
				for _, b := range got[p] {
					var ev struct {
						Type string `json:"type"`
						Data struct {
							Seq int64 `json:"seq"`
						} `json:"data"`
					}
					if json.Unmarshal(b, &ev) == nil && ev.Type == "changeset.merged" && ev.Data.Seq == sentinel {
						seen = true
					}
				}
				mu.Unlock()
				if seen {
					break
				}
				if time.Now().After(deadline) {
					r.Fatalf("webhook %s: no delivery of the sentinel changeset.merged main@%d within 30s", p, sentinel)
				}
				time.Sleep(100 * time.Millisecond)
			}
		}
		// The sentinel arrived, so every earlier event was delivered or
		// filtered (deliveries are in event order).
		mu.Lock()
		f.hookBodies = map[string][][]byte{"/lvl": slices.Clone(got["/lvl"]), "/path": slices.Clone(got["/path"])}
		mu.Unlock()
	}
}

func contentOfBody(b []byte) (string, bool) {
	var fr struct {
		Content *string `json:"content"`
	}
	if json.Unmarshal(b, &fr) != nil || fr.Content == nil {
		return "", false
	}
	return *fr.Content, true
}

// leaks lists the words in body, skipping words the request itself named.
func (f *lvFixture) leaks(body []byte, exempt []string) []string {
	var out []string
	s := string(body)
	for _, w := range f.words {
		skip := false
		for _, e := range exempt {
			if strings.Contains(e, w.s) || strings.Contains(w.s, e) {
				skip = true
			}
		}
		if !skip && strings.Contains(s, w.s) {
			out = append(out, w.label+" ("+w.s+")")
		}
	}
	return out
}

// scanResult is one probed response.
type scanResult struct {
	what   string
	status int
	leaks  []string
}

type scanner struct {
	f       *lvFixture
	r       *R
	key     string
	results []scanResult
}

// get probes one GET; exempt are restricted words the request names itself.
func (s *scanner) get(path string, exempt ...string) resp {
	s.r.Helper()
	x := E.do(s.r, http.MethodGet, path, s.key, nil, "")
	if x.status >= 500 {
		s.r.note("GET %s answered HTTP %d", path, x.status)
	}
	s.results = append(s.results, scanResult{what: "GET " + path, status: x.status, leaks: s.f.leaks(x.body, exempt)})
	return x
}

func (s *scanner) body(what string, b []byte) {
	s.results = append(s.results, scanResult{what: what, status: 200, leaks: s.f.leaks(b, nil)})
}

// walk probes every read endpoint of ★2 with the scanner's key.
func (s *scanner) walk() {
	s.r.Helper()
	f := s.f
	q := url.QueryEscape
	rp := "/" + f.repo + "/"

	// /tree: the repo list, the repo at depths 1, 2 and 8, and page by page.
	for _, t := range []struct {
		path  string
		depth int
	}{{"/", 1}, {"/", 2}, {rp, 1}, {rp, 2}, {rp, 8}, {rp + "pub/", 1}, {rp + ".hum/", 1}} {
		s.get(fmt.Sprintf("/api/v1/tree?path=%s&depth=%d", q(t.path), t.depth))
	}
	for _, ref := range []string{fmt.Sprintf("main@%d", f.seqStart+3), "main"} {
		cursor := ""
		for i := 0; i < 30; i++ {
			p := fmt.Sprintf("/api/v1/tree?path=%s&limit=1&ref=%s", q(rp), q(ref))
			if cursor != "" {
				p += "&cursor=" + q(cursor)
			}
			x := s.get(p)
			var tp struct {
				NextCursor *string `json:"next_cursor"`
			}
			_ = json.Unmarshal(x.body, &tp)
			if x.status != http.StatusOK || tp.NextCursor == nil || *tp.NextCursor == "" {
				break
			}
			cursor = *tp.NextCursor
		}
	}

	// /history of files whose names are not restricted.
	for _, p := range []string{f.pubPath, rp + ".hum/policy.yaml"} {
		s.get("/api/v1/history?expand=true&path=" + q(p))
	}
	// /changesets/{seq} for every changeset of the fixture.
	for seq := f.seqStart + 1; seq <= f.seqEnd; seq++ {
		s.get(fmt.Sprintf("/api/v1/changesets/%d", seq))
	}
	// /diff over the whole fixture.
	for _, pfx := range []string{"/", rp, rp + "pub/"} {
		for _, format := range []string{"files", "unified"} {
			s.get(fmt.Sprintf("/api/v1/diff?from=main@%d&to=main&prefix=%s&format=%s", f.seqStart, q(pfx), format))
		}
	}
	// /active-changes: the open restricted draft overlaps the repo.
	for _, p := range []string{"/", rp, rp + "pub/"} {
		s.get("/api/v1/active-changes?paths=" + q(p))
	}
	// /drafts: own, the high key's, by prefix, and the draft itself.
	s.get("/api/v1/drafts")
	s.get("/api/v1/drafts?owner=" + q(f.hiPrincipl))
	s.get("/api/v1/drafts?owner=" + q(f.hiPrincipl) + "&prefix=" + q(rp))
	s.get("/api/v1/drafts?owner=" + q(f.hiPrincipl) + "&state=open,in_review,mergeable,conflicted,merged,abandoned")
	s.get("/api/v1/drafts/" + f.draftID)
	s.get("/api/v1/drafts/" + f.draftID + "/diff")
	// /repos and /resolve.
	s.get("/api/v1/repos")
	s.get("/api/v1/resolve?repo=" + q(f.repo) + "&git=0123456789abcdef")
	s.get("/api/v1/resolve?repo="+q(f.secretRepo)+"&git=0123456789abcdef", f.secretRepo)
	// /retention of a public file and of the policy file.
	for _, p := range []string{f.pubPath, rp + ".hum/policy.yaml"} {
		s.get("/api/v1/retention?path=" + q(p))
	}
	// /events: every event the key may read now, page by page.
	after := int64(0)
	for i := 0; i < 100; i++ {
		x := s.get(fmt.Sprintf("/api/v1/events?after=%d&limit=1000", after))
		if x.routeMissing() || x.status != http.StatusOK {
			break
		}
		var page struct {
			Events    []json.RawMessage `json:"events"`
			NextAfter int64             `json:"next_after"`
		}
		decode(s.r, x.body, &page)
		if len(page.Events) == 0 || page.NextAfter <= after {
			break
		}
		after = page.NextAfter
	}
	// Direct reads of restricted paths: the names are the caller's own, the
	// answer must not add content, hashes, messages or other names.
	for _, p := range []string{f.planPath, f.deepPath} {
		parts := strings.Split(strings.TrimPrefix(p, rp), "/")
		var ex []string
		for _, pt := range parts {
			ex = append(ex, strings.TrimSuffix(strings.TrimSuffix(pt, ".md"), ".txt"))
		}
		s.get("/api/v1/files?hints=false&path="+q(p), ex...)
		s.get("/api/v1/history?path="+q(p), ex...)
		s.get("/api/v1/retention?path="+q(p), ex...)
	}
}

// leaked is the probes that found words, one line each.
func (s *scanner) leaked() []string {
	var out []string
	for _, x := range s.results {
		if len(x.leaks) > 0 {
			out = append(out, fmt.Sprintf("%s (HTTP %d): %s", x.what, x.status, strings.Join(x.leaks, ", ")))
		}
	}
	return out
}

// endpoint is the endpoint a probe belongs to, for the summaries.
func (s *scanner) endpoint(what string) string {
	if !strings.HasPrefix(what, "GET ") {
		return "webhook"
	}
	w := strings.TrimPrefix(what, "GET /api/v1")
	if i := strings.IndexAny(w, "?"); i >= 0 {
		w = w[:i]
	}
	if strings.HasPrefix(w, "/changesets/") {
		w = "/changesets/{seq}"
	}
	if strings.HasPrefix(w, "/drafts/") {
		w = "/drafts/{id}" + strings.TrimPrefix(w, "/drafts/"+s.f.draftID)
	}
	return w
}

// endpoints is "endpoint×probes" per endpoint; with leaks, "endpoint
// leaked/probes" instead.
func (s *scanner) endpoints(leaks bool) string {
	seen, bad := map[string]int{}, map[string]int{}
	var order []string
	for _, x := range s.results {
		w := s.endpoint(x.what)
		if seen[w] == 0 {
			order = append(order, w)
		}
		seen[w]++
		if len(x.leaks) > 0 {
			bad[w]++
		}
	}
	var parts []string
	for _, w := range order {
		if leaks {
			parts = append(parts, fmt.Sprintf("%s %d/%d", w, bad[w], seen[w]))
		} else {
			parts = append(parts, fmt.Sprintf("%s×%d", w, seen[w]))
		}
	}
	return strings.Join(parts, ", ")
}

// hiddenChangesets checks changesets touching only restricted paths come
// back as HiddenChangeset (D43 Q5); a 404 is noted, not a leak.
func (s *scanner) hiddenChangesets() {
	for _, x := range s.results {
		if !strings.HasPrefix(x.what, "GET /api/v1/changesets/") {
			continue
		}
		if x.status == http.StatusNotFound {
			s.r.note("%s answers 404; D43 Q5 wants 200 HiddenChangeset (K-3 #159, I-6 siyao)", x.what)
		}
	}
}

// Row 27 (#118 ★2, #82): a key whose paths do not cover the restricted
// directory or repo sees none of their names, contents, hashes or messages
// on any read endpoint or in its webhook. Path scoping is v0.1, so every
// word found fails the row whatever the level work's state.
func TestRow27ProbePathScopedKey(t *testing.T) {
	r := row(t, 27, "v0.2 levels: a key outside the restricted paths sees no restricted names (★2)")
	f := levelsFixture(r, false)
	s := &scanner{f: f, r: r, key: f.pathKey}
	s.walk()
	if f.hookGap != "" {
		r.gap("webhook not probed: %s", f.hookGap)
	} else {
		for i, b := range f.hookBodies["/path"] {
			s.body(fmt.Sprintf("webhook delivery %d to the /%s/pub/ admin key", i+1, f.repo), b)
		}
	}
	if l := s.leaked(); len(l) > 0 {
		r.Fatalf("key on /%s/pub/ sees restricted words in %d of %d responses (leaking/probed: %s): %s",
			f.repo, len(l), len(s.results), s.endpoints(true), strings.Join(l, " | "))
	}
	r.ok("key on /%s/pub/: %d responses with none of %d restricted words (%s)", f.repo, len(s.results), len(f.words), s.endpoints(false))
	if f.hookGap == "" {
		r.ok("%d webhook deliveries to an admin key on /%s/pub/ carry no restricted word", len(f.hookBodies["/path"]), f.repo)
	}
	r.finish()
}

// Row 28 (#118 ★2): a key that covers the repo but whose max_level (1) is
// below restricted (2) sees none of the restricted words. Before the policy
// is in force (see the file comment) what the scan finds is a gap; after,
// any word is a failure.
func TestRow28ProbeLowLevelKey(t *testing.T) {
	r := row(t, 28, "v0.2 levels: a max_level-1 key sees no restricted names (★2)")
	f := levelsFixture(r, true)
	s := &scanner{f: f, r: r, key: f.lvlKey}
	s.walk()
	if f.hookGap != "" {
		r.gap("webhook not probed: %s", f.hookGap)
	} else {
		for i, b := range f.hookBodies["/lvl"] {
			s.body(fmt.Sprintf("webhook delivery %d to the max_level-1 admin key on /", i+1), b)
		}
	}
	l := s.leaked()
	switch {
	case f.enforced && len(l) > 0:
		r.Fatalf("policy in force (%s), yet the max_level-1 key sees restricted words in %d of %d responses: %s",
			f.probeNote, len(l), len(s.results), strings.Join(l, " | "))
	case f.enforced:
		r.ok("policy in force (%s); %d responses to the max_level-1 key carry none of %d restricted words (%s)", f.probeNote, len(s.results), len(f.words), s.endpoints(false))
		s.hiddenChangesets()
	case len(l) > 0:
		r.ok("scanned %d responses to the max_level-1 key (%s)", len(s.results), s.endpoints(false))
		r.gap("with the policy not in force %d of %d responses show restricted words (leaking/probed: %s); expected until K-A #157, K-3 #159 (reads, drafts, repos), S-2 (events and webhooks, storage); first: %s",
			len(l), len(s.results), s.endpoints(true), l[0])
	default:
		r.ok("scanned %d responses to the max_level-1 key (%s); none shows a restricted word", len(s.results), s.endpoints(false))
		r.note("the policy is not in force but no response showed a restricted word: check the fixture")
	}
	if f.concealBad != "" {
		r.Fatalf("%s", f.concealBad)
	}
	r.finish()
}

// Row 29 (#118 7, "会话钥匙的 agent 条件"): agent_read: deny refuses a
// session key's reads and writes; agent_read: labels refuses a session key
// that lacks one of the labels and admits one that has them all; person
// keys are not affected. Denied reads on a level without conceal are 403
// PATH_FORBIDDEN without need_level (D43).
func TestRow29ProbeSessionAgentRules(t *testing.T) {
	r := row(t, 29, "v0.2 levels: agent_read deny and labels hold for session keys")
	f := levelsFixture(r, true)
	rp := "/" + f.repo + "/"
	denyFile, labelsFile, okFile := rp+"agentdeny/a.md", rp+"agentlabels/b.md", rp+"agentok/c.md"
	session := func(name string, labels map[string]string) string {
		return f.issue(r, name+"-"+runID, map[string]any{"kind": "session", "paths": []string{rp}, "ops": []string{"read", "write", "merge"},
			"expires_in": 3600, "agent_session": "sess-" + name + "-" + runID, "agent_runtime": "e2e", "labels": labels}).Secret
	}
	sNone := session("snone", map[string]string{})
	sPart := session("spart", map[string]string{"account": "compliant"})
	sFull := session("sfull", map[string]string{"account": "compliant", "region": "north"})
	person := f.issue(r, "lvperson-"+runID, map[string]any{"kind": "person", "principal": "user:lvperson-" + runID,
		"paths": []string{rp}, "ops": []string{"read", "write", "merge"}}).Secret

	var wrong []string // allowed where the policy says no, or the wrong refusal
	read := func(key, who, path string, want bool) {
		r.Helper()
		x := E.do(r, http.MethodGet, "/api/v1/files?hints=false&path="+url.QueryEscape(path), key, nil, "")
		switch {
		case want && x.status == http.StatusOK:
		case want:
			r.Fatalf("%s reading %s: HTTP %d %s, want 200", who, path, x.status, x.body)
		case x.status == http.StatusOK:
			wrong = append(wrong, fmt.Sprintf("%s reads %s (200)", who, path))
		case x.status == http.StatusForbidden && x.errCode() == string(apierr.PathForbidden):
			if strings.Contains(string(x.body), "need_level") {
				wrong = append(wrong, fmt.Sprintf("%s refused on %s with need_level, D43: an agent refusal carries no level: %s", who, path, x.body))
			}
		default:
			wrong = append(wrong, fmt.Sprintf("%s refused on %s with HTTP %d, want 403 PATH_FORBIDDEN (level 1 is not concealed): %s", who, path, x.status, x.body))
		}
	}
	write := func(key, who, dir string, want bool) {
		r.Helper()
		_, err := tryCommit(E.client(key), dir, "agent write "+who, map[string]string{dir + who + "-" + runID + ".md": "x\n"})
		ce, isAPI := client.AsError(err)
		switch {
		case want && err == nil:
		case want:
			r.Fatalf("%s writing under %s: %v, want allowed", who, dir, err)
		case err == nil:
			wrong = append(wrong, fmt.Sprintf("%s writes and merges under %s", who, dir))
		case isAPI && ce.Code == apierr.PathForbidden:
		default:
			wrong = append(wrong, fmt.Sprintf("%s writing under %s: %v, want 403 PATH_FORBIDDEN", who, dir, err))
		}
	}

	// Controls that hold with or without the policy.
	read(sNone, "session key without labels", okFile, true)
	read(sFull, "session key with account+region", labelsFile, true)
	read(person, "person key", denyFile, true)
	read(person, "person key", labelsFile, true)
	write(person, "person", rp+"agentdeny/", true)
	r.ok("controls: session keys read agentok/, the fully labelled one reads agentlabels/, a person key reads and writes agentdeny/ and agentlabels/")

	read(sNone, "session key without labels", denyFile, false)
	read(sFull, "session key with account+region", denyFile, false)
	read(sNone, "session key without labels", labelsFile, false)
	read(sPart, "session key with account only", labelsFile, false)
	write(sNone, "snone", rp+"agentdeny/", false)
	write(sPart, "spart", rp+"agentlabels/", false)

	switch {
	case !f.enforced && len(wrong) > 0:
		r.gap("policy not in force (%s): agent_read is not applied, %d of 6 refusals do not happen (K-A #157, K-0/K-3 #159 Airing); first: %s",
			f.probeNote, len(wrong), wrong[0])
	case len(wrong) > 0:
		r.Fatalf("policy in force (%s), but: %s", f.probeNote, strings.Join(wrong, " | "))
	default:
		r.ok("agent_read: deny refuses reads (403, no need_level) and writes of session keys; agent_read: labels refuses a session key missing region")
		if !f.enforced {
			r.note("the agent refusals hold although the level probe says the policy is not in force")
		}
	}
	r.finish()
}
