package pgcore

import (
	"context"
	"strings"

	"github.com/airingursb/hum/internal/core"
)

// One page of a directory on a line, in time proportional to the page, not to
// the directory (acceptance row 19: thousands of flat subdirectories).
//
// path_versions and dir_versions only index children by (ref, parent), so
// "children after X, by name" would read every child and sort. The path
// registry has a byte-ordered index on the full path (paths_prefix,
// text_pattern_ops), and a direct child "D/c" sorts right before its own
// subtree "D/c/...". walkChildrenSQL walks that index: land on the next path
// at or after the cursor; if it is a direct child, check it is live at the
// version and step past it; if it is deeper (the subtree of a child already
// seen), jump past the whole subtree with "D/c0" ('0' is the byte after '/').
// Each step is one index probe, and the walk stops after `want` live
// children. Paths that never lived on the line cost a probe each, which is
// the price of using the append-only registry.
//
// $1 ref_id, $2 seq, $3 the directory prefix "D/", $4 the end of its range
// "D0", $5 the inclusive start, $6 how many live children to find.
const walkChildrenSQL = `
WITH RECURSIVE walk(path, direct, live, hits) AS (
  SELECT f.path, f.direct, f.direct AND ` + liveSQL + `, (f.direct AND ` + liveSQL + `)::int
  FROM (SELECT p.path, strpos(substr(p.path, length($3) + 1), '/') = 0 AS direct
        FROM paths p WHERE p.path ~>=~ $5 AND p.path ~<~ $4
        ORDER BY p.path USING ~<~ LIMIT 1) f
  UNION ALL
  SELECT x.path, x.direct, x.live, w.hits + x.live::int
  FROM walk w, LATERAL (
    SELECT f.path, f.direct, f.direct AND ` + liveSQL + ` AS live
    FROM (SELECT p.path, strpos(substr(p.path, length($3) + 1), '/') = 0 AS direct
          FROM paths p
          WHERE p.path ~>=~ (CASE WHEN w.direct THEN w.path || chr(1)
                ELSE left(w.path, length($3) + strpos(substr(w.path, length($3) + 1), '/') - 1) || '0' END)
            AND p.path ~<~ $4
          ORDER BY p.path USING ~<~ LIMIT 1) f) x
  WHERE w.hits < $6
)
SELECT path FROM walk WHERE live`

// liveSQL: path f.path is a live file, a pruned file (a pruned_ranges row
// covers the version, 8.6: it is listed, marked pruned), or a directory with
// live children, at ($1, $2). A path can be registered both as a file and as
// a directory. Each branch is a correlated scalar subquery with LIMIT 1
// rather than EXISTS: the planner may turn EXISTS into a hash of the whole
// table, which costs O(table) per page; this way every check is one index
// probe.
const liveSQL = `(COALESCE((SELECT true FROM paths q JOIN path_versions pv ON pv.ref_id = $1 AND pv.path_id = q.path_id
      AND pv.from_seq <= $2 AND (pv.to_seq IS NULL OR pv.to_seq > $2) WHERE q.path = f.path AND NOT q.is_dir LIMIT 1), false)
   OR COALESCE((SELECT true FROM paths q JOIN pruned_ranges pr ON pr.ref_id = $1 AND pr.path_id = q.path_id
      AND pr.from_seq <= $2 AND pr.to_seq > $2 WHERE q.path = f.path AND NOT q.is_dir LIMIT 1), false)
   OR COALESCE((SELECT true FROM paths q JOIN dir_versions dv ON dv.ref_id = $1 AND dv.dir_id = q.path_id
      AND dv.from_seq <= $2 AND (dv.to_seq IS NULL OR dv.to_seq > $2) AND dv.live_children > 0 WHERE q.path = f.path AND q.is_dir LIMIT 1), false))`

// childDetailsSQL turns the walked paths into entries. A pruned file has no
// interval row; its mode comes from the last change at or before the
// version (changesets are never pruned).
const childDetailsSQL = `
SELECT p.path, p.name, p.is_dir, pv.blob, pv.mode, pv.size, dv.dir_id IS NOT NULL, pr.path_id IS NOT NULL, cf.new_mode
FROM paths p
LEFT JOIN path_versions pv ON NOT p.is_dir AND pv.ref_id = $1 AND pv.path_id = p.path_id
  AND pv.from_seq <= $2 AND (pv.to_seq IS NULL OR pv.to_seq > $2)
LEFT JOIN pruned_ranges pr ON NOT p.is_dir AND pv.path_id IS NULL AND pr.ref_id = $1 AND pr.path_id = p.path_id
  AND pr.from_seq <= $2 AND pr.to_seq > $2
LEFT JOIN LATERAL (SELECT f.new_mode FROM changeset_files f
  WHERE pr.path_id IS NOT NULL AND f.path_id = p.path_id AND f.ref_id = $1 AND f.seq <= $2 ORDER BY f.seq DESC LIMIT 1) cf ON true
LEFT JOIN dir_versions dv ON p.is_dir AND dv.ref_id = $1 AND dv.dir_id = p.path_id
  AND dv.from_seq <= $2 AND (dv.to_seq IS NULL OR dv.to_seq > $2) AND dv.live_children > 0
WHERE p.path = ANY($3)`

