package pgcore

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
	"github.com/airingursb/hum/internal/core/policy"
)

// R5 (#145): the three points Airing raised in #hum-dev on R4, plus the
// per-level reference check K-5 (#177) brought up.

// 1. retention.pruned: outbox.paths holds the full path of every pruned
// file, the same list as data.files, never the repo prefix. internal/store
// passes an event through unredacted when every touched path is visible to
// the key; with "/kb/" as the touched path, a key covering only /kb/docs/
// would get every entry of files.
func TestRetentionPrunedPathsAreFiles(t *testing.T) {
	e := newRetEnv(t)
	e.rules("retention:\n  - paths: [\"**\"]\n    keep_versions: 1\n")
	files := []string{"/kb/docs/a.md", "/kb/state/b.json", "/kb/z.txt"}
	for v := 0; v < 2; v++ {
		for _, p := range files {
			e.upsert(p, fmt.Sprintf("%s v%d\n", p, v))
		}
	}
	e.advance(2 * day)
	e.enqueue()
	if rep := e.prune(); rep.Rows != len(files) || rep.Paths != len(files) {
		t.Fatalf("prune %+v", rep)
	}
	var payload string
	var paths, prefixes []string
	must(t, e.pool.QueryRow(e.ctx, `SELECT payload::text, paths, prefixes FROM outbox WHERE type = 'retention.pruned'`).Scan(&payload, &paths, &prefixes))
	var pl retentionPrunedPayload
	must(t, json.Unmarshal([]byte(payload), &pl))
	if pl.FilesTruncated || !slices.Equal(pl.Files, files) || !slices.Equal(paths, pl.Files) {
		t.Fatalf("files %v (truncated %v), outbox paths %v", pl.Files, pl.FilesTruncated, paths)
	}
	if slices.Contains(paths, "/kb/") {
		t.Fatalf("outbox paths hold the repo prefix: %v", paths)
	}
	if !slices.Contains(prefixes, "/kb/") {
		t.Fatalf("prefixes %v", prefixes)
	}
	e.checkInvariants()
}

// 2. A key with op admin whose paths do not cover /<repo>/ gets the same
// PATH_FORBIDDEN from every RetentionAdmin method whether the repo exists
// or not: same code, message and details (the HTTP layer adds only the
// request_id). The same name is asked before and after the repo is created,
// so the answers can be compared byte for byte.
func TestRetentionAdminNoRepoProbe(t *testing.T) {
	e := newRetEnv(t)
	other, _ := e.key(core.IssueKeyRequest{Paths: []string{"/a/"}, Ops: []core.Op{core.OpRead, core.OpAdmin}})
	until := e.clock.Now().Add(time.Hour)
	calls := map[string]func(repo string) error{
		"status": func(repo string) error {
			_, err := e.svc.RetentionStatus(e.ctx, other, repo)
			return err
		},
		"hold": func(repo string) error {
			_, err := e.svc.HoldRetention(e.ctx, other, core.RetentionHoldRequest{Repo: repo, Until: until, Reason: "probe"})
			return err
		},
		"release": func(repo string) error {
			_, err := e.svc.ReleaseRetention(e.ctx, other, core.RetentionReleaseRequest{Repo: repo})
			return err
		},
	}
	encode := func(name string, err error) []byte {
		t.Helper()
		ce := wantCode(t, err, apierr.PathForbidden)
		b, jerr := json.Marshal(map[string]any{"code": ce.Code, "message": ce.Message, "details": ce.Details})
		must(t, jerr)
		return b
	}
	type answer struct{ name, form string }
	before := map[answer][]byte{}
	for name, call := range calls {
		for _, form := range []string{"ghost", "/ghost/"} {
			before[answer{name, form}] = encode(name, call(form))
		}
	}
	e.repo("ghost")
	for name, call := range calls {
		for _, form := range []string{"ghost", "/ghost/"} {
			got := encode(name, call(form))
			if want := before[answer{name, form}]; !bytes.Equal(got, want) {
				t.Errorf("%s %q: repo absent %s, present %s", name, form, want, got)
			}
		}
	}
	// The answer names the root asked for, not anything read from repos.
	var ce *core.Error
	if !errors.As(calls["status"]("kb"), &ce) || ce.Code != apierr.PathForbidden || ce.Details.(*core.PathForbiddenDetails).Path != "/kb/" {
		t.Fatalf("existing repo kb: %+v", ce)
	}
	// A key covering the root still tells an unknown repo apart.
	_, err := e.svc.RetentionStatus(e.ctx, e.admin, "nope")
	wantCode(t, err, apierr.NotFound)
	if n := e.count64(`SELECT count(*) FROM repos WHERE retention_hold_until IS NOT NULL`); n != 0 {
		t.Fatal("refused hold changed a repo")
	}
}

