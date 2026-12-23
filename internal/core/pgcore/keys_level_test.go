package pgcore

import (
	"crypto/rand"
	"maps"
	"testing"
	"time"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/auth"
	"github.com/airingursb/hum/internal/core"
)

func lvp(l core.Level) *core.Level { return &l }

func keyCount(t *testing.T, e *env) int {
	t.Helper()
	var n int
	must(t, e.pool.QueryRow(e.ctx, `SELECT count(*) FROM access_keys`).Scan(&n))
	return n
}

// An explicit max_level is stored, returned by IssueKey and GetKey, and read
// back by Authenticate into Caller.MaxLevel.
func TestIssueKeyExplicitMaxLevel(t *testing.T) {
	e := newEnv(t)
	for _, lv := range []core.Level{0, 1, 2} {
		c, k := e.key(core.IssueKeyRequest{Paths: []string{"/kb/"}, Ops: []core.Op{core.OpRead}, MaxLevel: lvp(lv)})
		if k.Info.MaxLevel != lv || c.MaxLevel != lv {
			t.Fatalf("max_level %d: issued %d, authenticated %d", lv, k.Info.MaxLevel, c.MaxLevel)
		}
		info, err := e.svc.GetKey(e.ctx, e.admin, c.KeyID)
		must(t, err)
		if info.MaxLevel != lv {
			t.Fatalf("GetKey max_level %d, want %d", info.MaxLevel, lv)
		}
		var stored int16
		must(t, e.pool.QueryRow(e.ctx, `SELECT max_level FROM access_keys WHERE key_id = $1`, c.KeyID).Scan(&stored))
		if core.Level(stored) != lv {
			t.Fatalf("stored max_level %d, want %d", stored, lv)
		}
	}
	// Session keys take it too.
	s, _ := e.key(core.IssueKeyRequest{Kind: core.KeySession, AgentSession: "s_1", ExpiresIn: time.Hour,
		Paths: []string{"/kb/"}, Ops: []core.Op{core.OpRead}, MaxLevel: lvp(0)})
	if s.MaxLevel != 0 {
		t.Fatalf("session key max_level %d, want 0", s.MaxLevel)
	}

	// Levels outside the config are INVALID_ARGUMENT, even for admin.
	before := keyCount(t, e)
	for _, lv := range []core.Level{-1, 3, 100} {
		_, err := e.svc.IssueKey(e.ctx, e.admin, core.IssueKeyRequest{Name: "x", Kind: core.KeyService,
			Paths: []string{"/kb/"}, Ops: []core.Op{core.OpRead}, MaxLevel: lvp(lv)})
		wantCode(t, err, apierr.InvalidArgument)
	}
	if n := keyCount(t, e); n != before {
		t.Fatalf("%d keys after refused issues, want %d", n, before)
	}
}

// Without max_level a key gets min(issuer's max_level, KeyDefault).
func TestIssueKeyInheritsMaxLevel(t *testing.T) {
	e := newEnv(t)
	kd := e.svc.Levels().KeyDefault
	if kd != 1 {
		t.Fatalf("test assumes the default KeyDefault 1, got %d", kd)
	}
	if e.admin.MaxLevel != kd {
		t.Fatalf("bootstrap key max_level %d, want KeyDefault %d", e.admin.MaxLevel, kd)
	}
	for _, tc := range []struct{ parent, want core.Level }{{0, 0}, {1, 1}, {2, 1}} {
		p, _ := e.key(core.IssueKeyRequest{Paths: []string{"/kb/"}, Ops: []core.Op{core.OpRead, core.OpIssue}, MaxLevel: lvp(tc.parent)})
		c, k := e.keyFrom(p, core.IssueKeyRequest{Paths: []string{"/kb/a/"}, Ops: []core.Op{core.OpRead}})
		if k.Info.MaxLevel != tc.want || c.MaxLevel != tc.want {
			t.Fatalf("parent %d: child issued %d, authenticated %d, want %d", tc.parent, k.Info.MaxLevel, c.MaxLevel, tc.want)
		}
	}
}

