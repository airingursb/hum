package core

import (
	"context"
	"io"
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
