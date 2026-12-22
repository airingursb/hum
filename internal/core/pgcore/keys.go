package pgcore

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"golang.org/x/text/unicode/norm"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/auth"
	"github.com/airingursb/hum/internal/core"
)

// MaxSessionKeyLifetime is the longest a session key may live (13.1,
// suggested 12h).
const MaxSessionKeyLifetime = 12 * time.Hour

// lastUsedEvery throttles access_keys.last_used_at writes (13.1).
const lastUsedEvery = time.Minute

// v01Ops are the ops a bootstrap key gets (D7).
var v01Ops = []core.Op{core.OpRead, core.OpWrite, core.OpMerge, core.OpAdmin, core.OpIssue}

const keyColumns = `key_id, name, principal, author_name, author_email, kind, paths, ops, parent_key_id, issued_by,
	agent_session, agent_runtime, agent_model, ticket, labels::text, expires_at, revoked_at, revoked_reason,
	last_used_at, created_at, max_level`

func scanKey(row pgx.Row) (core.KeyInfo, error) {
	var k core.KeyInfo
	var name, parent, session, runtime, model, ticket, labels, reason *string
	var kind, maxLevel int16
	var ops []string
	if err := row.Scan(&k.KeyID, &name, &k.Principal, &k.AuthorName, &k.AuthorEmail, &kind, &k.Paths, &ops,
		&parent, &k.IssuedBy, &session, &runtime, &model, &ticket, &labels, &k.ExpiresAt, &k.RevokedAt,
		&reason, &k.LastUsedAt, &k.CreatedAt, &maxLevel); err != nil {
		return k, err
	}
	k.Name, k.ParentKeyID = strOr(name), strOr(parent)
	k.Kind = core.KeyKind(kind)
	// access_keys.max_level is read as stored so the caller carries the
	// key's real level the moment decisions start using it (#130).
	k.MaxLevel = core.Level(maxLevel)
	k.AgentSession, k.AgentRuntime, k.AgentModel, k.Ticket = strOr(session), strOr(runtime), strOr(model), strOr(ticket)
	k.RevokedReason = strOr(reason)
	for _, o := range ops {
		k.Ops = append(k.Ops, core.Op(o))
	}
	if labels != nil {
		_ = json.Unmarshal([]byte(*labels), &k.Labels)
	}
	k.CreatedAt = k.CreatedAt.UTC()
	for _, t := range []**time.Time{&k.ExpiresAt, &k.RevokedAt, &k.LastUsedAt} {
		if *t != nil {
			u := (*t).UTC()
			*t = &u
		}
	}
	return k, nil
}

func actorKindOf(k core.KeyKind) core.ActorKind {
	switch k {
	case core.KeySession:
		return core.ActorAgent
	case core.KeyService, core.KeyBuild:
		return core.ActorService
	default:
		return core.ActorHuman
	}
}

func callerOf(k core.KeyInfo) core.Caller {
	return core.Caller{
		KeyID: k.KeyID, Principal: k.Principal, AuthorName: k.AuthorName, AuthorEmail: k.AuthorEmail,
		Kind: k.Kind, ActorKind: actorKindOf(k.Kind),
		Paths: slices.Clone(k.Paths), Ops: slices.Clone(k.Ops),
		AgentSession: k.AgentSession, AgentRuntime: k.AgentRuntime, AgentModel: k.AgentModel,
		Ticket: k.Ticket, Labels: k.Labels, ExpiresAt: k.ExpiresAt, MaxLevel: k.MaxLevel,
	}
}

func scopeOf(c core.Caller) auth.Scope {
	ops := make([]string, len(c.Ops))
	for i, o := range c.Ops {
		ops[i] = string(o)
	}
	return auth.Scope{KeyID: c.KeyID, Paths: c.Paths, Ops: ops}
}

// denied turns an auth.Denied into a *core.Error with PathForbiddenDetails.
func denied(d *auth.Denied) error {
	if d == nil {
		return nil
	}
	e := &core.Error{Code: d.Code, Message: d.Message}
	if d.Code != apierr.InvalidArgument {
		ops := make([]core.Op, len(d.KeyOps))
		for i, o := range d.KeyOps {
			ops[i] = core.Op(o)
		}
		e.Details = &core.PathForbiddenDetails{Path: d.Path, Need: core.Op(d.Need), KeyID: d.KeyID, KeyPaths: d.KeyPaths, KeyOps: ops}
	}
	return e
}