// A key without admin cannot issue above its own max_level: 403
// PATH_FORBIDDEN, need: issue, need_level = the level asked for.
func TestIssueKeyMaxLevelAboveParent(t *testing.T) {
	e := newEnv(t)
	p1, _ := e.key(core.IssueKeyRequest{Paths: []string{"/kb/"}, Ops: []core.Op{core.OpRead, core.OpIssue}, MaxLevel: lvp(1)})
	before := keyCount(t, e)
	_, err := e.svc.IssueKey(e.ctx, p1, core.IssueKeyRequest{Name: "x", Kind: core.KeyService,
		Paths: []string{"/kb/a/"}, Ops: []core.Op{core.OpRead}, MaxLevel: lvp(2)})
	ce := wantCode(t, err, apierr.PathForbidden)
	d, ok := ce.Details.(*core.PathForbiddenDetails)
	if !ok {
		t.Fatalf("details %T, want *PathForbiddenDetails", ce.Details)
	}
	if d.Need != core.OpIssue || d.NeedLevel == nil || *d.NeedLevel != 2 || d.PathLevel != nil || d.KeyID != p1.KeyID {
		t.Fatalf("details %+v", d)
	}
	if n := keyCount(t, e); n != before {
		t.Fatalf("key created despite 403")
	}
	// The refusal is audited as denied.
	var denied int
	must(t, e.pool.QueryRow(e.ctx, `SELECT count(*) FROM audit_log WHERE action = 'key.issue' AND result = 2 AND key_id = $1`, p1.KeyID).Scan(&denied))
	if denied != 1 {
		t.Fatalf("%d denied key.issue rows, want 1", denied)
	}

	// Equal or lower is fine.
	for _, lv := range []core.Level{0, 1} {
		c, _ := e.keyFrom(p1, core.IssueKeyRequest{Paths: []string{"/kb/a/"}, Ops: []core.Op{core.OpRead}, MaxLevel: lvp(lv)})
		if c.MaxLevel != lv {
			t.Fatalf("child max_level %d, want %d", c.MaxLevel, lv)
		}
	}
	// A level-0 key cannot hand out level 1 either, and a level-2 key can
	// hand out 2 (no admin needed when not above its own).
	p0, _ := e.key(core.IssueKeyRequest{Paths: []string{"/kb/"}, Ops: []core.Op{core.OpRead, core.OpIssue}, MaxLevel: lvp(0)})
	_, err = e.svc.IssueKey(e.ctx, p0, core.IssueKeyRequest{Name: "x", Kind: core.KeyService,
		Paths: []string{"/kb/a/"}, Ops: []core.Op{core.OpRead}, MaxLevel: lvp(1)})
	wantCode(t, err, apierr.PathForbidden)
	p2, _ := e.key(core.IssueKeyRequest{Paths: []string{"/kb/"}, Ops: []core.Op{core.OpRead, core.OpIssue}, MaxLevel: lvp(2)})
	c2, _ := e.keyFrom(p2, core.IssueKeyRequest{Paths: []string{"/kb/a/"}, Ops: []core.Op{core.OpRead}, MaxLevel: lvp(2)})
	if c2.MaxLevel != 2 {
		t.Fatalf("child of level-2 key: max_level %d, want 2", c2.MaxLevel)
	}
	// An unconfigured level is INVALID_ARGUMENT for a caller who may issue
	// the key otherwise...
	_, err = e.svc.IssueKey(e.ctx, p1, core.IssueKeyRequest{Name: "x", Kind: core.KeyService,
		Paths: []string{"/kb/a/"}, Ops: []core.Op{core.OpRead}, MaxLevel: lvp(3)})
	wantCode(t, err, apierr.InvalidArgument)
	// ... but only after the scope check: a caller asking for paths beyond
	// its own gets the 403, and learns nothing about the configured levels.
	_, err = e.svc.IssueKey(e.ctx, p1, core.IssueKeyRequest{Name: "x", Kind: core.KeyService,
		Paths: []string{"/other/"}, Ops: []core.Op{core.OpRead}, MaxLevel: lvp(3)})
	wantCode(t, err, apierr.PathForbidden)
}

