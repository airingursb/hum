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
	"slices"
	"strconv"

	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/sync/errgroup"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
	"github.com/airingursb/hum/internal/core/policy"
)

// blobKey is the object key of archived content (6.5).
func blobKey(h core.Hash, level int16, compression int16) string {
	x := hex.EncodeToString(h[:])
	k := "blobs/l" + strconv.Itoa(int(level)) + "/" + x[0:2] + "/" + x[2:4] + "/" + x
	if compression == 1 {
		k += ".zst"
	}
	return k
}

// stagingKey is the object key of an upload (core.ObjectStore, 4.3 of #130):
// staging/l{level}/{draft_id}/{upload_id}, level from stagingLevel.
func stagingKey(level core.Level, draftID, uploadID string) string {
	return "staging/l" + strconv.Itoa(int(level)) + "/" + draftID + "/" + uploadID
}

// stagingLevel is the level in the staging key of an upload to a draft with
// this scope (4.3 of #130, D43): the highest level a path in the scope can
// have, so an upload never lands under a level below its content's. A
// draft without a declared scope, a scope that reaches a concealed level,
// or a policy whose rules cannot be listed uses the highest configured
// level.
func (s *Service) stagingLevel(snap core.PolicySnapshot, scope []string) core.Level {
	top := s.levels.Default
	for _, d := range s.levels.Levels {
		top = max(top, d.ID)
	}
	if len(scope) == 0 {
		return top
	}
	var hi core.Level
	for _, p := range scope {
		ls, ok := policy.LevelsUnder(snap, p)
		if !ok {
			return top
		}
		for _, l := range ls {
			if d, ok := s.levelDef(l); !ok || d.Conceal {
				return top // a level missing from the config fails closed, like policy.CanRead
			}
			hi = max(hi, l)
		}
	}
	return hi
}

// levelDef is the config of level l; ok is false when l is not configured.
func (s *Service) levelDef(l core.Level) (core.LevelDef, bool) {
	for _, d := range s.levels.Levels {
		if d.ID == l {
			return d, true
		}
	}
	return core.LevelDef{}, false
}

// pathLevels is the level of each path under the current policy (13.4):
// the level its content is archived at. tx is the caller's transaction, or
// s.pool outside one.
func (s *Service) pathLevels(ctx context.Context, tx q, paths []string) ([]core.Level, error) {
	snap, err := s.policyOn(ctx, tx)
	if err != nil {
		return nil, err
	}
	out := make([]core.Level, len(paths))
	for i, p := range paths {
		out[i] = snap.LevelOf(p)
	}
	return out, nil
}

type blobMeta struct {
	size        int64
	isText      bool
	lineCount   *int32
	level       int16
	compression int16
	gitSHA1     []byte
	reclaimed   bool  // reclaimed_at is set: retention deleted the object (G9)
	purged      bool  // the content was hard-deleted (13.9): purged_at or a purges row
	storedSize  int64 // set by blobMetasAt only; 0 means size (uncompressed)
}

// blobMetas reads one blobs row per hash: a row whose object is still there
// first, then the lowest level. It is for what does not depend on the
// level (size, git sha1) where no path, so no level, is known, such as
// Bridge.BlobInfo; content stored for a path is read with blobMetasAt, and
// whether content is present at a level is liveBlobsAt's answer.
func blobMetas(ctx context.Context, tx q, hs []core.Hash) (map[core.Hash]blobMeta, error) {
	out := make(map[core.Hash]blobMeta, len(hs))
	if len(hs) == 0 {
		return out, nil
	}
	raw := make([][]byte, len(hs))
	for i := range hs {
		raw[i] = append([]byte(nil), hs[i][:]...)
	}
	rows, err := tx.Query(ctx, `SELECT DISTINCT ON (b.sha256) b.sha256, b.size, b.is_text, b.line_count, b.level, b.compression, b.git_sha1, b.reclaimed_at IS NOT NULL,
	    `+purgedSQL+`
	  FROM blobs b WHERE b.sha256 = ANY($1) ORDER BY b.sha256, (b.reclaimed_at IS NULL AND b.purged_at IS NULL) DESC, b.level`, raw)
	if err != nil {
		return nil, internal(err, "read blobs")
	}
	defer rows.Close()
	for rows.Next() {
		var h []byte
		var m blobMeta
		if err := rows.Scan(&h, &m.size, &m.isText, &m.lineCount, &m.level, &m.compression, &m.gitSHA1, &m.reclaimed, &m.purged); err != nil {
			return nil, internal(err, "scan blob")
		}
		out[mustHash(h)] = m
	}
	return out, internal(rows.Err(), "read blobs")
}

