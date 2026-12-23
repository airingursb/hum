package backup

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// The manifest's sha256 only catches damage: whoever can write the bucket
// can rewrite a table file and its manifest entry together. Restore
// therefore recomputes the two hash chains inside its transaction before
// committing (verifyChains); a forged row breaks its chain unless the
// forger also recomputes every later hash and the heads, which still
// differ from the hashes recorded elsewhere (git export, audit copies).
//
// The encodings below are the same as pgcore's ("hum-changeset-v1" in
// pgcore/changeset.go changesetText, "hum-audit-v1" in pgcore/audit.go
// auditText, verified there by VerifyAudit). pgcore's functions are not
// exported and run in their own read-only transaction, which cannot see
// the rows Restore has not committed yet, so they are restated here. The
// restore tests check both against each other: VerifyAudit must pass on
// every restored database, and a forged changesets row must fail here.

// verifyBatch is how many changesets are hashed per query.
const verifyBatch = 500

// timeFormat is the RFC 3339 UTC microsecond format of both encodings (D18).
const timeFormat = "2006-01-02T15:04:05.000000Z"

// verifyChains recomputes every line's changeset chain and the audit chain
// in tx and checks them against refs and audit_chain_head.
func verifyChains(ctx context.Context, tx pgx.Tx) error {
	if err := verifyAudit(ctx, tx); err != nil {
		return err
	}
	rows, err := tx.Query(ctx, `SELECT ref_id, name, head_seq, head_hash FROM refs ORDER BY ref_id`)
	if err != nil {
		return fmt.Errorf("backup: verify: list refs: %w", err)
	}
	type ref struct {
		id   int16
		name string
		head int64
		hash []byte
	}
	var refs []ref
	for rows.Next() {
		var r ref
		if err := rows.Scan(&r.id, &r.name, &r.head, &r.hash); err != nil {
			rows.Close()
			return fmt.Errorf("backup: verify: list refs: %w", err)
		}
		refs = append(refs, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return fmt.Errorf("backup: verify: list refs: %w", err)
	}
	for _, r := range refs {
		if err := verifyLine(ctx, tx, r.id, r.name, r.head, r.hash); err != nil {
			return err
		}
	}
	return nil
}

// oneLine is pgcore's oneLine: free text never carries a newline.
func oneLine(s string) string {
	if strings.ContainsAny(s, "\r\n") {
		return strings.NewReplacer("\r", " ", "\n", " ").Replace(s)
	}
	return s
}

// textWriter writes "key value\n" lines, "-" for an empty value.
type textWriter struct{ strings.Builder }

func (b *textWriter) line(k, v string) {
	if v == "" {
		v = "-"
	}
	b.WriteString(k)
	b.WriteByte(' ')
	b.WriteString(oneLine(v))
	b.WriteByte('\n')
}

func str(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// canonicalJSON is pgcore's canonicalizeJSON: keys sorted by UTF-8 bytes,
// no insignificant whitespace, numbers as written.
func canonicalJSON(raw []byte) ([]byte, error) {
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
			writeJSONString(buf, k)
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
		writeJSONString(buf, v)
	case json.Number:
		buf.WriteString(v.String())
	case bool:
		buf.WriteString(strconv.FormatBool(v))
	case nil:
		buf.WriteString("null")
	default:
		return fmt.Errorf("unexpected JSON value %T", x)
	}
	return nil
}

func writeJSONString(buf *bytes.Buffer, s string) {
	enc := json.NewEncoder(buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(s) // a string always encodes
	buf.Truncate(buf.Len() - 1)
}

// verifyAudit recomputes audit_log from id 1 (pgcore verifyAuditChain).
func verifyAudit(ctx context.Context, tx pgx.Tx) error {
	rows, err := tx.Query(ctx, `SELECT id, at, principal, key_id, on_behalf_of, agent_session, action, target,
	       result, error_code, idem_key, detail::text, prev_hash, hash
	  FROM audit_log ORDER BY id`)
	if err != nil {
		return fmt.Errorf("backup: verify audit: %w", err)
	}
	defer rows.Close()
	prev := []byte{}
	var prevID int64
	for rows.Next() {
		var id int64
		var at time.Time
		var principal, action, target string
		var keyID, behalf, session, errCode, idem, detail *string
		var result int16
		var prevHash, hash []byte
		if err := rows.Scan(&id, &at, &principal, &keyID, &behalf, &session, &action, &target,
			&result, &errCode, &idem, &detail, &prevHash, &hash); err != nil {
			return fmt.Errorf("backup: verify audit: %w", err)
		}
		if id != prevID+1 {
			return fmt.Errorf("backup: audit chain has a gap before id %d", id)
		}
		// The first row's prev_hash is 32 zero bytes, the seed head's hash.
		// Hashes are read as 32 bytes, short values zero-padded (pgcore
		// mustHash).
		prevHash, hash = fixed32(prevHash), fixed32(hash)
		if prevID == 0 {
			if !bytes.Equal(prevHash, make([]byte, 32)) {
				return fmt.Errorf("backup: audit chain broken at id %d: first row has a parent", id)
			}
		} else if !bytes.Equal(prevHash, prev) {
			return fmt.Errorf("backup: audit chain broken at id %d: prev_hash is not the hash of id %d", id, prevID)
		}
		dh := ""
		if detail != nil {
			canon, err := canonicalJSON([]byte(*detail))
			if err != nil {
				return fmt.Errorf("backup: audit id %d: detail: %w", id, err)
			}
			sum := sha256.Sum256(canon)
			dh = hex.EncodeToString(sum[:])
		}
		var b textWriter
		b.WriteString("hum-audit-v1\n")
		b.line("id", strconv.FormatInt(id, 10))
		b.line("at", at.UTC().Format(timeFormat))
		b.line("principal", principal)
		b.line("key", str(keyID))
		b.line("behalf", str(behalf))
		b.line("session", str(session))
		b.line("action", action)
		b.line("target", target)
		b.line("result", strconv.Itoa(int(result)))
		b.line("error", str(errCode))
		b.line("idem", str(idem))
		b.line("detail", dh)
		h := sha256.New()
		h.Write(prevHash)
		h.Write([]byte(b.String()))
		if !bytes.Equal(h.Sum(nil), hash) {
			return fmt.Errorf("backup: audit id %d: content does not match its hash", id)
		}
		prev = append(prev[:0], hash...)
		prevID = id
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("backup: verify audit: %w", err)
	}
	rows.Close()
	var headID int64
	var headHash []byte
	if err := tx.QueryRow(ctx, `SELECT id, hash FROM audit_chain_head WHERE one`).Scan(&headID, &headHash); err != nil {
		return fmt.Errorf("backup: verify audit head: %w", err)
	}
	if headID != prevID || (prevID > 0 && !bytes.Equal(headHash, prev)) {
		return fmt.Errorf("backup: audit chain head is id %d, the rows end at id %d (or the head hash differs)", headID, prevID)
	}
	return nil
}

type csFile struct {
	path       string
	op         int16
	old, new   []byte
	oldM, newM *int16
}

type csRow struct {
	seq                  int64
	hash, parent         []byte
	kind, actor          int16
	message, author      string
	behalf, key, session *string
	runtime, model, tkt  *string
	labels, draft        *string
	draftRev             *int32
	createdAt            time.Time
	files                []csFile
}

// verifyLine recomputes one line's changeset chain (pgcore verifyLine).
func verifyLine(ctx context.Context, tx pgx.Tx, refID int16, name string, headSeq int64, headHash []byte) error {
	prev := make([]byte, 32)
	var prevSeq int64
	for {
		rows, err := tx.Query(ctx, `SELECT seq, hash, parent_hash, kind, message, author, on_behalf_of, actor_kind, key_id,
		    agent_session, agent_runtime, agent_model, ticket, labels::text, draft_id, draft_rev, created_at
		  FROM changesets WHERE ref_id = $1 AND seq > $2 ORDER BY seq LIMIT $3`, refID, prevSeq, verifyBatch)
		if err != nil {
			return fmt.Errorf("backup: verify line %s: %w", name, err)
		}
		css, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (*csRow, error) {
			c := &csRow{}
			err := row.Scan(&c.seq, &c.hash, &c.parent, &c.kind, &c.message, &c.author, &c.behalf, &c.actor, &c.key,
				&c.session, &c.runtime, &c.model, &c.tkt, &c.labels, &c.draft, &c.draftRev, &c.createdAt)
			return c, err
		})
		if err != nil {
			return fmt.Errorf("backup: verify line %s: %w", name, err)
		}
		if len(css) > 0 {
			if err := loadCSFiles(ctx, tx, refID, css); err != nil {
				return fmt.Errorf("backup: verify line %s: %w", name, err)
			}
		}
		for _, c := range css {
			c.parent, c.hash = fixed32(c.parent), fixed32(c.hash)
			if c.seq != prevSeq+1 {
				return fmt.Errorf("backup: line %s has a gap before seq %d", name, c.seq)
			}
			if !bytes.Equal(c.parent, prev) {
				return fmt.Errorf("backup: line %s chain broken at seq %d: parent_hash is not the hash of seq %d", name, c.seq, prevSeq)
			}
			h := sha256.New()
			h.Write(c.parent)
			h.Write(changesetText(name, c))
			if !bytes.Equal(h.Sum(nil), c.hash) {
				return fmt.Errorf("backup: line %s seq %d: content does not match its hash", name, c.seq)
			}
			prev = append(prev[:0], c.hash...)
			prevSeq = c.seq
		}
		if len(css) < verifyBatch {
			break
		}
	}
	if prevSeq != headSeq || !bytes.Equal(prev, headHash) {
		return fmt.Errorf("backup: line %s: head is %d, the chain ends at %d (or the head hash differs)", name, headSeq, prevSeq)
	}
	return nil
}

func loadCSFiles(ctx context.Context, tx pgx.Tx, refID int16, css []*csRow) error {
	bySeq := make(map[int64]*csRow, len(css))
	for _, c := range css {
		bySeq[c.seq] = c
	}
	rows, err := tx.Query(ctx, `SELECT f.seq, p.path, f.op, f.old_blob, f.new_blob, f.old_mode, f.new_mode
	  FROM changeset_files f JOIN paths p ON p.path_id = f.path_id
	 WHERE f.ref_id = $1 AND f.seq BETWEEN $2 AND $3`, refID, css[0].seq, css[len(css)-1].seq)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var seq int64
		var f csFile
		if err := rows.Scan(&seq, &f.path, &f.op, &f.old, &f.new, &f.oldM, &f.newM); err != nil {
			return err
		}
		if c, ok := bySeq[seq]; ok {
			c.files = append(c.files, f)
		}
	}
	return rows.Err()
}