// D43 Q13: a key with admin may issue above its own level (up to the top
// configured level); that is visible in the audit detail, and the admin
// key itself keeps its own level.
func TestIssueKeyAdminAboveOwnLevel(t *testing.T) {
	e := newEnv(t)
	if e.admin.MaxLevel != 1 {
		t.Fatalf("admin max_level %d, want 1", e.admin.MaxLevel)
	}
	c, k := e.key(core.IssueKeyRequest{Paths: []string{"/kb/"}, Ops: []core.Op{core.OpRead}, MaxLevel: lvp(2)})
	if c.MaxLevel != 2 {
		t.Fatalf("issued max_level %d, want 2", c.MaxLevel)
	}
	var issuer, lv *int
	must(t, e.pool.QueryRow(e.ctx, `SELECT (detail->>'issuer_max_level')::int, (detail->>'max_level')::int
	  FROM audit_log WHERE action = 'key.issue' AND target = $1`, "key/"+k.Info.KeyID).Scan(&issuer, &lv))
	if issuer == nil || *issuer != 1 || lv == nil || *lv != 2 {
		t.Fatalf("audit detail issuer_max_level %v max_level %v, want 1 and 2", issuer, lv)
	}
	// A key issued at or below the issuer's level carries no marker.
	_, k1 := e.key(core.IssueKeyRequest{Paths: []string{"/kb/"}, Ops: []core.Op{core.OpRead}})
	var marked bool
	must(t, e.pool.QueryRow(e.ctx, `SELECT detail ? 'issuer_max_level' FROM audit_log WHERE action = 'key.issue' AND target = $1`,
		"key/"+k1.Info.KeyID).Scan(&marked))
	if marked {
		t.Fatal("issuer_max_level recorded for a key at the issuer's level")
	}
	self, err := e.svc.GetKey(e.ctx, e.admin, e.admin.KeyID)
	must(t, err)
	if self.MaxLevel != 1 {
		t.Fatalf("admin max_level changed to %d", self.MaxLevel)
	}
}