// pageLineDir returns up to limit visible direct children of dir after the
// name `after`, sorted by name bytes, on a line version (no draft overlay),
// and whether more follow. Entries the caller may not see are skipped and the
// walk goes on, so a page is short only at the end of the directory.
func (s *Service) pageLineDir(ctx context.Context, ra readAuth, v *view, dir, after string, limit int) ([]core.TreeEntry, bool, error) {
	hi := strings.TrimSuffix(dir, "/") + "0"
	lo := dir + after + "\x01"
	var out []core.TreeEntry
	for {
		want := limit + 1 - len(out)
		paths, err := s.walkChildren(ctx, v, dir, hi, lo, want)
		if err != nil {
			return nil, false, err
		}
		entries, err := s.childEntries(ctx, v, paths)
		if err != nil {
			return nil, false, err
		}
		for _, e := range entries {
			p := dir + e.Name
			if e.Type == core.EntryDir {
				p += "/"
			}
			if visibleEntry(ra, p, &e) {
				out = append(out, e)
			}
		}
		if len(out) > limit {
			return out[:limit], true, nil
		}
		if len(paths) < want {
			return out, false, nil
		}
		lo = paths[len(paths)-1] + "\x01"
	}
}

func (s *Service) walkChildren(ctx context.Context, v *view, dir, hi, lo string, want int) ([]string, error) {
	rows, err := s.pool.Query(ctx, walkChildrenSQL, v.rv.RefID, v.rv.Seq, dir, hi, lo, want)
	if err != nil {
		return nil, internal(err, "walk directory")
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return nil, internal(err, "scan directory walk")
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, internal(err, "walk directory")
	}
	return out, nil
}

// childEntries loads the entries for walked paths, in the walk's order.
func (s *Service) childEntries(ctx context.Context, v *view, paths []string) ([]core.TreeEntry, error) {
	if len(paths) == 0 {
		return nil, nil
	}
	rows, err := s.pool.Query(ctx, childDetailsSQL, v.rv.RefID, v.rv.Seq, paths)
	if err != nil {
		return nil, internal(err, "read directory entries")
	}
	defer rows.Close()
	byPath := map[string]core.TreeEntry{}
	for rows.Next() {
		var p, name string
		var isDir, dirLive, pruned bool
		var blob []byte
		var mode, prunedMode *int16
		var size *int64
		if err := rows.Scan(&p, &name, &isDir, &blob, &mode, &size, &dirLive, &pruned, &prunedMode); err != nil {
			return nil, internal(err, "scan directory entry")
		}
		switch {
		case isDir && dirLive:
			byPath[p] = core.TreeEntry{Name: name, Type: core.EntryDir}
		case !isDir && blob != nil:
			byPath[p] = core.TreeEntry{Name: name, Type: entryType(core.Mode(*mode)), Mode: core.Mode(*mode), Blob: mustHash(blob), Size: *size}
		case !isDir && pruned:
			byPath[p] = prunedEntry(name, prunedMode)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, internal(err, "read directory entries")
	}
	out := make([]core.TreeEntry, 0, len(paths))
	for _, p := range paths {
		if e, ok := byPath[p]; ok {
			out = append(out, e)
		}
	}
	return out, nil
}

// visibleEntry applies the same per-entry checks as listDir: files the
// caller may read, directories it may list (paths, level and agent
// condition, D43); anything else is left out without a trace. p is the
// entry's full path, with a trailing "/" for directories. It sets the
// entry's current level.
func visibleEntry(ra readAuth, p string, e *core.TreeEntry) bool {
	if e.Type == core.EntryDir {
		if !ra.dir(p).OK {
			return false
		}
		e.Level = ra.dirLevel(p)
		return true
	}
	if !ra.file(p).OK {
		return false
	}
	e.Level = ra.fileLevel(p)
	return true
}

// prunedEntry is a file listed at an old version whose interval row was
// pruned (8.6): no hash, no size.
func prunedEntry(name string, mode *int16) core.TreeEntry {
	m := core.ModeFile
	if mode != nil {
		m = core.Mode(*mode)
	}
	return core.TreeEntry{Name: name, Type: entryType(m), Mode: m, Pruned: true}
}