// blobAt is content stored at one level: the key of a blobs row
// (sha256, level). Content is stored once per level, never deduplicated
// across levels (13.4, D43).
type blobAt struct {
	h  core.Hash
	lv core.Level
}

// blobMetasAt reads the blobs row (h, lv) of each pair (4.3 of #130). A pair
// without a row at its level falls back to a row of the same hash at
// another level, preferring one whose object is still there, then the
// highest level: a backfill that has not reached it yet, a lowered level, or
// copy_from in a draft. Access is decided on lv either way; the fallback
// only says which copy the bytes come from, and meta.level tells which row
// answered. Pairs whose hash has no row at all are left out.
func blobMetasAt(ctx context.Context, tx q, ps []blobAt) (map[blobAt]blobMeta, error) {
	out := make(map[blobAt]blobMeta, len(ps))
	if len(ps) == 0 {
		return out, nil
	}
	var raw [][]byte
	seen := map[core.Hash]bool{}
	for _, p := range ps {
		if !seen[p.h] {
			seen[p.h] = true
			raw = append(raw, append([]byte(nil), p.h[:]...))
		}
	}
	rows, err := tx.Query(ctx, `SELECT b.sha256, b.size, b.stored_size, b.is_text, b.line_count, b.level, b.compression, b.git_sha1,
	    b.reclaimed_at IS NULL AND b.purged_at IS NULL, b.reclaimed_at IS NOT NULL, `+purgedSQL+`
	  FROM blobs b WHERE b.sha256 = ANY($1)
	  ORDER BY b.sha256, (b.reclaimed_at IS NULL AND b.purged_at IS NULL) DESC, b.level DESC`, raw)
	if err != nil {
		return nil, internal(err, "read blobs")
	}
	defer rows.Close()
	type row struct {
		m    blobMeta
		live bool
	}
	byHash := map[core.Hash][]row{}
	for rows.Next() {
		var h []byte
		var r row
		if err := rows.Scan(&h, &r.m.size, &r.m.storedSize, &r.m.isText, &r.m.lineCount, &r.m.level, &r.m.compression, &r.m.gitSHA1, &r.live, &r.m.reclaimed, &r.m.purged); err != nil {
			return nil, internal(err, "scan blob")
		}
		byHash[mustHash(h)] = append(byHash[mustHash(h)], r)
	}
	if err := rows.Err(); err != nil {
		return nil, internal(err, "read blobs")
	}
	// pick picks the first row (live first, then highest level) that ok
	// accepts.
	pick := func(rs []row, ok func(row) bool) (blobMeta, bool) {
		for _, r := range rs {
			if ok(r) {
				return r.m, true
			}
		}
		return blobMeta{}, false
	}
	for _, p := range ps {
		rs := byHash[p.h]
		if len(rs) == 0 {
			continue
		}
		exact := func(r row) bool { return core.Level(r.m.level) == p.lv }
		// The live row at the level asked for, else any live row, else the
		// row at that level even if reclaimed (its read then answers that),
		// else whatever there is.
		m, ok := pick(rs, func(r row) bool { return r.live && exact(r) })
		if !ok {
			m, ok = pick(rs, func(r row) bool { return r.live })
		}
		if !ok {
			m, ok = pick(rs, exact)
		}
		if !ok {
			m = rs[0].m
		}
		out[p] = m
	}
	return out, nil
}

