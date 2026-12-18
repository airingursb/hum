package pgcore

import (
	"bytes"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"strconv"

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
	rows, err := tx.Query(ctx, `SELECT DISTINCT ON (sha256) sha256, size, is_text, line_count, level, compression, git_sha1
	  FROM blobs WHERE sha256 = ANY($1) ORDER BY sha256, level`, raw)
	if err != nil {
		return nil, internal(err, "read blobs")
	}
	defer rows.Close()
	for rows.Next() {
		var h []byte
		var m blobMeta
		if err := rows.Scan(&h, &m.size, &m.isText, &m.lineCount, &m.level, &m.compression, &m.gitSHA1); err != nil {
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

func registerBlob(ctx context.Context, tx q, h core.Hash, m blobMeta) error {
	_, err := tx.Exec(ctx, `INSERT INTO blobs (sha256, level, size, stored_size, compression, git_sha1, is_text, created_at)
	  VALUES ($1, $2, $3, $3, 0, $4, $5, now()) ON CONFLICT DO NOTHING`, h[:], m.level, m.size, m.gitSHA1, m.isText)
	return internal(err, "register blob")
}

// readBlob returns the whole content of an archived blob.
func (s *Service) readBlob(ctx context.Context, h core.Hash, m blobMeta) ([]byte, error) {
	if s.objects == nil {
		return nil, internal(fmt.Errorf("no object store configured"), "read blob")
	}
	rc, err := s.objects.Get(ctx, blobKey(h, m.level, m.compression))
	if err != nil {
		return nil, &core.Error{Code: apierr.Unavailable, Message: "object storage read failed", Cause: err}
	}
	defer rc.Close()
	if m.compression != 0 {
		return nil, internal(fmt.Errorf("compressed blobs are not supported yet"), "read blob")
	}
	b, err := io.ReadAll(rc)
	if err != nil {
		return nil, &core.Error{Code: apierr.Unavailable, Message: "object storage read failed", Cause: err}
	}
	return b, nil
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
