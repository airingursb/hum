package pgcore

import (
	"strings"
	"testing"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

func (s *memStore) countPrefix(prefix string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for k := range s.m {
		if strings.HasPrefix(k, prefix) {
			n++
		}
	}
	return n
}

// #94, design 7.3: new_blob only names content uploaded to this draft. The
// same content being archived elsewhere in the repo, under paths the caller
// cannot read, does not make it usable, and uploads:check does not say so.
func TestNewBlobNeedsAnUploadToThisDraft(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	secret := strings.Repeat("only for /kb/secret/\n", 4)
	sum, size := h(secret), int64(len(secret))
	e.commit(e.admin, put("/kb/secret/plan.md", secret), put("/kb/docs/x.md", "base\n"))

	docs := e.agent("/kb/docs/")
	d := e.open(docs, "copy by hash")

	// uploads:check does not reveal that the content is archived
	pr, err := e.svc.CheckUploads(e.ctx, docs, d.Draft.ID, []core.UploadProbe{{Path: "/kb/docs/leak.md", SHA256: sum}})
	must(t, err)
	if len(pr) != 1 || !pr[0].Need {
		t.Fatalf("uploads:check %+v, want need=true", pr)
	}

	// new_blob without an upload is BLOB_MISSING, naming the path
	_, err = e.svc.WriteChanges(e.ctx, docs, core.WriteChangesRequest{DraftID: d.Draft.ID, Changes: []core.Change{
		{Path: "/kb/docs/leak.md", Op: core.OpAdd, NewBlob: &sum}}})
	ce := wantCode(t, err, apierr.BlobMissing)
	if det := ce.Details.(*core.BlobMissingDetails); len(det.Missing) != 1 || det.Missing[0].Path != "/kb/docs/leak.md" || det.Missing[0].SHA256 != sum {
		t.Fatalf("details %+v", det)
	}
	if rev := e.draftRev(docs, d.Draft.ID); rev != 0 {
		t.Fatalf("rev %d after BLOB_MISSING, want 0", rev)
	}

	// the same for take=content with new_blob when resolving a conflict
	other := e.agent("/kb/docs/")
	dc := e.open(docs, "conflicted")
	wc := e.write(docs, dc.Draft.ID, 0, modify("/kb/docs/x.md", h("base\n"), "mine\n"))
	e.commit(other, modify("/kb/docs/x.md", h("base\n"), "theirs\n"))
	_, err = e.svc.Merge(e.ctx, docs, core.MergeRequest{DraftID: dc.Draft.ID, Rev: wc.Rev})
	wantCode(t, err, apierr.MergeConflict)
	_, err = e.svc.Resolve(e.ctx, docs, core.ResolveRequest{DraftID: dc.Draft.ID, ExpectedRev: wc.Rev,
		Resolutions: []core.Resolution{{Path: "/kb/docs/x.md", Take: core.TakeContent, NewBlob: &sum}}})
	wantCode(t, err, apierr.BlobMissing)
	if rev := e.draftRev(docs, dc.Draft.ID); rev != wc.Rev {
		t.Fatalf("rev %d after BLOB_MISSING, want %d", rev, wc.Rev)
	}

	// uploaded once to this draft, the write goes through, and archiving
	// dedups: no second blob object, only the staged upload
	blobs := e.obj.countPrefix("blobs/")
	_, err = e.svc.Upload(e.ctx, docs, d.Draft.ID, sum, size, strings.NewReader(secret))
	must(t, err)
	staged := e.obj.count()
	pr, err = e.svc.CheckUploads(e.ctx, docs, d.Draft.ID, []core.UploadProbe{{Path: "/kb/docs/leak.md", SHA256: sum}})
	must(t, err)
	if pr[0].Need {
		t.Fatalf("uploads:check after uploading %+v, want need=false", pr)
	}
	e.write(docs, d.Draft.ID, 0, core.Change{Path: "/kb/docs/leak.md", Op: core.OpAdd, NewBlob: &sum})
	if n := e.obj.countPrefix("blobs/"); n != blobs {
		t.Fatalf("blob objects %d after the write, want %d (archived once)", n, blobs)
	}
	if n := e.obj.count(); n != staged {
		t.Fatalf("objects %d after the write, want %d", n, staged)
	}
	var rows int
	must(t, e.pool.QueryRow(e.ctx, `SELECT count(*) FROM blobs WHERE sha256 = $1`, sum[:]).Scan(&rows))
	if rows != 1 {
		t.Fatalf("blobs rows %d for the content, want 1", rows)
	}

	// and the conflict resolves with new_blob once it is uploaded there too
	_, err = e.svc.Upload(e.ctx, docs, dc.Draft.ID, sum, size, strings.NewReader(secret))
	must(t, err)
	_, err = e.svc.Resolve(e.ctx, docs, core.ResolveRequest{DraftID: dc.Draft.ID, ExpectedRev: wc.Rev,
		Resolutions: []core.Resolution{{Path: "/kb/docs/x.md", Take: core.TakeContent, NewBlob: &sum}}})
	must(t, err)
}

// An upload belongs to its draft: another draft, even the same caller's,
// cannot name it with new_blob.
func TestNewBlobUploadIsPerDraft(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	a := e.agent("/kb/")
	body := strings.Repeat("staged in one draft\n", 4)
	sum := h(body)

	d1, d2 := e.open(a, "one"), e.open(a, "two")
	_, err := e.svc.Upload(e.ctx, a, d1.Draft.ID, sum, int64(len(body)), strings.NewReader(body))
	must(t, err)

	pr, err := e.svc.CheckUploads(e.ctx, a, d2.Draft.ID, []core.UploadProbe{{Path: "/kb/two.md", SHA256: sum}})
	must(t, err)
	if !pr[0].Need {
		t.Fatalf("uploads:check in the other draft %+v, want need=true", pr)
	}
	_, err = e.svc.WriteChanges(e.ctx, a, core.WriteChangesRequest{DraftID: d2.Draft.ID, Changes: []core.Change{
		{Path: "/kb/two.md", Op: core.OpAdd, NewBlob: &sum}}})
	wantCode(t, err, apierr.BlobMissing)
	if rev := e.draftRev(a, d2.Draft.ID); rev != 0 {
		t.Fatalf("rev %d after BLOB_MISSING, want 0", rev)
	}

	// still not after the first draft attached it (archived now)
	e.write(a, d1.Draft.ID, 0, core.Change{Path: "/kb/one.md", Op: core.OpAdd, NewBlob: &sum})
	_, err = e.svc.WriteChanges(e.ctx, a, core.WriteChangesRequest{DraftID: d2.Draft.ID, Changes: []core.Change{
		{Path: "/kb/two.md", Op: core.OpAdd, NewBlob: &sum}}})
	wantCode(t, err, apierr.BlobMissing)
	if rev := e.draftRev(a, d2.Draft.ID); rev != 0 {
		t.Fatalf("rev %d after BLOB_MISSING, want 0", rev)
	}
}
