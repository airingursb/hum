package pgcore

import (
	"context"
	"strconv"
	"strings"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/auth"
	"github.com/airingursb/hum/internal/core"
	"github.com/airingursb/hum/internal/core/policy"
)

// History of a directory (8.1: "目录：先用 paths 的前缀索引找出目录下所有路径，
// 再查 changeset_files，按版本号倒序合并"). One entry per changeset that touched
// a file below the prefix, newest first.
//
// Each page is two steps on existing indexes, no extra table:
//
//  1. the newest changeset numbers that touched the prefix: for a directory
//     with few paths (smallDirPaths), from each path's newest changes by
//     cf_path_hist (dirSeqsByPathSQL), bounded by paths x page; for a large
//     one by walking changeset_files backwards by its primary key
//     (dirSeqsSQL), which stops at the first page when the directory is busy.
//  2. those changesets' files below the prefix, and the changesets
//     themselves.
//
// The queries that start from a changeset spell that order out (a fenced
// subquery, then one paths probe per file). Written as a plain join, the
// planner, told ORDER BY path LIMIT, may walk every path below the prefix in
// path order and probe the changeset for each: 200,000 probes per changeset,
// minutes per page, on a repo where most changesets touch a few files.
//
// Files the caller may not read are left out and not counted; a changeset
// left with none is skipped, so a page is short only at the end. When the
// whole subtree is readable (the common case for service keys) counting and
// listing are done in SQL, so a changeset touching every file of a large
// directory (an import snapshot) costs one count, not one row per file.
const dirSeqsSQL = `SELECT c.seq FROM changesets c
 WHERE c.ref_id = $1 AND c.seq > $2 AND c.seq <= $3 AND c.file_count > 0
   AND EXISTS (SELECT 1 FROM (SELECT f.path_id FROM changeset_files f WHERE f.ref_id = c.ref_id AND f.seq = c.seq OFFSET 0) f
     CROSS JOIN LATERAL (SELECT path FROM paths WHERE path_id = f.path_id OFFSET 0) p
     WHERE p.path LIKE $4)
 ORDER BY c.seq DESC LIMIT $5`

// dirSeqsByPathSQL is dirSeqsSQL driven from the paths below the prefix:
// for each path its newest $5 changes in range by cf_path_hist, then the
// newest $5 of those. Used when the prefix has few paths (smallDirPaths):
// there the planner, told LIMIT, would otherwise walk changeset_files
// backwards from the head hoping for an early hit, and for a directory that
// has not changed since an import read every change of the line.
const dirSeqsByPathSQL = `SELECT DISTINCT x.seq FROM paths p CROSS JOIN LATERAL (
   SELECT f.seq FROM changeset_files f WHERE f.path_id = p.path_id AND f.ref_id = $1 AND f.seq > $2 AND f.seq <= $3
   ORDER BY f.seq DESC LIMIT $5) x
 WHERE p.path LIKE $4 AND NOT p.is_dir ORDER BY x.seq DESC LIMIT $5`

// smallDirPaths: up to this many registered paths below a prefix, walk the
// paths (dirSeqsByPathSQL); above it, walk the line backwards (dirSeqsSQL),
// where a busy directory has its newest changes near the head. Counting stops
// at the threshold, so deciding costs at most this many index entries. A
// variable so tests can run both walks on the same data.
var smallDirPaths = 20000

// dirSeqsAllSQL is dirSeqsSQL for the root prefix "/": every changeset
// with a file matches (file_count is its number of changeset_files rows),
// so an import snapshot costs one row, not one per file.
const dirSeqsAllSQL = `SELECT seq FROM changesets
 WHERE ref_id = $1 AND seq > $2 AND seq <= $3 AND file_count > 0 ORDER BY seq DESC LIMIT $4`

// dirCountsSQL counts the files below the prefix each changeset touched.
const dirCountsSQL = `SELECT u.seq, (SELECT count(*) FROM (SELECT f.path_id FROM changeset_files f WHERE f.ref_id = $1 AND f.seq = u.seq OFFSET 0) f
     CROSS JOIN LATERAL (SELECT path FROM paths WHERE path_id = f.path_id OFFSET 0) p
   WHERE p.path LIKE $3) FROM unnest($2::bigint[]) AS u(seq)`