// changesetText is "hum-changeset-v1" (6.3, pgcore changesetText).
func changesetText(ref string, c *csRow) []byte {
	var b textWriter
	b.WriteString("hum-changeset-v1\n")
	b.line("ref", ref)
	b.line("seq", strconv.FormatInt(c.seq, 10))
	b.line("parent", hex.EncodeToString(c.parent))
	b.line("kind", strconv.Itoa(int(c.kind)))
	b.line("author", c.author)
	b.line("on-behalf-of", str(c.behalf))
	b.line("actor", strconv.Itoa(int(c.actor)))
	b.line("key", str(c.key))
	b.line("session", str(c.session))
	b.line("runtime", str(c.runtime))
	b.line("model", str(c.model))
	b.line("ticket", str(c.tkt))
	if d := str(c.draft); d != "" {
		rev := 0
		if c.draftRev != nil {
			rev = int(*c.draftRev)
		}
		b.line("draft", d+" "+strconv.Itoa(rev))
	} else {
		b.line("draft", "")
	}
	b.line("created", c.createdAt.UTC().Format(timeFormat))
	msum := sha256.Sum256([]byte(c.message))
	b.line("message-sha256", hex.EncodeToString(msum[:]))
	b.line("labels-sha256", labelsHash(c.labels))
	files := append([]csFile(nil), c.files...)
	sort.Slice(files, func(i, j int) bool { return files[i].path < files[j].path })
	for _, f := range files {
		b.WriteString("file ")
		b.WriteString(oneLine(f.path))
		b.WriteByte(' ')
		b.WriteString(opLetter(f.op))
		b.WriteByte(' ')
		b.WriteString(hexOrDash(f.old))
		b.WriteByte(' ')
		b.WriteString(hexOrDash(f.new))
		b.WriteByte(' ')
		b.WriteString(modeOrDash(f.oldM))
		b.WriteByte(' ')
		b.WriteString(modeOrDash(f.newM))
		b.WriteByte('\n')
	}
	return []byte(b.String())
}

