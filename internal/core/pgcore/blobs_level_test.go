package pgcore

import (
	"context"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
	"github.com/airingursb/hum/internal/core/policy"
)

// Content is stored by the level of its path (13.4, #118/#130 K-2).

// countingStore counts object writes (Put and Copy) per destination key.
type countingStore struct {
	*memStore
	mu     sync.Mutex
	writes map[string]int
}

func (s *countingStore) Put(ctx context.Context, key string, size int64, body io.Reader) error {
	s.count(key)
	return s.memStore.Put(ctx, key, size, body)
}

func (s *countingStore) Copy(ctx context.Context, src, dst string) error {
	s.count(dst)
	return s.memStore.Copy(ctx, src, dst)
}

func (s *countingStore) count(key string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.writes[key]++
}

func (s *countingStore) written(key string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.writes[key]
}

// Levels for these tests: the default three plus a level 3 that is neither
// concealed nor constant-time. Level 2 (restricted) is both.
func levelTestConfig() core.LevelConfig {
	lc := core.DefaultLevelConfig()
	lc.Levels = append(lc.Levels, core.LevelDef{ID: 3, Name: "vault"})
	return lc
}

// withLevels sets the level config and compiles the policy for repo kb:
// /kb/vault/ at 3, /kb/secret/ at 2 (restricted), the rest at 1. It
// stands in for the policy reader until policy_rules are read (4.6).
func (e *env) withLevels() *countingStore {
	e.t.Helper()
	lc := levelTestConfig()
	three, two := core.Level(3), core.Level(2)
	snap, err := policy.Compile(lc, 1, []core.HumPolicy{{Repo: "kb", Rules: []core.PolicyRule{
		{Prefix: "/kb/vault/", Level: &three},
		{Prefix: "/kb/secret/", Level: &two},
	}}})
	must(e.t, err)
	e.svc.levels = lc
	e.pinPolicy(snap)
	st := &countingStore{memStore: e.obj, writes: map[string]int{}}
	e.svc.objects = st
	return st
}

// topAgent is e.agent at max_level 3, the top of levelTestConfig: reads
// are masked by level (K-3), so a writer that puts content on every level
// must be able to read them all.
func (e *env) topAgent(paths ...string) core.Caller {
	e.t.Helper()
	return e.leveled(3, core.IssueKeyRequest{Paths: paths, Ops: []core.Op{core.OpRead, core.OpWrite, core.OpMerge}})
}

// pinPolicy makes snap the compiled policy at the current policy_head
// version, without writing policy tables: Policy answers it until the head
// moves.
func (e *env) pinPolicy(snap core.PolicySnapshot) {
	e.t.Helper()
	var head int64
	must(e.t, e.pool.QueryRow(e.ctx, `SELECT version FROM policy_head WHERE one`).Scan(&head))
	e.svc.policy.cur.Store(&policyEntry{version: head, snap: snap})
}

// blobLevels lists the levels at which content is registered in blobs.
func (e *env) blobLevels(sum core.Hash) []core.Level {
	e.t.Helper()
	rows, err := e.pool.Query(e.ctx, `SELECT level FROM blobs WHERE sha256 = $1 ORDER BY level`, sum[:])
	must(e.t, err)
	defer rows.Close()
	var out []core.Level
	for rows.Next() {
		var l int16
		must(e.t, rows.Scan(&l))
		out = append(out, core.Level(l))
	}
	must(e.t, rows.Err())
	return out
}

func (e *env) levelsUsed() []core.Level {
	e.t.Helper()
	rows, err := e.pool.Query(e.ctx, `SELECT level FROM levels_used ORDER BY level`)
	must(e.t, err)
	defer rows.Close()
	var out []core.Level
	for rows.Next() {
		var l int16
		must(e.t, rows.Scan(&l))
		out = append(out, core.Level(l))
	}
	must(e.t, rows.Err())
	return out
}

