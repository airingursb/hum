package pgcore

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

// auditRow is one audit_log entry before its chain position is known.
type auditRow struct {
	At           time.Time
	Principal    string
	KeyID        string
	OnBehalfOf   string
	AgentSession string
	Action       string
	Target       string
	Result       core.AuditResult
	ErrorCode    string
	IdemKey      string
	Detail       map[string]any
}

func auditFor(c core.Caller, at time.Time, action, target string, idem *core.Idempotency) auditRow {
	return auditRow{
		At: at, Principal: c.Principal, KeyID: c.KeyID, AgentSession: c.AgentSession,
		Action: action, Target: target, Result: core.AuditOK, IdemKey: idemKey(idem),
	}
}

// auditTimeFormat is RFC 3339 UTC with microseconds (D18).
const auditTimeFormat = "2006-01-02T15:04:05.000000Z"

// auditText is the "hum-audit-v1" encoding documented in internal/core/admin.go.
func auditText(id int64, r auditRow, detailHash string) []byte {
	var b strings.Builder
	line := func(k, v string) {
		if v == "" {
			v = "-"
		}
		b.WriteString(k)
		b.WriteByte(' ')
		b.WriteString(oneLine(v))
		b.WriteByte('\n')
	}
	b.WriteString("hum-audit-v1\n")
	line("id", strconv.FormatInt(id, 10))
	line("at", r.At.UTC().Format(auditTimeFormat))
	line("principal", r.Principal)
	line("key", r.KeyID)
	line("behalf", r.OnBehalfOf)
	line("session", r.AgentSession)
	line("action", r.Action)
	line("target", r.Target)
	line("result", strconv.Itoa(int(r.Result)))
	line("error", r.ErrorCode)
	line("idem", r.IdemKey)
	line("detail", detailHash)
	return []byte(b.String())
}

// oneLine keeps the encoding unambiguous: free-text fields never carry a
// newline (they are rejected or replaced at write time).
func oneLine(s string) string {
	if strings.ContainsAny(s, "\r\n") {
		return strings.NewReplacer("\r", " ", "\n", " ").Replace(s)
	}
	return s
}

func chainHash(prev []byte, text []byte) []byte {
	h := sha256.New()
	h.Write(prev)
	h.Write(text)
	return h.Sum(nil)
}

// canonicalJSON renders v with object keys sorted by UTF-8 bytes and no
// insignificant whitespace. Numbers keep their literal text, so a value read
// back from jsonb encodes the same way.
func canonicalJSON(v any) ([]byte, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	return canonicalizeJSON(raw)
}

