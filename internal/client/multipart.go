package client

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/airingursb/hum/internal/apierr"
)

// Multipart uploads (7.3 step 2, #85, DECISIONS D46): content over
// MaxUploadSize, up to MaxMultipartSize, goes from the client straight to
// object storage in parts, over short-lived URLs humd signs. UploadFile
// uses them on its own; the calls below are the five endpoints as they
// are.

// MaxMultipartSize is the largest content one multipart upload may carry
// (openapi UploadStartRequest.size: 2 GiB).
const MaxMultipartSize int64 = 2 << 30

// DefaultUploadConcurrency is how many parts UploadFile sends at once.
const DefaultUploadConcurrency = 4

// MaxSignParts is the most parts one sign call may name (openapi
// UploadSignRequest maxItems).
const MaxSignParts = 100

const (
	// signBatch is how many parts are signed at once. Small enough that a
	// slow link still sends a batch before its URLs run out (5 minutes),
	// large enough to keep the sign calls, each a write for the rate
	// limit, few: 128 parts of a 2 GiB file take 4.
	signBatch = 32
	// partURLMargin: a URL this close to expires_at is signed again
	// rather than sent, so a part does not start just before it runs out.
	partURLMargin = 10 * time.Second
	// maxPartResigns is how often one part may need a new URL in a row
	// (it ran out, or storage answered 403) before the upload gives up.
	maxPartResigns = 5
	// maxCompleteRounds is how often complete may answer BLOB_MISSING
	// with parts to send again.
	maxCompleteRounds = 3
	// maxVerifyWait is how long UploadFile waits for humd to read the
	// joined content back (2 GiB takes tens of seconds) before it gives up
	// waiting; the upload itself stays and may still become verified.
	maxVerifyWait = 15 * time.Minute
)

// SignedPart is one signed part URL (openapi SignedPart): send one PUT of
// exactly that part's bytes to URL with every header in Headers.
type SignedPart struct {
	Part      int               `json:"part"`
	Method    string            `json:"method"`
	URL       string            `json:"url"`
	Headers   map[string]string `json:"headers"`
	ExpiresAt time.Time         `json:"expires_at"`
}

// UploadProgress is what Client.Progress receives while UploadFile sends
// a multipart upload.
type UploadProgress struct {
	Path string
	// Phase is "sending" while parts go up (Sent of Total bytes),
	// "verifying" while humd reads the joined content back, and "done".
	Phase       string
	Sent, Total int64
	Parts       int // parts sent so far
	PartCount   int
}

// StartUpload starts a multipart upload of size bytes for path
// (POST /drafts/{id}/uploads:start). The answer is the upload in state
// receiving with its part plan, or, when the draft already has the content
// verified, that upload in state verified (HTTP 200).
func (c *Client) StartUpload(ctx context.Context, draftID, path, blob string, size int64, idemKey string) (*Upload, error) {
	var out Upload
	res, err := c.do(ctx, call{method: http.MethodPost, path: "/drafts/" + url.PathEscape(draftID) + "/uploads:start",
		body: map[string]any{"path": path, "sha256": blob, "size": size}, idemKey: c.idemKey(idemKey)}, &out)
	if err != nil {
		return nil, err
	}
	out.Raw = res.body
	return &out, nil
}

// SignUploadParts signs PUT URLs for parts of a multipart upload
// (POST /drafts/{id}/uploads/{upload}/sign, a read-only POST), at most
// MaxSignParts at a time.
func (c *Client) SignUploadParts(ctx context.Context, draftID, uploadID string, parts []int) ([]SignedPart, error) {
	var out struct {
		Parts []SignedPart `json:"parts"`
	}
	_, err := c.do(ctx, call{method: http.MethodPost, path: uploadPath(draftID, uploadID) + "/sign",
		body: map[string]any{"parts": parts}, want: http.StatusOK}, &out)
	if err != nil {
		return nil, err
	}
	return out.Parts, nil
}

