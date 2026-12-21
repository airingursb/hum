package pgcore

import (
	"encoding/hex"
	"strings"
	"testing"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

func TestBridgeBlobs(t *testing.T) {
	e := newEnv(t)
	body := "hello\n"
	info, err := e.svc.PutBlob(e.ctx, 1, int64(len(body)), strings.NewReader(body))
	must(t, err)
	// git hash-object of "hello\n"
	if info.SHA256 != h(body) || info.Size != 6 || !info.IsText ||
		hex.EncodeToString(info.GitSHA1[:]) != "ce013625030ba8dba906f756967f9e9ca394464a" {
		t.Fatalf("blob %+v", info)
	}
	again, err := e.svc.PutBlob(e.ctx, 1, int64(len(body)), strings.NewReader(body))
	must(t, err)
	if again != info {
		t.Fatalf("second put %+v", again)
	}
	_, err = e.svc.PutBlob(e.ctx, 1, 3, strings.NewReader(body))
	wantCode(t, err, apierr.InvalidArgument)
	bin, err := e.svc.PutBlob(e.ctx, 1, 3, strings.NewReader("a\x00b"))
	must(t, err)
	if bin.IsText {
		t.Fatal("NUL content should not be text")
	}
	got, err := e.svc.BlobInfo(e.ctx, []core.Hash{info.SHA256, bin.SHA256, h("missing")})
	must(t, err)
	if len(got) != 2 || got[info.SHA256] != info || got[bin.SHA256] != bin {
		t.Fatalf("blob info %+v", got)
	}
}

func TestBridgeChangesetsAndLegacy(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	e.repo("ops")
	a := e.agent("/kb/", "/ops/")
	e.commit(a, put("/kb/a.md", "a"))
	e.commit(a, put("/ops/b.md", "b"))
	e.commit(a, put("/kb/c.md", "c"), put("/ops/d.md", "d"))

	all, err := e.svc.ChangesetsSince(e.ctx, "main", 0, "", 0)
	must(t, err)
	if len(all) != 3 {
		t.Fatalf("all %d", len(all))
	}
	kb, err := e.svc.ChangesetsSince(e.ctx, "main", 0, "/kb/", 0)
	must(t, err)
	if len(kb) != 2 || kb[0].Seq != 1 || kb[1].Seq != 3 || len(kb[1].Files) != 1 || kb[1].Files[0].Path != "/kb/c.md" {
		t.Fatalf("kb %+v", kb)
	}
	// chain hash stays the full changeset's, even with files filtered
	if kb[1].Hash != all[2].Hash {
		t.Fatal("hash changed by filtering")
	}
	after, err := e.svc.ChangesetsSince(e.ctx, "main", 1, "/kb", 1)
	must(t, err)
	if len(after) != 1 || after[0].Seq != 3 {
		t.Fatalf("after %+v", after)
	}

	set, err := e.svc.RetentionRulesAt(e.ctx, "kb", 3)
	must(t, err)
	if set.SourceSeq != 0 || len(set.Rules) != 0 {
		t.Fatalf("rules %+v", set)
	}
	_, err = e.svc.RetentionRulesAt(e.ctx, "nope", 3)
	wantCode(t, err, apierr.NotFound)

	_, err = e.svc.EnsureLegacyRef(e.ctx, a, "kb")
	wantCode(t, err, apierr.OpForbidden)
	ref, err := e.svc.EnsureLegacyRef(e.ctx, e.admin, "kb")
	must(t, err)
	if ref.Name != "legacy/kb" || ref.Kind != core.RefKind(3) || ref.HeadSeq != 0 {
		t.Fatalf("legacy %+v", ref)
	}
	ref2, err := e.svc.EnsureLegacyRef(e.ctx, e.admin, "/kb/")
	must(t, err)
	if ref2 != ref {
		t.Fatalf("second ensure %+v", ref2)
	}
	refs, err := e.svc.Refs(e.ctx, e.admin)
	must(t, err)
	if len(refs) != 2 {
		t.Fatalf("refs %+v", refs)
	}
	repos, err := e.svc.ListRepos(e.ctx, e.admin)
	must(t, err)
	for _, r := range repos {
		if r.Name == "kb" && r.LegacyRef != "legacy/kb" {
			t.Fatalf("repo %+v", r)
		}
	}
	_, err = e.svc.EnsureLegacyRef(e.ctx, e.admin, "nope")
	wantCode(t, err, apierr.NotFound)
}
