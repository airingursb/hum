package gitbridge

import (
	"regexp"
	"strconv"
	"strings"
	"unicode"

	"github.com/airingursb/hum/internal/core"
)

// ExportRuleVersion is the version of the export rules below (12.4). Rules
// that have been used are frozen: any change to how a commit is built must
// bump this and apply only to later commits. Stored in
// repos.export_rule_version at the first export.
const ExportRuleVersion = 1

// sanitizeIdent cleans an author name or email for a git signature (12.4):
// drop '<', '>', newlines and control characters, collapse runs of
// whitespace into one space, trim.
func sanitizeIdent(s string) string {
	var b strings.Builder
	space := false
	for _, r := range s {
		switch {
		case r == '<' || r == '>':
			continue
		case unicode.IsSpace(r):
			space = true
			continue
		case unicode.IsControl(r):
			continue
		}
		if space && b.Len() > 0 {
			b.WriteByte(' ')
		}
		space = false
		b.WriteRune(r)
	}
	return b.String()
}

// authorIdent returns the exported author name and email of a changeset.
// Name falls back to the local part of the email (12.4); if that is empty
// too, to the principal, then "hum" (assumed, not in the design).
func authorIdent(by core.Provenance) (name, email string) {
	email = sanitizeIdent(by.AuthorEmail)
	name = sanitizeIdent(by.AuthorName)
	if name == "" {
		if i := strings.IndexByte(email, '@'); i > 0 {
			name = email[:i]
		} else if i < 0 {
			name = email
		}
	}
	if name == "" {
		name = sanitizeIdent(by.Author)
	}
	if name == "" {
		name = "hum"
	}
	return name, email
}

// NormalizeMessage applies the merge-time message normalisation (12.4):
// "\r\n" and "\r" become "\n", trailing whitespace is removed from every
// line, leading and trailing blank lines are dropped. It is idempotent, so
// applying it again at export changes nothing for messages core already
// normalised.
func NormalizeMessage(m string) string {
	m = strings.ReplaceAll(m, "\r\n", "\n")
	m = strings.ReplaceAll(m, "\r", "\n")
	lines := strings.Split(m, "\n")
	for i, l := range lines {
		lines[i] = strings.TrimRightFunc(l, unicode.IsSpace)
	}
	for len(lines) > 0 && lines[0] == "" {
		lines = lines[1:]
	}
	for len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	return strings.Join(lines, "\n")
}

var trailerLine = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]*: \S`)

// splitTrailers splits a normalised message into body and an existing
// trailer block: the last paragraph, if it is not the first paragraph and
// every line looks like "Token: value".
func splitTrailers(m string) (body string, trailers []string) {
	i := strings.LastIndex(m, "\n\n")
	if i < 0 {
		return m, nil
	}
	last := strings.Split(m[i+2:], "\n")
	for _, l := range last {
		if !trailerLine.MatchString(l) {
			return m, nil
		}
	}
	return m[:i], last
}

func oneLine(s string) string {
	return sanitizeIdent(s) // same rules: no newlines or control characters
}

// humTrailers returns hum's trailers in the fixed order of 12.4, then
// Hum-Retention lines (assumed order: after the 12.4 ones).
func humTrailers(cs core.Changeset, retentionSkip []string) []string {
	out := []string{"Hum-Changeset: " + cs.Ref + "@" + strconv.FormatInt(cs.Seq, 10)}
	if cs.DraftID != "" {
		out = append(out, "Hum-Draft: "+oneLine(cs.DraftID)+"@r"+strconv.Itoa(cs.DraftRev))
	}
	if v := oneLine(cs.By.AgentSession); v != "" {
		out = append(out, "Hum-Session: "+v)
	}
	rt, model := oneLine(cs.By.AgentRuntime), oneLine(cs.By.AgentModel)
	switch {
	case rt != "" && model != "":
		out = append(out, "Hum-Agent: "+rt+"/"+model)
	case rt != "":
		out = append(out, "Hum-Agent: "+rt)
	case model != "":
		out = append(out, "Hum-Agent: "+model)
	}
	if v := oneLine(cs.By.Ticket); v != "" {
		out = append(out, "Hum-Ticket: "+v)
	}
	for _, p := range retentionSkip {
		out = append(out, "Hum-Retention: skip "+oneLine(p))
	}
	return out
}

// ExportMessage builds the commit message of an exported changeset (12.4):
// body + blank line + trailer block + "\n". Trailers already in the message
// stay first, then hum's.
func ExportMessage(cs core.Changeset, retentionSkip []string) string {
	body, existing := splitTrailers(NormalizeMessage(cs.Message))
	trailers := append(existing, humTrailers(cs, retentionSkip)...)
	block := strings.Join(trailers, "\n")
	if body == "" {
		return block + "\n"
	}
	return body + "\n\n" + block + "\n"
}

// ExportCommit builds the commit object for a changeset on top of parent
// (nil for a repo's first commit) with the given root tree.
func ExportCommit(cs core.Changeset, tree core.SHA1, parent *core.SHA1, committer Identity, retentionSkip []string) *Commit {
	name, email := authorIdent(cs.By)
	when := cs.CreatedAt.Unix() // truncated to seconds; zone always +0000
	c := &Commit{
		Tree:      tree,
		Author:    Signature{Name: name, Email: email, When: when},
		Committer: Signature{Name: sanitizeIdent(committer.Name), Email: sanitizeIdent(committer.Email), When: when},
		Message:   []byte(ExportMessage(cs, retentionSkip)),
	}
	if parent != nil {
		c.Parents = []core.SHA1{*parent}
	}
	return c
}