// dirFilesSQL lists, per changeset, the first $4 files below the prefix by
// path bytes.
const dirFilesSQL = `SELECT x.seq, x.path, x.op, x.old_blob, x.new_blob, x.old_mode, x.new_mode, x.merge_kind
 FROM unnest($2::bigint[]) AS u(seq) CROSS JOIN LATERAL (
   SELECT f.seq, p.path, f.op, f.old_blob, f.new_blob, f.old_mode, f.new_mode, f.merge_kind
   FROM (SELECT * FROM changeset_files f WHERE f.ref_id = $1 AND f.seq = u.seq OFFSET 0) f
     CROSS JOIN LATERAL (SELECT path FROM paths WHERE path_id = f.path_id OFFSET 0) p
   WHERE p.path LIKE $3 ORDER BY p.path USING ~<~ LIMIT $4) x`

// dirAllFilesSQL lists every file below the prefix of these changesets, for
// a caller that may not read the whole subtree (filtered in Go).
const dirAllFilesSQL = `SELECT f.seq, p.path, f.op, f.old_blob, f.new_blob, f.old_mode, f.new_mode, f.merge_kind
 FROM changeset_files f JOIN paths p ON p.path_id = f.path_id
 WHERE f.ref_id = $1 AND f.seq = ANY($2) AND p.path LIKE $3 ORDER BY f.seq DESC, p.path USING ~<~`

// The ByPath variants below answer the same questions from the paths below
// the prefix, one primary-key probe per path: used for a changeset that
// touched more files than the directory has paths (an import snapshot seen
// from a small directory), where the queries above would read every file of
// the changeset. The LIMIT 1 keeps each probe a probe (the planner cannot
// turn a limited subquery into a hash join over the whole changeset).
const dirCountsByPathSQL = `SELECT u.seq, (SELECT count(*) FROM paths p CROSS JOIN LATERAL (
     SELECT 1 FROM changeset_files f WHERE f.ref_id = $1 AND f.seq = u.seq AND f.path_id = p.path_id LIMIT 1) x
   WHERE p.path LIKE $3) FROM unnest($2::bigint[]) AS u(seq)`

const dirFilesByPathSQL = `SELECT x.seq, x.path, x.op, x.old_blob, x.new_blob, x.old_mode, x.new_mode, x.merge_kind
 FROM unnest($2::bigint[]) AS u(seq) CROSS JOIN LATERAL (
   SELECT f.seq, p.path, f.op, f.old_blob, f.new_blob, f.old_mode, f.new_mode, f.merge_kind
   FROM paths p CROSS JOIN LATERAL (
     SELECT * FROM changeset_files f WHERE f.ref_id = $1 AND f.seq = u.seq AND f.path_id = p.path_id LIMIT 1) f
   WHERE p.path LIKE $3 ORDER BY p.path USING ~<~ LIMIT $4) x`

const dirAllFilesByPathSQL = `SELECT f.seq, p.path, f.op, f.old_blob, f.new_blob, f.old_mode, f.new_mode, f.merge_kind
 FROM unnest($2::bigint[]) AS u(seq) CROSS JOIN paths p CROSS JOIN LATERAL (
   SELECT * FROM changeset_files f WHERE f.ref_id = $1 AND f.seq = u.seq AND f.path_id = p.path_id LIMIT 1) f
 WHERE p.path LIKE $3 ORDER BY f.seq DESC, p.path USING ~<~`

// subtreeReadable reports whether c may read every path at or below dir, so
// a listing below it needs no per-path check: the key's paths cover dir, no
// level below dir is above the key's, and it is not a session key (whose
// agent condition can differ below dir).
func (a readAuth) subtreeReadable(dir string) bool {
	if a.c.Kind == core.KeySession || !auth.Covers(a.c.Paths, dir) {
		return false
	}
	levels, ok := policy.LevelsUnder(a.snap, dir)
	if !ok {
		return false
	}
	for _, l := range levels {
		if l > a.c.MaxLevel {
			return false
		}
	}
	return true
}