// Authenticate resolves a plaintext secret (13.1, D4): one lookup by
// secret_sha256, no cache; expiry and revocation of the key or any ancestor
// give KEY_EXPIRED.
func (s *Service) Authenticate(ctx context.Context, secret string) (core.Caller, error) {
	if !auth.ValidSecret(secret) {
		return core.Caller{}, cerr(apierr.Unauthenticated, "access key is malformed")
	}
	h := auth.SecretHash(secret)
	k, err := scanKey(s.pool.QueryRow(ctx, `SELECT `+keyColumns+` FROM access_keys WHERE secret_sha256 = $1`, h[:]))
	if errors.Is(err, pgx.ErrNoRows) {
		return core.Caller{}, cerr(apierr.Unauthenticated, "unknown access key")
	}
	if err != nil {
		return core.Caller{}, internal(err, "authenticate")
	}
	now := s.now()
	if k.RevokedAt != nil {
		return core.Caller{}, cerrf(apierr.KeyExpired, "key %s was revoked", k.KeyID)
	}
	if k.ExpiresAt != nil && !now.Before(*k.ExpiresAt) {
		return core.Caller{}, cerrf(apierr.KeyExpired, "key %s expired at %s", k.KeyID, k.ExpiresAt.Format(time.RFC3339))
	}
	if k.ParentKeyID != "" {
		var bad bool
		err := s.pool.QueryRow(ctx, `WITH RECURSIVE chain(key_id, parent_key_id, revoked_at, expires_at, depth) AS (
		    SELECT key_id, parent_key_id, revoked_at, expires_at, 1 FROM access_keys WHERE key_id = $1
		  UNION ALL
		    SELECT k.key_id, k.parent_key_id, k.revoked_at, k.expires_at, c.depth + 1
		      FROM access_keys k JOIN chain c ON k.key_id = c.parent_key_id
		     WHERE c.depth < 64)
		  SELECT coalesce(bool_or(revoked_at IS NOT NULL OR (expires_at IS NOT NULL AND expires_at <= $2)), false) FROM chain`,
			k.ParentKeyID, now).Scan(&bad)
		if err != nil {
			return core.Caller{}, internal(err, "check key ancestors")
		}
		if bad {
			return core.Caller{}, cerrf(apierr.KeyExpired, "key %s was issued by a key that is revoked or expired", k.KeyID)
		}
	}
	if k.LastUsedAt == nil || now.Sub(*k.LastUsedAt) >= lastUsedEvery {
		if _, err := s.pool.Exec(ctx, `UPDATE access_keys SET last_used_at = $2
		   WHERE key_id = $1 AND (last_used_at IS NULL OR last_used_at <= $3)`,
			k.KeyID, now, now.Add(-lastUsedEvery)); err != nil {
			return core.Caller{}, internal(err, "update last_used_at")
		}
	}
	return callerOf(k), nil
}

func validPrincipal(p string) bool {
	name, ok := strings.CutPrefix(p, "user:")
	if !ok {
		name, ok = strings.CutPrefix(p, "app:")
	}
	return ok && name != "" && !strings.ContainsAny(name, " \t\r\n") && len(p) <= 200
}

func noNewline(field, v string) error {
	if strings.ContainsAny(v, "\r\n") {
		return cerrf(apierr.InvalidArgument, "%s must not contain a line break", field)
	}
	return nil
}

// normKeyPaths NFC-normalises key path prefixes and checks their shape.
func normKeyPaths(paths []string) ([]string, error) {
	if len(paths) == 0 {
		return nil, cerr(apierr.InvalidArgument, "paths must list at least one prefix")
	}
	out := make([]string, 0, len(paths))
	for _, p := range paths {
		n := norm.NFC.String(p)
		if p == "/" {
			out = append(out, "/")
			continue
		}
		if _, perr := normPath(n, strings.HasSuffix(n, "/")); perr != nil {
			return nil, perr
		}
		if !slices.Contains(out, n) {
			out = append(out, n)
		}
	}
	return out, nil
}

