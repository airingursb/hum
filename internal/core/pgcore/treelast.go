package pgcore

import (
	"context"
	"slices"
	"strings"

	"github.com/airingursb/hum/internal/core"
)

// GET /tree?recursive=true and ?last_change=true (8.1). Both read a line
// version only and use the existing indexes, no extra table:
//
//   - recursive: every file below the directory, one flat page sorted by the
//     bytes of the full path. It walks paths_prefix (text_pattern_ops) in
//     order and probes path_versions / pruned_ranges by primary key for each
//     path, so a page costs about its size plus the paths below that never
//     lived on the line.
//   - last_change: the live interval of a file at version N starts at the
//     changeset that last changed its content or mode (path_versions rows
//     are only written by merges, 6.4), so "last change at N" is that row's
//     from_seq; no walk over changeset_files.

// recursiveFilesSQL: $1 ref_id, $2 seq, $3 inclusive start, $4 exclusive end
// ("D0" for directory "D/"), $5 how many.
const recursiveFilesSQL = `
SELECT p.path, pv.blob, pv.mode, pv.size, pr.path_id IS NOT NULL, cf.new_mode
FROM paths p
LEFT JOIN path_versions pv ON pv.ref_id = $1 AND pv.path_id = p.path_id
  AND pv.from_seq <= $2 AND (pv.to_seq IS NULL OR pv.to_seq > $2)
LEFT JOIN pruned_ranges pr ON pv.path_id IS NULL AND pr.ref_id = $1 AND pr.path_id = p.path_id
  AND pr.from_seq <= $2 AND pr.to_seq > $2
LEFT JOIN LATERAL (SELECT f.new_mode FROM changeset_files f
  WHERE pr.path_id IS NOT NULL AND f.path_id = p.path_id AND f.ref_id = $1 AND f.seq <= $2 ORDER BY f.seq DESC LIMIT 1) cf ON true
WHERE p.path ~>=~ $3 AND p.path ~<~ $4 AND NOT p.is_dir AND (pv.path_id IS NOT NULL OR pr.path_id IS NOT NULL)
ORDER BY p.path USING ~<~ LIMIT $5`