// liveBlobsAt is the set of pairs with a blobs row at exactly that level
// whose object is still there (not reclaimed or purged). Unlike
// blobMetasAt it never answers from another level: it decides whether
// content is present at a level, not where to read it from.
func liveBlobsAt(ctx context.Context, tx q, ps []blobAt) (map[blobAt]bool, error) {
	out := make(map[blobAt]bool, len(ps))
	if len(ps) == 0 {
		return out, nil
	}
	raw, lvs := make([][]byte, len(ps)), make([]int16, len(ps))
	for i, p := range ps {
		raw[i], lvs[i] = append([]byte(nil), p.h[:]...), int16(p.lv)
	}
	rows, err := tx.Query(ctx, `SELECT b.sha256, b.level FROM blobs b
	  JOIN unnest($1::bytea[], $2::int2[]) AS x(h, l) ON b.sha256 = x.h AND b.level = x.l
	  WHERE b.reclaimed_at IS NULL AND b.purged_at IS NULL`, raw, lvs)
	if err != nil {
		return nil, internal(err, "read blobs")
	}
	defer rows.Close()
	for rows.Next() {
		var h []byte
		var l int16
		if err := rows.Scan(&h, &l); err != nil {
			return nil, internal(err, "scan blob")
		}
		out[blobAt{mustHash(h), core.Level(l)}] = true
	}
	return out, internal(rows.Err(), "read blobs")
}

// isText is git's heuristic: no NUL byte in the first 8000 bytes.
func isText(b []byte) bool {
	if len(b) > textProbeBytes {
		b = b[:textProbeBytes]
	}
	return bytes.IndexByte(b, 0) < 0
}

func gitBlobSHA1(b []byte) []byte {
	h := sha1.New()
	fmt.Fprintf(h, "blob %d\x00", len(b))
	h.Write(b)
	return h.Sum(nil)
}

// putBlob archives content at level lv (if new there) and registers it in
// blobs. Content addressed, so repeated calls are harmless.
func (s *Service) putBlob(ctx context.Context, tx q, content []byte, lv core.Level) (core.Hash, blobMeta, error) {
	h := core.Hash(sha256.Sum256(content))
	at := blobAt{h, lv}
	metas, err := s.ensureBlobsAt(ctx, tx, []archiveItem{contentItem(at, content)})
	if err != nil {
		return h, blobMeta{}, err
	}
	return h, metas[at], nil
}

// putParallel bounds concurrent object store writes in ensureBlobsAt.
// Against S3 each write is a network round trip, so a batch of inline
// changes written one by one costs a round trip per file.
const putParallel = 16

// putBlobs is putBlob for many contents, contents[i] at levels[i]: one
// lookup for all, the missing objects written in parallel, then one insert
// for their rows. The result is in the order of contents; equal contents
// share a hash, and are stored once per level.
func (s *Service) putBlobs(ctx context.Context, tx q, contents [][]byte, levels []core.Level) ([]core.Hash, error) {
	if len(levels) != len(contents) {
		return nil, internal(fmt.Errorf("%d contents, %d levels", len(contents), len(levels)), "store blobs")
	}
	hs := make([]core.Hash, len(contents))
	items := make([]archiveItem, len(contents))
	for i, c := range contents {
		hs[i] = core.Hash(sha256.Sum256(c))
		items[i] = contentItem(blobAt{hs[i], levels[i]}, c)
	}
	if _, err := s.ensureBlobsAt(ctx, tx, items); err != nil {
		return nil, err
	}
	return hs, nil
}

// archiveItem is content to archive at one level and where its bytes come
// from: content in memory, or the object src (a staging upload of the
// draft, or for archiveRefs another level's object). Only archiveRefs
// copies from another level's prefix, for content a merged draft already
// references; new_blob never does (13.4, D41).
type archiveItem struct {
	at      blobAt
	content []byte   // nil when copying from src
	src     string   // object key to copy when content is nil
	meta    blobMeta // of the content; level is set from at
}

func contentItem(at blobAt, c []byte) archiveItem {
	return archiveItem{at: at, content: c, meta: blobMeta{size: int64(len(c)), isText: isText(c), gitSHA1: gitBlobSHA1(c)}}
}

