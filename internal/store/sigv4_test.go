package store

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

// The two cases below are the worked examples in Amazon's public description
// of Signature Version 4 for S3 (GET object with header signing, and a
// presigned GET URL), using the example credentials that page publishes.
var (
	awsDocCreds = sigCreds{
		accessKey: "AKIAIOSFODNN7EXAMPLE",
		secretKey: "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY",
		region:    "us-east-1",
	}
	awsDocTime = time.Date(2013, 5, 24, 0, 0, 0, 0, time.UTC)
)

func TestSigV4HeaderExample(t *testing.T) {
	req, _ := http.NewRequest("GET", "https://examplebucket.s3.amazonaws.com/test.txt", nil)
	req.Header.Set("Range", "bytes=0-9")
	awsDocCreds.signRequest(req, emptyBodySHA, awsDocTime)
	want := "AWS4-HMAC-SHA256 Credential=AKIAIOSFODNN7EXAMPLE/20130524/us-east-1/s3/aws4_request, " +
		"SignedHeaders=host;range;x-amz-content-sha256;x-amz-date, " +
		"Signature=f0e8bdb87c964420e857bd35b5d6ed310bd44f0170aba48dd91039c6036bdb41"
	if got := req.Header.Get("Authorization"); got != want {
		t.Fatalf("Authorization\n got %s\nwant %s", got, want)
	}
}

func TestSigV4PresignExample(t *testing.T) {
	u, _ := url.Parse("https://examplebucket.s3.amazonaws.com/test.txt")
	got := awsDocCreds.presign("GET", u, 86400*time.Second, awsDocTime)
	const wantSig = "aeeed9bbccd4d02ee5c0109b86d86835f995330da4c265957d157751f604d404"
	if !strings.HasSuffix(got, "&X-Amz-Signature="+wantSig) {
		t.Fatalf("presigned URL %s, want signature %s", got, wantSig)
	}
	if !strings.HasPrefix(got, "https://examplebucket.s3.amazonaws.com/test.txt?X-Amz-Algorithm=AWS4-HMAC-SHA256&") {
		t.Fatalf("presigned URL %s", got)
	}
}

func TestURIEncode(t *testing.T) {
	cases := []struct{ in, path, query string }{
		{"blobs/l1/ab/cd/abcd.zst", "blobs/l1/ab/cd/abcd.zst", "blobs%2Fl1%2Fab%2Fcd%2Fabcd.zst"},
		{"a b+c=d&é~", "a%20b%2Bc%3Dd%26%C3%A9~", "a%20b%2Bc%3Dd%26%C3%A9~"},
	}
	for _, c := range cases {
		if got := escapeKey(c.in); got != c.path {
			t.Errorf("escapeKey(%q) = %q, want %q", c.in, got, c.path)
		}
		if got := uriEncode(c.in, true); got != c.query {
			t.Errorf("uriEncode(%q) = %q, want %q", c.in, got, c.query)
		}
	}
}