// blobLevel is the level of every path when no policy file sets one
// (core.DefaultLevelConfig().Default).
const blobLevel = 1

// secretAtTwo puts /kb/secret/ at level 2 (restricted) and the rest of kb at
// the default level 1, as a merged .hum/policy.yaml would; pinPolicy makes
// it the policy at the current policy_head version.
func (e *env) secretAtTwo() {
	e.t.Helper()
	two := core.Level(2)
	snap, err := policy.Compile(core.DefaultLevelConfig(), 1, []core.HumPolicy{{Repo: "kb", Rules: []core.PolicyRule{
		{Prefix: "/kb/secret/", Level: &two},
	}}})
	must(e.t, err)
	e.pinPolicy(snap)
}

// markCopy sets reclaim_after of (content, level) to now, as a prune would
// have a grace period ago.
func (e *env) markCopy(content string, level int16) {
	e.t.Helper()
	hh := h(content)
	tag, err := e.pool.Exec(e.ctx, `UPDATE blobs SET reclaim_after = $3 WHERE sha256 = $1 AND level = $2`, hh[:], level, e.clock.Now())
	must(e.t, err)
	if tag.RowsAffected() != 1 {
		e.t.Fatalf("no row (%q, %d)", content, level)
	}
}

// copyState is (reclaim_after set, reclaimed_at set, object present).
func (e *env) copyState(content string, level int16) (marked, reclaimed, object bool) {
	e.t.Helper()
	hh := h(content)
	var ra, rd *time.Time
	must(e.t, e.pool.QueryRow(e.ctx, `SELECT reclaim_after, reclaimed_at FROM blobs WHERE sha256 = $1 AND level = $2`, hh[:], level).Scan(&ra, &rd))
	ok, err := e.obj.Exists(e.ctx, blobKey(hh, level, 0))
	must(e.t, err)
	return ra != nil, rd != nil, ok
}

