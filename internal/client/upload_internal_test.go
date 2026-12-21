package client

import (
	"strings"
	"testing"

	"github.com/airingursb/hum/internal/apierr"
)

// A BLOB_MISSING after the one re-upload says so; other errors are left alone.
func TestNoteReuploaded(t *testing.T) {
	blob := BlobOf([]byte("x"))
	missing := &Error{Status: 422, Code: apierr.BlobMissing, Message: "content not uploaded"}
	if err := noteReuploaded(missing, blob); !strings.Contains(err.Error(), "already uploaded once more") {
		t.Fatalf("got %v", err)
	}
	other := &Error{Status: 409, Code: apierr.MergeConflict, Message: "conflict"}
	if err := noteReuploaded(other, blob); err.Error() != "MERGE_CONFLICT (HTTP 409): conflict" {
		t.Fatalf("got %v", err)
	}
	if noteReuploaded(nil, blob) != nil {
		t.Fatal("nil error changed")
	}
}
