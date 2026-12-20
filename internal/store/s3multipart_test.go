package store

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"
)

type fakeUpload struct {
	key       string
	initiated time.Time
	parts     map[int]fakePart
}

type fakePart struct {
	data     []byte
	etag     string
	modified time.Time
}

// serveMultipart answers the multipart and list calls of the fake; false
// means "not a multipart request". f.mu is held.
func (f *fakeS3) serveMultipart(w http.ResponseWriter, r *http.Request, key string) bool {
	q := r.URL.Query()
	_, isUploads := q["uploads"]
	id := q.Get("uploadId")
	switch {
	case key == "" && r.Method == http.MethodGet && isUploads:
		f.listUploads(w, q.Get("prefix"), q.Get("key-marker"), q.Get("upload-id-marker"))
	case key == "" && r.Method == http.MethodGet && q.Get("list-type") == "2":
		f.listObjects(w, q.Get("prefix"), q.Get("start-after"))
	case key != "" && r.Method == http.MethodPost && isUploads:
		f.nextID++
		id := fmt.Sprintf("fake-upload-%04d", f.nextID)
		f.uploads[id] = &fakeUpload{key: key, initiated: f.now(), parts: map[int]fakePart{}}
		fmt.Fprintf(w, `<InitiateMultipartUploadResult><Bucket>%s</Bucket><Key>%s</Key><UploadId>%s</UploadId></InitiateMultipartUploadResult>`, f.bucket, key, id)
	case key != "" && id != "":
		u, ok := f.uploads[id]
		if !ok || u.key != key {
			f.fail(w, 404, "NoSuchUpload")
			return true
		}
		switch r.Method {
		case http.MethodPut:
			n, err := strconv.Atoi(q.Get("partNumber"))
			if err != nil || n < 1 || n > MaxParts {
				f.fail(w, 400, "InvalidArgument")
				return true
			}
			b, err := io.ReadAll(r.Body)
			if err != nil || int64(len(b)) != r.ContentLength {
				f.fail(w, 400, "IncompleteBody")
				return true
			}
			sum := md5.Sum(b)
			p := fakePart{data: b, etag: `"` + hex.EncodeToString(sum[:]) + `"`, modified: f.now()}
			u.parts[n] = p
			w.Header().Set("ETag", p.etag)
		case http.MethodGet:
			marker, _ := strconv.Atoi(q.Get("part-number-marker"))
			max, _ := strconv.Atoi(q.Get("max-parts"))
			if max <= 0 || max > 1000 {
				max = 1000
			}
			var nums []int
			for n := range u.parts {
				if n > marker {
					nums = append(nums, n)
				}
			}
			sort.Ints(nums)
			trunc := len(nums) > max
			if trunc {
				nums = nums[:max]
			}
			var b strings.Builder
			fmt.Fprintf(&b, `<ListPartsResult><IsTruncated>%t</IsTruncated>`, trunc)
			if len(nums) > 0 {
				fmt.Fprintf(&b, `<NextPartNumberMarker>%d</NextPartNumberMarker>`, nums[len(nums)-1])
			}
			for _, n := range nums {
				p := u.parts[n]
				fmt.Fprintf(&b, `<Part><PartNumber>%d</PartNumber><LastModified>%s</LastModified><ETag>&quot;%s&quot;</ETag><Size>%d</Size></Part>`,
					n, p.modified.UTC().Format(time.RFC3339Nano), strings.Trim(p.etag, `"`), len(p.data))
			}
			b.WriteString(`</ListPartsResult>`)
			fmt.Fprint(w, b.String())
		case http.MethodPost:
			var x struct {
				Parts []struct {
					PartNumber int    `xml:"PartNumber"`
					ETag       string `xml:"ETag"`
				} `xml:"Part"`
			}
			body, _ := io.ReadAll(r.Body)
			if err := xml.Unmarshal(body, &x); err != nil || len(x.Parts) == 0 {
				f.fail(w, 400, "MalformedXML")
				return true
			}
			var out []byte
			for i, cp := range x.Parts {
				p, ok := u.parts[cp.PartNumber]
				if !ok || p.etag != cp.ETag {
					f.fail(w, 400, "InvalidPart")
					return true
				}
				if i > 0 && cp.PartNumber <= x.Parts[i-1].PartNumber {
					f.fail(w, 400, "InvalidPartOrder")
					return true
				}
				if f.minPart > 0 && i < len(x.Parts)-1 && len(p.data) < f.minPart {
					f.fail(w, 400, "EntityTooSmall")
					return true
				}
				out = append(out, p.data...)
			}
			f.objects[key] = out
			f.modified[key] = f.now()
			delete(f.uploads, id)
			fmt.Fprintf(w, `<CompleteMultipartUploadResult><Key>%s</Key><ETag>"x-%d"</ETag></CompleteMultipartUploadResult>`, key, len(x.Parts))
		case http.MethodDelete:
			delete(f.uploads, id)
			w.WriteHeader(204)
		default:
			f.fail(w, 405, "MethodNotAllowed")
		}
	default:
		return false
	}
	return true
}