// CompleteUpload asks humd to join the parts it holds
// (POST /drafts/{id}/uploads/{upload}/complete, 202); humd then verifies
// the content in the background: poll GetUpload. Parts still missing are
// BLOB_MISSING with missing_parts; that answer is kept for the key, so
// complete again with another key once they are sent.
func (c *Client) CompleteUpload(ctx context.Context, draftID, uploadID, idemKey string) (*Upload, error) {
	var out Upload
	res, err := c.do(ctx, call{method: http.MethodPost, path: uploadPath(draftID, uploadID) + "/complete",
		body: map[string]any{}, idemKey: c.idemKey(idemKey), want: http.StatusAccepted}, &out)
	if err != nil {
		return nil, err
	}
	out.Raw = res.body
	return &out, nil
}

// GetUpload returns one upload of the draft (GET /drafts/{id}/uploads/{upload}).
func (c *Client) GetUpload(ctx context.Context, draftID, uploadID string) (*Upload, error) {
	var out Upload
	res, err := c.do(ctx, call{method: http.MethodGet, path: uploadPath(draftID, uploadID), want: http.StatusOK}, &out)
	if err != nil {
		return nil, err
	}
	out.Raw = res.body
	return &out, nil
}

// AbortUpload gives a multipart upload up (DELETE /drafts/{id}/uploads/{upload}).
func (c *Client) AbortUpload(ctx context.Context, draftID, uploadID, idemKey string) error {
	_, err := c.do(ctx, call{method: http.MethodDelete, path: uploadPath(draftID, uploadID),
		idemKey: c.idemKey(idemKey), want: http.StatusNoContent}, nil)
	return err
}

func uploadPath(draftID, uploadID string) string {
	return "/drafts/" + url.PathEscape(draftID) + "/uploads/" + url.PathEscape(uploadID)
}

// derivedKey makes the Idempotency-Key of one step of a multipart upload
// from the key of its start, so every step of one upload has its own key
// and the same start key always gives the same ones.
func derivedKey(step, key string) string {
	sum := sha256.Sum256([]byte("hum " + step + "\n" + key))
	return step + "-" + hex.EncodeToString(sum[:16])
}

// partPlan is how the server cut the file (Upload.part_size, part_count).
type partPlan struct {
	size, partSize int64
	count          int
}

func (p partPlan) off(n int) int64 { return int64(n-1) * p.partSize }

func (p partPlan) len(n int) int64 {
	if n == p.count {
		return p.size - p.off(n)
	}
	return p.partSize
}

func planOf(u *Upload, size int64) (partPlan, error) {
	p := partPlan{size: size, partSize: u.PartSize, count: u.PartCount}
	if u.Size != size || p.partSize <= 0 || p.count < 1 || p.count > 10000 ||
		int64(p.count) != (size+p.partSize-1)/p.partSize {
		return p, &Error{Code: apierr.Internal, Local: true,
			Message: fmt.Sprintf("server sent an unusable part plan for upload %s: %d bytes in %d parts of %d", u.UploadID, u.Size, u.PartCount, u.PartSize)}
	}
	return p, nil
}

// multipart is one UploadFile of content over MaxUploadSize.
type multipart struct {
	c       *Client
	draftID string
	path    string
	r       io.ReaderAt
	up      *FileUpload

	uploadID string // of the current try

	mu   sync.Mutex
	sent int64
	done int
}