// pageRecursive returns up to limit visible files below dir after the
// relative name `after`, and whether more follow. Names are relative to dir.
func (s *Service) pageRecursive(ctx context.Context, ra readAuth, v *view, dir, after string, limit int) ([]core.TreeEntry, bool, error) {
	hi := strings.TrimSuffix(dir, "/") + "0"
	lo := dir
	if after != "" {
		lo = dir + after + "\x01"
	}
	var out []core.TreeEntry
	for {
		want := limit + 1 - len(out)
		rows, err := s.pool.Query(ctx, recursiveFilesSQL, v.rv.RefID, v.rv.Seq, lo, hi, want)
		if err != nil {
			return nil, false, internal(err, "list files below directory")
		}
		n := 0
		last := ""
		for rows.Next() {
			var p string
			var blob []byte
			var mode, prunedMode *int16
			var size *int64
			var pruned bool
			if err := rows.Scan(&p, &blob, &mode, &size, &pruned, &prunedMode); err != nil {
				rows.Close()
				return nil, false, internal(err, "scan file below directory")
			}
			n++
			last = p
			name := p[len(dir):]
			var e core.TreeEntry
			if pruned {
				e = prunedEntry(name, prunedMode)
			} else {
				m := core.Mode(*mode)
				e = core.TreeEntry{Name: name, Type: entryType(m), Mode: m, Blob: mustHash(blob), Size: *size}
			}
			if visibleEntry(ra, p, &e) {
				out = append(out, e)
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, false, internal(err, "list files below directory")
		}
		if len(out) > limit {
			return out[:limit], true, nil
		}
		if n < want {
			return out, false, nil
		}
		lo = last + "\x01"
	}
}

// withLastChange fills LastChange on the page's file entries (and those of
// nested children) and page.Changes, when the request asked for it.
func (s *Service) withLastChange(ctx context.Context, req core.ListTreeRequest, v *view, dir string, page *core.TreePage) error {
	if !req.LastChange {
		return nil
	}
	page.Changes = []core.ChangeInfo{}
	byPath := map[string]*core.TreeEntry{}
	var walk func(base string, es []core.TreeEntry)
	walk = func(base string, es []core.TreeEntry) {
		for i := range es {
			e := &es[i]
			switch {
			case e.Type == core.EntryDir:
				walk(base+e.Name+"/", e.Children)
			case !e.Pruned:
				byPath[base+e.Name] = e
			}
		}
	}
	walk(dir, page.Entries)
	if len(byPath) == 0 {
		return nil
	}
	paths := make([]string, 0, len(byPath))
	for p := range byPath {
		paths = append(paths, p)
	}
	rows, err := s.pool.Query(ctx, `SELECT p.path, pv.from_seq FROM paths p JOIN path_versions pv ON pv.ref_id = $1 AND pv.path_id = p.path_id
	  AND pv.from_seq <= $2 AND (pv.to_seq IS NULL OR pv.to_seq > $2) WHERE p.path = ANY($3) AND NOT p.is_dir`, v.rv.RefID, v.rv.Seq, paths)
	if err != nil {
		return internal(err, "read last changes")
	}
	seqOf := map[string]int64{}
	for rows.Next() {
		var p string
		var seq int64
		if err := rows.Scan(&p, &seq); err != nil {
			rows.Close()
			return internal(err, "scan last change")
		}
		seqOf[p] = seq
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return internal(err, "read last changes")
	}
	seen := map[int64]bool{}
	var seqs []int64
	for _, n := range seqOf {
		if !seen[n] {
			seen[n] = true
			seqs = append(seqs, n)
		}
	}
	css, err := s.changesetsBySeq(ctx, v.rv.RefID, v.rv.Ref, seqs)
	if err != nil {
		return err
	}
	for p, n := range seqOf {
		if cs, ok := css[n]; ok {
			byPath[p].LastChange = &core.LastChange{Seq: n, CreatedAt: cs.CreatedAt}
		}
	}
	slices.Sort(seqs)
	slices.Reverse(seqs)
	for _, n := range seqs {
		if cs, ok := css[n]; ok {
			page.Changes = append(page.Changes, core.ChangeInfo{Seq: n, Message: cs.Message, DraftID: cs.DraftID, DraftRev: cs.DraftRev, By: cs.By, CreatedAt: cs.CreatedAt})
		}
	}
	return nil
}

// withGitSHA1 fills GitSHA1 on the page's file and symlink entries (and those
// of nested children) from blobs.git_sha1: one query per page, no content
// read. Gitlinks keep nil (their git id is the content, not a blob id);
// pruned entries have no blob.
func (s *Service) withGitSHA1(ctx context.Context, page *core.TreePage) error {
	var refs []*core.TreeEntry
	var walk func(es []core.TreeEntry)
	walk = func(es []core.TreeEntry) {
		for i := range es {
			e := &es[i]
			switch {
			case e.Type == core.EntryDir:
				walk(e.Children)
			case e.Type == core.EntryGitlink, e.Pruned:
			default:
				refs = append(refs, e)
			}
		}
	}
	walk(page.Entries)
	if len(refs) == 0 {
		return nil
	}
	hashes := make([]core.Hash, 0, len(refs))
	seen := map[core.Hash]bool{}
	for _, e := range refs {
		if !seen[e.Blob] {
			seen[e.Blob] = true
			hashes = append(hashes, e.Blob)
		}
	}
	metas, err := blobMetas(ctx, s.pool, hashes)
	if err != nil {
		return err
	}
	for _, e := range refs {
		m, ok := metas[e.Blob]
		if !ok || len(m.gitSHA1) != len(core.SHA1{}) {
			continue
		}
		var id core.SHA1
		copy(id[:], m.gitSHA1)
		e.GitSHA1 = &id
	}
	return nil
}