func (e *env) wantStored(sum core.Hash, content string, levels ...core.Level) {
	e.t.Helper()
	if got := e.blobLevels(sum); !slices.Equal(got, levels) {
		e.t.Fatalf("blobs rows of %q at levels %v, want %v", content, got, levels)
	}
	for _, l := range []core.Level{0, 1, 2, 3} {
		b, ok := e.obj.m[blobKey(sum, int16(l), 0)]
		if want := slices.Contains(levels, l); ok != want || ok && string(b) != content {
			e.t.Fatalf("object of %q at level %d: present %v (%q), want %v", content, l, ok, b, want)
		}
	}
}

func (e *env) stagingKeyOf(uploadID string) string {
	e.t.Helper()
	var key string
	must(e.t, e.pool.QueryRow(e.ctx, `SELECT staging_key FROM uploads WHERE upload_id = $1`, uploadID).Scan(&key))
	return key
}

func TestContentStoredAtPathLevel(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	st := e.withLevels()
	a := e.topAgent("/kb/")
	if got := e.levelsUsed(); !slices.Equal(got, nil) {
		t.Fatalf("levels_used %v before any blob", got)
	}

	// inline content under a level-3 path: level-3 storage only
	x := "vault note\n"
	d := e.open(a, "vault", "/kb/vault/")
	w := e.write(a, d.Draft.ID, 0, put("/kb/vault/a.md", x))
	e.wantStored(h(x), x, 3)
	if got := e.levelsUsed(); !slices.Equal(got, []core.Level{3}) {
		t.Fatalf("levels_used %v, want [3]", got)
	}

	// an upload to a draft scoped to the level-3 directory is staged under
	// l3 and archived at 3
	big := strings.Repeat("large vault file\n", 64)
	up, err := e.svc.Upload(e.ctx, a, d.Draft.ID, h(big), int64(len(big)), strings.NewReader(big))
	must(t, err)
	key := e.stagingKeyOf(up.UploadID)
	if want := "staging/l3/" + d.Draft.ID + "/" + up.UploadID; key != want {
		t.Fatalf("staging key %s, want %s", key, want)
	}
	if string(e.obj.m[key]) != big {
		t.Fatal("upload not stored at its staging key")
	}
	sum := h(big)
	w = e.write(a, d.Draft.ID, w.Rev, core.Change{Path: "/kb/vault/big.md", Op: core.OpAdd, NewBlob: &sum})
	e.wantStored(sum, big, 3)

	// same bytes again at the same level: stored once
	w = e.write(a, d.Draft.ID, w.Rev, put("/kb/vault/b.md", x))
	e.wantStored(h(x), x, 3)
	if n := st.written(blobKey(h(x), 3, 0)); n != 1 {
		t.Fatalf("level-3 object written %d times, want 1 (level 3 is not constant-time)", n)
	}
	if _, err := e.svc.Merge(e.ctx, a, core.MergeRequest{DraftID: d.Draft.ID, Rev: w.Rev}); err != nil {
		t.Fatal(err)
	}
	if f := e.read(a, "main", "/kb/vault/big.md"); string(f.Content) != big {
		t.Fatal("level-3 content does not read back")
	}

	// same bytes at a level-1 path: a second copy, no dedup across levels
	e.commit(a, put("/kb/pub.md", x))
	e.wantStored(h(x), x, 1, 3)
	if got := e.levelsUsed(); !slices.Equal(got, []core.Level{1, 3}) {
		t.Fatalf("levels_used %v, want [1 3]", got)
	}
	if f := e.read(a, "main", "/kb/pub.md"); string(f.Content) != x {
		t.Fatalf("level-1 copy reads %q", f.Content)
	}
}

