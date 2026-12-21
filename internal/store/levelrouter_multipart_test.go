package store

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

// A multipart upload of a level 2 staging key runs on level 2's backend
// under the route's prefix, never on the main one; the router lists
// uploads across backends with router keys, completes, aborts and refuses
// keys outside staging/ like the backends do.
func TestLevelRouterMultipart(t *testing.T) {
	clock := time.Now()
	now := func() time.Time { return clock }
	mainFS, _ := newSignedFS(t, now)
	l2FS, _ := newSignedFS(t, now)
	r, err := newLevelRouter(core.DefaultLevelConfig(), mainFS, map[core.Level]LevelRoute{2: {Store: l2FS, Prefix: "restricted"}})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	parts := []string{"abcdefg", "hij"}
	plan := PartPlan{Size: 10, PartSize: 7, Count: 2, Last: 3}

	key := "staging/l2/d_mp/u_1"
	id, err := r.CreateMultipart(ctx, key)
	if err != nil || id == "" {
		t.Fatalf("create on level 2 = %q, %v", id, err)
	}
	if p, err := l2FS.ListMultipartUploads(ctx, "restricted/staging/", "", ""); err != nil || len(p.Uploads) != 1 || p.Uploads[0].Key != "restricted/"+key {
		t.Fatalf("level 2 backend uploads %+v, %v", p, err)
	}
	if p, err := mainFS.ListMultipartUploads(ctx, "", "", ""); err != nil || len(p.Uploads) != 0 {
		t.Fatalf("main backend has %+v, %v: a level 2 upload leaked there", p, err)
	}

	keyMain := "staging/d_mp/u_2"
	idMain, err := r.CreateMultipart(ctx, keyMain)
	if err != nil {
		t.Fatal(err)
	}
	// Both, with router keys, in key order ("staging/d..." < "staging/l...").
	p, err := r.ListMultipartUploads(ctx, "staging/", "", "")
	if err != nil || len(p.Uploads) != 2 || p.Truncated || p.Uploads[0].Key != keyMain || p.Uploads[0].ID != idMain ||
		p.Uploads[1].Key != key || p.Uploads[1].ID != id {
		t.Fatalf("router list %+v, %v", p, err)
	}
	if p, err := r.ListMultipartUploads(ctx, "staging/l2/", "", ""); err != nil || len(p.Uploads) != 1 || p.Uploads[0].Key != key {
		t.Fatalf("router list of level 2 %+v, %v", p, err)
	}
	if p, err := r.ListMultipartUploads(ctx, "staging/", keyMain, idMain); err != nil || len(p.Uploads) != 1 || p.Uploads[0].Key != key {
		t.Fatalf("router list after the markers %+v, %v", p, err)
	}

	// Parts through the signed URLs, then complete: the object is on level
	// 2's backend under its prefix and reads back through the router.
	for n := 1; n <= plan.Count; n++ {
		if s := putPart(t, mustSign(t, r, key, id, plan, n, plan.PartLen(n)), strings.NewReader(parts[n-1])); s != 200 {
			t.Fatalf("part %d: HTTP %d", n, s)
		}
	}
	pp, err := r.ListParts(ctx, key, id, 0)
	if err != nil || len(pp.Parts) != 2 {
		t.Fatalf("parts %+v, %v", pp, err)
	}
	done := make([]CompletedPart, len(pp.Parts))
	for i, x := range pp.Parts {
		done[i] = CompletedPart{Number: x.Number, ETag: x.ETag}
	}
	if err := r.CompleteMultipart(ctx, key, id, done); err != nil {
		t.Fatalf("complete: %v", err)
	}
	rc, err := r.Get(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(rc)
	rc.Close()
	if string(b) != "abcdefghij" {
		t.Fatalf("content %q", b)
	}
	if ok, err := l2FS.Exists(ctx, "restricted/"+key); err != nil || !ok {
		t.Fatalf("object on level 2's backend: %v %v", ok, err)
	}
	if ok, _ := mainFS.Exists(ctx, key); ok {
		t.Fatal("object on the main backend")
	}

	if err := r.AbortMultipart(ctx, keyMain, idMain); err != nil {
		t.Fatalf("abort: %v", err)
	}
	if p, err := r.ListMultipartUploads(ctx, "staging/", "", ""); err != nil || len(p.Uploads) != 0 {
		t.Fatalf("uploads left %+v, %v", p, err)
	}

	if _, err := r.CreateMultipart(ctx, "blobs/l2/ab"); !errors.Is(err, ErrBadKey) {
		t.Fatalf("multipart into blobs/ = %v, want ErrBadKey", err)
	}
	if _, err := r.CreateMultipart(ctx, "staging/l7/d_x/u_1"); !errors.Is(err, ErrUnknownLevel) {
		t.Fatalf("unknown level = %v, want ErrUnknownLevel", err)
	}
	// The prefixed root is accepted only for staging/: the backend still
	// refuses a prefixed key outside it.
	if _, err := l2FS.CreateMultipart(ctx, "restricted/blobs/l2/ab"); !errors.Is(err, ErrBadKey) {
		t.Fatalf("backend multipart into restricted/blobs/ = %v, want ErrBadKey", err)
	}
}

// A backend without multipart support makes the router answer UNAVAILABLE,
// as core answers for a store without the interface.
func TestLevelRouterMultipartUnsupported(t *testing.T) {
	fs, err := NewFSStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	r, err := newLevelRouter(core.DefaultLevelConfig(), plainStore{fs}, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, err = r.CreateMultipart(context.Background(), "staging/d_x/u_1")
	var ce *core.Error
	if !errors.As(err, &ce) || ce.Code != apierr.Unavailable {
		t.Fatalf("create on a backend without multipart = %v, want UNAVAILABLE", err)
	}
	if p, err := r.ListMultipartUploads(context.Background(), "staging/", "", ""); err != nil || len(p.Uploads) != 0 {
		t.Fatalf("list = %+v, %v", p, err)
	}
}
