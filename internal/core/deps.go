package core

import (
	"context"
	"io"
	"net/http"
	"time"
)

// ObjectStore is what core needs from internal/store's S3-compatible object
// storage (peer 2). Keys:
//
//	blobs/l{level}/{hex[0:2]}/{hex[2:4]}/{hex}[.zst]   archived content (6.5)
//	staging/l{level}/{draft_id}/{upload_id}              per-draft uploads (7.3)
//
// level is a Level id (13.4). Staging uses the highest level in the draft's
// scope (the highest configured level when the draft declares no scope or
// its scope has a concealed level), so restricted uploads never land under
// a lower level. Keys written before levels were enforced have no l{level}
// segment under staging/. internal/store routes blobs/l{level}/ and
// staging/l{level}/ to that level's backend; core does not know how many
// buckets there are.
//
// Clients never receive storage credentials; only short-lived signed GET URLs
// for paths they were authorised to read (8.3).
type ObjectStore interface {
	Put(ctx context.Context, key string, size int64, body io.Reader) error
	Get(ctx context.Context, key string) (io.ReadCloser, error)
	// GetRange reads [offset, offset+length) for line-range reads of large files.
	GetRange(ctx context.Context, key string, offset, length int64) (io.ReadCloser, error)
	Copy(ctx context.Context, srcKey, dstKey string) error
	Delete(ctx context.Context, key string) error
	Exists(ctx context.Context, key string) (bool, error)
	SignGet(ctx context.Context, key string, ttl time.Duration) (url string, err error)
}

// IDs generates "<prefix>_" + ULID identifiers (d_, k_, u_, wh_, j_).
type IDs interface {
	New(prefix string) string
}

// Notifier is told after a commit that outbox rows exist (pg_notify on
// 'hum_events' is sent inside the transaction; this hook is for in-process
// wake-ups in a single-instance deployment).
type Notifier interface {
	Notify(eventID int64)
}

// MultipartStore is the optional storage interface for direct multipart
// uploads of 100 MB to 2 GB (7.3 step 2, #85, #181; DECISIONS D46). The
// client PUTs parts straight to the object store with short-lived signed
// URLs and humd never carries the bytes. internal/store's S3Store and
// FSStore implement it (#191); humd hands the ObjectStore to core and core
// checks for this interface with a type assertion. A store without it
// answers multipart calls with UNAVAILABLE ("multipart uploads are not
// enabled on this server", 9.7), the single PUT keeps working.
//
// Keys are staging keys (see ObjectStore) that core generates from the
// authorised draft; clients only ever see hum's upload id, never a key or a
// backend upload id. Implementations refuse keys outside staging/, never
// sign for longer than UploadPartURLLifetime, and refuse plans over
// MaxMultipartSize or parts whose size is not the plan's, whatever the
// caller passes.
//
// internal/store adds helpers on top of this interface (#191): PlanParts
// builds a PartPlan, FinishMultipart lists and checks the parts and
// completes the upload (state 1 -> 2), VerifyStaged streams the staged
// object back once and checks size and SHA-256 (2 -> 3, or 5 on a
// mismatch), DiscardUpload aborts and deletes whatever is left of a void
// upload, and Reaper removes staging leftovers core lost track of.
//
// Method shapes follow internal/store/multipart.go of #191; the value types
// below live in core so internal/store can alias them.
type MultipartStore interface {
	// CreateMultipart starts an upload that will become key (a staging
	// key) and returns the backend's upload id (uploads.multipart_id).
	CreateMultipart(ctx context.Context, key string) (id string, err error)
	// SignPart returns a URL that accepts exactly one PUT of part
	// partNumber, exactly size bytes long, until ttl from now. plan is the
	// upload's plan (rebuilt from uploads.size and uploads.part_size); size
	// must be plan.PartLen(partNumber). ttl is capped at
	// UploadPartURLLifetime.
	SignPart(ctx context.Context, key, id string, plan PartPlan, partNumber int, size int64, ttl time.Duration) (SignedPart, error)
	// ListParts returns the parts the backend holds, by number, starting
	// after partNumber marker (0 = from the start).
	ListParts(ctx context.Context, key, id string, marker int) (PartPage, error)
	// CompleteMultipart joins parts (ascending numbers, ETags as listed)
	// into key and ends the upload.
	CompleteMultipart(ctx context.Context, key, id string, parts []CompletedPart) error
	// AbortMultipart drops an unfinished upload and its parts. When the id
	// is unknown the upload may already have been completed: check the
	// object at key.
	AbortMultipart(ctx context.Context, key, id string) error
	// ListMultipartUploads pages through unfinished uploads whose key
	// starts with prefix, ordered by key then id, after the given markers.
	// Used to find uploads core never recorded (humd died between create
	// and insert).
	ListMultipartUploads(ctx context.Context, prefix, keyMarker, idMarker string) (UploadPage, error)
}

// PartPlan is how a file of Size bytes is cut: Count parts of PartSize, the
// last one Last bytes. internal/store's PlanParts builds it and refuses
// sizes outside (MaxUploadSize, MaxMultipartSize] and part sizes S3 would
// not accept.
type PartPlan struct {
	Size     int64
	PartSize int64
	Count    int
	Last     int64
}

// PartLen is the length of part n (1-based); 0 when n is out of range.
func (p PartPlan) PartLen(n int) int64 {
	switch {
	case n < 1 || n > p.Count:
		return 0
	case n == p.Count:
		return p.Last
	}
	return p.PartSize
}

// SignedPart is what the client needs to send one part.
type SignedPart struct {
	PartNumber int
	Method     string // always PUT
	URL        string
	// Header must be sent exactly (Content-Length is part of the signature
	// where the backend supports it).
	Header  http.Header
	Expires time.Time
}

// Part is a part the backend has received.
type Part struct {
	Number   int
	Size     int64
	ETag     string
	Modified time.Time
}

// PartPage is one page of ListParts.
type PartPage struct {
	Parts      []Part
	NextMarker int  // pass as marker for the next page
	Truncated  bool // more pages follow
}

// CompletedPart names a part for CompleteMultipart.
type CompletedPart struct {
	Number int
	ETag   string
}

// PendingUpload is an unfinished multipart upload.
type PendingUpload struct {
	Key       string
	ID        string
	Initiated time.Time
}

// UploadPage is one page of ListMultipartUploads.
type UploadPage struct {
	Uploads                     []PendingUpload
	NextKeyMarker, NextIDMarker string
	Truncated                   bool
}