// uploadMultipart sends up's content as a multipart upload and waits until
// humd verified it: start, sign in batches, PUT the parts (several at
// once, each read straight from r), sign again what ran out, complete,
// send again what complete says is missing, then poll. A failed read-back
// starts over once, unless the content changed meanwhile. On failure the
// upload is given up (DELETE), except while it is being verified.
func (c *Client) uploadMultipart(ctx context.Context, draftID, path string, r io.ReaderAt, up *FileUpload) error {
	m := &multipart{c: c, draftID: draftID, path: path, r: r, up: up}
	key := c.idemKey("")
	for restart := 0; ; restart++ {
		err := m.once(ctx, key)
		var again *voidUpload
		if !errors.As(err, &again) {
			return err
		}
		if !again.mismatch {
			return again.err
		}
		if changedSince(r, up.Size, up.SHA256) {
			return &Error{Code: apierr.InvalidArgument, Local: true,
				Message: "the content changed while it was being uploaded; run the command again"}
		}
		if restart >= 1 {
			return again.err
		}
		c.logf("hum: upload %s of %s failed its read-back (%s); uploading it once more", again.uploadID, path, again.reason)
		key = RetryKey(key)
	}
}

// voidUpload is an upload humd voided; mismatch is true when its read-back
// found other content than declared, which a second upload may fix.
type voidUpload struct {
	uploadID, reason string
	mismatch         bool
	err              *Error
}

func (v *voidUpload) Error() string { return v.err.Error() }

// once runs one upload under the start key key.
func (m *multipart) once(ctx context.Context, key string) error {
	c, up := m.c, m.up
	st, err := c.StartUpload(ctx, m.draftID, m.path, up.SHA256, up.Size, key)
	if err != nil {
		return err
	}
	if err := sameContent(st, up); err != nil {
		return err
	}
	if st.State == "verified" || st.State == "attached" {
		// The draft already had it (200): nothing to send.
		up.Upload = st
		return nil
	}
	m.uploadID = st.UploadID
	plan, err := planOf(st, up.Size)
	if err != nil {
		m.abort(ctx, st.UploadID, key)
		return err
	}
	m.sent, m.done = 0, 0
	m.progress("sending", plan.count)

	parts := make([]int, plan.count)
	for i := range parts {
		parts[i] = i + 1
	}
	completeKey := derivedKey("complete", key)
	for round := 1; ; round++ {
		if err := m.sendParts(ctx, st.UploadID, plan, parts); err != nil {
			m.abort(ctx, st.UploadID, key)
			return err
		}
		done, err := c.CompleteUpload(ctx, m.draftID, st.UploadID, completeKey)
		if err == nil {
			st = done
			break
		}
		missing, ok := missingParts(err, st.UploadID, plan.count)
		if !ok || round >= maxCompleteRounds {
			m.abort(ctx, st.UploadID, key)
			return err
		}
		c.logf("hum: complete %s: storage lacks parts %v; sending them again", st.UploadID, missing)
		m.mu.Lock()
		for _, n := range missing {
			m.sent -= plan.len(n)
			m.done--
		}
		m.mu.Unlock()
		// BLOB_MISSING is the stored answer of completeKey (D21): the
		// next complete needs its own key.
		parts, completeKey = missing, RetryKey(completeKey)
	}
	m.progress("verifying", plan.count)
	st, err = m.waitVerified(ctx, st)
	if err != nil {
		return err
	}
	up.Upload = st
	m.progress("done", plan.count)
	return nil
}

// sameContent checks that an upload humd answered with is of up's content.
func sameContent(st *Upload, up *FileUpload) error {
	if (st.SHA256 != "" && st.SHA256 != up.SHA256) || st.UploadID == "" {
		return &Error{Code: apierr.Internal, Local: true,
			Message: fmt.Sprintf("server answered upload %q of %s for an upload of %s", st.UploadID, st.SHA256, up.SHA256)}
	}
	return nil
}

func (m *multipart) progress(phase string, count int) {
	if m.c.Progress == nil {
		return
	}
	m.mu.Lock()
	p := UploadProgress{Path: m.path, Phase: phase, Sent: m.sent, Total: m.up.Size, Parts: m.done, PartCount: count}
	m.mu.Unlock()
	m.c.Progress(p)
}

