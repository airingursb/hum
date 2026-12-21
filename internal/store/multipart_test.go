package store

import (
	"bytes"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/airingursb/hum/internal/core"
)

func mustSign(t *testing.T, ms MultipartStore, key, id string, plan PartPlan, n int, size int64) SignedPart {
	t.Helper()
	sp, err := ms.SignPart(context.Background(), key, id, plan, n, size, PartURLLifetime)
	if err != nil {
		t.Fatalf("sign part %d: %v", n, err)
	}
	if sp.Method != http.MethodPut || sp.PartNumber != n {
		t.Fatalf("signed part = %+v", sp)
	}
	return sp
}

// putPart sends body to a signed part URL the way a client would: method,
// URL and headers as given, Content-Length from the signed header.
func putPart(t *testing.T, sp SignedPart, body io.Reader) int {
	t.Helper()
	return putPartLen(t, sp, body, -2)
}

// putPartLen is putPart with an explicit Content-Length (-2 = as signed).
func putPartLen(t *testing.T, sp SignedPart, body io.Reader, length int64) int {
	t.Helper()
	req, err := http.NewRequest(sp.Method, sp.URL, body)
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range sp.Header {
		if k != "Content-Length" {
			req.Header[k] = v
		}
	}
	if length == -2 {
		length, _ = strconvParse(sp.Header.Get("Content-Length"))
	}
	req.ContentLength = length
	if length == 0 {
		req.Body = http.NoBody
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("put part: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	return resp.StatusCode
}

func strconvParse(s string) (int64, error) {
	var n int64
	_, err := fmt.Sscan(s, &n)
	return n, err
}

// mpStore is what the tests drive: a staging store that is also a full
// object store.
type mpStore interface {
	StagingStore
	core.ObjectStore
}

func sum256(b []byte) core.Hash { return core.Hash(sha256.Sum256(b)) }

// multipartContract runs on every MultipartStore with small parts (the size
// limits of PlanParts are tested on their own). advance moves the clock the
// store signs with and checks expiry against.
func multipartContract(t *testing.T, st mpStore, advance func(time.Duration)) {
	ctx := context.Background()
	key := "staging/d_mp/u_1"
	parts := []string{"abcdefg", "hijklmn", "opq"}
	whole := strings.Join(parts, "")
	plan := PartPlan{Size: int64(len(whole)), PartSize: 7, Count: 3, Last: 3}

	if _, err := st.CreateMultipart(ctx, "../escape"); !errors.Is(err, ErrBadKey) {
		t.Fatalf("create with bad key = %v", err)
	}
	id, err := st.CreateMultipart(ctx, key)
	if err != nil || id == "" {
		t.Fatalf("create = %q, %v", id, err)
	}

	// The 7.3 limits are the store's, not only the caller's: staging keys
	// only, the plan within 2 GiB and MaxParts, each part its planned size.
	if _, err := st.CreateMultipart(ctx, "blobs/l1/aa/bb/aabb"); !errors.Is(err, ErrBadKey) {
		t.Fatalf("create outside staging = %v", err)
	}
	if _, err := st.SignPart(ctx, "blobs/l1/aa/bb/aabb", id, plan, 1, 7, PartURLLifetime); !errors.Is(err, ErrBadKey) {
		t.Fatalf("sign outside staging = %v", err)
	}
	for _, c := range []struct {
		name string
		plan PartPlan
		n    int
		size int64
		want error
	}{
		{"short part", plan, 1, 6, ErrBadParts},
		{"long part", plan, 1, 8, ErrBadParts},
		{"last part signed full size", plan, 3, 7, ErrBadParts},
		{"part zero", plan, 0, 7, ErrBadParts},
		{"part beyond the plan", plan, 4, 7, ErrBadParts},
		{"plan over 2 GiB", PartPlan{Size: MaxMultipartSize + 1, PartSize: 1 << 30, Count: 3, Last: 1}, 1, 1 << 30, ErrTooLarge},
		{"plan over MaxParts", PartPlan{Size: MaxParts + 1, PartSize: 1, Count: MaxParts + 1, Last: 1}, 1, 1, ErrTooLarge},
		{"plan that does not add up", PartPlan{Size: 100, PartSize: 7, Count: 3, Last: 3}, 1, 7, ErrBadParts},
		{"empty plan", PartPlan{}, 1, 0, ErrBadParts},
	} {
		if _, err := st.SignPart(ctx, key, id, c.plan, c.n, c.size, PartURLLifetime); !errors.Is(err, c.want) {
			t.Errorf("sign %s = %v, want %v", c.name, err, c.want)
		}
	}
	if _, err := st.SignPart(ctx, key, id, plan, 1, 7, 0); err == nil {
		t.Error("signed with a zero ttl")
	}

	// Parts 3 and 2 arrive (out of order), part 1 is missing.
	for _, n := range []int{3, 2} {
		if s := putPart(t, mustSign(t, st, key, id, plan, n, plan.PartLen(n)), strings.NewReader(parts[n-1])); s != 200 {
			t.Fatalf("put part %d = %d", n, s)
		}
	}
	err = FinishMultipart(ctx, st, key, id, plan)
	var pe *PartsError
	if !errors.As(err, &pe) || !errors.Is(err, ErrPartsMissing) || len(pe.Missing) != 1 || pe.Missing[0] != 1 {
		t.Fatalf("finish with a gap = %v", err)
	}
	if ok, _ := st.Exists(ctx, key); ok {
		t.Fatal("object exists before the upload completed")
	}
	got, err := ListAllParts(ctx, st, key, id, 10)
	if err != nil || len(got) != 2 || got[0].Number != 2 || got[1].Number != 3 || got[1].Size != 3 {
		t.Fatalf("parts after the failed finish = %+v, %v", got, err)
	}

	// A part URL takes exactly the signed length.
	sp1 := mustSign(t, st, key, id, plan, 1, 7)
	if s := putPartLen(t, sp1, strings.NewReader("abcdef"), 6); s/100 == 2 {
		t.Fatalf("short part accepted: %d", s)
	}
	if s := putPartLen(t, sp1, strings.NewReader("abcdefgh"), 8); s/100 == 2 {
		t.Fatalf("long part accepted: %d", s)
	}
	// ... only for its own part number ...
	other := strings.Replace(sp1.URL, "partNumber=1", "partNumber=2", 1)
	if s := putPart(t, SignedPart{Method: http.MethodPut, URL: other, Header: sp1.Header}, strings.NewReader("XXXXXXX")); s/100 == 2 {
		t.Fatalf("URL reused for another part: %d", s)
	}
	// ... only for PUT: a download signature cannot write.
	dl, err := st.SignGet(ctx, key, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(dl)
	q := u.Query()
	q.Set("uploadId", id)
	q.Set("partNumber", "1")
	u.RawQuery = q.Encode()
	if s := putPart(t, SignedPart{Method: http.MethodPut, URL: u.String(), Header: http.Header{"Content-Length": {"7"}}}, strings.NewReader("XXXXXXX")); s/100 == 2 {
		t.Fatalf("download URL accepted a part: %d", s)
	}
	// ... and only until it expires: a caller asking for an hour still
	// gets PartURLLifetime.
	spLong, err := st.SignPart(ctx, key, id, plan, 1, 7, time.Hour)
	if err != nil {
		t.Fatalf("sign with a 1 h ttl = %v", err)
	}
	if !spLong.Expires.Equal(sp1.Expires) {
		t.Fatalf("1 h ttl expires %s, %s ttl expires %s", spLong.Expires, PartURLLifetime, sp1.Expires)
	}
	advance(PartURLLifetime + time.Second)
	if s := putPart(t, sp1, strings.NewReader(parts[0])); s != http.StatusForbidden {
		t.Fatalf("expired part URL = %d", s)
	}
	if s := putPart(t, spLong, strings.NewReader(parts[0])); s != http.StatusForbidden {
		t.Fatalf("part URL signed for 1 h still works after %s: %d", PartURLLifetime+time.Second, s)
	}
	got, _ = ListAllParts(ctx, st, key, id, 10)
	if len(got) != 2 {
		t.Fatalf("a refused PUT left a part: %+v", got)
	}

	// Re-signed after expiry; a resent part replaces the first copy.
	if s := putPart(t, mustSign(t, st, key, id, plan, 1, 7), strings.NewReader("ZZZZZZZ")); s != 200 {
		t.Fatalf("put part 1 = %d", s)
	}
	first, _ := ListAllParts(ctx, st, key, id, 10)
	if s := putPart(t, mustSign(t, st, key, id, plan, 1, 7), strings.NewReader(parts[0])); s != 200 {
		t.Fatalf("resend part 1 = %d", s)
	}
	got, _ = ListAllParts(ctx, st, key, id, 10)
	if len(got) != 3 || got[0].ETag == first[0].ETag {
		t.Fatalf("resent part not replaced: before %+v after %+v", first, got)
	}

	// Another key cannot use this upload id.
	if _, err := st.ListParts(ctx, "staging/d_other/u_1", id, 0); !errors.Is(err, ErrNoSuchUpload) {
		t.Fatalf("list parts under another key = %v", err)
	}
	if err := st.CompleteMultipart(ctx, key, id, []CompletedPart{{Number: 1, ETag: "wrong"}, {Number: 2, ETag: got[1].ETag}, {Number: 3, ETag: got[2].ETag}}); !errors.Is(err, ErrBadParts) {
		t.Fatalf("complete with a wrong ETag = %v", err)
	}

	pending, err := st.ListMultipartUploads(ctx, "staging/d_mp/", "", "")
	if err != nil || len(pending.Uploads) != 1 || pending.Uploads[0].ID != id || pending.Uploads[0].Key != key {
		t.Fatalf("pending uploads = %+v, %v", pending, err)
	}

	if err := FinishMultipart(ctx, st, key, id, plan); err != nil {
		t.Fatalf("finish = %v", err)
	}
	if b := mustRead(t)(st.Get(ctx, key)); string(b) != whole {
		t.Fatalf("joined object = %q", b)
	}
	if _, err := st.ListParts(ctx, key, id, 0); !errors.Is(err, ErrNoSuchUpload) {
		t.Fatalf("list parts after complete = %v", err)
	}
	// A lost answer: the retry sees no upload and must check the object.
	if err := FinishMultipart(ctx, st, key, id, plan); !errors.Is(err, ErrNoSuchUpload) {
		t.Fatalf("second finish = %v", err)
	}
	if err := st.AbortMultipart(ctx, key, id); !errors.Is(err, ErrNoSuchUpload) {
		t.Fatalf("abort after complete = %v", err)
	}
	if p, _ := st.ListMultipartUploads(ctx, "staging/", "", ""); len(p.Uploads) != 0 {
		t.Fatalf("completed upload still listed: %+v", p)
	}

	v, err := VerifyStaged(ctx, st, key, plan.Size, sum256([]byte(whole)))
	if err != nil {
		t.Fatalf("verify = %v", err)
	}
	gh := sha1.New()
	fmt.Fprintf(gh, "blob %d\x00%s", len(whole), whole)
	if v.Size != plan.Size || !bytes.Equal(v.GitSHA1, gh.Sum(nil)) || !v.IsText || v.LineCount != 0 {
		t.Fatalf("verified = %+v", v)
	}

	// Abort drops an open upload and its parts.
	k2 := "staging/d_mp/u_2"
	plan2 := PartPlan{Size: 3, PartSize: 3, Count: 1, Last: 3}
	id2, err := st.CreateMultipart(ctx, k2)
	if err != nil {
		t.Fatal(err)
	}
	if s := putPart(t, mustSign(t, st, k2, id2, plan2, 1, 3), strings.NewReader("xyz")); s != 200 {
		t.Fatalf("put = %d", s)
	}
	if err := st.AbortMultipart(ctx, k2, id2); err != nil {
		t.Fatalf("abort = %v", err)
	}
	if _, err := st.ListParts(ctx, k2, id2, 0); !errors.Is(err, ErrNoSuchUpload) {
		t.Fatalf("list parts after abort = %v", err)
	}
	// FSStore refuses to sign for an aborted upload, S3 signs offline;
	// either way no PUT lands.
	if sp, err := st.SignPart(ctx, k2, id2, plan2, 1, 3, PartURLLifetime); err == nil {
		if s := putPart(t, sp, strings.NewReader("xyz")); s/100 == 2 {
			t.Fatal("part accepted after abort")
		}
	} else if !errors.Is(err, ErrNoSuchUpload) {
		t.Fatalf("sign after abort = %v", err)
	}

	// DiscardUpload: open upload, completed object, nothing at all.
	k3 := "staging/d_mp/u_3"
	id3, _ := st.CreateMultipart(ctx, k3)
	if err := DiscardUpload(ctx, st, k3, id3); err != nil {
		t.Fatalf("discard open upload = %v", err)
	}
	if err := DiscardUpload(ctx, st, key, id); err != nil {
		t.Fatalf("discard completed upload = %v", err)
	}
	if ok, _ := st.Exists(ctx, key); ok {
		t.Fatal("discard left the completed object")
	}
	if err := DiscardUpload(ctx, st, key, ""); err != nil {
		t.Fatalf("discard again = %v", err)
	}
	if err := DiscardUpload(ctx, st, "blobs/l1/aa/bb/x", ""); !errors.Is(err, ErrBadKey) {
		t.Fatalf("discard outside staging = %v", err)
	}

	// Listing pages through every object in key order.
	for i := 0; i < 5; i++ {
		k := fmt.Sprintf("staging/d_ls/u_%d", i)
		if err := st.Put(ctx, k, 1, strings.NewReader("x")); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.Put(ctx, "blobs/l1/aa/bb/aabb", 1, strings.NewReader("x")); err != nil {
		t.Fatal(err)
	}
	var listed []string
	after := ""
	for {
		p, err := st.ListObjects(ctx, "staging/d_ls/", after)
		if err != nil {
			t.Fatal(err)
		}
		for _, o := range p.Objects {
			listed = append(listed, o.Key)
		}
		if !p.Truncated {
			break
		}
		after = p.Next
	}
	if strings.Join(listed, ",") != "staging/d_ls/u_0,staging/d_ls/u_1,staging/d_ls/u_2,staging/d_ls/u_3,staging/d_ls/u_4" {
		t.Fatalf("listed = %v", listed)
	}
}

func TestFSStoreMultipart(t *testing.T) {
	clock := time.Now()
	s, _ := newSignedFS(t, func() time.Time { return clock })
	multipartContract(t, s, func(d time.Duration) { clock = clock.Add(d) })

	// No leftovers: parts directories, temporary files.
	var left []string
	_ = filepath.Walk(s.root, func(p string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() && (strings.HasPrefix(info.Name(), ".put-") || strings.HasPrefix(info.Name(), ".part-")) {
			left = append(left, p)
		}
		return nil
	})
	ents, _ := os.ReadDir(s.mpRoot())
	if len(left) > 0 || len(ents) > 0 {
		t.Fatalf("leftovers: %v, %d multipart dirs", left, len(ents))
	}

	// The multipart directory is not part of the key space.
	ctx := context.Background()
	if err := s.Put(ctx, ".hum-multipart/x/key", 1, strings.NewReader("x")); !errors.Is(err, ErrBadKey) {
		t.Fatalf("put into the multipart dir = %v", err)
	}
}

func TestFSStoreMultipartNoSigning(t *testing.T) {
	s, err := NewFSStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	id, err := s.CreateMultipart(ctx, "staging/d_1/u_1")
	if err != nil {
		t.Fatal(err)
	}
	plan := PartPlan{Size: 10, PartSize: 10, Count: 1, Last: 10}
	if _, err := s.SignPart(ctx, "staging/d_1/u_1", id, plan, 1, 10, PartURLLifetime); !errors.Is(err, ErrSignUnsupported) {
		t.Fatalf("sign without config = %v", err)
	}
	if _, err := s.SignPart(ctx, "staging/d_1/u_1", "not-an-id", plan, 1, 10, PartURLLifetime); err == nil {
		t.Fatal("signed for a bad id")
	}
}

// A Complete that dies half way (crash after claiming the directory) is
// still found by ListMultipartUploads and removed by Abort.
func TestFSStoreMultipartStaleComplete(t *testing.T) {
	s, _ := newSignedFS(t, time.Now)
	ctx := context.Background()
	key := "staging/d_1/u_1"
	id, _ := s.CreateMultipart(ctx, key)
	dir := filepath.Join(s.mpRoot(), id)
	if err := os.Rename(dir, dir+fsCompleting+"crashed"); err != nil {
		t.Fatal(err)
	}
	p, err := s.ListMultipartUploads(ctx, "staging/", "", "")
	if err != nil || len(p.Uploads) != 1 || p.Uploads[0].ID != id {
		t.Fatalf("stale complete not listed: %+v, %v", p, err)
	}
	if err := s.AbortMultipart(ctx, key, id); err != nil {
		t.Fatal(err)
	}
	if ents, _ := os.ReadDir(s.mpRoot()); len(ents) != 0 {
		t.Fatalf("abort left %d entries", len(ents))
	}
}

func TestPlanParts(t *testing.T) {
	for _, c := range []struct {
		size, part int64
		count      int
		last       int64
		err        error
	}{
		{core.MaxUploadSize, 0, 0, 0, ErrBadParts}, // exactly 100 MB: single PUT
		{core.MaxUploadSize + 1, 0, 7, core.MaxUploadSize + 1 - 6*DefaultPartSize, nil},
		{MaxMultipartSize, 0, 128, DefaultPartSize, nil},
		{MaxMultipartSize + 1, 0, 0, 0, ErrTooLarge},
		{MaxMultipartSize, MinPartSize, 410, MaxMultipartSize - 409*MinPartSize, nil},
		{MaxMultipartSize, MinPartSize - 1, 0, 0, ErrBadParts},
		{MaxMultipartSize, MaxPartSize + 1, 0, 0, ErrBadParts},
	} {
		p, err := PlanParts(c.size, c.part)
		if c.err != nil {
			if !errors.Is(err, c.err) {
				t.Errorf("PlanParts(%d, %d) = %v, want %v", c.size, c.part, err, c.err)
			}
			continue
		}
		if err != nil || p.Count != c.count || p.Last != c.last {
			t.Errorf("PlanParts(%d, %d) = %+v, %v; want %d parts, last %d", c.size, c.part, p, err, c.count, c.last)
			continue
		}
		var total int64
		for n := 1; n <= p.Count; n++ {
			total += p.PartLen(n)
		}
		if total != c.size || p.PartLen(0) != 0 || p.PartLen(p.Count+1) != 0 {
			t.Errorf("parts of %+v add up to %d", p, total)
		}
	}
}

func TestCheckParts(t *testing.T) {
	plan := PartPlan{Size: 25, PartSize: 10, Count: 3, Last: 5}
	ok := []Part{{Number: 2, Size: 10, ETag: "b"}, {Number: 1, Size: 10, ETag: "a"}, {Number: 3, Size: 5, ETag: "c"}}
	done, err := CheckParts(plan, ok)
	if err != nil || len(done) != 3 || done[0] != (CompletedPart{Number: 1, ETag: "a"}) || done[2] != (CompletedPart{Number: 3, ETag: "c"}) {
		t.Fatalf("complete set = %+v, %v", done, err)
	}
	var pe *PartsError
	if _, err := CheckParts(plan, ok[1:2]); !errors.As(err, &pe) || fmt.Sprint(pe.Missing) != "[2 3]" {
		t.Fatalf("gaps = %v", err)
	}
	for name, parts := range map[string][]Part{
		"short middle part": {{Number: 1, Size: 10}, {Number: 2, Size: 9}, {Number: 3, Size: 5}},
		"long last part":    {{Number: 1, Size: 10}, {Number: 2, Size: 10}, {Number: 3, Size: 6}},
		"beyond the plan":   {{Number: 1, Size: 10}, {Number: 2, Size: 10}, {Number: 3, Size: 5}, {Number: 4, Size: 1}},
		"part zero":         {{Number: 0, Size: 10}, {Number: 1, Size: 10}, {Number: 2, Size: 10}, {Number: 3, Size: 5}},
		"listed twice":      {{Number: 1, Size: 10}, {Number: 1, Size: 10}, {Number: 2, Size: 10}, {Number: 3, Size: 5}},
	} {
		if _, err := CheckParts(plan, parts); !errors.Is(err, ErrBadParts) {
			t.Errorf("%s = %v, want ErrBadParts", name, err)
		}
	}
	if err := FinishMultipart(context.Background(), nil, "k", "id", PartPlan{Size: MaxMultipartSize + 1, Count: 1}); !errors.Is(err, ErrBadParts) {
		t.Fatalf("oversized plan = %v", err)
	}
}

func TestLevelStagingKey(t *testing.T) {
	k := LevelStagingKey(3, "d_1", "u_1")
	if k != "staging/l3/d_1/u_1" || !IsStagingKey(k) {
		t.Fatalf("key = %s", k)
	}
	if l, ok := StagingLevel(k); !ok || l != 3 {
		t.Fatalf("level = %d %v", l, ok)
	}
	for _, k := range []string{StagingKey("d_1", "u_1"), "staging/l/d/u", "staging/l03/d/u", "staging/lx/d/u", "staging/l3", "blobs/l3/aa/bb/x"} {
		if _, ok := StagingLevel(k); ok {
			t.Errorf("StagingLevel(%q) ok", k)
		}
	}
	if IsStagingKey("blobs/l1/aa/bb/x") || IsStagingKey("staging/../x") {
		t.Fatal("IsStagingKey too loose")
	}
}

// failingGetter serves the first n bytes of an object and then fails, like
// a connection dropped mid-read; it passes Delete through.
type failingGetter struct {
	*FSStore
	n int64
}

func (g failingGetter) Get(ctx context.Context, key string) (io.ReadCloser, error) {
	rc, err := g.FSStore.Get(ctx, key)
	if err != nil {
		return nil, err
	}
	return struct {
		io.Reader
		io.Closer
	}{io.MultiReader(io.LimitReader(rc, g.n), errReader{}), rc}, nil
}

type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, errors.New("connection reset") }

func TestVerifyStaged(t *testing.T) {
	ctx := context.Background()
	s, err := NewFSStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	content := []byte("line one\nline two\n")
	put := func(key string, b []byte) {
		t.Helper()
		if err := s.Put(ctx, key, int64(len(b)), bytes.NewReader(b)); err != nil {
			t.Fatal(err)
		}
	}
	gone := func(key string) bool {
		ok, err := s.Exists(ctx, key)
		if err != nil {
			t.Fatal(err)
		}
		return !ok
	}
	size := int64(len(content))

	put("staging/d/ok", content)
	v, err := VerifyStaged(ctx, s, "staging/d/ok", size, sum256(content))
	if err != nil || !v.IsText || v.LineCount != 2 || v.Size != size || v.SHA256 != sum256(content) {
		t.Fatalf("good object = %+v, %v", v, err)
	}

	var ce *ContentError
	put("staging/d/hash", content)
	_, err = VerifyStaged(ctx, s, "staging/d/hash", size, sum256([]byte("something else")))
	if !errors.As(err, &ce) || ce.Reason != "hash_mismatch" || ce.Actual != sum256(content) || !errors.Is(err, ErrContentMismatch) {
		t.Fatalf("wrong hash = %v", err)
	}
	if !gone("staging/d/hash") {
		t.Fatal("object with the wrong hash kept")
	}

	put("staging/d/short", content[:5])
	_, err = VerifyStaged(ctx, s, "staging/d/short", size, sum256(content))
	if !errors.As(err, &ce) || ce.Reason != "too_short" || ce.Read != 5 {
		t.Fatalf("truncated = %v", err)
	}
	if !gone("staging/d/short") {
		t.Fatal("truncated object kept")
	}

	put("staging/d/long", append(append([]byte(nil), content...), 'x'))
	_, err = VerifyStaged(ctx, s, "staging/d/long", size, sum256(content))
	if !errors.As(err, &ce) || ce.Reason != "too_long" {
		t.Fatalf("too long = %v", err)
	}
	if !gone("staging/d/long") {
		t.Fatal("oversized object kept")
	}

	// A read failure is not a content mismatch: the object stays for a
	// retry, and the upload stays in state 2.
	put("staging/d/flaky", content)
	_, err = VerifyStaged(ctx, failingGetter{s, 4}, "staging/d/flaky", size, sum256(content))
	if err == nil || errors.Is(err, ErrContentMismatch) {
		t.Fatalf("read failure = %v", err)
	}
	if gone("staging/d/flaky") {
		t.Fatal("object deleted after a read failure")
	}
	if _, err := VerifyStaged(ctx, s, "staging/d/missing", size, sum256(content)); !errors.Is(err, ErrNotFound) || errors.Is(err, ErrContentMismatch) {
		t.Fatalf("missing object = %v", err)
	}
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := VerifyStaged(cctx, s, "staging/d/flaky", size, sum256(content)); err == nil || errors.Is(err, ErrContentMismatch) {
		t.Fatalf("cancelled = %v", err)
	}

	// Binary: a NUL in the first 8000 bytes; one after does not count.
	bin := make([]byte, 9000)
	bin[100] = 0
	for i := range bin {
		if i != 100 {
			bin[i] = 'a'
		}
	}
	put("staging/d/bin", bin)
	if v, err := VerifyStaged(ctx, s, "staging/d/bin", int64(len(bin)), sum256(bin)); err != nil || v.IsText {
		t.Fatalf("binary = %+v, %v", v, err)
	}
	bin[100], bin[8500] = 'a', 0
	put("staging/d/late-nul", bin)
	if v, err := VerifyStaged(ctx, s, "staging/d/late-nul", int64(len(bin)), sum256(bin)); err != nil || !v.IsText {
		t.Fatalf("NUL after 8000 bytes = %+v, %v", v, err)
	}
	put("staging/d/empty", nil)
	if v, err := VerifyStaged(ctx, s, "staging/d/empty", 0, sum256(nil)); err != nil || v.Size != 0 || !v.IsText {
		t.Fatalf("empty = %+v, %v", v, err)
	}
}

// An object far larger than declared is rejected after reading just past
// the declaration, not after reading all of it.
func TestVerifyStagedStopsEarly(t *testing.T) {
	g := &streamGetter{size: 1 << 40}
	_, err := VerifyStaged(context.Background(), g, "staging/d/huge", 1<<20, core.Hash{})
	var ce *ContentError
	if !errors.As(err, &ce) || ce.Reason != "too_long" {
		t.Fatalf("huge = %v", err)
	}
	if g.read > 1<<20+verifyBuffer {
		t.Fatalf("read %d bytes of a 1 TiB object declared as 1 MiB", g.read)
	}
}

func TestReaper(t *testing.T) {
	ctx := context.Background()
	s, _ := newSignedFS(t, time.Now)
	f, srv := newFakeS3(t)
	clock := time.Now()
	f.now = func() time.Time { return clock }
	s3 := newFakeS3Store(t, f, srv)
	s3.now = f.now
	for name, st := range map[string]mpStore{"fs": s, "s3": s3} {
		t.Run(name, func(t *testing.T) { reaperContract(t, st) })
	}

	if _, err := (&Reaper{Store: s, TTL: time.Minute, Live: notLive}).Run(ctx); err == nil {
		t.Fatal("TTL shorter than a part URL accepted")
	}
	if _, err := (&Reaper{Store: s, TTL: time.Hour, Live: notLive, Prefix: "blobs/"}).Run(ctx); !errors.Is(err, ErrBadKey) {
		t.Fatalf("reaper outside staging = %v", err)
	}
}

func notLive(context.Context, string) (bool, error) { return false, nil }

// Without Live the Reaper refuses to run, and touches nothing: on S3 a
// completed object carries its upload's initiation time, so by age alone a
// slow upload just completed (or one waiting for VerifyStaged) is already
// "old" and would be deleted.
func TestReaperRequiresLive(t *testing.T) {
	ctx := context.Background()
	f, srv := newFakeS3(t)
	clock := time.Now()
	f.now = func() time.Time { return clock }
	s3 := newFakeS3Store(t, f, srv)
	s3.now = f.now
	fsst, _ := newSignedFS(t, time.Now)
	for name, st := range map[string]mpStore{"fs": fsst, "s3": s3} {
		t.Run(name, func(t *testing.T) {
			key := "staging/d_nolive/u_done"
			if err := st.Put(ctx, key, 1, strings.NewReader("x")); err != nil {
				t.Fatal(err)
			}
			open := "staging/d_nolive/u_open"
			id, err := st.CreateMultipart(ctx, open)
			if err != nil {
				t.Fatal(err)
			}
			r := &Reaper{Store: st, TTL: time.Hour, Now: func() time.Time { return time.Now().Add(48 * time.Hour) }}
			stats, err := r.Run(ctx)
			if err == nil || !strings.Contains(err.Error(), "Live") {
				t.Fatalf("run without Live = %+v, %v; want an error", stats, err)
			}
			if stats.Aborted+stats.Deleted != 0 {
				t.Fatalf("run without Live touched %+v", stats)
			}
			if ok, _ := st.Exists(ctx, key); !ok {
				t.Fatal("object deleted by a reaper without Live")
			}
			if _, err := st.ListParts(ctx, open, id, 0); err != nil {
				t.Fatalf("upload aborted by a reaper without Live: %v", err)
			}
		})
	}
}

func reaperContract(t *testing.T, st mpStore) {
	ctx := context.Background()
	mustPut := func(key string) {
		t.Helper()
		if err := st.Put(ctx, key, 1, strings.NewReader("x")); err != nil {
			t.Fatal(err)
		}
	}
	oldID, _ := st.CreateMultipart(ctx, "staging/d_r/u_open")
	liveID, _ := st.CreateMultipart(ctx, "staging/d_r/u_live")
	mustPut("staging/d_r/u_failed")
	mustPut("staging/d_r/u_verified")
	mustPut("staging/d_r2/u_a")
	mustPut("staging/d_r2/u_b")
	mustPut("blobs/l1/aa/bb/aabbcc")

	live := map[string]bool{"staging/d_r/u_live": true, "staging/d_r/u_verified": true}
	isLive := func(_ context.Context, k string) (bool, error) { return live[k], nil }

	// Nothing is old yet.
	r := &Reaper{Store: st, TTL: 24 * time.Hour, Live: isLive}
	if stats, err := r.Run(ctx); err != nil || stats.Aborted+stats.Deleted+stats.Kept != 0 {
		t.Fatalf("fresh run = %+v, %v", stats, err)
	}

	// A day later: a limit of 2 stops early, the next run finishes.
	r.Now = func() time.Time { return time.Now().Add(25 * time.Hour) }
	r.Limit = 2
	s1, err := r.Run(ctx)
	if err != nil || s1.Aborted+s1.Deleted != 2 {
		t.Fatalf("limited run = %+v, %v", s1, err)
	}
	r.Limit = 0
	s2, err := r.Run(ctx)
	if err != nil || len(s2.Errors) != 0 {
		t.Fatalf("second run = %+v, %v", s2, err)
	}
	if s1.Aborted+s2.Aborted != 1 || s1.Deleted+s2.Deleted != 3 {
		t.Fatalf("runs = %+v then %+v; want 1 abort, 3 deletes", s1, s2)
	}
	if _, err := st.ListParts(ctx, "staging/d_r/u_open", oldID, 0); !errors.Is(err, ErrNoSuchUpload) {
		t.Fatalf("old upload not aborted: %v", err)
	}
	if _, err := st.ListParts(ctx, "staging/d_r/u_live", liveID, 0); err != nil {
		t.Fatalf("live upload aborted: %v", err)
	}
	for k, want := range map[string]bool{
		"staging/d_r/u_failed": false, "staging/d_r/u_verified": true,
		"staging/d_r2/u_a": false, "staging/d_r2/u_b": false, "blobs/l1/aa/bb/aabbcc": true,
	} {
		if ok, _ := st.Exists(ctx, k); ok != want {
			t.Errorf("%s exists = %v, want %v", k, ok, want)
		}
	}

	// A failing Live check keeps the key and is reported.
	mustPut("staging/d_r/u_unsure")
	r.Live = func(context.Context, string) (bool, error) { return false, errors.New("db down") }
	s3, err := r.Run(ctx)
	if err != nil || len(s3.Errors) == 0 || s3.Deleted != 0 || s3.Aborted != 0 {
		t.Fatalf("run with failing Live = %+v, %v", s3, err)
	}
	if ok, _ := st.Exists(ctx, "staging/d_r/u_unsure"); !ok {
		t.Fatal("deleted although Live failed")
	}
	_ = st.AbortMultipart(ctx, "staging/d_r/u_live", liveID)
}