// Merged and resolved content is archived at the level of its path.
func TestMergeResultsStoredAtPathLevel(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	e.withLevels()
	a, b := e.topAgent("/kb/"), e.topAgent("/kb/")

	base := "a\nb\n"
	e.commit(a, put("/kb/vault/log.md", base))
	da, db := e.open(a, "A"), e.open(b, "B")
	wa := e.write(a, da.Draft.ID, 0, modify("/kb/vault/log.md", h(base), base+"from a\n"))
	wb := e.write(b, db.Draft.ID, 0, modify("/kb/vault/log.md", h(base), base+"from b\n"))
	_, err := e.svc.Merge(e.ctx, a, core.MergeRequest{DraftID: da.Draft.ID, Rev: wa.Rev})
	must(t, err)
	m, err := e.svc.Merge(e.ctx, b, core.MergeRequest{DraftID: db.Draft.ID, Rev: wb.Rev})
	must(t, err)
	if len(m.AutoMerged) != 1 {
		t.Fatalf("merge %+v, want one three-way merge", m)
	}
	merged := base + "from a\nfrom b\n"
	e.wantStored(h(merged), merged, 3)

	e.commit(a, put("/kb/vault/x.md", "base\n"))
	da, db = e.open(a, "A"), e.open(b, "B")
	wa = e.write(a, da.Draft.ID, 0, modify("/kb/vault/x.md", h("base\n"), "mine a\n"))
	wb = e.write(b, db.Draft.ID, 0, modify("/kb/vault/x.md", h("base\n"), "mine b\n"))
	_, err = e.svc.Merge(e.ctx, a, core.MergeRequest{DraftID: da.Draft.ID, Rev: wa.Rev})
	must(t, err)
	_, err = e.svc.Merge(e.ctx, b, core.MergeRequest{DraftID: db.Draft.ID, Rev: wb.Rev})
	wantCode(t, err, apierr.MergeConflict)
	resolved := "mine a\nmine b\n"
	_, err = e.svc.Resolve(e.ctx, b, core.ResolveRequest{DraftID: db.Draft.ID, ExpectedRev: wb.Rev,
		Resolutions: []core.Resolution{{Path: "/kb/vault/x.md", Take: core.TakeContent, Content: []byte(resolved)}}})
	must(t, err)
	e.wantStored(h(resolved), resolved, 3)
}

// The staging level is the highest level the draft's scope reaches; no
// scope, or a scope that reaches a concealed level, takes the top level.
func TestStagingLevel(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	e.withLevels()
	snap, err := e.svc.Policy(e.ctx)
	must(t, err)
	for _, c := range []struct {
		scope []string
		want  core.Level
	}{
		{nil, 3},
		{[]string{"/kb/docs/"}, 1},
		{[]string{"/kb/docs/a.md"}, 1},
		{[]string{"/kb/docs/", "/kb/vault/"}, 3},
		{[]string{"/kb/vault/inner/"}, 3},
		{[]string{"/kb/secret/"}, 3}, // concealed (restricted): top
		{[]string{"/kb/"}, 3},        // reaches /kb/secret/
	} {
		if got := e.svc.stagingLevel(snap, c.scope); got != c.want {
			t.Errorf("stagingLevel(%v) = %d, want %d", c.scope, got, c.want)
		}
	}
	// with the default config, an unscoped draft stages at restricted
	e.svc.levels = core.DefaultLevelConfig()
	if got := e.svc.stagingLevel(snap, nil); got != 2 {
		t.Fatalf("default config, no scope: %d, want 2", got)
	}
	if got := e.svc.stagingLevel(snap, []string{"/kb/docs/"}); got != 1 {
		t.Fatalf("default config, /kb/docs/: %d, want 1", got)
	}

	e.withLevels()
	a := e.topAgent("/kb/")
	body := "staged\n"
	for _, c := range []struct {
		scope []string
		want  string
	}{
		{nil, "staging/l3/"},
		{[]string{"/kb/docs/"}, "staging/l1/"},
	} {
		d := e.open(a, "s", c.scope...)
		up, err := e.svc.Upload(e.ctx, a, d.Draft.ID, h(body), int64(len(body)), strings.NewReader(body))
		must(t, err)
		if key := e.stagingKeyOf(up.UploadID); !strings.HasPrefix(key, c.want+d.Draft.ID+"/") {
			t.Fatalf("scope %v: staging key %s, want under %s", c.scope, key, c.want)
		}
	}
}

