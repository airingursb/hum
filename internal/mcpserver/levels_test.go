package mcpserver

import (
	"context"
	"strings"
	"testing"

	"github.com/airingursb/hum/internal/client"
	"github.com/airingursb/hum/internal/client/clienttest"
)

// Confidentiality levels through the MCP tools (13.4, v0.2, #118 I-7): the
// tools return humd's bodies as is (9.9), so a hidden changeset reaches the
// agent as humd's placeholder and listings carry humd's level numbers; the
// tool descriptions say what both mean.

func TestShowHiddenChangeset(t *testing.T) {
	srv, b := humd(t, map[string]string{"/hum/sec/a.md": "a\n"})
	ctx := context.Background()
	d, err := b.OpenDraft(ctx, client.OpenDraftRequest{Title: "t", Paths: []string{"/hum/sec/"}}, "h:1")
	if err != nil {
		t.Fatal(err)
	}
	blob := clienttest.Blob("a\n")
	if _, err := b.WriteChanges(ctx, d.DraftID, client.ChangesRequest{Changes: []client.Change{
		{Path: "/hum/sec/a.md", Op: "modify", BaseBlob: &blob, ContentB64: client.InlineContent([]byte("b\n"))}}}, "h:2"); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Merge(ctx, d.DraftID, 1, "h:3"); err != nil {
		t.Fatal(err)
	}
	srv.SetLevel("/hum/sec/", clienttest.LevelRestricted)

	var out map[string]any
	call(t, connect(t, b), "hum_show", map[string]any{"changeset": "main@2"}, &out)
	if len(out) != 4 || out["hidden"] != true || out["ref"] != "main" || out["seq"] != float64(2) || out["created_at"] == nil {
		t.Fatalf("hum_show = %v, want humd's placeholder as is", out)
	}
}

func TestListCarriesLevel(t *testing.T) {
	srv, b := humd(t, map[string]string{"/hum/a.md": "a", "/hum/pub/b.md": "b", "/hum/sec/c.md": "c"})
	srv.SetLevel("/hum/pub/", clienttest.LevelPublic)
	srv.SetLevel("/hum/sec/", clienttest.LevelRestricted)

	var tr client.TreeResponse
	call(t, connect(t, b), "hum_list", map[string]any{"path": "/hum"}, &tr)
	got := map[string]int{}
	for _, e := range tr.Entries {
		if e.Level == nil {
			t.Fatalf("%s has no level: %+v", e.Name, tr.Entries)
		}
		got[e.Name] = *e.Level
	}
	if len(got) != 2 || got["a.md"] != clienttest.LevelInternal || got["pub"] != clienttest.LevelPublic {
		t.Fatalf("entries = %v; the concealed sec/ must not be listed", got)
	}
}

func TestToolDescriptionsExplainConcealment(t *testing.T) {
	_, b := humd(t, nil)
	res, err := connect(t, b).ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	desc := map[string]string{}
	for _, tool := range res.Tools {
		desc[tool.Name] = tool.Description
	}
	for _, name := range []string{"hum_read", "hum_read_many", "hum_list", "hum_log", "hum_diff", "hum_active"} {
		if !strings.Contains(desc[name], "behaves as if it does not exist") {
			t.Errorf("%s does not say a concealed path looks missing: %q", name, desc[name])
		}
	}
	for name, want := range map[string]string{
		"hum_read": "need_level", "hum_list": "level", "hum_show": "hidden: true",
	} {
		if !strings.Contains(desc[name], want) {
			t.Errorf("%s does not mention %q: %q", name, want, desc[name])
		}
	}
}
