package client

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/airingursb/hum/internal/apierr"
)

func TestPlanOf(t *testing.T) {
	size := int64(MaxUploadSize + 5)
	good := &Upload{UploadID: "u_1", Size: size, PartSize: 16 << 20, PartCount: 7}
	p, err := planOf(good, size)
	if err != nil || p.len(1) != 16<<20 || p.len(7) != size-6*(16<<20) || p.off(7) != 6*(16<<20) {
		t.Fatalf("plan %+v %v", p, err)
	}
	for _, u := range []*Upload{
		{Size: size, PartSize: 16 << 20, PartCount: 8},
		{Size: size, PartSize: 0, PartCount: 7},
		{Size: size + 1, PartSize: 16 << 20, PartCount: 7},
		{Size: size, PartSize: 1, PartCount: int(size)},
	} {
		if _, err := planOf(u, size); err == nil {
			t.Errorf("plan %+v accepted", u)
		}
	}
}

func TestMissingParts(t *testing.T) {
	missing := func(details string) error {
		return &Error{Status: 422, Code: apierr.BlobMissing, Details: json.RawMessage(details)}
	}
	if got, ok := missingParts(missing(`{"missing":[],"upload_id":"u_1","missing_parts":[5,2,5]}`), "u_1", 9); !ok || !slices.Equal(got, []int{2, 5}) {
		t.Fatalf("got %v %v", got, ok)
	}
	for _, err := range []error{
		missing(`{"missing":[],"upload_id":"u_2","missing_parts":[1]}`), // another upload
		missing(`{"missing_parts":[0]}`),
		missing(`{"missing_parts":[10]}`),
		missing(`{"missing":[{"path":"/hum/a"}]}`),
		&Error{Status: 400, Code: apierr.InvalidArgument},
		&Error{Code: apierr.BlobMissing, Local: true, Details: json.RawMessage(`{"missing_parts":[1]}`)},
	} {
		if got, ok := missingParts(err, "u_1", 9); ok {
			t.Errorf("%v: got %v", err, got)
		}
	}
}

func TestPendingUpload(t *testing.T) {
	err := &Error{Status: 422, Code: apierr.BlobMissing, Details: json.RawMessage(
		`{"missing":[{"path":"/hum/a","sha256":"sha256:aa","size":1},{"path":"/hum/b","sha256":"sha256:bb","size":2,"upload_id":"u_9","state":"received"}]}`)}
	if id, st := pendingUpload(err, "sha256:bb"); id != "u_9" || st != "received" {
		t.Fatalf("got %q %q", id, st)
	}
	if id, _ := pendingUpload(err, "sha256:aa"); id != "" {
		t.Fatalf("got %q", id)
	}
}

func TestDerivedKey(t *testing.T) {
	a, b := derivedKey("complete", "k1"), derivedKey("abort", "k1")
	if a == b || a != derivedKey("complete", "k1") || a == derivedKey("complete", "k2") || !strings.HasPrefix(a, "complete-") || len(a) > 200 {
		t.Fatalf("keys %q %q", a, b)
	}
}