// On a constant-time level, content the level already holds is written
// again; on other levels it is not (13.5 item 5, D43 Q7).
func TestConstantTimeArchive(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	st := e.withLevels()
	a := e.topAgent("/kb/")

	x := "restricted note\n"
	d := e.open(a, "secret", "/kb/secret/")
	w := e.write(a, d.Draft.ID, 0, put("/kb/secret/a.md", x))
	w = e.write(a, d.Draft.ID, w.Rev, put("/kb/secret/b.md", x))
	e.wantStored(h(x), x, 2)
	if n := st.written(blobKey(h(x), 2, 0)); n != 2 {
		t.Fatalf("restricted object written %d times, want 2", n)
	}

	big := strings.Repeat("restricted upload\n", 32)
	sum := h(big)
	for i, p := range []string{"/kb/secret/c.md", "/kb/secret/d.md"} {
		dd := e.open(a, "up", "/kb/secret/")
		_, err := e.svc.Upload(e.ctx, a, dd.Draft.ID, sum, int64(len(big)), strings.NewReader(big))
		must(t, err)
		e.write(a, dd.Draft.ID, 0, core.Change{Path: p, Op: core.OpAdd, NewBlob: &sum})
		if n := st.written(blobKey(sum, 2, 0)); n != i+1 {
			t.Fatalf("upload %d: restricted object written %d times, want %d", i, n, i+1)
		}
	}
	e.wantStored(sum, big, 2)
	var attached int
	must(t, e.pool.QueryRow(e.ctx, `SELECT count(*) FROM uploads WHERE sha256 = $1 AND state = 4`, sum[:]).Scan(&attached))
	if attached != 2 {
		t.Fatalf("%d uploads attached, want 2", attached)
	}
}

// The git importer stores content at the level it passes.
func TestBridgePutBlobByLevel(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	e.withLevels()
	body := "imported\n"
	for _, l := range []core.Level{3, 1, 3} {
		info, err := e.svc.PutBlob(e.ctx, l, int64(len(body)), strings.NewReader(body))
		must(t, err)
		if info.SHA256 != h(body) || info.Size != int64(len(body)) {
			t.Fatalf("info %+v", info)
		}
	}
	e.wantStored(h(body), body, 1, 3)
	_, err := e.svc.PutBlob(e.ctx, 7, int64(len(body)), strings.NewReader(body))
	wantCode(t, err, apierr.InvalidArgument)
	for p, want := range map[string]core.Level{"/kb/vault/x": 3, "/kb/secret/x": 2, "/kb/x": 1} {
		got, err := e.svc.LevelOf(e.ctx, p)
		if err != nil || got != want {
			t.Fatalf("LevelOf(%s) = %d %v, want %d", p, got, err, want)
		}
	}
}

// blobMetasAt answers the row at the asked level, else a row at another
// level (highest first), for reads. promoteUploads never copies such a
// row to the level it is written at: without an upload of this draft it
// fails, and stores nothing at the new level.
func TestBlobMetasAtFallback(t *testing.T) {
	e := newEnv(t)
	e.withLevels()
	x := "only low\n"
	_, _, err := e.svc.putBlob(e.ctx, e.pool, []byte(x), 0)
	must(t, err)
	_, _, err = e.svc.putBlob(e.ctx, e.pool, []byte(x), 1)
	must(t, err)
	ms, err := blobMetasAt(e.ctx, e.pool, []blobAt{{h(x), 0}, {h(x), 1}, {h(x), 3}, {h("none"), 1}})
	must(t, err)
	if len(ms) != 3 || ms[blobAt{h(x), 0}].level != 0 || ms[blobAt{h(x), 1}].level != 1 || ms[blobAt{h(x), 3}].level != 1 {
		t.Fatalf("metas %+v", ms)
	}

	// The row at the asked level is reclaimed: a live copy at another level
	// answers (K-2 review), and the reclaimed row only when nothing lives.
	hx := h(x)
	_, err = e.pool.Exec(e.ctx, `UPDATE blobs SET reclaimed_at = now() WHERE sha256 = $1 AND level = 0`, hx[:])
	must(t, err)
	ms, err = blobMetasAt(e.ctx, e.pool, []blobAt{{h(x), 0}})
	must(t, err)
	if ms[blobAt{h(x), 0}].level != 1 {
		t.Fatalf("reclaimed exact row answered: level %d, want the live level 1", ms[blobAt{h(x), 0}].level)
	}
	_, err = e.pool.Exec(e.ctx, `UPDATE blobs SET reclaimed_at = now() WHERE sha256 = $1`, hx[:])
	must(t, err)
	ms, err = blobMetasAt(e.ctx, e.pool, []blobAt{{h(x), 0}})
	must(t, err)
	if ms[blobAt{h(x), 0}].level != 0 {
		t.Fatalf("nothing live: level %d, want the exact row 0", ms[blobAt{h(x), 0}].level)
	}
	_, err = e.pool.Exec(e.ctx, `UPDATE blobs SET reclaimed_at = NULL WHERE sha256 = $1`, hx[:])
	must(t, err)

	err = e.svc.promoteUploads(e.ctx, e.pool, "d_none", []blobAt{{h(x), 3}})
	wantCode(t, err, apierr.Internal)
	e.wantStored(h(x), x, 0, 1)
	must(t, e.svc.promoteUploads(e.ctx, e.pool, "d_none", []blobAt{{h(x), 1}}))
	e.wantStored(h(x), x, 0, 1)
	err = e.svc.promoteUploads(e.ctx, e.pool, "d_none", []blobAt{{h("none"), 3}})
	wantCode(t, err, apierr.Internal)
}

