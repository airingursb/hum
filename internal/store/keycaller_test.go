package store_test

import (
	"context"
	"testing"
	"time"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
	"github.com/airingursb/hum/internal/gitbridge"
	"github.com/airingursb/hum/internal/store"
	"github.com/airingursb/hum/internal/store/pgtest"
)

func TestKeyCaller(t *testing.T) {
	ctx := context.Background()
	db := pgtest.New(t)
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	insert := func(id, parent string, kind int, revoked bool) {
		t.Helper()
		var rev *time.Time
		if revoked {
			rev = &now
		}
		var par *string
		if parent != "" {
			par = &parent
		}
		if _, err := db.Pool.Exec(ctx, `INSERT INTO access_keys (key_id, secret_sha256, principal, author_name, author_email,
			kind, paths, ops, parent_key_id, issued_by, agent_session, labels, revoked_at, created_at)
			VALUES ($1::text, sha256(convert_to($1::text, 'UTF8')), 'user:x', 'X', 'x@example.com', $2, '{/r/}', '{read,admin}',
			$3, 'user:x', 's_1', '{"account":"compliant"}', $4, $5)`, id, kind, par, rev, now); err != nil {
			t.Fatal(err)
		}
	}
	insert("k_root", "", 1, false)
	insert("k_child", "k_root", 3, false)
	insert("k_gone", "", 1, true)
	insert("k_orphan", "k_gone", 2, false)
	kc := store.NewKeyCaller(db.Pool, store.WithClock(func() time.Time { return now }))
	c, err := kc.JobCaller()(ctx, gitbridge.Job{KeyID: "k_child"})
	if err != nil {
		t.Fatal(err)
	}
	if c.KeyID != "k_child" || c.Principal != "user:x" || c.Kind != core.KeySession || c.ActorKind != core.ActorAgent ||
		len(c.Paths) != 1 || c.Paths[0] != "/r/" || len(c.Ops) != 2 || c.Ops[1] != core.OpAdmin ||
		c.AgentSession != "s_1" || c.Labels["account"] != "compliant" || c.MaxLevel != 1 {
		t.Fatalf("caller %+v", c)
	}
	// max_level comes from the row, not a default: raise it and read it back.
	if _, err := db.Pool.Exec(ctx, `UPDATE access_keys SET max_level = 2 WHERE key_id = 'k_child'`); err != nil {
		t.Fatal(err)
	}
	if c, err := kc.Caller(ctx, "k_child"); err != nil || c.MaxLevel != 2 {
		t.Fatalf("after max_level = 2: %+v, %v", c, err)
	}
	for id, code := range map[string]apierr.Code{"k_gone": apierr.KeyExpired, "k_orphan": apierr.KeyExpired, "k_none": apierr.Unauthenticated} {
		if _, err := kc.Caller(ctx, id); !isCode(err, code) {
			t.Fatalf("%s: %v, want %s", id, err, code)
		}
	}
}
