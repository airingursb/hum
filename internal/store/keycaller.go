package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
	"github.com/airingursb/hum/internal/gitbridge"
)

// KeyCaller rebuilds the Caller of a key from access_keys by key_id, for
// background work that runs as the key that asked for it (bridge jobs:
// gitbridge.CallerFunc). Like pgcore's Authenticate it refuses, with
// KEY_EXPIRED, a key that is revoked or expired or was issued by one that
// is; an unknown key is UNAUTHENTICATED. It does not touch last_used_at.
//
// It mirrors pgcore's key-to-Caller mapping; if core grows a lookup by
// key id, use that instead.
type KeyCaller struct {
	pool Querier
	o    pgOptions
}

// NewKeyCaller returns the lookup.
func NewKeyCaller(pool Querier, opts ...PGOption) *KeyCaller {
	return &KeyCaller{pool: pool, o: newPGOptions(opts)}
}

// JobCaller is a gitbridge.CallerFunc: the job runs as the key that created
// it, checked again when the job starts.
func (k *KeyCaller) JobCaller() gitbridge.CallerFunc {
	return func(ctx context.Context, j gitbridge.Job) (core.Caller, error) { return k.Caller(ctx, j.KeyID) }
}

// Caller looks the key up.
func (k *KeyCaller) Caller(ctx context.Context, keyID string) (core.Caller, error) {
	var (
		c                               core.Caller
		kind                            int16
		ops                             []string
		session, runtime, model, ticket *string
		labels                          *string
		maxLevel                        int16
		bad                             bool
	)
	err := k.pool.QueryRow(ctx, `
		WITH RECURSIVE chain(key_id, parent_key_id, revoked_at, expires_at, depth) AS (
		    SELECT key_id, parent_key_id, revoked_at, expires_at, 1 FROM access_keys WHERE key_id = $1
		  UNION ALL
		    SELECT p.key_id, p.parent_key_id, p.revoked_at, p.expires_at, c.depth + 1
		      FROM access_keys p JOIN chain c ON p.key_id = c.parent_key_id
		     WHERE c.depth < 64)
		SELECT k.key_id, k.principal, k.author_name, k.author_email, k.kind, k.paths, k.ops,
		       k.agent_session, k.agent_runtime, k.agent_model, k.ticket, k.labels::text, k.expires_at, k.max_level,
		       (SELECT coalesce(bool_or(revoked_at IS NOT NULL OR
		                (expires_at IS NOT NULL AND expires_at <= coalesce($2::timestamptz, now()))), false) FROM chain)
		FROM access_keys k WHERE k.key_id = $1`, keyID, k.o.at()).Scan(
		&c.KeyID, &c.Principal, &c.AuthorName, &c.AuthorEmail, &kind, &c.Paths, &ops,
		&session, &runtime, &model, &ticket, &labels, &c.ExpiresAt, &maxLevel, &bad)
	if errors.Is(err, pgx.ErrNoRows) {
		return core.Caller{}, &core.Error{Code: apierr.Unauthenticated, Message: "unknown access key " + keyID}
	}
	if err != nil {
		return core.Caller{}, fmt.Errorf("store: key %s: %w", keyID, err)
	}
	if bad {
		return core.Caller{}, &core.Error{Code: apierr.KeyExpired, Message: "key " + keyID + " (or the key that issued it) is revoked or expired"}
	}
	c.Kind = core.KeyKind(kind)
	c.MaxLevel = core.Level(maxLevel)
	switch c.Kind {
	case core.KeySession:
		c.ActorKind = core.ActorAgent
	case core.KeyService, core.KeyBuild:
		c.ActorKind = core.ActorService
	default:
		c.ActorKind = core.ActorHuman
	}
	for _, o := range ops {
		c.Ops = append(c.Ops, core.Op(o))
	}
	c.AgentSession, c.AgentRuntime, c.AgentModel, c.Ticket = deref(session), deref(runtime), deref(model), deref(ticket)
	if labels != nil {
		_ = json.Unmarshal([]byte(*labels), &c.Labels)
	}
	if c.ExpiresAt != nil {
		u := c.ExpiresAt.UTC()
		c.ExpiresAt = &u
	}
	return c, nil
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