func (f *fakeS3) listUploads(w http.ResponseWriter, prefix, km, im string) {
	type row struct{ key, id string }
	var rows []row
	for id, u := range f.uploads {
		if strings.HasPrefix(u.key, prefix) && (km == "" || u.key > km || (u.key == km && id > im)) {
			rows = append(rows, row{u.key, id})
		}
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].key != rows[j].key {
			return rows[i].key < rows[j].key
		}
		return rows[i].id < rows[j].id
	})
	const max = 2 // small pages so paging is exercised
	trunc := len(rows) > max
	if trunc {
		rows = rows[:max]
	}
	var b strings.Builder
	fmt.Fprintf(&b, `<ListMultipartUploadsResult><IsTruncated>%t</IsTruncated>`, trunc)
	if trunc {
		fmt.Fprintf(&b, `<NextKeyMarker>%s</NextKeyMarker><NextUploadIdMarker>%s</NextUploadIdMarker>`, rows[len(rows)-1].key, rows[len(rows)-1].id)
	}
	for _, r := range rows {
		fmt.Fprintf(&b, `<Upload><Key>%s</Key><UploadId>%s</UploadId><Initiated>%s</Initiated></Upload>`,
			r.key, r.id, f.uploads[r.id].initiated.UTC().Format(time.RFC3339Nano))
	}
	b.WriteString(`</ListMultipartUploadsResult>`)
	fmt.Fprint(w, b.String())
}