// IssueKey creates a key no wider than the caller's (13.1).
func (s *Service) IssueKey(ctx context.Context, c core.Caller, req core.IssueKeyRequest) (core.IssuedKey, error) {
	ik, err := s.issueKey(ctx, c, req)
	if err != nil {
		s.auditDenied(ctx, c, "key.issue", "key/-", req.Idem, err)
	}
	return ik, err
}

func (s *Service) issueKey(ctx context.Context, c core.Caller, req core.IssueKeyRequest) (core.IssuedKey, error) {
	if !hasOp(c, core.OpIssue) {
		return core.IssuedKey{}, denied(auth.CheckOp(scopeOf(c), auth.OpIssue))
	}
	switch req.Kind {
	case core.KeyPerson, core.KeyService, core.KeySession:
	default:
		return core.IssuedKey{}, cerr(apierr.InvalidArgument, "kind must be person, service or session")
	}
	paths, err := normKeyPaths(req.Paths)
	if err != nil {
		return core.IssuedKey{}, err
	}
	if len(req.Ops) == 0 {
		return core.IssuedKey{}, cerr(apierr.InvalidArgument, "ops must list at least one operation")
	}
	var ops []string
	for _, o := range req.Ops {
		if !slices.Contains(ops, string(o)) {
			ops = append(ops, string(o))
		}
	}
	principal := req.Principal
	if principal == "" {
		principal = c.Principal
	}
	if !validPrincipal(principal) {
		return core.IssuedKey{}, cerr(apierr.InvalidArgument, "principal must be user:<name> or app:<name>")
	}
	if principal != c.Principal && !hasOp(c, core.OpAdmin) {
		return core.IssuedKey{}, denied(&auth.Denied{Code: apierr.OpForbidden, Need: auth.OpAdmin, KeyID: c.KeyID,
			KeyPaths: c.Paths, KeyOps: scopeOf(c).Ops,
			Message: "issuing a key for another principal needs the admin operation"})
	}
	authorName, authorEmail := req.AuthorName, req.AuthorEmail
	if authorName == "" {
		authorName = c.AuthorName
	}
	if authorEmail == "" {
		authorEmail = c.AuthorEmail
	}
	session, runtime, model, ticket := req.AgentSession, req.AgentRuntime, req.AgentModel, req.Ticket
	if session == "" {
		session = c.AgentSession
	}
	if runtime == "" {
		runtime = c.AgentRuntime
	}
	if model == "" {
		model = c.AgentModel
	}
	if ticket == "" {
		ticket = c.Ticket
	}
	labels := req.Labels
	if labels == nil {
		labels = c.Labels
	}
	for f, v := range map[string]string{"name": req.Name, "author_name": authorName, "author_email": authorEmail,
		"agent_session": session, "agent_runtime": runtime, "agent_model": model, "ticket": ticket} {
		if err := noNewline(f, v); err != nil {
			return core.IssuedKey{}, err
		}
	}
	if req.ExpiresIn < 0 {
		return core.IssuedKey{}, cerr(apierr.InvalidArgument, "expires_in must be positive")
	}
	if req.Kind == core.KeySession {
		if session == "" {
			return core.IssuedKey{}, cerr(apierr.InvalidArgument, "session keys need agent_session")
		}
		if req.ExpiresIn == 0 {
			return core.IssuedKey{}, cerr(apierr.InvalidArgument, "session keys need expires_in")
		}
		if req.ExpiresIn > MaxSessionKeyLifetime {
			return core.IssuedKey{}, cerr(apierr.InvalidArgument, "session keys live at most 12 hours")
		}
	}
	now := s.now()
	var expires *time.Time
	if req.ExpiresIn > 0 {
		t := now.Add(req.ExpiresIn).Truncate(time.Microsecond)
		expires = &t
	}
	if d := auth.CheckNarrower(scopeOf(c), c.ExpiresAt, paths, ops, expires); d != nil {
		return core.IssuedKey{}, denied(d)
	}
	// Only now, after the scope check: a caller who may not issue this key
	// learns nothing about the level configuration from the answer.
	lc := s.Levels()
	if req.MaxLevel != nil && !levelConfigured(lc, *req.MaxLevel) {
		return core.IssuedKey{}, cerrf(apierr.InvalidArgument, "max_level %d is not a configured level (GET /levels)", *req.MaxLevel)
	}
	maxLevel, err := childMaxLevel(c, lc, req.MaxLevel)
	if err != nil {
		return core.IssuedKey{}, err
	}
	if err := checkChildLabels(c, req.Labels); err != nil {
		return core.IssuedKey{}, err
	}
	// Revocation and the ancestor check walk the chain at most 64 deep, so
	// the chain is capped well below that when a key is issued.
	var depth int
	if err := s.pool.QueryRow(ctx, `WITH RECURSIVE chain(key_id, parent_key_id, depth) AS (
	    SELECT key_id, parent_key_id, 1 FROM access_keys WHERE key_id = $1
	  UNION ALL
	    SELECT k.key_id, k.parent_key_id, c.depth + 1 FROM access_keys k JOIN chain c ON k.key_id = c.parent_key_id
	     WHERE c.depth <= $2)
	  SELECT coalesce(max(depth), 0) FROM chain`, c.KeyID, MaxKeyChain).Scan(&depth); err != nil {
		return core.IssuedKey{}, internal(err, "read key chain")
	}
	if depth >= MaxKeyChain {
		return core.IssuedKey{}, cerrf(apierr.InvalidArgument, "key %s is %d keys below the root; keys can't be issued deeper than %d", c.KeyID, depth-1, MaxKeyChain)
	}
	secret, err := auth.GenerateSecret(s.rand)
	if err != nil {
		return core.IssuedKey{}, internal(err, "generate secret")
	}
	info := core.KeyInfo{
		KeyID: s.ids.New("k"), Name: req.Name, Kind: req.Kind, Principal: principal,
		AuthorName: authorName, AuthorEmail: authorEmail, Paths: paths, ParentKeyID: c.KeyID,
		IssuedBy: c.Principal, AgentSession: session, AgentRuntime: runtime, AgentModel: model,
		Ticket: ticket, Labels: labels, ExpiresAt: expires, CreatedAt: now, MaxLevel: maxLevel,
	}
	for _, o := range ops {
		info.Ops = append(info.Ops, core.Op(o))
	}
	res := core.IssuedKey{Info: info, Secret: secret}
	err = s.inTx(ctx, func(tx pgx.Tx, _ *txState) error {
		if err := insertKey(ctx, tx, info, secret); err != nil {
			return err
		}
		if err := saveIdem(ctx, tx, req.Idem, res, nil); err != nil {
			return err
		}
		a := auditFor(c, now, "key.issue", "key/"+info.KeyID, req.Idem)
		a.Detail = keyDetail(info)
		if info.MaxLevel > c.MaxLevel {
			// The admin exception of D43 Q13: recorded so an audit query
			// finds every key issued above its issuer's own level.
			a.Detail["issuer_max_level"] = int(c.MaxLevel)
		}
		_, err := appendAudit(ctx, tx, a)
		return err
	})
	if err != nil {
		return core.IssuedKey{}, err
	}
	return res, nil
}