// ensureBlobsAt archives each item at its level (ensureBlobAt, 4.3 of #130)
// and returns the row of each:
//
//   - a row (h, level) exists: nothing is stored, except on a level with
//     ConstantTimeArchive, where the object is written again so that new
//     and known content take the same time (13.5 item 5, D43 Q7);
//   - otherwise the object is written or copied, then the row inserted.
//     Rows only after every object is stored: a blobs row promises
//     content. The level goes into levels_used before its first row.
//
// Same content at two levels is stored twice; within a level it is stored
// once. Objects are written in parallel; on tx that is a transaction (new
// uploads in a write) they are written inside it, as before levels.
func (s *Service) ensureBlobsAt(ctx context.Context, tx q, items []archiveItem) (map[blobAt]blobMeta, error) {
	out, register, err := s.storeObjects(ctx, tx, items)
	if err != nil {
		return nil, err
	}
	if _, err := s.registerBlobs(ctx, tx, register); err != nil {
		return nil, err
	}
	return out, nil
}

// storeObjects is the object half of ensureBlobsAt: it looks the items up
// on tx, writes or copies the objects that must be written, and returns
// the row of each item and the items whose rows registerBlobs must insert.
// The reclassify job (reclassify.go) calls the halves apart, so that its
// copies run outside the batch transaction that inserts the rows.
func (s *Service) storeObjects(ctx context.Context, tx q, items []archiveItem) (map[blobAt]blobMeta, []archiveItem, error) {
	ats := make([]blobAt, len(items))
	for i, it := range items {
		ats[i] = it.at
	}
	metas, err := blobMetasAt(ctx, tx, ats)
	if err != nil {
		return nil, nil, err
	}
	// Purged content is never stored again (13.9): refused before any
	// object is written. Every row of a purged hash carries the mark
	// (purgedSQL), and blobMetasAt answers a hash from any of its rows. The
	// write's locked check (lockPurges) decides; this one only keeps the
	// object from being written at all.
	var hits []core.Hash
	hit := map[core.Hash]bool{}
	for _, it := range items {
		if m, ok := metas[it.at]; ok && m.purged && !hit[it.at.h] {
			hit[it.at.h] = true
			hits = append(hits, it.at.h)
		}
	}
	if len(hits) > 0 {
		r, err := purgeRecord(ctx, tx, hits[0], false)
		if err != nil {
			return nil, nil, err
		}
		if r == nil {
			r = &core.PurgeRecord{Blob: hits[0]}
		}
		return nil, nil, purgedError(purgedDetails(r, "", ""))
	}
	live, err := liveBlobsAt(ctx, tx, ats)
	if err != nil {
		return nil, nil, err
	}
	out := make(map[blobAt]blobMeta, len(items))
	var write, register []archiveItem
	for _, it := range items {
		if _, done := out[it.at]; done {
			continue
		}
		def, ok := s.levelDef(it.at.lv)
		if !ok {
			return nil, nil, internal(fmt.Errorf("level %d is not in the level config", it.at.lv), "store blob")
		}
		if m, ok := metas[it.at]; ok && core.Level(m.level) == it.at.lv {
			out[it.at] = m
			if !live[it.at] && it.meta.compression == m.compression {
				// The row is there but its object was reclaimed (retention,
				// 6.13): the content is stored again, and registerBlobs,
				// which runs after every object is written, makes the row
				// live again. Only with the row's compression, so the key
				// matches the row.
				it.meta.level = int16(it.at.lv)
				write = append(write, it)
				register = append(register, it)
				continue
			}
			if def.ConstantTimeArchive && it.meta.compression == m.compression &&
				(it.content != nil || it.src != blobKey(it.at.h, m.level, m.compression)) {
				write = append(write, it)
			}
			continue
		}
		it.meta.level = int16(it.at.lv)
		out[it.at] = it.meta
		write = append(write, it)
		register = append(register, it)
	}
	if len(write) == 0 {
		return out, register, nil
	}
	if s.objects == nil {
		return nil, nil, internal(fmt.Errorf("no object store configured"), "store blob")
	}
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(putParallel)
	for _, it := range write {
		g.Go(func() error { return s.putObject(gctx, it) })
	}
	if err := g.Wait(); err != nil {
		return nil, nil, err
	}
	return out, register, nil
}