func (f *fakeS3) listObjects(w http.ResponseWriter, prefix, after string) {
	var keys []string
	for k := range f.objects {
		if strings.HasPrefix(k, prefix) && k > after {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	const max = 2
	trunc := len(keys) > max
	if trunc {
		keys = keys[:max]
	}
	var b strings.Builder
	fmt.Fprintf(&b, `<ListBucketResult><IsTruncated>%t</IsTruncated>`, trunc)
	for _, k := range keys {
		fmt.Fprintf(&b, `<Contents><Key>%s</Key><Size>%d</Size><LastModified>%s</LastModified></Contents>`,
			k, len(f.objects[k]), f.modified[k].UTC().Format(time.RFC3339Nano))
	}
	b.WriteString(`</ListBucketResult>`)
	fmt.Fprint(w, b.String())
}

func TestS3StoreMultipartFake(t *testing.T) {
	f, srv := newFakeS3(t)
	s := newFakeS3Store(t, f, srv)
	clock := time.Now()
	f.now = func() time.Time { return clock }
	s.now = f.now
	multipartContract(t, s, func(d time.Duration) { clock = clock.Add(d) })
}

func TestS3StoreMultipartQuirks(t *testing.T) {
	ctx := context.Background()
	f, srv := newFakeS3(t)
	s := newFakeS3Store(t, f, srv)

	// Real S3 refuses non-last parts under 5 MiB; that is a bad part list,
	// not a transient failure.
	f.minPart = 4
	key := "staging/d_q/u_small"
	small := PartPlan{Size: 3, PartSize: 2, Count: 2, Last: 1}
	id, err := s.CreateMultipart(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	for n, body := range []string{"ab", "c"} {
		if st := putPart(t, mustSign(t, s, key, id, small, n+1, int64(len(body))), strings.NewReader(body)); st != 200 {
			t.Fatalf("part %d = %d", n+1, st)
		}
	}
	err = FinishMultipart(ctx, s, key, id, small)
	if !errors.Is(err, ErrBadParts) {
		t.Fatalf("EntityTooSmall = %v, want ErrBadParts", err)
	}

	// The part URL is on PublicEndpoint and signs content-length.
	pub, err := NewS3Store(S3Config{Endpoint: "http://minio:9000", PublicEndpoint: "https://files.example.test",
		Bucket: "b", AccessKeyID: "a", SecretKey: "s"})
	if err != nil {
		t.Fatal(err)
	}
	three := PartPlan{Size: 2*MinPartSize + 1234, PartSize: MinPartSize, Count: 3, Last: 1234}
	sp, err := pub.SignPart(ctx, "staging/d_1/u_1", "up1", three, 3, 1234, PartURLLifetime)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(sp.URL, "https://files.example.test/b/staging/d_1/u_1?") ||
		!strings.Contains(sp.URL, "partNumber=3") || !strings.Contains(sp.URL, "uploadId=up1") ||
		!strings.Contains(sp.URL, "X-Amz-SignedHeaders=content-length%3Bhost") ||
		!strings.Contains(sp.URL, "X-Amz-Expires=300") || sp.Header.Get("Content-Length") != "1234" {
		t.Fatalf("signed part = %+v", sp)
	}
	if _, err := pub.SignPart(ctx, "staging/d_1/u_1", "up1", three, 0, MinPartSize, PartURLLifetime); !errors.Is(err, ErrBadParts) {
		t.Fatalf("part 0 = %v", err)
	}
	if _, err := pub.SignPart(ctx, "staging/d_1/u_1", "up1", three, 4, 1, PartURLLifetime); !errors.Is(err, ErrBadParts) {
		t.Fatalf("part beyond the plan = %v", err)
	}
	// An hour asked for is signed as PartURLLifetime (X-Amz-Expires=300).
	long, err := pub.SignPart(ctx, "staging/d_1/u_1", "up1", three, 3, 1234, time.Hour)
	if err != nil || !strings.Contains(long.URL, "X-Amz-Expires=300") || !long.Expires.Equal(sp.Expires) {
		t.Fatalf("1 h ttl = %+v, %v", long, err)
	}
	// The largest plan PlanParts makes (2 GiB) signs; one byte more does not.
	big, err := PlanParts(MaxMultipartSize, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pub.SignPart(ctx, "staging/d_1/u_1", "up1", big, big.Count, big.Last, PartURLLifetime); err != nil {
		t.Fatalf("last part of a 2 GiB plan = %v", err)
	}
	big.Size, big.Last = big.Size+1, 1
	big.Count++
	if _, err := pub.SignPart(ctx, "staging/d_1/u_1", "up1", big, 1, big.PartSize, PartURLLifetime); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("plan of 2 GiB + 1 = %v", err)
	}
	if _, err := pub.SignPart(ctx, "blobs/l1/aa/bb/aabb", "up1", three, 3, 1234, PartURLLifetime); !errors.Is(err, ErrBadKey) {
		t.Fatalf("sign outside staging = %v", err)
	}

	// Complete answering 200 with an <Error> body is a failure.
	if err := decodeXML(&http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(
		[]byte(`<Error><Code>InternalError</Code><Message>x</Message></Error>`)))}, &struct{}{}, "COMPLETE", "k"); err == nil {
		t.Fatal("error in a 200 answer was ignored")
	}
}

// TestS3StoreMultipartLive runs one real multipart upload (a 5 MiB part and
// a 1 byte part, the smallest S3 accepts) against the server named by the
// same HUM_TEST_S3_* variables as TestS3StoreLive, then a reaper pass over
// its own prefix. Proposal 8: check the deployment's S3-compatible store
// before turning multipart on.
func TestS3StoreMultipartLive(t *testing.T) {
	endpoint := os.Getenv("HUM_TEST_S3_ENDPOINT")
	if endpoint == "" {
		t.Skip("HUM_TEST_S3_ENDPOINT not set")
	}
	ctx := context.Background()
	s, err := NewS3Store(S3Config{
		Endpoint:    endpoint,
		Region:      os.Getenv("HUM_TEST_S3_REGION"),
		Bucket:      os.Getenv("HUM_TEST_S3_BUCKET"),
		AccessKeyID: os.Getenv("HUM_TEST_S3_ACCESS_KEY"),
		SecretKey:   os.Getenv("HUM_TEST_S3_SECRET_KEY"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.EnsureBucket(ctx); err != nil {
		t.Fatal(err)
	}
	prefix := fmt.Sprintf("staging/d_live%d/", time.Now().UnixNano())
	key := prefix + "u_1"
	plan := PartPlan{Size: MinPartSize + 1, PartSize: MinPartSize, Count: 2, Last: 1}
	id, err := s.CreateMultipart(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	var off int64
	for n := 1; n <= plan.Count; n++ {
		ln := plan.PartLen(n)
		if st := putPart(t, mustSign(t, s, key, id, plan, n, ln), &patternReader{off: off, n: ln}); st != 200 {
			t.Fatalf("part %d = %d", n, st)
		}
		off += ln
	}
	// A part URL refuses another length (content-length is signed).
	if st := putPartLen(t, mustSign(t, s, key, id, plan, 2, 1), strings.NewReader("ab"), 2); st/100 == 2 {
		t.Fatalf("part of the wrong length accepted: %d", st)
	}
	if err := FinishMultipart(ctx, s, key, id, plan); err != nil {
		t.Fatal(err)
	}
	if v, err := VerifyStaged(ctx, s, key, plan.Size, patternSum(plan.Size)); err != nil || v.Size != plan.Size {
		t.Fatalf("verify = %+v, %v", v, err)
	}
	id2, err := s.CreateMultipart(ctx, prefix+"u_2")
	if err != nil {
		t.Fatal(err)
	}
	r := &Reaper{Store: s, TTL: time.Hour, Prefix: prefix, Live: notLive, Now: func() time.Time { return time.Now().Add(2 * time.Hour) }}
	stats, err := r.Run(ctx)
	if err != nil || stats.Aborted != 1 || stats.Deleted != 1 {
		t.Fatalf("reaper = %+v, %v", stats, err)
	}
	if _, err := s.ListParts(ctx, prefix+"u_2", id2, 0); !errors.Is(err, ErrNoSuchUpload) {
		t.Fatalf("list parts after reap = %v", err)
	}
}