func canonicalizeJSON(raw []byte) ([]byte, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var x any
	if err := dec.Decode(&x); err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	if err := writeCanonical(&buf, x); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func writeCanonical(buf *bytes.Buffer, x any) error {
	switch v := x.(type) {
	case map[string]any:
		keys := make([]string, 0, len(v))
		for k := range v {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		buf.WriteByte('{')
		for i, k := range keys {
			if i > 0 {
				buf.WriteByte(',')
			}
			if err := writeJSONString(buf, k); err != nil {
				return err
			}
			buf.WriteByte(':')
			if err := writeCanonical(buf, v[k]); err != nil {
				return err
			}
		}
		buf.WriteByte('}')
	case []any:
		buf.WriteByte('[')
		for i, e := range v {
			if i > 0 {
				buf.WriteByte(',')
			}
			if err := writeCanonical(buf, e); err != nil {
				return err
			}
		}
		buf.WriteByte(']')
	case string:
		return writeJSONString(buf, v)
	case json.Number:
		buf.WriteString(v.String())
	case bool:
		if v {
			buf.WriteString("true")
		} else {
			buf.WriteString("false")
		}
	case nil:
		buf.WriteString("null")
	default:
		b, err := json.Marshal(v)
		if err != nil {
			return err
		}
		buf.Write(b)
	}
	return nil
}

func writeJSONString(buf *bytes.Buffer, s string) error {
	enc := json.NewEncoder(buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(s); err != nil {
		return err
	}
	// Encode appends a newline.
	buf.Truncate(buf.Len() - 1)
	return nil
}

// detailBytes returns the canonical JSON of detail (nil when empty) and the
// hex sha256 that enters the chain ("" -> "-").
func detailBytes(detail map[string]any) ([]byte, string, error) {
	if len(detail) == 0 {
		return nil, "", nil
	}
	b, err := canonicalJSON(detail)
	if err != nil {
		return nil, "", err
	}
	sum := sha256.Sum256(b)
	return b, hex.EncodeToString(sum[:]), nil
}

// appendAudit appends one entry to the audit chain inside tx. It locks
// audit_chain_head, so callers keep it as the last statement before commit
// (13.7 step 1).
func appendAudit(ctx context.Context, tx pgx.Tx, r auditRow) (int64, error) {
	detail, detailHash, err := detailBytes(r.Detail)
	if err != nil {
		return 0, internal(err, "audit detail")
	}
	var lastID int64
	var lastHash []byte
	if err := tx.QueryRow(ctx, `SELECT id, hash FROM audit_chain_head WHERE one FOR UPDATE`).Scan(&lastID, &lastHash); err != nil {
		return 0, internal(err, "lock audit chain head")
	}
	id := lastID + 1
	hash := chainHash(lastHash, auditText(id, r, detailHash))
	var detailArg any
	if detail != nil {
		detailArg = string(detail)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO audit_log
	  (id, at, principal, key_id, on_behalf_of, agent_session, action, target, result, error_code, idem_key, detail, prev_hash, hash)
	  VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12::jsonb,$13,$14)`,
		id, r.At, oneLine(r.Principal), nullStr(r.KeyID), nullStr(r.OnBehalfOf), nullStr(r.AgentSession),
		r.Action, oneLine(r.Target), int16(r.Result), nullStr(r.ErrorCode), nullStr(oneLine(r.IdemKey)), detailArg,
		lastHash, hash); err != nil {
		return 0, internal(err, "insert audit row")
	}
	if _, err := tx.Exec(ctx, `UPDATE audit_chain_head SET id = $1, hash = $2 WHERE one`, id, hash); err != nil {
		return 0, internal(err, "update audit chain head")
	}
	return id, nil
}

// auditDenied records a refused write (result 2) in its own transaction, so
// probing is visible (13.6). Only permission refusals are logged this way;
// failures to log are ignored so the caller still gets the real error.
func (s *Service) auditDenied(ctx context.Context, c core.Caller, action, target string, idem *core.Idempotency, err error) {
	switch coreCode(err) {
	case apierr.PathForbidden, apierr.OpForbidden, apierr.MergeNotAllowed:
	default:
		return
	}
	r := auditFor(c, s.now(), action, target, idem)
	r.Result = core.AuditDenied
	r.ErrorCode = string(coreCode(err))
	if ce, ok := err.(*core.Error); ok {
		if d, ok := ce.Details.(*core.PathForbiddenDetails); ok && d.Path != "" {
			r.Detail = map[string]any{"path": d.Path, "need": string(d.Need)}
		}
	}
	_ = s.inTx(context.WithoutCancel(ctx), func(tx pgx.Tx, _ *txState) error {
		_, err := appendAudit(ctx, tx, r)
		return err
	})
}

// ---------- Audit interface ----------

func requireAdmin(c core.Caller) error {
	if hasOp(c, core.OpAdmin) {
		return nil
	}
	return withDetails(cerrf(apierr.OpForbidden, "key %s does not have the admin operation", c.KeyID),
		&core.PathForbiddenDetails{Need: core.OpAdmin, KeyID: c.KeyID, KeyPaths: c.Paths, KeyOps: c.Ops})
}

func hasOp(c core.Caller, op core.Op) bool {
	for _, o := range c.Ops {
		if o == op {
			return true
		}
	}
	return false
}

// ListAudit pages audit_log in id order. Admin only.
func (s *Service) ListAudit(ctx context.Context, c core.Caller, req core.AuditQuery) (core.AuditPage, error) {
	if err := requireAdmin(c); err != nil {
		return core.AuditPage{}, err
	}
	limit := clampLimit(req.Limit)
	rows, err := s.pool.Query(ctx, `SELECT id, at, principal, key_id, on_behalf_of, agent_session, action, target,
	       result, error_code, idem_key, detail::text, prev_hash, hash
	  FROM audit_log
	 WHERE id > $1 AND ($2 = '' OR principal = $2) AND ($3 = '' OR action = $3)
	 ORDER BY id LIMIT $4`, req.After, req.Principal, req.Action, limit+1)
	if err != nil {
		return core.AuditPage{}, internal(err, "list audit")
	}
	defer rows.Close()
	var page core.AuditPage
	for rows.Next() {
		e, _, err := scanAudit(rows)
		if err != nil {
			return core.AuditPage{}, internal(err, "scan audit")
		}
		page.Entries = append(page.Entries, e)
	}
	if err := rows.Err(); err != nil {
		return core.AuditPage{}, internal(err, "list audit")
	}
	if len(page.Entries) > limit {
		page.Entries = page.Entries[:limit]
		page.NextAfter = page.Entries[limit-1].ID
	}
	return page, nil
}

// scanAudit reads one audit row; raw is the stored detail JSON text.
func scanAudit(rows pgx.Rows) (core.AuditEntry, *string, error) {
	var e core.AuditEntry
	var keyID, behalf, session, errCode, idem, detail *string
	var result int16
	var prev, hash []byte
	if err := rows.Scan(&e.ID, &e.At, &e.Principal, &keyID, &behalf, &session, &e.Action, &e.Target,
		&result, &errCode, &idem, &detail, &prev, &hash); err != nil {
		return e, nil, err
	}
	e.At = e.At.UTC()
	e.KeyID, e.OnBehalfOf, e.AgentSession = strOr(keyID), strOr(behalf), strOr(session)
	e.ErrorCode, e.IdemKey = strOr(errCode), strOr(idem)
	e.Result = core.AuditResult(result)
	e.PrevHash, e.Hash = mustHash(prev), mustHash(hash)
	if detail != nil {
		dec := json.NewDecoder(strings.NewReader(*detail))
		dec.UseNumber()
		_ = dec.Decode(&e.Detail)
	}
	return e, detail, nil
}

// VerifyAudit recomputes the audit chain and, unless AuditOnly, every line's
// changeset chain, stopping at the first mismatch (13.7, acceptance 17).
func (s *Service) VerifyAudit(ctx context.Context, c core.Caller, opts core.VerifyOptions) (core.VerifyReport, error) {
	if err := requireAdmin(c); err != nil {
		return core.VerifyReport{}, err
	}
	// One snapshot for the rows, the chain head and the refs: read
	// separately, a write landing mid-check looks like tampering.
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return core.VerifyReport{}, internal(err, "begin verify")
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	rep := core.VerifyReport{OK: true}
	fail, checked, err := s.verifyAuditChain(ctx, tx, opts.FromID)
	if err != nil {
		return core.VerifyReport{}, err
	}
	rep.AuditChecked = checked
	if fail != nil {
		rep.OK = false
		rep.FirstFailure = fail
		return rep, nil
	}
	if opts.AuditOnly {
		return rep, nil
	}
	refs, err := tx.Query(ctx, `SELECT ref_id, name, head_seq, head_hash FROM refs ORDER BY ref_id`)
	if err != nil {
		return core.VerifyReport{}, internal(err, "list refs")
	}
	type refRow struct {
		id   int16
		name string
		head int64
		hash []byte
	}
	var all []refRow
	for refs.Next() {
		var r refRow
		if err := refs.Scan(&r.id, &r.name, &r.head, &r.hash); err != nil {
			refs.Close()
			return core.VerifyReport{}, internal(err, "scan refs")
		}
		all = append(all, r)
	}
	refs.Close()
	if err := refs.Err(); err != nil {
		return core.VerifyReport{}, internal(err, "list refs")
	}
	for _, r := range all {
		lv, fail, err := s.verifyLine(ctx, tx, r.id, r.name, r.head, r.hash)
		if err != nil {
			return core.VerifyReport{}, err
		}
		rep.Lines = append(rep.Lines, lv)
		if fail != nil {
			rep.OK = false
			rep.FirstFailure = fail
			return rep, nil
		}
	}
	return rep, nil
}

func (s *Service) verifyAuditChain(ctx context.Context, tx q, fromID int64) (*core.VerifyFailure, int64, error) {
	if fromID < 1 {
		fromID = 1
	}
	rows, err := tx.Query(ctx, `SELECT id, at, principal, key_id, on_behalf_of, agent_session, action, target,
	       result, error_code, idem_key, detail::text, prev_hash, hash
	  FROM audit_log WHERE id >= $1 ORDER BY id`, fromID)
	if err != nil {
		return nil, 0, internal(err, "read audit")
	}
	defer rows.Close()
	var checked int64
	var prevHash []byte
	var prevID int64
	first := true
	failAt := func(e core.AuditEntry, p core.VerifyProblem) *core.VerifyFailure {
		return &core.VerifyFailure{Chain: "audit", ID: e.ID, At: e.At, Action: e.Action, Problem: p}
	}
	for rows.Next() {
		e, detail, err := scanAudit(rows)
		if err != nil {
			return nil, checked, internal(err, "scan audit")
		}
		switch {
		case first && e.ID != fromID:
			return failAt(e, core.VerifyGap), checked, nil
		case !first && e.ID != prevID+1:
			return failAt(e, core.VerifyGap), checked, nil
		}
		if first {
			if fromID == 1 && e.PrevHash != (core.Hash{}) {
				return failAt(e, core.VerifyChainBroken), checked, nil
			}
		} else if !bytes.Equal(e.PrevHash[:], prevHash) {
			return failAt(e, core.VerifyChainBroken), checked, nil
		}
		dh := ""
		if detail != nil {
			canon, err := canonicalizeJSON([]byte(*detail))
			if err != nil {
				return failAt(e, core.VerifyContentChanged), checked, nil
			}
			sum := sha256.Sum256(canon)
			dh = hex.EncodeToString(sum[:])
		}
		r := auditRow{At: e.At, Principal: e.Principal, KeyID: e.KeyID, OnBehalfOf: e.OnBehalfOf,
			AgentSession: e.AgentSession, Action: e.Action, Target: e.Target, Result: e.Result,
			ErrorCode: e.ErrorCode, IdemKey: e.IdemKey}
		want := chainHash(e.PrevHash[:], auditText(e.ID, r, dh))
		if !bytes.Equal(want, e.Hash[:]) {
			return failAt(e, core.VerifyContentChanged), checked, nil
		}
		checked++
		prevHash = append(prevHash[:0], e.Hash[:]...)
		prevID = e.ID
		first = false
	}
	if err := rows.Err(); err != nil {
		return nil, checked, internal(err, "read audit")
	}
	var headID int64
	var headHash []byte
	if err := tx.QueryRow(ctx, `SELECT id, hash FROM audit_chain_head WHERE one`).Scan(&headID, &headHash); err != nil {
		return nil, checked, internal(err, "read audit head")
	}
	if first {
		// No rows at or after fromID.
		if headID >= fromID {
			return &core.VerifyFailure{Chain: "audit", ID: headID, Problem: core.VerifyHeadMismatch}, checked, nil
		}
		return nil, checked, nil
	}
	if headID != prevID || !bytes.Equal(headHash, prevHash) {
		return &core.VerifyFailure{Chain: "audit", ID: headID, Problem: core.VerifyHeadMismatch}, checked, nil
	}
	return nil, checked, nil
}

// verifyLine recomputes one line's changeset chain ("hum-changeset-v1").
func (s *Service) verifyLine(ctx context.Context, tx q, refID int16, name string, headSeq int64, headHash []byte) (core.LineVerify, *core.VerifyFailure, error) {
	lv := core.LineVerify{Ref: name, OK: true}
	prev := make([]byte, 32)
	var prevSeq int64
	const batch = 500
	for {
		css, err := s.loadChangesets(ctx, tx, refID, name, prevSeq, batch)
		if err != nil {
			return lv, nil, err
		}
		for _, cs := range css {
			fail := func(p core.VerifyProblem) *core.VerifyFailure {
				lv.OK = false
				return &core.VerifyFailure{Chain: name, ID: cs.Seq, At: cs.CreatedAt, Action: changesetKindName(cs.Kind), Problem: p}
			}
			if cs.Seq != prevSeq+1 {
				return lv, fail(core.VerifyGap), nil
			}
			if !bytes.Equal(cs.ParentHash[:], prev) {
				return lv, fail(core.VerifyChainBroken), nil
			}
			want := changesetHash(cs.ParentHash, cs)
			if want != cs.Hash {
				return lv, fail(core.VerifyContentChanged), nil
			}
			lv.Checked++
			prev = append(prev[:0], cs.Hash[:]...)
			prevSeq = cs.Seq
		}
		if len(css) < batch {
			break
		}
	}
	if prevSeq != headSeq || !bytes.Equal(prev, headHash) {
		lv.OK = false
		return lv, &core.VerifyFailure{Chain: name, ID: headSeq, Problem: core.VerifyHeadMismatch}, nil
	}
	return lv, nil, nil
}

func clampLimit(n int) int {
	if n <= 0 {
		return core.DefaultPageLimit
	}
	if n > core.MaxPageLimit {
		return core.MaxPageLimit
	}
	return n
}