func (s *Service) dirHistory(ctx context.Context, c core.Caller, req core.HistoryRequest) (core.HistoryPage, error) {
	page := core.HistoryPage{Entries: []core.HistoryEntry{}}
	if err := needRead(c); err != nil {
		return page, err
	}
	prefix := req.Path
	if prefix != "/" {
		var err error
		if prefix, err = normPath(prefix, true); err != nil {
			return page, err
		}
	}
	ra, err := s.readAuth(ctx, c)
	if err != nil {
		return page, err
	}
	// Decided like GET /tree (D43): a directory on a concealed level the key
	// may not read has no history, anything else it may not read is 403.
	d := ra.dir(prefix)
	if !d.OK && !d.Conceal {
		return page, ra.deny(prefix, d)
	}
	rv, _, err := s.resolve(ctx, s.pool, c, req.Version)
	if err != nil {
		return page, err
	}
	upTo := rv.Seq
	if req.Page.Cursor != "" {
		n, err := strconv.ParseInt(req.Page.Cursor, 10, 64)
		if err != nil || n < 1 {
			return page, cerr(apierr.InvalidArgument, "bad cursor")
		}
		if n-1 < upTo {
			upTo = n - 1
		}
	}
	if !d.OK {
		return page, nil
	}
	lo := int64(0) // exclusive
	if req.After != "" {
		av, _, err := s.resolve(ctx, s.pool, c, req.After)
		if err != nil {
			return page, err
		}
		if av.RefID != rv.RefID {
			return page, cerr(apierr.InvalidArgument, "after must be a version on the same line as ref")
		}
		lo = av.Seq
	}
	if !req.Since.IsZero() {
		// Changeset times are not assumed to grow with seq (imports carry
		// git times): the oldest seq created at or after Since is a lower
		// bound, and every entry is checked against Since again below.
		var first *int64
		if err := s.pool.QueryRow(ctx, `SELECT min(seq) FROM changesets WHERE ref_id = $1 AND seq > $2 AND seq <= $3 AND created_at >= $4`,
			rv.RefID, lo, upTo, req.Since).Scan(&first); err != nil {
			return page, internal(err, "read history bound")
		}
		if first == nil {
			return page, nil
		}
		lo = max(lo, *first-1)
	}
	limit := clampLimit(req.Page.Limit)
	filesLimit := req.FilesLimit
	if filesLimit <= 0 {
		filesLimit = core.DefaultPageLimit
	}
	filesLimit = min(filesLimit, core.MaxPageLimit)
	full := ra.subtreeReadable(prefix)
	like := likePrefix(prefix)
	// nPaths: how many paths are registered below the prefix, or -1 when
	// that is more than smallDirPaths (or the prefix is the root).
	nPaths := -1
	if prefix != "/" {
		var n int
		if err := s.pool.QueryRow(ctx, `SELECT count(*) FROM (SELECT 1 FROM paths WHERE path LIKE $1 LIMIT $2) x`, like, smallDirPaths+1).Scan(&n); err != nil {
			return page, internal(err, "count directory paths")
		}
		if n <= smallDirPaths {
			nPaths = n
		}
	}
	small := nPaths >= 0
	for upTo > lo && len(page.Entries) <= limit {
		want := limit + 1 - len(page.Entries)
		seqs, err := s.dirSeqs(ctx, rv.RefID, prefix, like, small, lo, upTo, want)
		if err != nil {
			return page, err
		}
		if len(seqs) == 0 {
			break
		}
		entries, err := s.dirEntries(ctx, ra, rv, prefix, like, nPaths, seqs, full, req.Files, filesLimit)
		if err != nil {
			return page, err
		}
		for _, e := range entries {
			if !req.Since.IsZero() && e.CreatedAt.Before(req.Since) {
				continue
			}
			page.Entries = append(page.Entries, e)
		}
		if len(seqs) < want {
			break
		}
		upTo = seqs[len(seqs)-1] - 1
	}
	if len(page.Entries) > limit {
		page.Entries = page.Entries[:limit]
		page.NextCursor = strconv.FormatInt(page.Entries[limit-1].Seq, 10)
	}
	return page, nil
}

// dirSeqs returns up to want changeset numbers in (lo, upTo] that touched a
// file below prefix, newest first.
func (s *Service) dirSeqs(ctx context.Context, refID int16, prefix, like string, small bool, lo, upTo int64, want int) ([]int64, error) {
	var args []any
	sql := dirSeqsSQL
	switch {
	case prefix == "/":
		sql, args = dirSeqsAllSQL, []any{refID, lo, upTo, want}
	case small:
		sql, args = dirSeqsByPathSQL, []any{refID, lo, upTo, like, want}
	default:
		args = []any{refID, lo, upTo, like, want}
	}
	rows, err := s.pool.Query(ctx, sql, args...)
	if err != nil {
		return nil, internal(err, "read directory history")
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var n int64
		if err := rows.Scan(&n); err != nil {
			return nil, internal(err, "scan directory history")
		}
		out = append(out, n)
	}
	return out, internal(rows.Err(), "read directory history")
}

