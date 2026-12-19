package gitbridge

import (
	"testing"
	"time"

	"github.com/airingursb/hum/internal/core"
)

func TestExportCommitFields(t *testing.T) {
	cs := core.Changeset{
		Ref: "main", Seq: 1236, Message: "fix: thing  \r\n\r\nlonger body\n\n",
		By: core.Provenance{AuthorName: " Ada <x>\nLovelace ", AuthorEmail: "ada@example.com",
			AgentSession: "s_1", AgentRuntime: "claude-code", AgentModel: "opus", Ticket: "T-1"},
		DraftID: "d_01", DraftRev: 3, CreatedAt: time.Unix(1700000000, 999_000_000).In(time.FixedZone("x", 3600)),
	}
	c := ExportCommit(cs, EmptyTreeSHA, nil, Identity{Name: "hum", Email: "hum@noreply.example.com"}, []string{"state/**"})
	enc := string(c.Encode())
	wantMsg := "fix: thing\n\nlonger body\n\nHum-Changeset: main@1236\nHum-Draft: d_01@r3\nHum-Session: s_1\nHum-Agent: claude-code/opus\nHum-Ticket: T-1\nHum-Retention: skip state/**\n"
	want := "tree " + Hex(EmptyTreeSHA) + "\nauthor Ada x Lovelace <ada@example.com> 1700000000 +0000\ncommitter hum <hum@noreply.example.com> 1700000000 +0000\n\n" + wantMsg
	if enc != want {
		t.Fatalf("got\n%s\nwant\n%s", enc, want)
	}
}

func TestExportMessageTrailers(t *testing.T) {
	cs := core.Changeset{Ref: "main", Seq: 7}
	cases := []struct{ in, want string }{
		{"", "Hum-Changeset: main@7\n"},
		{"docs: update readme", "docs: update readme\n\nHum-Changeset: main@7\n"},
		{"title\n\nCo-authored-by: B <b@x>", "title\n\nCo-authored-by: B <b@x>\nHum-Changeset: main@7\n"},
		{"title\n\nnot: a trailer block\njust text", "title\n\nnot: a trailer block\njust text\n\nHum-Changeset: main@7\n"},
	}
	for _, tc := range cases {
		cs.Message = tc.in
		if got := ExportMessage(cs, nil); got != tc.want {
			t.Errorf("%q: got %q want %q", tc.in, got, tc.want)
		}
	}
}

func TestAuthorFallbacks(t *testing.T) {
	for _, tc := range []struct {
		by         core.Provenance
		name, mail string
	}{
		{core.Provenance{AuthorEmail: "bot@example.com"}, "bot", "bot@example.com"},
		{core.Provenance{AuthorName: "<>", Author: "app:ci"}, "app:ci", ""},
		{core.Provenance{}, "hum", ""},
	} {
		n, m := authorIdent(tc.by)
		if n != tc.name || m != tc.mail {
			t.Errorf("%+v: got %q %q", tc.by, n, m)
		}
	}
}