// registerBlobs is the row half of ensureBlobsAt: it records the items'
// levels in levels_used and inserts their blobs rows, after storeObjects
// stored every object. A row already there is left as it is, unless its
// object was reclaimed (not purged, 13.9): storeObjects wrote the object
// again, so the row is made live again (reclaimed_at, reclaim_after
// cleared). Rows are changed only after the objects are written: tx may be
// the pool (archiveRefs in the merge precheck), where each statement
// commits alone, and a live row must never lack its object. It returns how
// many rows it inserted or made live.
func (s *Service) registerBlobs(ctx context.Context, tx q, register []archiveItem) (int64, error) {
	if len(register) == 0 {
		return 0, nil
	}
	// Rows in (sha256, level) order: the upsert locks each row it inserts
	// or makes live, and two writers must take blobs row locks in the same
	// order (reuse.go).
	register = slices.Clone(register)
	slices.SortFunc(register, func(a, b archiveItem) int {
		if c := bytes.Compare(a.at.h[:], b.at.h[:]); c != 0 {
			return c
		}
		return int(a.at.lv) - int(b.at.lv)
	})
	n := len(register)
	raw, level, size, stored, comp, git, text := make([][]byte, n), make([]int16, n), make([]int64, n), make([]int64, n), make([]int16, n), make([][]byte, n), make([]bool, n)
	var lvs []core.Level
	for i, it := range register {
		m := it.meta
		raw[i], level[i], size[i], comp[i], git[i], text[i] = append([]byte(nil), it.at.h[:]...), m.level, m.size, m.compression, m.gitSHA1, m.isText
		stored[i] = m.storedSize
		if m.compression == 0 || stored[i] == 0 {
			stored[i] = m.size
		}
		lvs = append(lvs, it.at.lv)
	}
	if err := s.noteLevels(ctx, tx, lvs); err != nil {
		return 0, err
	}
	tag, err := tx.Exec(ctx, `INSERT INTO blobs (sha256, level, size, stored_size, compression, git_sha1, is_text, created_at)
	  SELECT h, l, n, sn, c, g, t, now() FROM unnest($1::bytea[], $2::int2[], $3::int8[], $4::int8[], $5::int2[], $6::bytea[], $7::bool[]) AS x(h, l, n, sn, c, g, t)
	  ON CONFLICT (sha256, level) DO UPDATE SET reclaimed_at = NULL, reclaim_after = NULL
	    WHERE blobs.reclaimed_at IS NOT NULL AND blobs.purged_at IS NULL`, raw, level, size, stored, comp, git, text)
	if err != nil {
		return 0, internal(err, "register blobs")
	}
	return tag.RowsAffected(), nil
}

