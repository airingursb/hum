package pgcore

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"sort"
	"strconv"
	"strings"

	"github.com/airingursb/hum/internal/core"
)

// changesetText is the "hum-changeset-v1" canonical encoding of 6.3. Files
// are sorted by path bytes; empty values are "-"; message and labels enter
// through their sha256.
func changesetText(cs core.Changeset) []byte {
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
	b.WriteString("hum-changeset-v1\n")
	line("ref", cs.Ref)
	line("seq", strconv.FormatInt(cs.Seq, 10))
	line("parent", hex.EncodeToString(cs.ParentHash[:]))
	line("kind", strconv.Itoa(int(cs.Kind)))
	line("author", cs.By.Author)
	line("on-behalf-of", cs.By.OnBehalfOf)
	line("actor", strconv.Itoa(int(cs.By.ActorKind)))
	line("key", cs.By.KeyID)
	line("session", cs.By.AgentSession)
	line("runtime", cs.By.AgentRuntime)
	line("model", cs.By.AgentModel)
	line("ticket", cs.By.Ticket)
	if cs.DraftID != "" {
		line("draft", cs.DraftID+" "+strconv.Itoa(cs.DraftRev))
	} else {
		line("draft", "")
	}
	line("created", cs.CreatedAt.UTC().Format(auditTimeFormat))
	msum := sha256.Sum256([]byte(cs.Message))
	line("message-sha256", hex.EncodeToString(msum[:]))
	line("labels-sha256", labelsHash(cs.By.Labels))
	files := append([]core.ChangesetFile(nil), cs.Files...)
	sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })
	for _, f := range files {
		b.WriteString("file ")
		b.WriteString(oneLine(f.Path))
		b.WriteByte(' ')
		b.WriteString(opLetter(f.Op))
		b.WriteByte(' ')
		b.WriteString(hexOrDash(f.OldBlob))
		b.WriteByte(' ')
		b.WriteString(hexOrDash(f.NewBlob))
		b.WriteByte(' ')
		b.WriteString(modeOrDash(f.OldMode))
		b.WriteByte(' ')
		b.WriteString(modeOrDash(f.NewMode))
		b.WriteByte('\n')
	}
	return []byte(b.String())
}

// changesetHash = sha256(parent_hash || text).
func changesetHash(parent core.Hash, cs core.Changeset) core.Hash {
	h := sha256.New()
	h.Write(parent[:])
	h.Write(changesetText(cs))
	var out core.Hash
	copy(out[:], h.Sum(nil))
	return out
}