// abort gives the upload up after a failure, also when ctx was cancelled
// (Ctrl-C); errors only go to the log, the server voids it after 24 hours
// anyway.
func (m *multipart) abort(ctx context.Context, uploadID, key string) {
	actx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	if err := m.c.AbortUpload(actx, m.draftID, uploadID, derivedKey("abort", key)); err != nil {
		m.c.logf("hum: give up upload %s: %v", uploadID, err)
	}
}

// missingParts returns the parts a BLOB_MISSING from complete names.
func missingParts(err error, uploadID string, count int) ([]int, bool) {
	ce, ok := AsError(err)
	if !ok || ce.Local || ce.Code != apierr.BlobMissing {
		return nil, false
	}
	var det struct {
		UploadID     string `json:"upload_id"`
		MissingParts []int  `json:"missing_parts"`
	}
	if json.Unmarshal(ce.Details, &det) != nil || len(det.MissingParts) == 0 || (det.UploadID != "" && det.UploadID != uploadID) {
		return nil, false
	}
	out := slices.Clone(det.MissingParts)
	slices.Sort(out)
	out = slices.Compact(out)
	if out[0] < 1 || out[len(out)-1] > count {
		return nil, false
	}
	return out, true
}

// partResult is how sending one part ended.
type partResult struct {
	n       int
	resign  bool // the URL ran out or storage refused it: sign again
	err     error
	why     string
	partLen int64
}

// sendParts sends the given parts: signed signBatch at a time, each batch
// spread over the client's concurrency. Parts whose URL ran out are signed
// again, up to maxPartResigns times in a row.
func (m *multipart) sendParts(ctx context.Context, uploadID string, plan partPlan, parts []int) error {
	c := m.c
	workers := c.UploadConcurrency
	if workers <= 0 {
		workers = DefaultUploadConcurrency
	}
	resigns := map[int]int{}
	queue := slices.Clone(parts)
	for len(queue) > 0 {
		batch := queue[:min(len(queue), signBatch, MaxSignParts)]
		queue = queue[len(batch):]
		signed, err := c.SignUploadParts(ctx, m.draftID, uploadID, batch)
		if err != nil {
			return err
		}
		byPart := make(map[int]SignedPart, len(signed))
		for _, sp := range signed {
			byPart[sp.Part] = sp
		}
		for _, n := range batch {
			if _, ok := byPart[n]; !ok {
				return &Error{Code: apierr.Internal, Local: true, Message: fmt.Sprintf("server signed no URL for part %d of upload %s", n, uploadID)}
			}
		}

		jobs := make(chan int)
		results := make(chan partResult)
		bctx, cancel := context.WithCancel(ctx)
		var wg sync.WaitGroup
		for range min(workers, len(batch)) {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for n := range jobs {
					results <- m.sendPart(bctx, byPart[n], plan, n)
				}
			}()
		}
		go func() {
			defer close(jobs)
			for _, n := range batch {
				select {
				case jobs <- n:
				case <-bctx.Done():
					return
				}
			}
		}()
		go func() { wg.Wait(); close(results) }()

		var first error
		var again []int
		for res := range results {
			switch {
			case res.err != nil:
				if first == nil {
					first = res.err
					cancel()
				}
			case res.resign:
				resigns[res.n]++
				if resigns[res.n] > maxPartResigns && first == nil {
					first = &Error{Code: apierr.Unavailable, Local: true, Retryable: true,
						Message: fmt.Sprintf("part %d of upload %s needed a new URL %d times in a row (%s); the link may be too slow for 5-minute URLs", res.n, uploadID, resigns[res.n], res.why)}
					cancel()
				}
				again = append(again, res.n)
			default:
				resigns[res.n] = 0
				m.mu.Lock()
				m.sent += res.partLen
				m.done++
				m.mu.Unlock()
				m.progress("sending", plan.count)
			}
		}
		cancel()
		if first != nil {
			return first
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		slices.Sort(again)
		queue = append(again, queue...)
	}
	return nil
}