// Counter-example 1 of the K-2 review: uploads:check must not say whether
// content exists at a level the draft's path does not have (13.5 item 1).
// Only the draft's own verified uploads count (openapi checkUploads), so
// restricted and same-level content alike answer need: true.
func TestUploadCheckDoesNotProbeOtherLevels(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	e.withLevels()
	a := e.topAgent("/kb/")
	secret, vault, internal := "the restricted contract\n", "the vault note\n", "an internal note\n"
	e.commit(a, put("/kb/secret/contract.md", secret))
	e.commit(a, put("/kb/vault/note.md", vault))
	e.commit(a, put("/kb/docs/note.md", internal))

	low := e.agent("/kb/docs/")
	d := e.open(low, "probe", "/kb/docs/")
	own := "uploaded here\n"
	_, err := e.svc.Upload(e.ctx, low, d.Draft.ID, h(own), int64(len(own)), strings.NewReader(own))
	must(t, err)
	var probes []core.UploadProbe
	for _, c := range []string{secret, vault, internal, own} {
		probes = append(probes, core.UploadProbe{Path: "/kb/docs/x.md", SHA256: h(c), Size: int64(len(c))})
	}
	res, err := e.svc.CheckUploads(e.ctx, low, d.Draft.ID, probes)
	must(t, err)
	for i, want := range []bool{true, true, true, false} {
		if res[i].Need != want {
			t.Errorf("probe %d: need %v, want %v", i, res[i].Need, want)
		}
	}
}