// fixed32 pads or cuts b to 32 bytes, as pgcore's mustHash does.
func fixed32(b []byte) []byte {
	out := make([]byte, 32)
	copy(out, b)
	return out
}

// labelsHash: labels are a map of strings; empty or unreadable is "-".
func labelsHash(raw *string) string {
	if raw == nil {
		return ""
	}
	// pgcore ignores the Unmarshal error and hashes whatever it decoded.
	var l map[string]string
	_ = json.Unmarshal([]byte(*raw), &l)
	if len(l) == 0 {
		return ""
	}
	b, err := json.Marshal(l)
	if err != nil {
		return ""
	}
	canon, err := canonicalJSON(b)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(canon)
	return hex.EncodeToString(sum[:])
}

func opLetter(op int16) string {
	switch op {
	case 1:
		return "A"
	case 2:
		return "M"
	case 3:
		return "D"
	case 4:
		return "P"
	}
	return "?"
}

// hexOrDash: pgcore keeps a blob only when it is 32 bytes (toHash).
func hexOrDash(h []byte) string {
	if len(h) != 32 {
		return "-"
	}
	return hex.EncodeToString(h)
}

func modeOrDash(m *int16) string {
	if m == nil || *m == 0 {
		return "-"
	}
	return strconv.Itoa(int(*m))
}