// sendPart PUTs part n to its signed URL, retrying network errors, 5xx
// and 429 like do. It asks for a new URL (resign) when this one ran out or
// is about to, or storage answered 403, which is how S3 and humd's file
// store refuse an expired signature.
func (m *multipart) sendPart(ctx context.Context, sp SignedPart, plan partPlan, n int) partResult {
	c := m.c
	size := plan.len(n)
	res := partResult{n: n, partLen: size}
	maxRetries := max(c.MaxRetries, 0)
	for attempt := 1; ; attempt++ {
		if ctx.Err() != nil {
			res.err = ctx.Err()
			return res
		}
		if time.Until(sp.ExpiresAt) < partURLMargin {
			res.resign, res.why = true, "URL ran out"
			return res
		}
		status, retryAfter, err := c.putPart(ctx, sp, m.r, plan.off(n), size)
		switch {
		case err != nil && !err.Retryable:
			res.err = err
			return res
		case err == nil && status >= 200 && status < 300:
			return res
		case err == nil && status == http.StatusForbidden:
			res.resign, res.why = true, "storage answered 403"
			return res
		case err == nil && status != http.StatusTooManyRequests && status < 500:
			res.err = &Error{Status: status, Code: codeForStatus(status), Local: true,
				Message: fmt.Sprintf("storage refused part %d of upload %s with HTTP %d", n, m.uploadID, status)}
			return res
		}
		// A transport error, 429 or 5xx: retry the same URL.
		if attempt > maxRetries {
			if err != nil {
				res.err = err
			} else {
				res.err = &Error{Status: status, Code: codeForStatus(status), Local: true, Retryable: true,
					Message: fmt.Sprintf("storage answered HTTP %d to part %d %d times", status, n, attempt)}
			}
			return res
		}
		if changedSince(m.r, m.up.Size, m.up.SHA256) {
			res.err = &Error{Code: apierr.InvalidArgument, Local: true,
				Message: "the content changed while it was being uploaded; run the command again"}
			return res
		}
		wait := retryAfter
		if wait <= 0 {
			wait = c.backoff(attempt)
		}
		wait = min(wait, MaxRetryAfter)
		c.logf("hum: PUT part %d: %s; retry %d/%d in %s", n, partErrText(status, err), attempt, maxRetries, wait)
		if c.sleep(ctx, wait) != nil {
			res.err = ctx.Err()
			return res
		}
	}
}

func partErrText(status int, err *Error) string {
	if err != nil {
		return err.Message
	}
	return "HTTP " + strconv.Itoa(status)
}

// putPart sends one PUT of size bytes of r from off to a signed URL, with
// the URL's headers and no access key (the URL carries the signature).
// It returns the status, or a transport error (Retryable) or a local one.
func (c *Client) putPart(ctx context.Context, sp SignedPart, r io.ReaderAt, off, size int64) (int, time.Duration, *Error) {
	target, err := c.resolve(sp.URL)
	if err != nil {
		return 0, 0, &Error{Code: apierr.Internal, Local: true, Message: "bad part URL from server: " + err.Error()}
	}
	method := sp.Method
	if method == "" {
		method = http.MethodPut
	}
	req, err := http.NewRequestWithContext(ctx, method, target, io.NewSectionReader(r, off, size))
	if err != nil {
		return 0, 0, &Error{Code: apierr.Internal, Local: true, Message: err.Error()}
	}
	req.ContentLength = size
	req.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(io.NewSectionReader(r, off, size)), nil }
	for k, v := range sp.Headers {
		switch http.CanonicalHeaderKey(k) {
		case "Content-Length":
			if v != strconv.FormatInt(size, 10) {
				return 0, 0, &Error{Code: apierr.Internal, Local: true,
					Message: fmt.Sprintf("server signed part %d for %s bytes, the plan says %d", sp.Part, v, size)}
			}
		case "Host":
			req.Host = v
		default:
			req.Header.Set(k, v)
		}
	}
	if req.Header.Get("User-Agent") == "" {
		req.Header.Set("User-Agent", c.userAgent())
	}
	c.logf("hum: PUT part %d (%d bytes)", sp.Part, size)
	resp, err := c.httpClient().Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return 0, 0, &Error{Code: apierr.Unavailable, Local: true, Message: "upload interrupted: " + ctx.Err().Error()}
		}
		return 0, 0, &Error{Code: apierr.Unavailable, Local: true, Retryable: true,
			Message: fmt.Sprintf("cannot send part %d to storage: %v", sp.Part, err)}
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	return resp.StatusCode, parseRetryAfter(resp.Header.Get("Retry-After")), nil
}

