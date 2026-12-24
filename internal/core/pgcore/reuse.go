package pgcore

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"sort"

	"github.com/jackc/pgx/v5"
	"golang.org/x/sync/errgroup"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

// The write-time reuse check (R4: #119 G1 and 4.4, D42 Q11, 6.13).
//
// A write that references content already in blobs (dedup by hash) commits
// that reference only at the end of its transaction, while the reclaim job
// (ReclaimBlobs, R5) deletes the objects of due rows nobody references.
// Content whose row is not marked (reclaim_after empty) is reused without a
// lock: a row is marked at least a grace period before the job may take it,
// and a write commits well within that. A marked row is the window R4
// closes: the job may take it at any moment, find no reference yet, and
// delete the object under the writer's feet.
//
// So a write passes every content it reuses to reviveBlobs, inside its
// transaction, before it commits the reference. reviveBlobs reads the rows
// without a lock; only marked or reclaimed ones are locked FOR UPDATE, in
// one statement in (sha256, level) order, and read again under the lock.
// ReclaimBlobs takes its rows FOR UPDATE SKIP LOCKED in the same order and
// deletes inside its transaction while it holds them, so under the lock a
// row is in one of three states:
//
//   - live and not marked: another writer or the job's own reference check
//     cleared it meanwhile; nothing to do.
//   - marked, not reclaimed: the object should be there, unless a reclaim
//     deleted it and then failed to commit, so it is checked (Exists) and,
//     if missing, written again from what the writer holds; then
//     reclaim_after is cleared. The job sets it again only a grace period
//     ahead of a later prune, by when this reference is committed and seen.
//   - reclaimed (reclaimed_at set): a reclaim held the row while the writer
//     stored or found the content outside the transaction, then deleted the
//     object and committed, and the writer got the lock after it. The
//     content is stored again through ensureBlobsAt, whose reclaimed branch
//     (storeObjects, then registerBlobs) writes the object first and only
//     then makes the row live: R5's path, now under the writer's lock. A
//     write that does not hold the content (copy_from, an import of a blob
//     stored with PutBlob earlier) fails instead: 410 VERSION_PRUNED for a
//     copy (D42 Q2), BLOB_MISSING for an import.
//
// A row is never cleared without its object being there.
//
// Lock order in a write transaction: its draft rows (or refs/repos rows for
// merges and imports) first, then the blobs rows, all in this one
// statement, then any blobs row the same transaction inserts or makes live
// (promoteUploads, the restores here, which touch rows already locked),
// then audit_chain_head and the outbox lock. PruneBatch takes blobs rows
// in the same (sha256, level) order before audit_chain_head; ReclaimBlobs
// never waits for a blobs row and takes nothing a writer takes after its
// blobs rows (policy_head FOR SHARE included: a merge that changes the
// policy locks its blobs rows before its UPDATE of policy_head). The
// reclassify job locks its source rows FOR SHARE in the same order before
// inserting rows. So a writer at most waits for the job or another writer
// to commit.
//
// Which writes reuse content (see each call): inline content and uploads
// in WriteChanges and Resolve, copy_from in both, three-way merge results
// (decide) in Merge, Rebase and followStack, the archive of a draft's
// content at merge time (archiveOverlay), and AppendImported's blobs.
// Content that a write takes from a version that is itself referenced at
// read time (take=target, chmod, a merge's draft or target side, the import
// snapshot's legacy files) needs no check: the reference it was read
// through is removed only by a prune, which marks the row a full grace
// period ahead.

// reuse is one content a write references: at is the blobs row the
// reference reads (the content at its path's level).
type reuse struct {
	at blobAt
	// anyLevel: any live row of at.h backs the reference (copy_from, imports:
	// reads fall back to another level's copy, a merge archives from it).
	// Otherwise exactly the row at.
	anyLevel bool
	// again is where the object can be stored again from: the content, or
	// an object (staging upload, another level's copy) to copy. nil when the
	// write does not hold the content.
	again *archiveItem
	// uploadOf, when set, is the draft whose upload of at.h is again
	// (looked up only when needed).
	uploadOf string
	// gone is the error when the content is gone and cannot be stored again.
	gone error
}

func contentReuse(at blobAt, c []byte) reuse {
	it := contentItem(at, c)
	return reuse{at: at, again: &it}
}

func itemReuse(it archiveItem) reuse {
	return reuse{at: it.at, again: &it}
}