// 3. ReclaimBlobs checks references per (hash, level): (h, L) is referenced
// when some path_versions row or live draft holds h on a path whose current
// level is L. A copy not referenced at its level is deleted when every level
// its references need has a live copy, and kept (the regrade job's source)
// when some does not.
//
// Writers store everything at level 1; the policy here moves some paths to
// level 2, and the level 2 copies are written straight into blobs (addLevel,
// as the regrade job would).
func TestRetentionReclaimPerLevel(t *testing.T) {
	e := newRetEnv(t)
	const (
		moved   = "moved: level 2 copy exists\n"   // /kb/secret/a.txt, now level 2; (h,2) written
		pending = "pending: no level 2 copy yet\n" // /kb/secret/b.txt, now level 2; no (h,2)
		drafted = "drafted: in an open draft\n"    // open draft on /kb/secret/d.txt, level 2; (h,2) written
		plain   = "plain: level 1 path\n"          // /kb/plain.txt, level 1
	)
	e.upsert("/kb/secret/a.txt", moved)
	e.upsert("/kb/secret/b.txt", pending)
	e.upsert("/kb/plain.txt", plain)
	d := e.open(e.admin, "level 2 draft")
	e.write(e.admin, d.Draft.ID, 0, put("/kb/secret/d.txt", drafted))
	e.secretAtTwo()

	e.addLevel(moved, 2)
	e.addLevel(drafted, 2)
	e.addLevel(plain, 2) // a stray copy at a level nothing references
	for _, c := range []string{moved, pending, drafted, plain} {
		e.markCopy(c, 1)
	}
	e.markCopy(plain, 2)

	rep, err := e.svc.ReclaimBlobs(e.ctx, e.run(), 0)
	must(t, err)
	// deleted: (moved,1), (drafted,1), (plain,2); kept: (pending,1) as the
	// last copy, (plain,1) referenced at its level.
	if rep.Deleted != 3 || rep.Kept != 2 || rep.Failed != 0 {
		t.Fatalf("reclaim %+v", rep)
	}
	for _, c := range []struct {
		content           string
		level             int16
		reclaimed, object bool
	}{
		{moved, 1, true, false},
		{moved, 2, false, true},
		{drafted, 1, true, false},
		{drafted, 2, false, true},
		{pending, 1, false, true},
		{plain, 1, false, true},
		{plain, 2, true, false},
	} {
		marked, reclaimed, object := e.copyState(c.content, c.level)
		if marked || reclaimed != c.reclaimed || object != c.object {
			t.Errorf("(%q, %d): marked %v reclaimed %v object %v; want reclaimed %v object %v",
				c.content, c.level, marked, reclaimed, object, c.reclaimed, c.object)
		}
	}

	// Once the regrade job has written (pending, 2), the level 1 copy has no
	// reference at its level and is not the last copy: deleted.
	e.addLevel(pending, 2)
	e.markCopy(pending, 1)
	rep, err = e.svc.ReclaimBlobs(e.ctx, e.run(), 0)
	must(t, err)
	if rep.Deleted != 1 || rep.Kept != 0 {
		t.Fatalf("after regrade %+v", rep)
	}
	if _, reclaimed, object := e.copyState(pending, 1); !reclaimed || object {
		t.Fatalf("(pending, 1) reclaimed %v object %v", reclaimed, object)
	}
	if _, reclaimed, object := e.copyState(pending, 2); reclaimed || !object {
		t.Fatalf("(pending, 2) reclaimed %v object %v", reclaimed, object)
	}
}

// With no policy file (every path at level 1) the per-level answer is the
// same: a stray
// level 2 copy of content referenced only at level 1 is deleted, the level
// 1 copy is kept; content with no reference goes at every level.
func TestRetentionReclaimPerLevelUniform(t *testing.T) {
	e := newRetEnv(t)
	const used, gone = "used at level 1\n", "no reference left\n"
	e.upsert("/kb/used.txt", used)
	e.upsert("/kb/gone.txt", gone)
	// Drop gone's interval rows so nothing references it any more, as a
	// prune of its history would (the path is not read again).
	_, err := e.pool.Exec(e.ctx, `DELETE FROM path_versions WHERE path_id = $1`, e.pathID("/kb/gone.txt"))
	must(t, err)
	for _, c := range []string{used, gone} {
		e.addLevel(c, 2)
		e.markCopy(c, 1)
		e.markCopy(c, 2)
	}
	rep, err := e.svc.ReclaimBlobs(e.ctx, e.run(), 0)
	must(t, err)
	if rep.Deleted != 3 || rep.Kept != 1 {
		t.Fatalf("reclaim %+v", rep)
	}
	if _, reclaimed, object := e.copyState(used, 1); reclaimed || !object {
		t.Fatalf("(used, 1) reclaimed %v object %v", reclaimed, object)
	}
	for _, c := range []struct {
		content string
		level   int16
	}{{used, 2}, {gone, 1}, {gone, 2}} {
		if _, reclaimed, object := e.copyState(c.content, c.level); !reclaimed || object {
			t.Errorf("(%q, %d) reclaimed %v object %v", c.content, c.level, reclaimed, object)
		}
	}
}
