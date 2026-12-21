package store

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

// AWS Signature Version 4 for S3, written against the published algorithm:
// canonical request -> string to sign -> HMAC chain over date, region and
// service. Only what S3Store sends is covered: header signing for requests
// and query signing for presigned GETs.

const (
	sigAlgorithm   = "AWS4-HMAC-SHA256"
	sigService     = "s3"
	amzDateFormat  = "20060102T150405Z"
	unsignedBody   = "UNSIGNED-PAYLOAD"
	emptyBodySHA   = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
	hdrContentSHA  = "X-Amz-Content-Sha256"
	hdrAmzDate     = "X-Amz-Date"
	hdrSecurityTok = "X-Amz-Security-Token"
)

type sigCreds struct {
	accessKey    string
	secretKey    string
	sessionToken string
	region       string
}

// signRequest adds X-Amz-Date, X-Amz-Content-Sha256 and Authorization to req.
// It signs host, every x-amz-* header, range and content-type.
func (c sigCreds) signRequest(req *http.Request, payloadHash string, t time.Time) {
	t = t.UTC()
	amzDate := t.Format(amzDateFormat)
	req.Header.Set(hdrAmzDate, amzDate)
	req.Header.Set(hdrContentSHA, payloadHash)
	if c.sessionToken != "" {
		req.Header.Set(hdrSecurityTok, c.sessionToken)
	}

	names := []string{"host"}
	values := map[string]string{"host": hostHeader(req)}
	for k, v := range req.Header {
		lk := strings.ToLower(k)
		if strings.HasPrefix(lk, "x-amz-") || lk == "range" || lk == "content-type" || lk == "content-md5" {
			names = append(names, lk)
			values[lk] = strings.Join(trimAll(v), ",")
		}
	}
	sort.Strings(names)
	var ch strings.Builder
	for _, n := range names {
		ch.WriteString(n)
		ch.WriteByte(':')
		ch.WriteString(values[n])
		ch.WriteByte('\n')
	}
	signed := strings.Join(names, ";")

	canonical := strings.Join([]string{
		req.Method,
		canonicalURI(req.URL),
		canonicalQuery(req.URL.Query()),
		ch.String(),
		signed,
		payloadHash,
	}, "\n")
	scope := c.scope(t)
	sig := c.signature(t, scope, canonical)
	req.Header.Set("Authorization", sigAlgorithm+" Credential="+c.accessKey+"/"+scope+
		", SignedHeaders="+signed+", Signature="+sig)
}

// presign returns u with the query-string signature for a GET valid for ttl.
// Only host is signed, so the URL works from any HTTP client.
func (c sigCreds) presign(method string, u *url.URL, ttl time.Duration, t time.Time) string {
	return c.presignHeaders(method, u, ttl, t, nil)
}

// presignHeaders is presign that also signs the given headers (lower-case
// names): the client must send them with exactly these values. Part uploads
// sign content-length so a URL cannot write a part of another length.
func (c sigCreds) presignHeaders(method string, u *url.URL, ttl time.Duration, t time.Time, hdr map[string]string) string {
	t = t.UTC()
	scope := c.scope(t)
	names := []string{"host"}
	values := map[string]string{"host": u.Host}
	for k, v := range hdr {
		names = append(names, k)
		values[k] = v
	}
	sort.Strings(names)
	var ch strings.Builder
	for _, n := range names {
		ch.WriteString(n + ":" + values[n] + "\n")
	}
	signed := strings.Join(names, ";")
	q := u.Query()
	q.Set("X-Amz-Algorithm", sigAlgorithm)
	q.Set("X-Amz-Credential", c.accessKey+"/"+scope)
	q.Set("X-Amz-Date", t.Format(amzDateFormat))
	q.Set("X-Amz-Expires", formatSeconds(ttl))
	q.Set("X-Amz-SignedHeaders", signed)
	if c.sessionToken != "" {
		q.Set("X-Amz-Security-Token", c.sessionToken)
	}
	canonical := strings.Join([]string{
		method,
		canonicalURI(u),
		canonicalQuery(q),
		ch.String(),
		signed,
		unsignedBody,
	}, "\n")
	sig := c.signature(t, scope, canonical)
	return u.Scheme + "://" + u.Host + canonicalURI(u) + "?" + canonicalQuery(q) + "&X-Amz-Signature=" + sig
}

func (c sigCreds) scope(t time.Time) string {
	return t.Format("20060102") + "/" + c.region + "/" + sigService + "/aws4_request"
}

func (c sigCreds) signature(t time.Time, scope, canonical string) string {
	sum := sha256.Sum256([]byte(canonical))
	toSign := sigAlgorithm + "\n" + t.Format(amzDateFormat) + "\n" + scope + "\n" + hex.EncodeToString(sum[:])
	k := hmacSHA256([]byte("AWS4"+c.secretKey), t.Format("20060102"))
	k = hmacSHA256(k, c.region)
	k = hmacSHA256(k, sigService)
	k = hmacSHA256(k, "aws4_request")
	return hex.EncodeToString(hmacSHA256(k, toSign))
}

func hmacSHA256(key []byte, data string) []byte {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(data))
	return m.Sum(nil)
}

func hostHeader(req *http.Request) string {
	if req.Host != "" {
		return req.Host
	}
	return req.URL.Host
}

// canonicalURI is the URI-encoded path; S3 encodes each segment once and
// keeps "/".
func canonicalURI(u *url.URL) string {
	p := u.Path
	if p == "" {
		return "/"
	}
	return escapeKey(p)
}

// canonicalQuery sorts parameters by name then value and encodes both.
func canonicalQuery(q url.Values) string {
	keys := make([]string, 0, len(q))
	for k := range q {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	for _, k := range keys {
		vs := append([]string(nil), q[k]...)
		sort.Strings(vs)
		for _, v := range vs {
			if b.Len() > 0 {
				b.WriteByte('&')
			}
			b.WriteString(uriEncode(k, true))
			b.WriteByte('=')
			b.WriteString(uriEncode(v, true))
		}
	}
	return b.String()
}

func trimAll(vs []string) []string {
	out := make([]string, len(vs))
	for i, v := range vs {
		out[i] = strings.Join(strings.Fields(v), " ")
	}
	return out
}

func formatSeconds(d time.Duration) string { return strconv.FormatInt(int64(d/time.Second), 10) }