// Counter-example 2 of the K-2 review: new_blob naming content stored only
// at another level, without uploading it, must not pull that content into
// the path's level (13.4: no dedup across levels). Content already stored
// at the path's own level does not count either (D41, design 7.3): only
// this draft's own uploads do, on every level.
func TestNewBlobOnlyFromOwnUploads(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	e.withLevels()
	a := e.topAgent("/kb/")
	secret, vault, internal := "the restricted contract\n", "the vault note\n", "an internal note\n"
	e.commit(a, put("/kb/secret/contract.md", secret))
	e.commit(a, put("/kb/vault/note.md", vault))
	e.commit(a, put("/kb/docs/note.md", internal))

	low := e.agent("/kb/docs/")
	d := e.open(low, "smuggle", "/kb/docs/")
	for _, c := range []string{secret, vault} {
		sum := h(c)
		_, err := e.svc.WriteChanges(e.ctx, low, core.WriteChangesRequest{DraftID: d.Draft.ID, ExpectedRev: 0,
			Changes: []core.Change{{Path: "/kb/docs/leak.md", Op: core.OpAdd, NewBlob: &sum}}})
		wantCode(t, err, apierr.BlobMissing)
	}
	e.wantStored(h(secret), secret, 2)
	e.wantStored(h(vault), vault, 3)

	// e2e row 23: content another key merged at the path's own level, never
	// uploaded to this draft, is missing too; after an upload it goes in
	sum := h(internal)
	_, err := e.svc.WriteChanges(e.ctx, low, core.WriteChangesRequest{DraftID: d.Draft.ID, ExpectedRev: 0,
		Changes: []core.Change{{Path: "/kb/docs/copy.md", Op: core.OpAdd, NewBlob: &sum}}})
	if ce := wantCode(t, err, apierr.BlobMissing); ce != nil {
		md, ok := ce.Details.(*core.BlobMissingDetails)
		if !ok || len(md.Missing) != 1 || md.Missing[0].Path != "/kb/docs/copy.md" || md.Missing[0].SHA256 != sum {
			t.Fatalf("details %+v", ce.Details)
		}
	}
	// the key that merged it is held to the same rule in a new draft
	ad := e.open(a, "again", "/kb/docs/")
	_, err = e.svc.WriteChanges(e.ctx, a, core.WriteChangesRequest{DraftID: ad.Draft.ID, ExpectedRev: 0,
		Changes: []core.Change{{Path: "/kb/docs/copy.md", Op: core.OpAdd, NewBlob: &sum}}})
	wantCode(t, err, apierr.BlobMissing)
	_, err = e.svc.Upload(e.ctx, low, d.Draft.ID, sum, int64(len(internal)), strings.NewReader(internal))
	must(t, err)
	e.write(low, d.Draft.ID, 0, core.Change{Path: "/kb/docs/copy.md", Op: core.OpAdd, NewBlob: &sum})
	e.wantStored(h(internal), internal, 1)

	// on a constant-time level the level's own content does not count either
	sd := e.open(a, "restricted", "/kb/secret/")
	sum = h(secret)
	_, err = e.svc.WriteChanges(e.ctx, a, core.WriteChangesRequest{DraftID: sd.Draft.ID, ExpectedRev: 0,
		Changes: []core.Change{{Path: "/kb/secret/again.md", Op: core.OpAdd, NewBlob: &sum}}})
	wantCode(t, err, apierr.BlobMissing)

	// resolve take=content with new_blob is held to the same rule
	base := "base\n"
	e.commit(a, put("/kb/docs/r.md", base))
	other, rd := e.open(a, "other"), e.open(low, "resolve", "/kb/docs/")
	wo := e.write(a, other.Draft.ID, 0, modify("/kb/docs/r.md", h(base), "theirs\n"))
	_, err = e.svc.Merge(e.ctx, a, core.MergeRequest{DraftID: other.Draft.ID, Rev: wo.Rev})
	must(t, err)
	w := e.write(low, rd.Draft.ID, 0, modify("/kb/docs/r.md", h(base), "mine\n"))
	_, err = e.svc.Merge(e.ctx, low, core.MergeRequest{DraftID: rd.Draft.ID, Rev: w.Rev})
	wantCode(t, err, apierr.MergeConflict)
	cur, err := e.svc.GetDraft(e.ctx, low, rd.Draft.ID)
	must(t, err)
	sum = h(secret)
	_, err = e.svc.Resolve(e.ctx, low, core.ResolveRequest{DraftID: rd.Draft.ID, ExpectedRev: cur.Rev,
		Resolutions: []core.Resolution{{Path: "/kb/docs/r.md", Take: core.TakeContent, NewBlob: &sum}}})
	wantCode(t, err, apierr.BlobMissing)
	e.wantStored(h(secret), secret, 2)
	sum = h(vault + internal) // never stored anywhere
	_, err = e.svc.Resolve(e.ctx, low, core.ResolveRequest{DraftID: rd.Draft.ID, ExpectedRev: cur.Rev,
		Resolutions: []core.Resolution{{Path: "/kb/docs/r.md", Take: core.TakeContent, NewBlob: &sum}}})
	wantCode(t, err, apierr.BlobMissing)
	sum = h("theirs\n") // merged at this very path and level, not uploaded here
	_, err = e.svc.Resolve(e.ctx, low, core.ResolveRequest{DraftID: rd.Draft.ID, ExpectedRev: cur.Rev,
		Resolutions: []core.Resolution{{Path: "/kb/docs/r.md", Take: core.TakeContent, NewBlob: &sum}}})
	wantCode(t, err, apierr.BlobMissing)
}

