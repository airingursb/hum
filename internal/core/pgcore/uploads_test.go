package pgcore

import (
	"strings"
	"testing"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

func (s *memStore) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.m)
}

// 9.2: uploading content this draft already has staged (verified, or
// attached to a write) stores nothing new and says so.
func TestUploadAlreadyStaged(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	a := e.agent("/kb/")
	d := e.open(a, "uploads")
	body := strings.Repeat("staged\n", 8)
	sum, size := h(body), int64(len(body))

	first, err := e.svc.Upload(e.ctx, a, d.Draft.ID, sum, size, strings.NewReader(body))
	must(t, err)
	if first.AlreadyStaged || first.State != 3 {
		t.Fatalf("first upload %+v", first)
	}
	objects := e.obj.count()

	again, err := e.svc.Upload(e.ctx, a, d.Draft.ID, sum, size, strings.NewReader(body))
	must(t, err)
	if !again.AlreadyStaged || again.UploadID != first.UploadID || again.State != 3 || again.SHA256 != sum || again.Size != size || !again.IsText {
		t.Fatalf("second upload %+v", again)
	}
	if n := e.obj.count(); n != objects {
		t.Fatalf("objects %d after a staged re-upload, want %d", n, objects)
	}
	var rows int
	must(t, e.pool.QueryRow(e.ctx, `SELECT count(*) FROM uploads WHERE draft_id = $1`, d.Draft.ID).Scan(&rows))
	if rows != 1 {
		t.Fatalf("uploads rows %d", rows)
	}
	// the body is still checked against the declared hash
	_, err = e.svc.Upload(e.ctx, a, d.Draft.ID, sum, size, strings.NewReader(strings.Repeat("other!\n", 8)))
	wantCode(t, err, apierr.HashMismatch)
	// a body that fails while it is read is the caller's: INVALID_ARGUMENT
	_, err = e.svc.Upload(e.ctx, a, d.Draft.ID, sum, size, &countingReader{r: strings.NewReader(body), failAfter: 10})
	wantCode(t, err, apierr.InvalidArgument)

	// attached to a write (state 4): still the same upload
	e.write(a, d.Draft.ID, 0, core.Change{Path: "/kb/big.md", Op: core.OpAdd, NewBlob: &sum})
	attached, err := e.svc.Upload(e.ctx, a, d.Draft.ID, sum, size, strings.NewReader(body))
	must(t, err)
	if !attached.AlreadyStaged || attached.UploadID != first.UploadID || attached.State != 4 {
		t.Fatalf("upload after the write %+v", attached)
	}

	// another draft has its own staging area
	other := e.open(a, "other")
	up, err := e.svc.Upload(e.ctx, a, other.Draft.ID, sum, size, strings.NewReader(body))
	must(t, err)
	if up.AlreadyStaged || up.UploadID == first.UploadID {
		t.Fatalf("upload in another draft %+v", up)
	}
}
