package pgcore

import (
	"testing"
	"time"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

// The caller and key reads carry access_keys.max_level as stored, so
// decisions see a key's real level as soon as they start using it (#130).
func TestKeyMaxLevelReadFromTable(t *testing.T) {
	e := newEnv(t)
	if e.admin.MaxLevel != 1 {
		t.Fatalf("bootstrap caller MaxLevel %d, want 1", e.admin.MaxLevel)
	}
	c, k := e.key(core.IssueKeyRequest{Paths: []string{"/kb/"}, Ops: []core.Op{core.OpRead}})
	if c.MaxLevel != 1 || k.Info.MaxLevel != 1 {
		t.Fatalf("new key: caller MaxLevel %d, issued MaxLevel %d, want 1", c.MaxLevel, k.Info.MaxLevel)
	}

	// A level set in the table (as K-1 or an operator will) is what
	// Authenticate, GetKey and ListKeys report.
	_, err := e.pool.Exec(e.ctx, `UPDATE access_keys SET max_level = 2 WHERE key_id = $1`, c.KeyID)
	must(t, err)
	c2, err := e.svc.Authenticate(e.ctx, k.Secret)
	must(t, err)
	if c2.MaxLevel != 2 {
		t.Fatalf("Authenticate MaxLevel %d, want 2", c2.MaxLevel)
	}
	info, err := e.svc.GetKey(e.ctx, e.admin, c.KeyID)
	must(t, err)
	if info.MaxLevel != 2 {
		t.Fatalf("GetKey MaxLevel %d, want 2", info.MaxLevel)
	}
	page, err := e.svc.ListKeys(e.ctx, e.admin, core.ListKeysRequest{})
	must(t, err)
	found := false
	for _, ki := range page.Keys {
		want := core.Level(1)
		if ki.KeyID == c.KeyID {
			want, found = 2, true
		}
		if ki.MaxLevel != want {
			t.Fatalf("ListKeys %s MaxLevel %d, want %d", ki.KeyID, ki.MaxLevel, want)
		}
	}
	if !found {
		t.Fatalf("ListKeys does not list %s", c.KeyID)
	}
	revoked, err := e.svc.RevokeKey(e.ctx, e.admin, c.KeyID, "", nil)
	must(t, err)
	if revoked.MaxLevel != 2 {
		t.Fatalf("RevokeKey MaxLevel %d, want 2", revoked.MaxLevel)
	}
	// Level 0 is a real level, not "unset".
	c0, k0 := e.key(core.IssueKeyRequest{Paths: []string{"/kb/"}, Ops: []core.Op{core.OpRead}})
	_, err = e.pool.Exec(e.ctx, `UPDATE access_keys SET max_level = 0 WHERE key_id = $1`, c0.KeyID)
	must(t, err)
	c0, err = e.svc.Authenticate(e.ctx, k0.Secret)
	must(t, err)
	if c0.MaxLevel != 0 {
		t.Fatalf("Authenticate MaxLevel %d, want 0", c0.MaxLevel)
	}
}

// Until IssueKey implements the D43 rules for max_level, asking for one is
// refused rather than silently ignored, for any value and any caller.
func TestIssueKeyRefusesMaxLevel(t *testing.T) {
	e := newEnv(t)
	for _, lv := range []core.Level{0, 1, 2} {
		lv := lv
		_, err := e.svc.IssueKey(e.ctx, e.admin, core.IssueKeyRequest{Name: "x", Kind: core.KeyService,
			Paths: []string{"/kb/"}, Ops: []core.Op{core.OpRead}, MaxLevel: &lv})
		wantCode(t, err, apierr.InvalidArgument)
	}
	sess := core.Level(1)
	_, err := e.svc.IssueKey(e.ctx, e.admin, core.IssueKeyRequest{Name: "x", Kind: core.KeySession, AgentSession: "s_1",
		ExpiresIn: time.Hour, Paths: []string{"/kb/"}, Ops: []core.Op{core.OpRead}, MaxLevel: &sess})
	wantCode(t, err, apierr.InvalidArgument)
	var n int
	must(t, e.pool.QueryRow(e.ctx, `SELECT count(*) FROM access_keys`).Scan(&n))
	if n != 1 {
		t.Fatalf("%d keys after refused issues, want only the bootstrap key", n)
	}
}

// Until exports check export_max_level, CreateRepo refuses it rather than
// creating a repo that silently has none.
func TestCreateRepoRefusesExportMaxLevel(t *testing.T) {
	e := newEnv(t)
	lv := core.Level(1)
	_, err := e.svc.CreateRepo(e.ctx, e.admin, core.CreateRepoRequest{Name: "kb", ExportMaxLevel: &lv})
	wantCode(t, err, apierr.InvalidArgument)
	var n int
	must(t, e.pool.QueryRow(e.ctx, `SELECT count(*) FROM repos WHERE name = 'kb'`).Scan(&n))
	if n != 0 {
		t.Fatalf("repo created despite export_max_level")
	}
	r, err := e.svc.CreateRepo(e.ctx, e.admin, core.CreateRepoRequest{Name: "kb"})
	must(t, err)
	if r.ExportMaxLevel != nil {
		t.Fatalf("ExportMaxLevel %v, want nil", *r.ExportMaxLevel)
	}
}