// levels_used is written in the transaction that registers the level's
// first blob, so a rollback takes both back.
func TestLevelsUsedFollowsTransaction(t *testing.T) {
	e := newEnv(t)
	e.withLevels()
	x := "low\n"
	_, _, err := e.svc.putBlob(e.ctx, e.pool, []byte(x), 1)
	must(t, err)
	rollback := cerr(apierr.Internal, "roll back")
	err = e.svc.inTx(e.ctx, func(tx pgx.Tx, _ *txState) error {
		if _, _, err := e.svc.putBlob(e.ctx, tx, []byte(x), 3); err != nil {
			return err
		}
		return rollback
	})
	wantCode(t, err, apierr.Internal)
	if got := e.levelsUsed(); !slices.Equal(got, []core.Level{1}) {
		t.Fatalf("levels_used %v after a rollback, want [1]", got)
	}
	if got := e.blobLevels(h(x)); !slices.Equal(got, []core.Level{1}) {
		t.Fatalf("blobs levels %v after a rollback, want [1]", got)
	}
	must(t, e.svc.inTx(e.ctx, func(tx pgx.Tx, _ *txState) error {
		_, _, err := e.svc.putBlob(e.ctx, tx, []byte(x), 3)
		return err
	}))
	if got := e.levelsUsed(); !slices.Equal(got, []core.Level{1, 3}) {
		t.Fatalf("levels_used %v, want [1 3]", got)
	}
}

// A read takes the copy at the level of the path it reads (4.9 of #130), not
// whichever level's row comes first.
func TestReadUsesPathLevelCopy(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	e.withLevels()
	a := e.topAgent("/kb/")
	x := "kept at two levels\n"
	e.commit(a, put("/kb/pub.md", x), put("/kb/vault/a.md", x))
	e.wantStored(h(x), x, 1, 3)
	e.obj.mu.Lock()
	delete(e.obj.m, blobKey(h(x), 1, 0))
	e.obj.mu.Unlock()
	if f := e.read(a, "main", "/kb/vault/a.md"); string(f.Content) != x {
		t.Fatalf("level-3 path reads %q", f.Content)
	}
}