// D43 Q3: labels left out inherit the issuer's, {} means none, and any
// other set must be a subset of the issuer's (same keys and values) unless
// the issuer has admin; else 403 OP_FORBIDDEN with need: admin.
func TestIssueKeyLabelsSubset(t *testing.T) {
	e := newEnv(t)
	parentLabels := map[string]string{"account": "compliant", "team": "a"}
	// Admin may give any labels, including ones it does not hold itself.
	p, pk := e.key(core.IssueKeyRequest{Paths: []string{"/kb/"}, Ops: []core.Op{core.OpRead, core.OpIssue}, Labels: parentLabels})
	if !maps.Equal(pk.Info.Labels, parentLabels) || !maps.Equal(p.Labels, parentLabels) {
		t.Fatalf("admin-issued labels %v / %v", pk.Info.Labels, p.Labels)
	}

	inherit, _ := e.keyFrom(p, core.IssueKeyRequest{Paths: []string{"/kb/a/"}, Ops: []core.Op{core.OpRead, core.OpIssue}})
	if !maps.Equal(inherit.Labels, parentLabels) {
		t.Fatalf("omitted labels: %v, want the parent's %v", inherit.Labels, parentLabels)
	}
	none, nk := e.keyFrom(p, core.IssueKeyRequest{Paths: []string{"/kb/a/"}, Ops: []core.Op{core.OpRead, core.OpIssue}, Labels: map[string]string{}})
	if len(none.Labels) != 0 || len(nk.Info.Labels) != 0 {
		t.Fatalf("labels {}: got %v", none.Labels)
	}
	sub, _ := e.keyFrom(p, core.IssueKeyRequest{Paths: []string{"/kb/a/"}, Ops: []core.Op{core.OpRead}, Labels: map[string]string{"team": "a"}})
	if !maps.Equal(sub.Labels, map[string]string{"team": "a"}) {
		t.Fatalf("subset labels: got %v", sub.Labels)
	}
	all, _ := e.keyFrom(p, core.IssueKeyRequest{Paths: []string{"/kb/a/"}, Ops: []core.Op{core.OpRead}, Labels: maps.Clone(parentLabels)})
	if !maps.Equal(all.Labels, parentLabels) {
		t.Fatalf("same labels: got %v", all.Labels)
	}

	before := keyCount(t, e)
	for name, tc := range map[string]struct {
		issuer core.Caller
		labels map[string]string
	}{
		"other value":          {p, map[string]string{"team": "b"}},
		"new key":              {p, map[string]string{"region": "eu"}},
		"one good one bad":     {p, map[string]string{"team": "a", "account": "other"}},
		"from a key with none": {none, map[string]string{"team": "a"}},
	} {
		_, err := e.svc.IssueKey(e.ctx, tc.issuer, core.IssueKeyRequest{Name: "x", Kind: core.KeyService,
			Paths: []string{"/kb/a/"}, Ops: []core.Op{core.OpRead}, Labels: tc.labels})
		ce := wantCode(t, err, apierr.OpForbidden)
		d, ok := ce.Details.(*core.PathForbiddenDetails)
		if !ok || d.Need != core.OpAdmin || d.KeyID != tc.issuer.KeyID || d.NeedLevel != nil {
			t.Fatalf("%s: details %+v", name, ce.Details)
		}
	}
	if n := keyCount(t, e); n != before {
		t.Fatalf("%d keys after refused issues, want %d", n, before)
	}
	// A key with no labels can still issue with labels omitted or {}.
	e.keyFrom(none, core.IssueKeyRequest{Paths: []string{"/kb/a/b/"}, Ops: []core.Op{core.OpRead}})
	e.keyFrom(none, core.IssueKeyRequest{Paths: []string{"/kb/a/b/"}, Ops: []core.Op{core.OpRead}, Labels: map[string]string{}})
}

// Keys written before levels were enforced have no max_level of their own
// in the insert (v0.1 left the column out), so they carry the column
// default 1 (D43 Q13: existing keys, admin keys included, stay at 1). They
// authenticate at 1, issue at most 1 without admin, and the column takes
// no NULL.
func TestPreLevelKeysAreLevelOne(t *testing.T) {
	e := newEnv(t)
	secret, err := auth.GenerateSecret(rand.Reader)
	must(t, err)
	h := auth.SecretHash(secret)
	_, err = e.pool.Exec(e.ctx, `INSERT INTO access_keys (key_id, secret_sha256, name, principal, author_name, author_email,
	    kind, paths, ops, parent_key_id, issued_by, created_at)
	  VALUES ('k_old', $1, 'old', 'user:old', 'Old', 'old@example.com', 2, '{/kb/}', '{read,issue}', $2, 'user:root', now())`,
		h[:], e.admin.KeyID)
	must(t, err)
	old, err := e.svc.Authenticate(e.ctx, secret)
	must(t, err)
	if old.MaxLevel != 1 {
		t.Fatalf("old key max_level %d, want 1", old.MaxLevel)
	}
	c, _ := e.keyFrom(old, core.IssueKeyRequest{Paths: []string{"/kb/a/"}, Ops: []core.Op{core.OpRead}})
	if c.MaxLevel != 1 {
		t.Fatalf("child of old key: max_level %d, want 1", c.MaxLevel)
	}
	_, err = e.svc.IssueKey(e.ctx, old, core.IssueKeyRequest{Name: "x", Kind: core.KeyService,
		Paths: []string{"/kb/a/"}, Ops: []core.Op{core.OpRead}, MaxLevel: lvp(2)})
	wantCode(t, err, apierr.PathForbidden)
	if _, err := e.pool.Exec(e.ctx, `UPDATE access_keys SET max_level = NULL WHERE key_id = 'k_old'`); err == nil {
		t.Fatal("access_keys.max_level accepted NULL")
	}
}