// archiveRefs makes sure content that a draft references is held at the
// level of its path when the draft merges (4.2 step 4 of #130): each pair
// (h, L) without a blobs row gets one, its object copied from a live row
// of h at another level. (A row at L that was reclaimed or purged is left
// to the retention job, as in ensureBlobsAt.) That covers copy_from, which reuses the
// source's hash at the source's level, and content archived at write time
// under a level that has changed since. It goes through ensureBlobsAt, so
// levels_used and constant-time levels follow the same rules as every
// other archive: on a constant_time_archive level the object is copied
// again when another level holds it, even if L holds it already.
//
// The caller vouches that the draft may reference h at each path: it is
// the draft's own content, already checked when written (copy_from reads,
// new_blob uploads). Content without any live row fails: a reference that
// no object backs is an internal error, as in contentOf.
//
// It returns the items it archived (one per pair, with the object each was
// or would be copied from), for the merge's reuse check (reviveBlobs).
func (s *Service) archiveRefs(ctx context.Context, tx q, ats []blobAt) ([]archiveItem, error) {
	if len(ats) == 0 {
		return nil, nil
	}
	var raw [][]byte
	seen := map[core.Hash]bool{}
	for _, at := range ats {
		if !seen[at.h] {
			seen[at.h] = true
			raw = append(raw, append([]byte(nil), at.h[:]...))
		}
	}
	rows, err := tx.Query(ctx, `SELECT sha256, level, size, stored_size, is_text, compression, git_sha1
	  FROM blobs WHERE sha256 = ANY($1) AND reclaimed_at IS NULL AND purged_at IS NULL
	  ORDER BY sha256, level DESC`, raw)
	if err != nil {
		return nil, internal(err, "read blobs")
	}
	defer rows.Close()
	live := map[core.Hash][]blobMeta{}
	for rows.Next() {
		var h []byte
		var m blobMeta
		if err := rows.Scan(&h, &m.level, &m.size, &m.storedSize, &m.isText, &m.compression, &m.gitSHA1); err != nil {
			return nil, internal(err, "scan blob")
		}
		live[mustHash(h)] = append(live[mustHash(h)], m)
	}
	if err := rows.Err(); err != nil {
		return nil, internal(err, "read blobs")
	}
	rows.Close()
	// Content purged since the draft wrote it (13.9) has no live row by
	// design: that is 410 PURGED, not the broken reference below.
	var gone []core.Hash
	for _, at := range ats {
		if len(live[at.h]) == 0 {
			gone = append(gone, at.h)
		}
	}
	if err := s.checkPurged(ctx, tx, gone); err != nil {
		return nil, err
	}
	items := make([]archiveItem, 0, len(ats))
	for _, at := range ats {
		ms := live[at.h]
		if len(ms) == 0 {
			return nil, internal(fmt.Errorf("no stored object for %x", at.h[:4]), "archive content")
		}
		// Another level's object first, so that a constant-time level
		// copies; the level's own object only when it is the sole copy,
		// and then ensureBlobsAt finds the row and writes nothing.
		src := ms[0]
		for _, m := range ms {
			if core.Level(m.level) != at.lv {
				src = m
				break
			}
		}
		items = append(items, archiveItem{at: at, src: blobKey(at.h, src.level, src.compression), meta: src})
	}
	if _, err := s.ensureBlobsAt(ctx, tx, items); err != nil {
		return nil, err
	}
	return items, nil
}

// noteLevels records levels in levels_used (13.4: humd refuses a level
// config that lacks a level ever written). Each level is inserted once per
// process: the cache is filled only after an insert outside a transaction,
// since an insert inside one rolls back with the blobs rows it covers.
func (s *Service) noteLevels(ctx context.Context, tx q, lvs []core.Level) error {
	var todo []int16
	for _, l := range lvs {
		if _, ok := s.levelsUsed.Load(l); !ok && !slices.Contains(todo, int16(l)) {
			todo = append(todo, int16(l))
		}
	}
	if len(todo) == 0 {
		return nil
	}
	if _, err := tx.Exec(ctx, `INSERT INTO levels_used (level, first_used) SELECT unnest($1::int2[]), now() ON CONFLICT DO NOTHING`, todo); err != nil {
		return internal(err, "record levels_used")
	}
	if _, pooled := tx.(*pgxpool.Pool); pooled {
		for _, l := range todo {
			s.levelsUsed.Store(core.Level(l), true)
		}
	}
	return nil
}

// readBlob returns the whole content of an archived blob. An object deleted
// by retention is not read: 410 VERSION_PRUNED, not a retryable 503 (G9).
func (s *Service) readBlob(ctx context.Context, h core.Hash, m blobMeta) ([]byte, error) {
	if m.purged {
		return nil, s.errPurged(ctx, h)
	}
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
	var reclaimed, purged bool
	err := s.pool.QueryRow(ctx, `SELECT b.reclaimed_at IS NOT NULL, `+purgedSQL+` FROM blobs b WHERE b.sha256 = $1 AND b.level = $2`, h[:], m.level).Scan(&reclaimed, &purged)
	if err == nil && purged {
		// Purged while this read was on its way (13.9): 410, not a retry.
		return s.errPurged(ctx, h)
	}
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