// resolve makes a URL the server sent absolute against Server (humd's own
// object handler may sign relative URLs on a filesystem deployment).
func (c *Client) resolve(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return "", err
	}
	if u.IsAbs() {
		return u.String(), nil
	}
	base, err := url.Parse(c.Server + "/")
	if err != nil {
		return "", err
	}
	return base.ResolveReference(u).String(), nil
}

// waitVerified polls the upload until humd verified it (verified or
// attached), backing off from 500 ms to 5 s, for at most maxVerifyWait.
func (m *multipart) waitVerified(ctx context.Context, st *Upload) (*Upload, error) {
	c := m.c
	wait, waited := 500*time.Millisecond, time.Duration(0)
	for {
		switch st.State {
		case "verified", "attached":
			return st, nil
		case "void":
			return nil, m.voided(st)
		case "received":
		default:
			return nil, &Error{Code: apierr.Internal, Local: true,
				Message: fmt.Sprintf("upload %s is %q after complete", st.UploadID, st.State)}
		}
		if waited >= maxVerifyWait {
			return nil, &Error{Code: apierr.Unavailable, Local: true, Retryable: true,
				Message: fmt.Sprintf("upload %s of %s is still being verified after %s; it stays in the draft, run the command again later (it is not sent again once verified)", st.UploadID, m.path, maxVerifyWait)}
		}
		if err := c.sleep(ctx, wait); err != nil {
			return nil, &Error{Code: apierr.Unavailable, Local: true,
				Message: fmt.Sprintf("interrupted while upload %s was being verified; it stays in the draft", st.UploadID)}
		}
		waited += wait
		wait = min(wait*2, 5*time.Second)
		next, err := c.GetUpload(ctx, m.draftID, st.UploadID)
		if err != nil {
			return nil, err
		}
		if err := sameContent(next, m.up); err != nil {
			return nil, err
		}
		st = next
	}
}

// voided turns a void upload into an error; a failed read-back keeps the
// server's HASH_MISMATCH (Upload.error) as the error.
func (m *multipart) voided(st *Upload) error {
	v := &voidUpload{uploadID: st.UploadID, reason: st.VoidReason}
	switch st.VoidReason {
	case "hash_mismatch", "too_short", "too_long":
		v.mismatch = true
		e := &Error{Code: apierr.HashMismatch, Local: true, Retryable: true,
			Message: fmt.Sprintf("upload %s of %s failed humd's read-back (%s)", st.UploadID, m.path, st.VoidReason)}
		var obj errorObject
		if len(st.Error) > 0 && json.Unmarshal(st.Error, &obj) == nil && obj.Code != "" {
			e.Code, e.Message, e.Next, e.Details = obj.Code, obj.Message, obj.Next, obj.Details
		}
		v.err = e
	case "draft_closed":
		v.err = &Error{Code: apierr.DraftClosed, Local: true,
			Message: fmt.Sprintf("upload %s was voided: draft %s was closed", st.UploadID, m.draftID)}
	default:
		v.err = &Error{Code: apierr.InvalidArgument, Local: true,
			Message: fmt.Sprintf("upload %s of %s was voided (%s); run the command again", st.UploadID, m.path, st.VoidReason)}
	}
	return v
}
