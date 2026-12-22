package pgcore

import (
	"fmt"
	"strings"
	"testing"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

// draftRev is the draft's current revision; a refused write or resolve must
// leave it where it was.
func (e *env) draftRev(c core.Caller, id string) int {
	e.t.Helper()
	d, err := e.svc.GetDraft(e.ctx, c, id)
	if err != nil {
		e.t.Fatalf("get draft %s: %v", id, err)
	}
	return d.Rev
}

// #94, design 7.3, D41: resolving a conflict with take=content and new_blob
// goes through the same rule as a write. Content archived elsewhere in the
// repo is BLOB_MISSING until it is uploaded to this draft; take=target in
// the same resolve needs no upload; the merge then carries both choices.
func TestResolveNewBlobNeedsOwnUpload(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	secret := strings.Repeat("archived under /kb/secret/\n", 4)
	sum, size := h(secret), int64(len(secret))
	e.commit(e.admin, put("/kb/secret/plan.md", secret), put("/kb/docs/x.md", "base x\n"), put("/kb/docs/y.md", "base y\n"))

	docs, other := e.agent("/kb/docs/"), e.agent("/kb/docs/")
	d := e.open(docs, "two conflicts")
	w := e.write(docs, d.Draft.ID, 0,
		modify("/kb/docs/x.md", h("base x\n"), "mine x\n"),
		modify("/kb/docs/y.md", h("base y\n"), "mine y\n"))
	e.commit(other,
		modify("/kb/docs/x.md", h("base x\n"), "theirs x\n"),
		modify("/kb/docs/y.md", h("base y\n"), "theirs y\n"))
	_, err := e.svc.Merge(e.ctx, docs, core.MergeRequest{DraftID: d.Draft.ID, Rev: w.Rev})
	wantCode(t, err, apierr.MergeConflict)

	resolutions := []core.Resolution{
		{Path: "/kb/docs/x.md", Take: core.TakeContent, NewBlob: &sum},
		{Path: "/kb/docs/y.md", Take: core.TakeTarget},
	}

	// archived hash, not uploaded here: BLOB_MISSING naming x.md only, and
	// nothing is applied, take=target included
	_, err = e.svc.Resolve(e.ctx, docs, core.ResolveRequest{DraftID: d.Draft.ID, ExpectedRev: w.Rev, Resolutions: resolutions})
	ce := wantCode(t, err, apierr.BlobMissing)
	if det := ce.Details.(*core.BlobMissingDetails); len(det.Missing) != 1 || det.Missing[0].Path != "/kb/docs/x.md" || det.Missing[0].SHA256 != sum {
		t.Fatalf("details %+v", det)
	}
	if rev := e.draftRev(docs, d.Draft.ID); rev != w.Rev {
		t.Fatalf("rev %d after BLOB_MISSING, want %d", rev, w.Rev)
	}
	got, err := e.svc.Conflicts(e.ctx, docs, d.Draft.ID)
	must(t, err)
	if len(got.Conflicts) != 2 {
		t.Fatalf("conflicts after BLOB_MISSING %+v, want both still open", got.Conflicts)
	}

	// uploaded to this draft, the same resolve goes through
	_, err = e.svc.Upload(e.ctx, docs, d.Draft.ID, sum, size, strings.NewReader(secret))
	must(t, err)
	r, err := e.svc.Resolve(e.ctx, docs, core.ResolveRequest{DraftID: d.Draft.ID, ExpectedRev: w.Rev, Resolutions: resolutions})
	must(t, err)
	if r.State != core.DraftOpen || r.Rev != w.Rev+1 {
		t.Fatalf("resolve %+v", r)
	}

	m, err := e.svc.Merge(e.ctx, docs, core.MergeRequest{DraftID: d.Draft.ID, Rev: r.Rev})
	must(t, err)
	if f := e.read(docs, fmt.Sprintf("%s@%d", m.Ref, m.Seq), "/kb/docs/x.md"); string(f.Content) != secret {
		t.Fatalf("x.md %q, want the uploaded content", f.Content)
	}
	if f := e.read(docs, fmt.Sprintf("%s@%d", m.Ref, m.Seq), "/kb/docs/y.md"); string(f.Content) != "theirs y\n" {
		t.Fatalf("y.md %q, want the target's", f.Content)
	}
}