// levelConfigured reports whether lv is a level id of the deployment config.
func levelConfigured(lc core.LevelConfig, lv core.Level) bool {
	for _, d := range lc.Levels {
		if d.ID == lv {
			return true
		}
	}
	return false
}

// childMaxLevel is the max_level of a key c issues (D43, Q13). Not asked:
// the lower of c's own level and LevelConfig.KeyDefault. Asked: at most c's
// own level, except that a caller with OpAdmin may go up to any configured
// level (issueKey has already refused unconfigured ones), so an existing deployment
// can issue its first restricted key; the admin key itself still reads only
// up to its own level. Otherwise 403 PATH_FORBIDDEN with need: issue and
// need_level set to the level asked for.
//
// This belongs next to the path, op and expiry checks in
// auth.CheckNarrower (D43 Q3); it lives here until internal/auth takes it.
func childMaxLevel(c core.Caller, lc core.LevelConfig, asked *core.Level) (core.Level, error) {
	if asked == nil {
		return min(c.MaxLevel, lc.KeyDefault), nil
	}
	lv := *asked
	if lv <= c.MaxLevel || hasOp(c, core.OpAdmin) {
		return lv, nil
	}
	return 0, &core.Error{
		Code:    apierr.PathForbidden,
		Message: fmt.Sprintf("key %s cannot issue a key with max_level %d: its own max_level is %d", c.KeyID, lv, c.MaxLevel),
		Details: &core.PathForbiddenDetails{Need: core.OpIssue, KeyID: c.KeyID, KeyPaths: slices.Clone(c.Paths),
			KeyOps: slices.Clone(c.Ops), NeedLevel: &lv},
	}
}