// mergedReuses is the reuse of each three-way result in ds (decide).
func mergedReuses(ds []decision) []reuse {
	var out []reuse
	for _, x := range ds {
		if x.merged != nil && x.conflict == nil && x.out.exists {
			out = append(out, contentReuse(blobAt{x.out.blob, x.mergedLv}, x.merged))
		}
	}
	return out
}

// reviveLockSQL locks the blobs rows (h, l) of $1, $2 that are not purged
// and reads their retention columns. ORDER BY is applied before FOR UPDATE
// (LockRows over a Sort, TestReuseLockOrder), so the rows are locked in
// (sha256, level) order whatever order the pairs come in, as ReclaimBlobs
// and PruneBatch take theirs. Under READ COMMITTED a row the reclaim
// changed while this waited is returned as that commit left it.
const reviveLockSQL = `SELECT b.sha256, b.level, b.reclaim_after IS NOT NULL, b.reclaimed_at IS NOT NULL, b.compression
  FROM blobs b JOIN unnest($1::bytea[], $2::int2[]) AS x(h, l) ON b.sha256 = x.h AND b.level = x.l
 WHERE b.purged_at IS NULL
 ORDER BY b.sha256, b.level FOR UPDATE OF b`

// reviveBlobs is the reuse check for rs inside tx (see the top of this
// file). tx must be a transaction: the locks are held until it commits.
func (s *Service) reviveBlobs(ctx context.Context, tx pgx.Tx, rs []reuse) error {
	if len(rs) == 0 {
		return nil
	}
	// Purged content (13.9) is refused before any blobs row is locked: the
	// shared purge lock of each hash comes before the row locks, and the
	// read of the rows below is the check (lockPurges, purge.go).
	hs := make([]core.Hash, len(rs))
	for i, r := range rs {
		hs[i] = r.at.h
	}
	if err := lockPurges(ctx, tx, hs); err != nil {
		return err
	}
	var raw [][]byte
	seenH := map[core.Hash]bool{}
	for _, r := range rs {
		if !seenH[r.at.h] {
			seenH[r.at.h] = true
			raw = append(raw, append([]byte(nil), r.at.h[:]...))
		}
	}
	type rowState = reuseRow
	// Purged rows (13.9) are left out everywhere: purge is final, nothing
	// brings such content back (readBefore refuses it).
	read := func(sql string, args ...any) (map[blobAt]rowState, error) {
		rows, err := tx.Query(ctx, sql, args...)
		if err != nil {
			return nil, internal(err, "read blobs")
		}
		defer rows.Close()
		out := map[blobAt]rowState{}
		for rows.Next() {
			var hb []byte
			var l int16
			var st rowState
			if err := rows.Scan(&hb, &l, &st.marked, &st.reclaimed, &st.comp); err != nil {
				return nil, internal(err, "scan blob")
			}
			out[blobAt{mustHash(hb), core.Level(l)}] = st
		}
		return out, internal(rows.Err(), "read blobs")
	}
	before, err := s.readBefore(ctx, tx, raw)
	if err != nil {
		return err
	}
	// Indexed once: an import looks up every hash of a commit, and a scan of
	// the whole map per hash is quadratic (a first commit of 200k files spent
	// over 10 s between statements and lost its transaction).
	byHash := func(m map[blobAt]rowState) map[core.Hash][]blobAt {
		out := make(map[core.Hash][]blobAt, len(m))
		for at := range m {
			out[at.h] = append(out[at.h], at)
		}
		return out
	}
	liveOf := byHash(before)
	// What needs the lock: an exact row that is marked or reclaimed; for
	// anyLevel, a hash none of whose live rows is unmarked.
	lock := map[blobAt]bool{}
	var exact []reuse
	var anyLv []reuse
	for _, r := range rs {
		if !r.anyLevel {
			if st, ok := before[r.at]; ok && (st.marked || st.reclaimed) {
				lock[r.at] = true
				exact = append(exact, r)
			}
			continue
		}
		clean := false
		live := liveOf[r.at.h]
		for _, at := range live {
			if st := before[at]; !st.reclaimed && !st.marked {
				clean = true
			}
		}
		if clean {
			continue
		}
		for _, at := range live {
			if !before[at].reclaimed {
				lock[at] = true
			}
		}
		anyLv = append(anyLv, r)
	}
	if len(exact) == 0 && len(anyLv) == 0 {
		return nil
	}
	held := map[blobAt]rowState{}
	if len(lock) > 0 {
		var hs [][]byte
		var lvs []int16
		for at := range lock {
			hs, lvs = append(hs, append([]byte(nil), at.h[:]...)), append(lvs, int16(at.lv))
		}
		held, err = read(reviveLockSQL, hs, lvs)
		if err != nil {
			return err
		}
	}
	if s.reuseHook != nil {
		s.reuseHook("reuse:locked")
	}
	if s.objects == nil {
		return internal(fmt.Errorf("no object store configured"), "store blob")
	}

	// Rows to look at under the lock: marked exact rows and every live row
	// of an anyLevel hash are checked for their object.
	check := map[blobAt]bool{}
	for _, r := range exact {
		if st, ok := held[r.at]; ok && st.marked && !st.reclaimed {
			check[r.at] = true
		}
	}
	heldOf := byHash(held)
	for _, r := range anyLv {
		for _, at := range heldOf[r.at.h] {
			if st := held[at]; !st.reclaimed && st.marked {
				check[at] = true
			}
		}
	}
	present, err := s.objectsExist(ctx, check, func(at blobAt) string { return blobKey(at.h, int16(at.lv), held[at].comp) })
	if err != nil {
		return err
	}

	var clear []blobAt        // marked rows whose object is (or will be) there
	var write []archiveItem   // objects of marked rows written again, then cleared
	var restore []archiveItem // reclaimed rows stored again (ensureBlobsAt)
	done := map[blobAt]bool{}
	for _, r := range exact {
		if done[r.at] {
			continue
		}
		st, ok := held[r.at]
		if !ok || (!st.marked && !st.reclaimed) {
			done[r.at] = true // revived or kept meanwhile
			continue
		}
		again, err := s.againOf(ctx, tx, r, rs)
		if err != nil {
			return err
		}
		switch {
		case st.reclaimed:
			if again == nil {
				return goneErr(r)
			}
			if again.meta.compression != st.comp {
				return internal(fmt.Errorf("reclaimed row of %x has compression %d", r.at.h[:4], st.comp), "store blob again")
			}
			restore = append(restore, *again)
		case present[r.at]:
			clear = append(clear, r.at)
		case again == nil:
			return goneErr(r)
		case again.meta.compression != st.comp:
			return internal(fmt.Errorf("object of %x missing, row has compression %d", r.at.h[:4], st.comp), "store blob again")
		default:
			write = append(write, *again)
			clear = append(clear, r.at)
		}
		done[r.at] = true
	}
	for _, r := range anyLv {
		ats := slices.Clone(heldOf[r.at.h])
		// The copy a read of the reference uses (blobMetasAt): the level
		// asked for, then the highest.
		sort.Slice(ats, func(i, j int) bool {
			ei, ej := ats[i].lv == r.at.lv, ats[j].lv == r.at.lv
			if ei != ej {
				return ei
			}
			return ats[i].lv > ats[j].lv
		})
		var keep *blobAt
		for _, at := range ats {
			st := held[at]
			if st.reclaimed {
				continue
			}
			if !st.marked || done[at] || present[at] {
				keep = &at
				break
			}
		}
		if keep == nil {
			return goneErr(r)
		}
		if st := held[*keep]; st.marked && !done[*keep] {
			clear = append(clear, *keep)
			done[*keep] = true
		}
	}

	if len(write) > 0 {
		g, gctx := errgroup.WithContext(ctx)
		g.SetLimit(putParallel)
		for _, it := range write {
			g.Go(func() error { return s.putObject(gctx, it) })
		}
		if err := g.Wait(); err != nil {
			return err
		}
	}
	if len(clear) > 0 {
		hs, lvs := make([][]byte, len(clear)), make([]int16, len(clear))
		for i, at := range clear {
			hs[i], lvs[i] = append([]byte(nil), at.h[:]...), int16(at.lv)
		}
		if _, err := tx.Exec(ctx, `UPDATE blobs b SET reclaim_after = NULL
		  FROM unnest($1::bytea[], $2::int2[]) AS x(h, l) WHERE b.sha256 = x.h AND b.level = x.l`, hs, lvs); err != nil {
			return internal(err, "revive blobs")
		}
	}
	if len(restore) > 0 {
		if _, err := s.ensureBlobsAt(ctx, tx, restore); err != nil {
			return err
		}
		// ensureBlobsAt makes a row live only after its object is stored;
		// check that it did, rather than let the reference point at a
		// reclaimed row.
		hs, lvs := make([][]byte, len(restore)), make([]int16, len(restore))
		for i, it := range restore {
			hs[i], lvs[i] = append([]byte(nil), it.at.h[:]...), int16(it.at.lv)
		}
		var left int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM blobs b JOIN unnest($1::bytea[], $2::int2[]) AS x(h, l)
		  ON b.sha256 = x.h AND b.level = x.l WHERE b.reclaimed_at IS NOT NULL OR b.reclaim_after IS NOT NULL`, hs, lvs).Scan(&left); err != nil {
			return internal(err, "revive blobs")
		}
		if left > 0 {
			return internal(fmt.Errorf("%d reclaimed rows not made live", left), "store blob again")
		}
	}
	return nil
}

// againOf is where r's object can be stored again from: r.again, another
// reuse of the same row that holds the content, or r's draft upload.
func (s *Service) againOf(ctx context.Context, tx q, r reuse, rs []reuse) (*archiveItem, error) {
	if r.again != nil {
		return r.again, nil
	}
	for _, o := range rs {
		if o.at == r.at && !o.anyLevel && o.again != nil {
			return o.again, nil
		}
	}
	for _, o := range rs {
		if o.at == r.at && !o.anyLevel && o.uploadOf != "" {
			it, ok, err := uploadItem(ctx, tx, o.uploadOf, o.at)
			if err != nil || !ok {
				return nil, err
			}
			return &it, nil
		}
	}
	return nil, nil
}

func goneErr(r reuse) error {
	if r.gone != nil {
		return r.gone
	}
	return internal(fmt.Errorf("content %x was reclaimed and cannot be stored again", r.at.h[:4]), "reuse content")
}

// objectsExist checks the objects of ats (key gives each key) in parallel.
func (s *Service) objectsExist(ctx context.Context, ats map[blobAt]bool, key func(blobAt) string) (map[blobAt]bool, error) {
	out := make(map[blobAt]bool, len(ats))
	if len(ats) == 0 {
		return out, nil
	}
	list := make([]blobAt, 0, len(ats))
	for at := range ats {
		list = append(list, at)
	}
	ok := make([]bool, len(list))
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(putParallel)
	for i, at := range list {
		g.Go(func() error {
			e, err := s.objects.Exists(gctx, key(at))
			if err != nil {
				return &core.Error{Code: apierr.Unavailable, Message: "object storage read failed", Cause: err}
			}
			ok[i] = e
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return nil, err
	}
	for i, at := range list {
		out[at] = ok[i]
	}
	return out, nil
}

// putObject writes the item's object at its level: the content, or a copy of src.
func (s *Service) putObject(ctx context.Context, it archiveItem) error {
	key := blobKey(it.at.h, int16(it.at.lv), it.meta.compression)
	if it.content == nil {
		if err := s.objects.Copy(ctx, it.src, key); err != nil {
			return &core.Error{Code: apierr.Unavailable, Message: "object storage copy failed", Cause: err}
		}
		return nil
	}
	if err := s.objects.Put(ctx, key, int64(len(it.content)), bytes.NewReader(it.content)); err != nil {
		return &core.Error{Code: apierr.Unavailable, Message: "object storage write failed", Cause: err}
	}
	return nil
}

// reuseRow is the retention state of one blobs row, as reviveBlobs reads it.
type reuseRow struct {
	marked, reclaimed bool
	comp              int16
}

// readBefore is reviveBlobs' first read: the retention columns of the live
// blobs rows of raw, and the purge check after lockPurges. A purged hash
// refuses the write (refusePurged); every row of it carries purgedSQL.
func (s *Service) readBefore(ctx context.Context, tx pgx.Tx, raw [][]byte) (map[blobAt]reuseRow, error) {
	rows, err := tx.Query(ctx, `SELECT b.sha256, b.level, b.reclaim_after IS NOT NULL, b.reclaimed_at IS NOT NULL, b.compression, `+purgedSQL+`
	  FROM blobs b WHERE b.sha256 = ANY($1)`, raw)
	if err != nil {
		return nil, internal(err, "read blobs")
	}
	out := map[blobAt]reuseRow{}
	var hits []core.Hash
	seen := map[core.Hash]bool{}
	for rows.Next() {
		var hb []byte
		var l int16
		var st reuseRow
		var purged bool
		if err := rows.Scan(&hb, &l, &st.marked, &st.reclaimed, &st.comp, &purged); err != nil {
			rows.Close()
			return nil, internal(err, "scan blob")
		}
		h := mustHash(hb)
		if purged {
			if !seen[h] {
				seen[h] = true
				hits = append(hits, h)
			}
			continue
		}
		out[blobAt{h, core.Level(l)}] = st
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, internal(err, "read blobs")
	}
	if err := s.refusePurged(ctx, tx, hits, nil); err != nil {
		return nil, err
	}
	return out, nil
}