// dirEntries builds the entries of these changesets (newest first), with
// the counts and files below the prefix the caller may read. Changesets
// with no readable file below the prefix are dropped. nPaths is the number
// of paths below the prefix when small, else -1 (see dirHistory).
func (s *Service) dirEntries(ctx context.Context, ra readAuth, rv core.ResolvedVersion, prefix, like string, nPaths int, seqs []int64, full, withFiles bool, filesLimit int) ([]core.HistoryEntry, error) {
	byseq, err := s.changesetsBySeq(ctx, rv.RefID, rv.Ref, seqs)
	if err != nil {
		return nil, err
	}
	// Wide changesets touched more files than the directory has paths: ask
	// from the paths. The rest: ask from the changeset's files.
	var narrow, wide []int64
	for _, n := range seqs {
		if cs, ok := byseq[n]; ok && nPaths >= 0 && cs.FileCount > nPaths {
			wide = append(wide, n)
		} else {
			narrow = append(narrow, n)
		}
	}
	counts := map[int64]int{}
	files := map[int64][]core.ChangesetFile{}
	for _, g := range []struct {
		seqs                       []int64
		countSQL, filesSQL, allSQL string
	}{
		{narrow, dirCountsSQL, dirFilesSQL, dirAllFilesSQL},
		{wide, dirCountsByPathSQL, dirFilesByPathSQL, dirAllFilesByPathSQL},
	} {
		if len(g.seqs) == 0 {
			continue
		}
		if !full {
			if err := s.scanDirFiles(ctx, g.allSQL, []any{rv.RefID, g.seqs, like}, func(seq int64, f core.ChangesetFile) {
				if !ra.file(f.Path).OK {
					return
				}
				counts[seq]++
				if withFiles && len(files[seq]) < filesLimit {
					files[seq] = append(files[seq], f)
				}
			}); err != nil {
				return nil, err
			}
			continue
		}
		if prefix == "/" {
			// Every file of the changeset is below the root.
			for _, n := range g.seqs {
				counts[n] = byseq[n].FileCount
			}
		} else if err := s.dirCounts(ctx, g.countSQL, rv.RefID, g.seqs, like, counts); err != nil {
			return nil, err
		}
		if withFiles {
			if err := s.scanDirFiles(ctx, g.filesSQL, []any{rv.RefID, g.seqs, like, filesLimit}, func(seq int64, f core.ChangesetFile) {
				files[seq] = append(files[seq], f)
			}); err != nil {
				return nil, err
			}
		}
	}
	out := make([]core.HistoryEntry, 0, len(seqs))
	for _, n := range seqs {
		cs, ok := byseq[n]
		if !ok || counts[n] == 0 {
			continue
		}
		e := core.HistoryEntry{Kind: core.HistoryChange, Ref: rv.Ref, Seq: cs.Seq, Message: cs.Message,
			DraftID: cs.DraftID, DraftRev: cs.DraftRev, By: cs.By, CreatedAt: cs.CreatedAt, FileCount: counts[n]}
		if withFiles {
			e.Files = files[n]
			if e.Files == nil {
				e.Files = []core.ChangesetFile{}
			}
			e.FilesTruncated = len(e.Files) < counts[n]
		}
		out = append(out, e)
	}
	return out, nil
}

func (s *Service) dirCounts(ctx context.Context, sql string, refID int16, seqs []int64, like string, into map[int64]int) error {
	rows, err := s.pool.Query(ctx, sql, refID, seqs, like)
	if err != nil {
		return internal(err, "count directory history files")
	}
	defer rows.Close()
	for rows.Next() {
		var seq int64
		var n int
		if err := rows.Scan(&seq, &n); err != nil {
			return internal(err, "scan directory history count")
		}
		into[seq] = n
	}
	return internal(rows.Err(), "count directory history files")
}

func (s *Service) scanDirFiles(ctx context.Context, sql string, args []any, each func(seq int64, f core.ChangesetFile)) error {
	rows, err := s.pool.Query(ctx, sql, args...)
	if err != nil {
		return internal(err, "read directory history files")
	}
	defer rows.Close()
	for rows.Next() {
		var seq int64
		f, err := scanChangesetFile(rows, &seq)
		if err != nil {
			return internal(err, "scan directory history file")
		}
		each(seq, f)
	}
	return internal(rows.Err(), "read directory history files")
}

// changesetsBySeq loads changesets (without files) by number.
func (s *Service) changesetsBySeq(ctx context.Context, refID int16, ref string, seqs []int64) (map[int64]core.Changeset, error) {
	out := make(map[int64]core.Changeset, len(seqs))
	if len(seqs) == 0 {
		return out, nil
	}
	rows, err := s.pool.Query(ctx, `SELECT `+changesetColumns+` FROM changesets c WHERE c.ref_id = $1 AND c.seq = ANY($2)`, refID, seqs)
	if err != nil {
		return nil, internal(err, "read changesets")
	}
	defer rows.Close()
	for rows.Next() {
		cs, err := scanChangeset(rows, ref)
		if err != nil {
			return nil, internal(err, "scan changeset")
		}
		out[cs.Seq] = cs
	}
	return out, internal(rows.Err(), "read changesets")
}

// isDirPath tells a directory prefix from a file path in GET /history.
func isDirPath(p string) bool { return strings.HasSuffix(p, "/") }