// checkChildLabels applies D43 Q3 to the labels a key asks for: nil
// inherits the caller's and an empty map means none, so neither is
// checked; otherwise every pair must be one of the caller's labels with the
// same value, unless the caller has OpAdmin. Else 403 OP_FORBIDDEN with
// need: admin. Without this, any key holding issue could give a child the
// labels an agent_read: labels rule asks for.
//
// Like childMaxLevel, this is the labels part of auth.CheckNarrower.
func checkChildLabels(c core.Caller, asked map[string]string) error {
	if len(asked) == 0 || hasOp(c, core.OpAdmin) {
		return nil
	}
	keys := make([]string, 0, len(asked))
	for k := range asked {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		if pv, ok := c.Labels[k]; ok && pv == asked[k] {
			continue
		}
		return &core.Error{
			Code: apierr.OpForbidden,
			Message: fmt.Sprintf("key %s cannot issue a key with label %s=%s: labels must be a subset of its own unless it has admin",
				c.KeyID, k, asked[k]),
			Details: &core.PathForbiddenDetails{Need: core.OpAdmin, KeyID: c.KeyID, KeyPaths: slices.Clone(c.Paths),
				KeyOps: slices.Clone(c.Ops)},
		}
	}
	return nil
}

func keyDetail(k core.KeyInfo) map[string]any {
	d := map[string]any{
		"principal": k.Principal, "kind": int(k.Kind), "paths": k.Paths, "ops": k.Ops,
		"max_level": int(k.MaxLevel),
	}
	if k.Name != "" {
		d["name"] = k.Name
	}
	if k.ParentKeyID != "" {
		d["parent"] = k.ParentKeyID
	}
	if k.ExpiresAt != nil {
		d["expires_at"] = k.ExpiresAt.UTC().Format(auditTimeFormat)
	}
	if k.AgentSession != "" {
		d["agent_session"] = k.AgentSession
	}
	return d
}

func insertKey(ctx context.Context, tx q, k core.KeyInfo, secret string) error {
	h := auth.SecretHash(secret)
	var labels any
	if len(k.Labels) > 0 {
		b, err := json.Marshal(k.Labels)
		if err != nil {
			return internal(err, "labels")
		}
		labels = string(b)
	}
	ops := make([]string, len(k.Ops))
	for i, o := range k.Ops {
		ops[i] = string(o)
	}
	_, err := tx.Exec(ctx, `INSERT INTO access_keys
	  (key_id, secret_sha256, name, principal, author_name, author_email, kind, paths, ops, parent_key_id, issued_by,
	   agent_session, agent_runtime, agent_model, ticket, labels, expires_at, created_at, max_level)
	  VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16::jsonb,$17,$18,$19)`,
		k.KeyID, h[:], nullStr(k.Name), k.Principal, k.AuthorName, k.AuthorEmail, int16(k.Kind), k.Paths, ops,
		nullStr(k.ParentKeyID), k.IssuedBy, nullStr(k.AgentSession), nullStr(k.AgentRuntime), nullStr(k.AgentModel),
		nullStr(k.Ticket), labels, k.ExpiresAt, k.CreatedAt, int16(k.MaxLevel))
	return internal(err, "insert key")
}