func labelsHash(l map[string]string) string {
	if len(l) == 0 {
		return ""
	}
	b, err := canonicalJSON(l)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func opLetter(op core.FileOp) string {
	switch op {
	case core.OpAdd:
		return "A"
	case core.OpModify:
		return "M"
	case core.OpDelete:
		return "D"
	case core.OpChmod:
		return "P"
	}
	return "?"
}

func hexOrDash(h *core.Hash) string {
	if h == nil {
		return "-"
	}
	return hex.EncodeToString(h[:])
}

func modeOrDash(m core.Mode) string {
	if m == 0 {
		return "-"
	}
	return strconv.Itoa(int(m))
}

func changesetKindName(k core.ChangesetKind) string {
	switch k {
	case core.ChangesetNormal:
		return "normal"
	case core.ChangesetRevert:
		return "revert"
	case core.ChangesetImport:
		return "import"
	}
	return "kind_" + strconv.Itoa(int(k))
}

const changesetColumns = `c.seq, c.hash, c.parent_hash, c.kind, c.message, c.author, c.author_name, c.author_email,
	c.on_behalf_of, c.actor_kind, c.key_id, c.agent_session, c.agent_runtime, c.agent_model, c.ticket, c.labels::text,
	c.draft_id, c.draft_rev, c.auto_merged_files, c.file_count, c.created_at`

type scanner interface{ Scan(dest ...any) error }

func scanChangeset(row scanner, ref string) (core.Changeset, error) {
	var cs core.Changeset
	var hash, parent []byte
	var kind, actor int16
	var behalf, key, session, runtime, model, ticket, labels, draft *string
	var draftRev *int32
	if err := row.Scan(&cs.Seq, &hash, &parent, &kind, &cs.Message, &cs.By.Author, &cs.By.AuthorName, &cs.By.AuthorEmail,
		&behalf, &actor, &key, &session, &runtime, &model, &ticket, &labels, &draft, &draftRev,
		&cs.AutoMergedFiles, &cs.FileCount, &cs.CreatedAt); err != nil {
		return cs, err
	}
	cs.Ref = ref
	cs.Hash, cs.ParentHash = mustHash(hash), mustHash(parent)
	cs.Kind = core.ChangesetKind(kind)
	cs.By.ActorKind = core.ActorKind(actor)
	cs.By.OnBehalfOf, cs.By.KeyID, cs.By.AgentSession = strOr(behalf), strOr(key), strOr(session)
	cs.By.AgentRuntime, cs.By.AgentModel, cs.By.Ticket = strOr(runtime), strOr(model), strOr(ticket)
	if labels != nil {
		_ = json.Unmarshal([]byte(*labels), &cs.By.Labels)
	}
	cs.DraftID = strOr(draft)
	if draftRev != nil {
		cs.DraftRev = int(*draftRev)
	}
	cs.CreatedAt = cs.CreatedAt.UTC()
	return cs, nil
}

// loadChangesets reads up to limit changesets with seq > afterSeq, with
// their files (all of them, unfiltered).
func (s *Service) loadChangesets(ctx context.Context, tx q, refID int16, ref string, afterSeq int64, limit int) ([]core.Changeset, error) {
	rows, err := tx.Query(ctx, `SELECT `+changesetColumns+` FROM changesets c
	 WHERE c.ref_id = $1 AND c.seq > $2 ORDER BY c.seq LIMIT $3`, refID, afterSeq, limit)
	if err != nil {
		return nil, internal(err, "read changesets")
	}
	var out []core.Changeset
	idx := map[int64]int{}
	for rows.Next() {
		cs, err := scanChangeset(rows, ref)
		if err != nil {
			rows.Close()
			return nil, internal(err, "scan changeset")
		}
		idx[cs.Seq] = len(out)
		out = append(out, cs)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, internal(err, "read changesets")
	}
	if len(out) == 0 {
		return out, nil
	}
	frows, err := tx.Query(ctx, `SELECT f.seq, p.path, f.op, f.old_blob, f.new_blob, f.old_mode, f.new_mode, f.merge_kind
	  FROM changeset_files f JOIN paths p ON p.path_id = f.path_id
	 WHERE f.ref_id = $1 AND f.seq BETWEEN $2 AND $3`, refID, out[0].Seq, out[len(out)-1].Seq)
	if err != nil {
		return nil, internal(err, "read changeset files")
	}
	defer frows.Close()
	for frows.Next() {
		var seq int64
		f, err := scanChangesetFile(frows, &seq)
		if err != nil {
			return nil, internal(err, "scan changeset file")
		}
		if i, ok := idx[seq]; ok {
			out[i].Files = append(out[i].Files, f)
		}
	}
	for i := range out {
		sort.Slice(out[i].Files, func(a, b int) bool { return out[i].Files[a].Path < out[i].Files[b].Path })
	}
	return out, internal(frows.Err(), "read changeset files")
}

func scanChangesetFile(row scanner, seq *int64) (core.ChangesetFile, error) {
	var f core.ChangesetFile
	var op, mk int16
	var oldB, newB []byte
	var oldM, newM *int16
	if err := row.Scan(seq, &f.Path, &op, &oldB, &newB, &oldM, &newM, &mk); err != nil {
		return f, err
	}
	f.Op = core.FileOp(op)
	f.OldBlob, f.NewBlob = toHash(oldB), toHash(newB)
	if oldM != nil {
		f.OldMode = core.Mode(*oldM)
	}
	if newM != nil {
		f.NewMode = core.Mode(*newM)
	}
	f.MergeKind = core.MergeKind(mk)
	return f, nil
}
