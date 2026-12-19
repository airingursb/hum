package pgcore

import (
	"bytes"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strconv"

	"golang.org/x/sync/errgroup"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

// v0.1 stores every blob at level 1 (internal), uncompressed.
const blobLevel = 1

// blobKey is the object key of archived content (6.5).
func blobKey(h core.Hash, level int16, compression int16) string {
	x := hex.EncodeToString(h[:])
	k := "blobs/l" + strconv.Itoa(int(level)) + "/" + x[0:2] + "/" + x[2:4] + "/" + x
	if compression == 1 {
		k += ".zst"
	}
	return k
}

func stagingKey(draftID, uploadID string) string {
	return "staging/" + draftID + "/" + uploadID
}

type blobMeta struct {
	size        int64
	isText      bool
	lineCount   *int32
	level       int16
	compression int16
	gitSHA1     []byte
	reclaimed   bool // reclaimed_at is set: retention deleted the object (G9)
}

// blobMetas reads blobs rows for the hashes (first level found).
func blobMetas(ctx context.Context, tx q, hs []core.Hash) (map[core.Hash]blobMeta, error) {
	out := make(map[core.Hash]blobMeta, len(hs))
	if len(hs) == 0 {
		return out, nil
	}
	raw := make([][]byte, len(hs))
	for i := range hs {
		raw[i] = append([]byte(nil), hs[i][:]...)
	}
	rows, err := tx.Query(ctx, `SELECT DISTINCT ON (sha256) sha256, size, is_text, line_count, level, compression, git_sha1, reclaimed_at IS NOT NULL
	  FROM blobs WHERE sha256 = ANY($1) ORDER BY sha256, level`, raw)
	if err != nil {
		return nil, internal(err, "read blobs")
	}
	defer rows.Close()
	for rows.Next() {
		var h []byte
		var m blobMeta
		if err := rows.Scan(&h, &m.size, &m.isText, &m.lineCount, &m.level, &m.compression, &m.gitSHA1, &m.reclaimed); err != nil {
			return nil, internal(err, "scan blob")
		}
		out[mustHash(h)] = m
	}
	return out, internal(rows.Err(), "read blobs")
}

// isText is git's heuristic: no NUL byte in the first 8000 bytes.
func isText(b []byte) bool {
	if len(b) > 8000 {
		b = b[:8000]
	}
	return bytes.IndexByte(b, 0) < 0
}

func gitBlobSHA1(b []byte) []byte {
	h := sha1.New()
	fmt.Fprintf(h, "blob %d\x00", len(b))
	h.Write(b)
	return h.Sum(nil)
}

// putBlob archives content (if new) and registers it in blobs. Content
// addressed, so repeated calls are harmless.
func (s *Service) putBlob(ctx context.Context, tx q, content []byte) (core.Hash, blobMeta, error) {
	h := core.Hash(sha256.Sum256(content))
	metas, err := blobMetas(ctx, tx, []core.Hash{h})
	if err != nil {
		return h, blobMeta{}, err
	}
	if m, ok := metas[h]; ok {
		return h, m, nil
	}
	if s.objects == nil {
		return h, blobMeta{}, internal(fmt.Errorf("no object store configured"), "store blob")
	}
	m := blobMeta{size: int64(len(content)), isText: isText(content), level: blobLevel, gitSHA1: gitBlobSHA1(content)}
	if err := s.objects.Put(ctx, blobKey(h, m.level, 0), m.size, bytes.NewReader(content)); err != nil {
		return h, m, &core.Error{Code: apierr.Unavailable, Message: "object storage write failed", Cause: err}
	}
	if err := registerBlob(ctx, tx, h, m); err != nil {
		return h, m, err
	}
	return h, m, nil
}

// putParallel bounds concurrent object store writes in putBlobs. Against S3
// each write is a network round trip, so a batch of inline changes written
// one by one costs a round trip per file.
const putParallel = 16

// putBlobs is putBlob for many contents: one lookup for all hashes, the
// missing objects written in parallel, then one insert for their rows. The
// result is in the order of contents; equal contents share a hash.
func (s *Service) putBlobs(ctx context.Context, tx q, contents [][]byte) ([]core.Hash, error) {
	hs := make([]core.Hash, len(contents))
	for i, c := range contents {
		hs[i] = core.Hash(sha256.Sum256(c))
	}
	metas, err := blobMetas(ctx, tx, hs)
	if err != nil {
		return nil, err
	}
	type newBlob struct {
		h core.Hash
		m blobMeta
		c []byte
	}
	var todo []newBlob
	seen := map[core.Hash]bool{}
	for i, c := range contents {
		h := hs[i]
		if _, ok := metas[h]; ok || seen[h] {
			continue
		}
		seen[h] = true
		todo = append(todo, newBlob{h: h, c: c, m: blobMeta{size: int64(len(c)), isText: isText(c), level: blobLevel, gitSHA1: gitBlobSHA1(c)}})
	}
	if len(todo) == 0 {
		return hs, nil
	}
	if s.objects == nil {
		return nil, internal(fmt.Errorf("no object store configured"), "store blob")
	}
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(putParallel)
	for _, b := range todo {
		g.Go(func() error {
			if err := s.objects.Put(gctx, blobKey(b.h, b.m.level, 0), b.m.size, bytes.NewReader(b.c)); err != nil {
				return &core.Error{Code: apierr.Unavailable, Message: "object storage write failed", Cause: err}
			}
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return nil, err
	}
	// Rows only after every object is stored: a blobs row promises content.
	raw, level, size, git, text := make([][]byte, len(todo)), make([]int16, len(todo)), make([]int64, len(todo)), make([][]byte, len(todo)), make([]bool, len(todo))
	for i, b := range todo {
		raw[i], level[i], size[i], git[i], text[i] = append([]byte(nil), b.h[:]...), b.m.level, b.m.size, b.m.gitSHA1, b.m.isText
	}
	_, err = tx.Exec(ctx, `INSERT INTO blobs (sha256, level, size, stored_size, compression, git_sha1, is_text, created_at)
	  SELECT h, l, n, n, 0, g, t, now() FROM unnest($1::bytea[], $2::int2[], $3::int8[], $4::bytea[], $5::bool[]) AS x(h, l, n, g, t)
	  ON CONFLICT DO NOTHING`, raw, level, size, git, text)
	if err != nil {
		return nil, internal(err, "register blobs")
	}
	return hs, nil
}

func registerBlob(ctx context.Context, tx q, h core.Hash, m blobMeta) error {
	_, err := tx.Exec(ctx, `INSERT INTO blobs (sha256, level, size, stored_size, compression, git_sha1, is_text, created_at)
	  VALUES ($1, $2, $3, $3, 0, $4, $5, now()) ON CONFLICT DO NOTHING`, h[:], m.level, m.size, m.gitSHA1, m.isText)
	return internal(err, "register blob")
}

// readBlob returns the whole content of an archived blob. An object deleted
// by retention is not read: 410 VERSION_PRUNED, not a retryable 503 (G9).
func (s *Service) readBlob(ctx context.Context, h core.Hash, m blobMeta) ([]byte, error) {
	if m.reclaimed {
		return nil, errReclaimed(h)
	}
	if s.objects == nil {
		return nil, internal(fmt.Errorf("no object store configured"), "read blob")
	}
	rc, err := s.objects.Get(ctx, blobKey(h, m.level, m.compression))
	if err != nil {
		return nil, s.objectReadFailed(ctx, h, m, err)
	}
	defer rc.Close()
	if m.compression != 0 {
		return nil, internal(fmt.Errorf("compressed blobs are not supported yet"), "read blob")
	}
	b, err := io.ReadAll(rc)
	if err != nil {
		return nil, s.objectReadFailed(ctx, h, m, err)
	}
	return b, nil
}

// objectReadFailed is readBlob's answer when the object store read fails.
// m was read before the reclaim job committed (reclaimed_at still empty)
// and the object is gone now: the row says so once that commit is visible,
// and the answer is 410 like any reclaimed content, not a 503 the caller
// would retry for ever. Otherwise, including while the job's transaction
// is still open, it is the retryable 503; the retry then sees the 410.
func (s *Service) objectReadFailed(ctx context.Context, h core.Hash, m blobMeta, cause error) error {
	var reclaimed bool
	err := s.pool.QueryRow(ctx, `SELECT reclaimed_at IS NOT NULL FROM blobs WHERE sha256 = $1 AND level = $2`, h[:], m.level).Scan(&reclaimed)
	if err == nil && reclaimed {
		return errReclaimed(h)
	}
	return &core.Error{Code: apierr.Unavailable, Message: "object storage read failed", Cause: cause}
}

// isReclaimed reports whether err is readBlob's 410 for reclaimed content.
func isReclaimed(err error) bool {
	var ce *core.Error
	return errors.As(err, &ce) && ce.Code == apierr.VersionPruned
}

// contentOf reads a blob by hash, looking up its metadata.
func (s *Service) contentOf(ctx context.Context, tx q, h core.Hash) ([]byte, blobMeta, error) {
	metas, err := blobMetas(ctx, tx, []core.Hash{h})
	if err != nil {
		return nil, blobMeta{}, err
	}
	m, ok := metas[h]
	if !ok {
		return nil, m, internal(fmt.Errorf("blob %x not registered", h[:4]), "read blob")
	}
	b, err := s.readBlob(ctx, h, m)
	return b, m, err
}