// keyVisible reports whether c may see key k: the key itself, a key on its
// issuer chain, or an admin.
func (s *Service) keyVisible(ctx context.Context, c core.Caller, keyID string) (bool, error) {
	if keyID == c.KeyID || hasOp(c, core.OpAdmin) {
		return true, nil
	}
	var ok bool
	err := s.pool.QueryRow(ctx, `WITH RECURSIVE chain(key_id, parent_key_id, depth) AS (
	    SELECT key_id, parent_key_id, 1 FROM access_keys WHERE key_id = $1
	  UNION ALL
	    SELECT k.key_id, k.parent_key_id, c.depth + 1 FROM access_keys k JOIN chain c ON k.key_id = c.parent_key_id
	     WHERE c.depth < 64)
	  SELECT EXISTS (SELECT 1 FROM chain WHERE parent_key_id = $2)`, keyID, c.KeyID).Scan(&ok)
	return ok, internal(err, "key chain")
}

// GetKey returns a key without its secret.
func (s *Service) GetKey(ctx context.Context, c core.Caller, keyID string) (core.KeyInfo, error) {
	ok, err := s.keyVisible(ctx, c, keyID)
	if err != nil {
		return core.KeyInfo{}, err
	}
	if !ok {
		return core.KeyInfo{}, cerrf(apierr.NotFound, "no key %s", keyID)
	}
	k, err := scanKey(s.pool.QueryRow(ctx, `SELECT `+keyColumns+` FROM access_keys WHERE key_id = $1`, keyID))
	if errors.Is(err, pgx.ErrNoRows) {
		return core.KeyInfo{}, cerrf(apierr.NotFound, "no key %s", keyID)
	}
	return k, internal(err, "get key")
}

// ListKeys lists keys the caller issued, directly or through its children,
// or every key for admins; never secrets.
func (s *Service) ListKeys(ctx context.Context, c core.Caller, req core.ListKeysRequest) (core.KeyPage, error) {
	limit := clampLimit(req.Page.Limit)
	after := ""
	if req.Page.Cursor != "" {
		b, err := base64.RawURLEncoding.DecodeString(req.Page.Cursor)
		if err != nil {
			return core.KeyPage{}, cerr(apierr.InvalidArgument, "bad cursor")
		}
		after = string(b)
	}
	var rows pgx.Rows
	var err error
	if hasOp(c, core.OpAdmin) {
		rows, err = s.pool.Query(ctx, `SELECT `+keyColumns+` FROM access_keys
		 WHERE key_id > $1 AND ($2 = '' OR principal = $2) AND ($3 OR revoked_at IS NULL)
		 ORDER BY key_id LIMIT $4`, after, req.Principal, req.IncludeRevoked, limit+1)
	} else {
		rows, err = s.pool.Query(ctx, `WITH RECURSIVE sub(key_id, depth) AS (
		    SELECT key_id, 1 FROM access_keys WHERE parent_key_id = $5
		  UNION ALL
		    SELECT k.key_id, s.depth + 1 FROM access_keys k JOIN sub s ON k.parent_key_id = s.key_id WHERE s.depth < 64)
		  SELECT `+keyColumns+` FROM access_keys
		 WHERE key_id IN (SELECT key_id FROM sub)
		   AND key_id > $1 AND ($2 = '' OR principal = $2) AND ($3 OR revoked_at IS NULL)
		 ORDER BY key_id LIMIT $4`, after, req.Principal, req.IncludeRevoked, limit+1, c.KeyID)
	}
	if err != nil {
		return core.KeyPage{}, internal(err, "list keys")
	}
	defer rows.Close()
	var page core.KeyPage
	for rows.Next() {
		k, err := scanKey(rows)
		if err != nil {
			return core.KeyPage{}, internal(err, "scan key")
		}
		page.Keys = append(page.Keys, k)
	}
	if err := rows.Err(); err != nil {
		return core.KeyPage{}, internal(err, "list keys")
	}
	if len(page.Keys) > limit {
		page.Keys = page.Keys[:limit]
		page.NextCursor = base64.RawURLEncoding.EncodeToString([]byte(page.Keys[limit-1].KeyID))
	}
	return page, nil
}

// MaxKeyChain is the most keys in a chain from the root key down, counting
// both ends. The recursive queries in Authenticate and RevokeKey stop at 64.
const MaxKeyChain = 32