// copy_from reuses the source's hash; the merge archives it at the level
// of the destination path (4.2 step 4 of #130), so the destination does not
// depend on the source level's copy (integration review of #158). The copy
// goes up a level: a copy down is refused (K-1, TestCopyFromDownRefused).
func TestCopyFromArchivesAtDestLevel(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	e.withLevels()
	a := e.topAgent("/kb/")
	x := "docs only\n"
	e.commit(a, put("/kb/docs/a.md", x))
	d := e.open(a, "copy")
	w := e.write(a, d.Draft.ID, 0, core.Change{Path: "/kb/vault/c.md", Op: core.OpAdd,
		CopyFrom: &core.CopySource{Path: "/kb/docs/a.md", Version: "main"}})
	// the draft references the source's copy until it merges (4.3)
	e.wantStored(h(x), x, 1)
	if f := e.read(a, "draft/"+d.Draft.ID, "/kb/vault/c.md"); string(f.Content) != x {
		t.Fatalf("draft reads %q", f.Content)
	}
	_, err := e.svc.Merge(e.ctx, a, core.MergeRequest{DraftID: d.Draft.ID, Rev: w.Rev})
	must(t, err)
	e.wantStored(h(x), x, 1, 3)
	if got := e.levelsUsed(); !slices.Equal(got, []core.Level{1, 3}) {
		t.Fatalf("levels_used %v, want [1 3]", got)
	}

	// the level-1 copy goes away: the level-3 path still reads
	e.obj.mu.Lock()
	delete(e.obj.m, blobKey(h(x), 1, 0))
	e.obj.mu.Unlock()
	sum := h(x)
	_, err = e.pool.Exec(e.ctx, `UPDATE blobs SET reclaimed_at = now() WHERE sha256 = $1 AND level = 1`, sum[:])
	must(t, err)
	if f := e.read(a, "main", "/kb/vault/c.md"); string(f.Content) != x {
		t.Fatalf("level-3 path reads %q", f.Content)
	}

	// copy_from in resolve take=content is archived by the merge too
	base, y := "base\n", "another docs note\n"
	e.commit(a, put("/kb/vault/r.md", base), put("/kb/docs/y.md", y))
	other, rd := e.open(a, "other"), e.open(a, "resolve")
	wo := e.write(a, other.Draft.ID, 0, modify("/kb/vault/r.md", h(base), "theirs\n"))
	_, err = e.svc.Merge(e.ctx, a, core.MergeRequest{DraftID: other.Draft.ID, Rev: wo.Rev})
	must(t, err)
	w = e.write(a, rd.Draft.ID, 0, modify("/kb/vault/r.md", h(base), "mine\n"))
	_, err = e.svc.Merge(e.ctx, a, core.MergeRequest{DraftID: rd.Draft.ID, Rev: w.Rev})
	wantCode(t, err, apierr.MergeConflict)
	cur, err := e.svc.GetDraft(e.ctx, a, rd.Draft.ID)
	must(t, err)
	r, err := e.svc.Resolve(e.ctx, a, core.ResolveRequest{DraftID: rd.Draft.ID, ExpectedRev: cur.Rev,
		Resolutions: []core.Resolution{{Path: "/kb/vault/r.md", Take: core.TakeContent,
			CopyFrom: &core.CopySource{Path: "/kb/docs/y.md", Version: "main"}}}})
	must(t, err)
	e.wantStored(h(y), y, 1)
	_, err = e.svc.Merge(e.ctx, a, core.MergeRequest{DraftID: rd.Draft.ID, Rev: r.Rev})
	must(t, err)
	e.wantStored(h(y), y, 1, 3)
}

// A copy onto a constant-time level is archived there like any other
// content: the object is written, the level recorded (13.5 item 5).
func TestCopyFromToConstantTimeLevel(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	st := e.withLevels()
	a := e.topAgent("/kb/")
	x := "internal, then restricted\n"
	e.commit(a, put("/kb/docs/a.md", x))
	e.commit(a, core.Change{Path: "/kb/secret/a.md", Op: core.OpAdd, CopyFrom: &core.CopySource{Path: "/kb/docs/a.md", Version: "main"}})
	e.wantStored(h(x), x, 1, 2)
	if n := st.written(blobKey(h(x), 2, 0)); n != 1 {
		t.Fatalf("restricted object written %d times, want 1", n)
	}
	// already held at 2: a second copy writes the object again (constant time)
	e.commit(a, core.Change{Path: "/kb/secret/b.md", Op: core.OpAdd, CopyFrom: &core.CopySource{Path: "/kb/docs/a.md", Version: "main"}})
	if n := st.written(blobKey(h(x), 2, 0)); n != 2 {
		t.Fatalf("restricted object written %d times, want 2", n)
	}
	if got := e.levelsUsed(); !slices.Equal(got, []core.Level{1, 2}) {
		t.Fatalf("levels_used %v, want [1 2]", got)
	}
}

// Content written under one level and merged after its path's level
// changed is archived at the new level by the merge (4.2 of #130).
func TestMergeArchivesAtLevelCurrentAtMerge(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	e.withLevels()
	a := e.topAgent("/kb/")
	x := "written at 1, merged at 3\n"
	d := e.open(a, "late")
	w := e.write(a, d.Draft.ID, 0, put("/kb/docs/a.md", x))
	e.wantStored(h(x), x, 1)
	three := core.Level(3)
	snap, err := policy.Compile(e.svc.levels, 1, []core.HumPolicy{{Repo: "kb", Rules: []core.PolicyRule{
		{Prefix: "/kb/docs/", Level: &three},
	}}})
	must(t, err)
	e.pinPolicy(snap)
	_, err = e.svc.Merge(e.ctx, a, core.MergeRequest{DraftID: d.Draft.ID, Rev: w.Rev})
	must(t, err)
	e.wantStored(h(x), x, 1, 3)
}