// RevokeKey revokes a key and every key below it (13.1).
func (s *Service) RevokeKey(ctx context.Context, c core.Caller, keyID string, reason string, idem *core.Idempotency) (core.KeyInfo, error) {
	ok, err := s.keyVisible(ctx, c, keyID)
	if err != nil {
		return core.KeyInfo{}, err
	}
	if !ok {
		return core.KeyInfo{}, cerrf(apierr.NotFound, "no key %s", keyID)
	}
	now := s.now()
	var info core.KeyInfo
	err = s.inTx(ctx, func(tx pgx.Tx, _ *txState) error {
		tag, err := tx.Exec(ctx, `WITH RECURSIVE sub(key_id, depth) AS (
		    SELECT key_id, 1 FROM access_keys WHERE key_id = $1
		  UNION ALL
		    SELECT k.key_id, s.depth + 1 FROM access_keys k JOIN sub s ON k.parent_key_id = s.key_id WHERE s.depth < 64)
		  UPDATE access_keys SET revoked_at = $2, revoked_by = $3, revoked_reason = $4
		   WHERE key_id IN (SELECT key_id FROM sub) AND revoked_at IS NULL`, keyID, now, c.Principal, nullStr(reason))
		if err != nil {
			return internal(err, "revoke key")
		}
		info, err = scanKey(tx.QueryRow(ctx, `SELECT `+keyColumns+` FROM access_keys WHERE key_id = $1`, keyID))
		if errors.Is(err, pgx.ErrNoRows) {
			return cerrf(apierr.NotFound, "no key %s", keyID)
		}
		if err != nil {
			return internal(err, "read key")
		}
		if err := saveIdem(ctx, tx, idem, info, nil); err != nil {
			return err
		}
		a := auditFor(c, now, "key.revoke", "key/"+keyID, idem)
		a.Detail = map[string]any{"revoked": tag.RowsAffected()}
		if reason != "" {
			a.Detail["reason"] = reason
		}
		_, err = appendAudit(ctx, tx, a)
		return err
	})
	return info, err
}

// Bootstrap creates the first admin key when access_keys is empty (D7).
func (s *Service) Bootstrap(ctx context.Context, req core.BootstrapRequest) (core.IssuedKey, error) {
	if !validPrincipal(req.Principal) {
		return core.IssuedKey{}, cerr(apierr.InvalidArgument, "principal must be user:<name> or app:<name>")
	}
	if req.AuthorName == "" || req.AuthorEmail == "" {
		return core.IssuedKey{}, cerr(apierr.InvalidArgument, "author name and email are required")
	}
	for f, v := range map[string]string{"name": req.Name, "author_name": req.AuthorName, "author_email": req.AuthorEmail} {
		if err := noNewline(f, v); err != nil {
			return core.IssuedKey{}, err
		}
	}
	secret, err := auth.GenerateSecret(s.rand)
	if err != nil {
		return core.IssuedKey{}, internal(err, "generate secret")
	}
	now := s.now()
	info := core.KeyInfo{
		KeyID: s.ids.New("k"), Name: req.Name, Kind: core.KeyPerson, Principal: req.Principal,
		AuthorName: req.AuthorName, AuthorEmail: req.AuthorEmail, Paths: []string{"/"},
		Ops: slices.Clone(v01Ops), IssuedBy: req.Principal, CreatedAt: now, MaxLevel: s.Levels().KeyDefault,
	}
	err = s.inTx(ctx, func(tx pgx.Tx, _ *txState) error {
		if _, err := tx.Exec(ctx, `LOCK TABLE access_keys IN EXCLUSIVE MODE`); err != nil {
			return internal(err, "lock access_keys")
		}
		var exists bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM access_keys)`).Scan(&exists); err != nil {
			return internal(err, "count keys")
		}
		if exists {
			return cerr(apierr.AlreadyExists, "access keys already exist; bootstrap runs only on an empty database")
		}
		if err := insertKey(ctx, tx, info, secret); err != nil {
			return err
		}
		a := auditRow{At: now, Principal: req.Principal, KeyID: info.KeyID, Action: "key.issue",
			Target: "key/" + info.KeyID, Result: core.AuditOK, Detail: keyDetail(info)}
		a.Detail["bootstrap"] = true
		_, err := appendAudit(ctx, tx, a)
		return err
	})
	if err != nil {
		return core.IssuedKey{}, err
	}
	return core.IssuedKey{Info: info, Secret: secret}, nil
}
