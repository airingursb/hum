package pgcore

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/auth"
	"github.com/airingursb/hum/internal/core"
)

func needRead(c core.Caller) error {
	return denied(auth.CheckOp(scopeOf(c), auth.OpRead))
}

// Refs lists lines (main and legacy/*).
func (s *Service) Refs(ctx context.Context, c core.Caller) ([]core.RefInfo, error) {
	if err := needRead(c); err != nil {
		return nil, err
	}
	rows, err := s.pool.Query(ctx, `SELECT name, kind, head_seq, head_hash, frozen, frozen_reason, created_at FROM refs ORDER BY ref_id`)
	if err != nil {
		return nil, internal(err, "list refs")
	}
	defer rows.Close()
	out := []core.RefInfo{}
	for rows.Next() {
		var r core.RefInfo
		var kind int16
		var hash []byte
		var reason *string
		if err := rows.Scan(&r.Name, &kind, &r.HeadSeq, &hash, &r.Frozen, &reason, &r.CreatedAt); err != nil {
			return nil, internal(err, "scan ref")
		}
		r.Kind, r.HeadHash, r.Reason, r.CreatedAt = core.RefKind(kind), mustHash(hash), strOr(reason), r.CreatedAt.UTC()
		out = append(out, r)
	}
	return out, internal(rows.Err(), "list refs")
}

// splitLines splits text into lines without their "\n"; a final newline does
// not start another line.
func splitLines(b []byte) []string {
	if len(b) == 0 {
		return nil
	}
	s := string(b)
	s = strings.TrimSuffix(s, "\n")
	return strings.Split(s, "\n")
}

// ReadFiles reads one or many files, whole or by line ranges (8.1).
func (s *Service) ReadFiles(ctx context.Context, c core.Caller, req core.ReadFilesRequest) (core.ReadFilesResult, error) {
	var res core.ReadFilesResult
	if len(req.Files) == 0 {
		return res, cerr(apierr.InvalidArgument, "no files requested")
	}
	paths := make([]string, len(req.Files))
	for i, f := range req.Files {
		p, err := normPath(f.Path, false)
		if err != nil {
			return res, err
		}
		paths[i] = p
	}
	if d := auth.CheckPaths(scopeOf(c), auth.OpRead, paths...); d != nil {
		return res, denied(d)
	}
	v, err := s.openView(ctx, s.pool, c, req.Version)
	if err != nil {
		return res, err
	}
	res.Version = v.rv
	ids, err := s.pathIDsOf(ctx, s.pool, paths)
	if err != nil {
		return res, err
	}
	var idList []int64
	for _, id := range ids {
		idList = append(idList, id)
	}
	states, err := v.states(ctx, s.pool, idList)
	if err != nil {
		return res, err
	}
	var hs []core.Hash
	for _, st := range states {
		if st.exists {
			hs = append(hs, st.blob)
		}
	}
	metas, err := blobMetas(ctx, s.pool, hs)
	if err != nil {
		return res, err
	}
	// Pruned files share one lookup: repos, rule sets and oldest kept
	// versions are read once for the batch, not once per file.
	pl := s.newPrunedLookup(s.pool)
	var prunedIDs []int64
	for id, st := range states {
		if st.pruned != nil {
			prunedIDs = append(prunedIDs, id)
		}
	}
	if err := pl.prefetchOldest(ctx, v.rv.RefID, v.rv.Ref, prunedIDs); err != nil {
		return res, err
	}
	for i, spec := range req.Files {
		p := paths[i]
		fr := core.FileResult{Path: p}
		id, ok := ids[p]
		st := states[id]
		if ok && st.pruned != nil {
			// The version is inside a pruned range (8.6): the file existed,
			// its content is gone. GET /files answers 410, batchGet marks it.
			if fr.Pruned, err = pl.details(ctx, v.rv, p, id, st.pruned); err != nil {
				return res, err
			}
			fr.Exists = true
			res.Files = append(res.Files, fr)
			continue
		}
		if !ok || !st.exists {
			res.Files = append(res.Files, fr)
			continue
		}
		m := metas[st.blob]
		if m.reclaimed {
			// Content a closed draft's revision still names, deleted by
			// retention (Q2, G9): no range explains it.
			fr.Exists, fr.Pruned = true, reclaimedDetails(p, v.rv)
			res.Files = append(res.Files, fr)
			continue
		}
		fr.Exists, fr.Blob, fr.Mode, fr.Size, fr.IsText = true, st.blob, st.mode, m.size, m.isText
		if len(spec.Lines) == 0 && m.size > core.InlineContentLimit {
			url, err := s.objects.SignGet(ctx, blobKey(st.blob, m.level, m.compression), core.DownloadURLLifetime)
			if err != nil {
				return res, &core.Error{Code: apierr.Unavailable, Message: "cannot sign download url", Cause: err}
			}
			fr.DownloadURL = url
			res.Files = append(res.Files, fr)
			continue
		}
		if len(spec.Lines) > 0 && !m.isText {
			return res, cerrf(apierr.NotText, "%s is not a text file; read it whole", p)
		}
		content, err := s.readBlob(ctx, st.blob, m)
		if isReclaimed(err) {
			// Reclaimed after metas was read: marked like the case above,
			// and so are later items naming the same content.
			m.reclaimed = true
			metas[st.blob] = m
			res.Files = append(res.Files, core.FileResult{Path: p, Exists: true, Pruned: reclaimedDetails(p, v.rv)})
			continue
		}
		if err != nil {
			return res, err
		}
		if m.isText {
			lines := splitLines(content)
			fr.TotalLines = len(lines)
			if m.lineCount == nil {
				_, _ = s.pool.Exec(ctx, `UPDATE blobs SET line_count = $2 WHERE sha256 = $1 AND line_count IS NULL`, st.blob[:], len(lines))
			}
			for _, r := range spec.Lines {
				from, to := r.From, r.To
				if from < 1 {
					return res, cerrf(apierr.InvalidArgument, "line ranges start at 1")
				}
				if to == 0 || to > len(lines) {
					if to > len(lines) {
						fr.Truncated = true
					}
					to = len(lines)
				}
				if to < from && r.To != 0 && r.To < from {
					return res, cerrf(apierr.InvalidArgument, "line range %d-%d is reversed", r.From, r.To)
				}
				if from > len(lines) {
					fr.Truncated = true
					fr.Ranges = append(fr.Ranges, core.LineSlice{From: from, To: from - 1})
					continue
				}
				text := strings.Join(lines[from-1:to], "\n")
				if to < len(lines) || bytes.HasSuffix(content, []byte("\n")) {
					text += "\n"
				}
				fr.Ranges = append(fr.Ranges, core.LineSlice{From: from, To: to, Text: text})
			}
		}
		if len(spec.Lines) == 0 {
			fr.Content = content
		}
		res.Files = append(res.Files, fr)
	}
	if req.Hints {
		exclude := ""
		if v.draft != nil {
			exclude = v.draft.id
		}
		res.Active, err = s.ActiveChanges(ctx, c, paths, exclude)
		if err != nil {
			return res, err
		}
	}
	return res, nil
}

// ---------- tree ----------

type treeCursor struct {
	V     string `json:"v"`
	After string `json:"a"`
}

func dirVisible(c core.Caller, dir string) bool {
	if auth.Covers(c.Paths, dir) {
		return true
	}
	for _, p := range c.Paths {
		if strings.HasPrefix(p, dir) {
			return true
		}
	}
	return false
}

func entryType(m core.Mode) core.EntryType {
	switch m {
	case core.ModeSymlink:
		return core.EntrySymlink
	case core.ModeGitlink:
		return core.EntryGitlink
	}
	return core.EntryFile
}

// ListTree lists a directory at a version (8.1, 9.3).
func (s *Service) ListTree(ctx context.Context, c core.Caller, req core.ListTreeRequest) (core.TreePage, error) {
	var page core.TreePage
	if err := needRead(c); err != nil {
		return page, err
	}
	dir := req.Path
	if dir == "" {
		dir = "/"
	}
	if !strings.HasSuffix(dir, "/") {
		dir += "/"
	}
	if dir != "/" {
		var err error
		if dir, err = normPath(dir, true); err != nil {
			return page, err
		}
	}
	if !dirVisible(c, dir) {
		return page, denied(auth.CheckPaths(scopeOf(c), auth.OpRead, dir))
	}
	version, after := req.Version, ""
	if req.Page.Cursor != "" {
		raw, err := base64.RawURLEncoding.DecodeString(req.Page.Cursor)
		var tc treeCursor
		if err != nil || json.Unmarshal(raw, &tc) != nil {
			return page, cerr(apierr.InvalidArgument, "bad cursor")
		}
		version, after = tc.V, tc.After
	}
	depth := req.Depth
	if depth <= 0 {
		depth = 1
	}
	if depth > core.MaxTreeDepth {
		depth = core.MaxTreeDepth
	}
	v, err := s.openView(ctx, s.pool, c, version)
	if err != nil {
		return page, err
	}
	page.Version, page.Path = v.rv, dir
	limit := clampLimit(req.Page.Limit)
	if v.overlay == nil && depth == 1 {
		entries, more, err := s.pageLineDir(ctx, c, v, dir, after, limit)
		if err != nil {
			return page, err
		}
		if more {
			b, _ := json.Marshal(treeCursor{V: versionName(v.rv), After: entries[len(entries)-1].Name})
			page.NextCursor = base64.RawURLEncoding.EncodeToString(b)
		}
		page.Entries = entries
		if page.Entries == nil {
			page.Entries = []core.TreeEntry{}
		}
		return page, nil
	}
	entries, err := s.listDir(ctx, c, v, dir, depth)
	if err != nil {
		return page, err
	}
	i := 0
	if after != "" {
		i = sort.Search(len(entries), func(k int) bool { return entries[k].Name > after })
	}
	entries = entries[i:]
	if len(entries) > limit {
		entries = entries[:limit]
		b, _ := json.Marshal(treeCursor{V: versionName(v.rv), After: entries[limit-1].Name})
		page.NextCursor = base64.RawURLEncoding.EncodeToString(b)
	}
	page.Entries = entries
	if page.Entries == nil {
		page.Entries = []core.TreeEntry{}
	}
	return page, nil
}

// listDir returns the visible direct children of dir (and deeper levels up
// to depth), sorted by name bytes.
func (s *Service) listDir(ctx context.Context, c core.Caller, v *view, dir string, depth int) ([]core.TreeEntry, error) {
	type ent struct {
		e    core.TreeEntry
		path string
	}
	byName := map[string]*ent{}
	dirPath := strings.TrimSuffix(dir, "/")
	if dirPath == "" {
		dirPath = "/"
	}
	dirID, err := s.dirIDOf(ctx, s.pool, dirPath)
	if err != nil {
		return nil, err
	}
	if dirID != 0 {
		rows, err := s.pool.Query(ctx, `SELECT p.name, p.path, pv.blob, pv.mode, pv.size FROM path_versions pv JOIN paths p ON p.path_id = pv.path_id
		 WHERE pv.ref_id = $1 AND pv.parent_id = $2 AND pv.from_seq <= $3 AND (pv.to_seq IS NULL OR pv.to_seq > $3)`, v.rv.RefID, dirID, v.rv.Seq)
		if err != nil {
			return nil, internal(err, "list files")
		}
		for rows.Next() {
			var name, p string
			var blob []byte
			var mode int16
			var size int64
			if err := rows.Scan(&name, &p, &blob, &mode, &size); err != nil {
				rows.Close()
				return nil, internal(err, "scan file")
			}
			byName[name] = &ent{e: core.TreeEntry{Name: name, Type: entryType(core.Mode(mode)), Mode: core.Mode(mode), Blob: mustHash(blob), Size: size}, path: p}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, internal(err, "list files")
		}
		// pruned files at this version (pr_dir), listed without hash or size
		rows, err = s.pool.Query(ctx, `SELECT p.name, p.path, cf.new_mode FROM pruned_ranges pr JOIN paths p ON p.path_id = pr.path_id
		  LEFT JOIN LATERAL (SELECT f.new_mode FROM changeset_files f WHERE f.path_id = pr.path_id AND f.ref_id = pr.ref_id AND f.seq <= $3
		     ORDER BY f.seq DESC LIMIT 1) cf ON true
		 WHERE pr.ref_id = $1 AND pr.parent_id = $2 AND pr.from_seq <= $3 AND pr.to_seq > $3`, v.rv.RefID, dirID, v.rv.Seq)
		if err != nil {
			return nil, internal(err, "list pruned files")
		}
		for rows.Next() {
			var name, p string
			var mode *int16
			if err := rows.Scan(&name, &p, &mode); err != nil {
				rows.Close()
				return nil, internal(err, "scan pruned file")
			}
			if _, ok := byName[name]; !ok {
				byName[name] = &ent{e: prunedEntry(name, mode), path: p}
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, internal(err, "list pruned files")
		}
		rows, err = s.pool.Query(ctx, `SELECT p.name, p.path FROM dir_versions dv JOIN paths p ON p.path_id = dv.dir_id
		 WHERE dv.ref_id = $1 AND dv.parent_id = $2 AND dv.from_seq <= $3 AND (dv.to_seq IS NULL OR dv.to_seq > $3) AND dv.live_children > 0`, v.rv.RefID, dirID, v.rv.Seq)
		if err != nil {
			return nil, internal(err, "list directories")
		}
		for rows.Next() {
			var name, p string
			if err := rows.Scan(&name, &p); err != nil {
				rows.Close()
				return nil, internal(err, "scan directory")
			}
			byName[name] = &ent{e: core.TreeEntry{Name: name, Type: core.EntryDir}, path: p + "/"}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, internal(err, "list directories")
		}
	}
	if v.overlay != nil {
		removed := map[string]int{} // subdir -> deletions below it
		added := map[string]bool{}
		var sizes []core.Hash
		for p, o := range v.byPath {
			if !strings.HasPrefix(p, dir) {
				continue
			}
			rest := p[len(dir):]
			if k := strings.IndexByte(rest, '/'); k >= 0 {
				name := rest[:k]
				if o.newBlob != nil {
					added[name] = true
				} else if o.baseBlob != nil {
					removed[name]++
				}
				continue
			}
			if o.newBlob == nil {
				delete(byName, rest)
				continue
			}
			sizes = append(sizes, *o.newBlob)
			byName[rest] = &ent{e: core.TreeEntry{Name: rest, Type: entryType(o.newMode), Mode: o.newMode, Blob: *o.newBlob}, path: p}
		}
		metas, err := blobMetas(ctx, s.pool, sizes)
		if err != nil {
			return nil, err
		}
		for _, e := range byName {
			if m, ok := metas[e.e.Blob]; ok && e.e.Type != core.EntryDir {
				e.e.Size = m.size
			}
		}
		for name := range added {
			if _, ok := byName[name]; !ok {
				byName[name] = &ent{e: core.TreeEntry{Name: name, Type: core.EntryDir}, path: dir + name + "/"}
			}
		}
		for name, n := range removed {
			if added[name] {
				continue
			}
			sub := dir + name + "/"
			var live int
			if err := s.pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM path_versions pv JOIN paths p ON p.path_id = pv.path_id
			  WHERE pv.ref_id = $1 AND p.path LIKE $2 AND pv.from_seq <= $3 AND (pv.to_seq IS NULL OR pv.to_seq > $3))
			  + (SELECT count(*) FROM pruned_ranges pr JOIN paths p ON p.path_id = pr.path_id
			  WHERE pr.ref_id = $1 AND p.path LIKE $2 AND pr.from_seq <= $3 AND pr.to_seq > $3)`,
				v.rv.RefID, likePrefix(sub), v.rv.Seq).Scan(&live); err != nil {
				return nil, internal(err, "count directory")
			}
			if live <= n {
				delete(byName, name)
			}
		}
	}
	out := make([]core.TreeEntry, 0, len(byName))
	for _, e := range byName {
		if e.e.Type == core.EntryDir {
			if !dirVisible(c, e.path) {
				continue
			}
			if depth > 1 {
				kids, err := s.listDir(ctx, c, v, e.path, depth-1)
				if err != nil {
					return nil, err
				}
				e.e.Children = kids
			}
		} else if !auth.Covers(c.Paths, e.path) {
			continue
		}
		out = append(out, e.e)
	}
	slices.SortFunc(out, func(a, b core.TreeEntry) int { return strings.Compare(a.Name, b.Name) })
	return out, nil
}

// ---------- history, changesets, diff ----------

// History lists a file's changes, newest first (Q4).
func (s *Service) History(ctx context.Context, c core.Caller, req core.HistoryRequest) (core.HistoryPage, error) {
	var page core.HistoryPage
	p, err := normPath(req.Path, false)
	if err != nil {
		return page, err
	}
	if d := auth.CheckPaths(scopeOf(c), auth.OpRead, p); d != nil {
		return page, denied(d)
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
	page.Entries = []core.HistoryEntry{}
	ids, err := s.pathIDsOf(ctx, s.pool, []string{p})
	if err != nil {
		return page, err
	}
	id, ok := ids[p]
	if !ok {
		return page, nil
	}
	limit := clampLimit(req.Page.Limit)
	var ranges []core.PrunedRange
	var spans [][2]int64 // [from, to) of each pruned range, newest first
	if !req.Expand {
		if ranges, spans, err = prunedRangesOf(ctx, s.pool, rv.RefID, rv.Ref, id, upTo); err != nil {
			return page, err
		}
	}
	// cursors[i] is where the page after entry i starts: its seq, or for a
	// folded range its from_seq, so one range is never split over two pages.
	var cursors []int64
	for len(page.Entries) <= limit && upTo >= 1 {
		n, next, err := s.historyRows(ctx, rv, id, upTo, limit+1-len(page.Entries), spans, ranges, &page, &cursors)
		if err != nil {
			return page, err
		}
		if n == 0 {
			break
		}
		upTo = next
	}
	if len(page.Entries) > limit {
		page.Entries = page.Entries[:limit]
		page.NextCursor = strconv.FormatInt(cursors[limit-1], 10)
	}
	return page, nil
}

// historyRows reads up to want changes of a path at or before upTo, newest
// first, and appends them to page. A change inside a pruned range (spans,
// newest first; empty when Expand is set) is folded: the range is appended
// once, as one HistoryPruned entry where its newest change would be, and the
// read stops there. It returns how many rows it read and where the next read
// starts (the range's from_seq - 1 after a fold).
func (s *Service) historyRows(ctx context.Context, rv core.ResolvedVersion, id, upTo int64, want int, spans [][2]int64, ranges []core.PrunedRange,
	page *core.HistoryPage, cursors *[]int64) (int, int64, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+changesetColumns+`, f.op, f.old_blob, f.new_blob
	  FROM changeset_files f JOIN changesets c ON c.ref_id = f.ref_id AND c.seq = f.seq
	 WHERE f.path_id = $1 AND f.ref_id = $2 AND f.seq <= $3 ORDER BY f.seq DESC LIMIT $4`, id, rv.RefID, upTo, want)
	if err != nil {
		return 0, 0, internal(err, "read history")
	}
	defer rows.Close()
	n, next := 0, int64(0)
	for rows.Next() {
		var op int16
		var oldB, newB []byte
		cs, err := scanChangeset(scanFn(func(dest ...any) error {
			return rows.Scan(append(dest, &op, &oldB, &newB)...)
		}), rv.Ref)
		if err != nil {
			return 0, 0, internal(err, "scan history")
		}
		n++
		next = cs.Seq - 1
		if k := slices.IndexFunc(spans, func(sp [2]int64) bool { return sp[0] <= cs.Seq && cs.Seq < sp[1] }); k >= 0 {
			pr := ranges[k]
			page.Entries = append(page.Entries, core.HistoryEntry{Kind: core.HistoryPruned, Pruned: &pr, Ref: rv.Ref})
			*cursors = append(*cursors, spans[k][0])
			return n, spans[k][0] - 1, nil
		}
		page.Entries = append(page.Entries, core.HistoryEntry{Kind: core.HistoryChange, Ref: rv.Ref, Seq: cs.Seq,
			Op: core.FileOp(op), OldBlob: toHash(oldB), NewBlob: toHash(newB), Message: cs.Message,
			DraftID: cs.DraftID, DraftRev: cs.DraftRev, By: cs.By, CreatedAt: cs.CreatedAt})
		*cursors = append(*cursors, cs.Seq)
	}
	if err := rows.Err(); err != nil {
		return 0, 0, internal(err, "read history")
	}
	if n < want {
		return 0, 0, nil // no more rows: stop after this batch
	}
	return n, next, nil
}

// prunedRangesOf lists a path's pruned ranges on a line that start at or
// before upTo, newest first (primary key prefix), as shown to callers and as
// [from, to) spans.
func prunedRangesOf(ctx context.Context, tx q, refID int16, ref string, id, upTo int64) ([]core.PrunedRange, [][2]int64, error) {
	rows, err := tx.Query(ctx, `SELECT from_seq, to_seq, change_count, first_at, last_at FROM pruned_ranges
	  WHERE ref_id = $1 AND path_id = $2 AND from_seq <= $3 ORDER BY from_seq DESC`, refID, id, upTo)
	if err != nil {
		return nil, nil, internal(err, "read pruned ranges")
	}
	defer rows.Close()
	var out []core.PrunedRange
	var spans [][2]int64
	for rows.Next() {
		var from, to int64
		var r core.PrunedRange
		if err := rows.Scan(&from, &to, &r.Changes, &r.FirstAt, &r.LastAt); err != nil {
			return nil, nil, internal(err, "scan pruned range")
		}
		r.From, r.To = ref+"@"+strconv.FormatInt(from, 10), ref+"@"+strconv.FormatInt(to, 10)
		r.FirstAt, r.LastAt = r.FirstAt.UTC(), r.LastAt.UTC()
		out, spans = append(out, r), append(spans, [2]int64{from, to})
	}
	return out, spans, internal(rows.Err(), "read pruned ranges")
}

type scanFn func(dest ...any) error

func (f scanFn) Scan(dest ...any) error { return f(dest...) }

// Changeset returns one changeset with the files the caller may read.
func (s *Service) Changeset(ctx context.Context, c core.Caller, ref string, seq int64) (core.Changeset, error) {
	if err := needRead(c); err != nil {
		return core.Changeset{}, err
	}
	if ref == "" {
		ref = "main"
	}
	refID, _, err := s.refByName(ctx, s.pool, ref)
	if err != nil {
		return core.Changeset{}, err
	}
	css, err := s.loadChangesets(ctx, s.pool, refID, ref, seq-1, 1)
	if err != nil {
		return core.Changeset{}, err
	}
	if len(css) == 0 || css[0].Seq != seq {
		return core.Changeset{}, cerrf(apierr.NotFound, "changeset %s@%d not found", ref, seq)
	}
	cs := css[0]
	var files []core.ChangesetFile
	for _, f := range cs.Files {
		if auth.Covers(c.Paths, f.Path) {
			files = append(files, f)
		}
	}
	if len(files) == 0 && cs.FileCount > 0 {
		return core.Changeset{}, cerrf(apierr.NotFound, "changeset %s@%d not found", ref, seq)
	}
	cs.Files = files
	if cs.GitCommits, err = changesetGitCommits(ctx, s.pool, refID, seq); err != nil {
		return core.Changeset{}, err
	}
	return cs, nil
}

// changesetGitCommits lists the git commits git_map ties to ref_id@seq
// (12.12 item 5): the imported commit (relation 1), side commits its merge
// brought in (2) and the commit export generated (3), sorted by sha. A
// changeset export skipped has none (D31); draft previews (4) are not
// listed.
func changesetGitCommits(ctx context.Context, tx q, refID int16, seq int64) ([]core.SHA1, error) {
	rows, err := tx.Query(ctx, `SELECT git_sha FROM git_map WHERE ref_id = $1 AND seq = $2 AND relation IN (1, 2, 3) ORDER BY git_sha`, refID, seq)
	if err != nil {
		return nil, internal(err, "read git commits")
	}
	defer rows.Close()
	out := []core.SHA1{}
	for rows.Next() {
		var b []byte
		if err := rows.Scan(&b); err != nil {
			return nil, internal(err, "scan git commit")
		}
		var sha core.SHA1
		copy(sha[:], b)
		out = append(out, sha)
	}
	if err := rows.Err(); err != nil {
		return nil, internal(err, "read git commits")
	}
	return out, nil
}

// Diff returns per-path net changes between two versions under a prefix.
func (s *Service) Diff(ctx context.Context, c core.Caller, req core.DiffRequest) (core.DiffResult, error) {
	var res core.DiffResult
	if err := needRead(c); err != nil {
		return res, err
	}
	prefix := req.Prefix
	if prefix == "" {
		prefix = "/"
	}
	if prefix != "/" {
		var err error
		if prefix, err = normPath(prefix, strings.HasSuffix(prefix, "/")); err != nil {
			return res, err
		}
	}
	from, err := s.openView(ctx, s.pool, c, req.From)
	if err != nil {
		return res, err
	}
	to, err := s.openView(ctx, s.pool, c, req.To)
	if err != nil {
		return res, err
	}
	if from.rv.RefID != to.rv.RefID {
		return res, cerr(apierr.InvalidArgument, "diff between different lines is not supported")
	}
	res.From, res.To = from.rv, to.rv
	res.Entries, err = s.diffViews(ctx, c, from, to, prefix)
	return res, err
}

// diffViews compares two views on the same line: candidate paths are those
// touched by changesets between the two seqs plus both drafts' overlays.
func (s *Service) diffViews(ctx context.Context, c core.Caller, from, to *view, prefix string) ([]core.DiffEntry, error) {
	lo, hi := from.rv.Seq, to.rv.Seq
	if lo > hi {
		lo, hi = hi, lo
	}
	cand := map[string]int64{}
	if hi > lo {
		rows, err := s.pool.Query(ctx, `SELECT DISTINCT p.path, p.path_id FROM changeset_files f JOIN paths p ON p.path_id = f.path_id
		 WHERE f.ref_id = $1 AND f.seq > $2 AND f.seq <= $3 AND p.path LIKE $4`, from.rv.RefID, lo, hi, likePrefix(prefix))
		if err != nil {
			return nil, internal(err, "diff paths")
		}
		for rows.Next() {
			var p string
			var id int64
			if err := rows.Scan(&p, &id); err != nil {
				rows.Close()
				return nil, internal(err, "scan diff path")
			}
			cand[p] = id
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, internal(err, "diff paths")
		}
	}
	for _, v := range []*view{from, to} {
		for p, o := range v.byPath {
			if strings.HasPrefix(p, prefix) || p == prefix {
				cand[p] = o.pathID
			}
		}
	}
	var ids []int64
	for p, id := range cand {
		if auth.Covers(c.Paths, p) {
			ids = append(ids, id)
		}
	}
	a, err := from.states(ctx, s.pool, ids)
	if err != nil {
		return nil, err
	}
	b, err := to.states(ctx, s.pool, ids)
	if err != nil {
		return nil, err
	}
	out := []core.DiffEntry{}
	var hs []core.Hash
	for p, id := range cand {
		if !auth.Covers(c.Paths, p) {
			continue
		}
		// A pruned side still has its hash (changeset_files, 8.6), so the
		// net op stays right; the entry is marked and gets no line diff.
		x, y := a[id].asOf(), b[id].asOf()
		e := core.DiffEntry{Path: p, OldBlob: x.blobPtr(), NewBlob: y.blobPtr(), Pruned: x.pruned != nil || y.pruned != nil}
		if x.exists {
			e.OldMode = x.mode
		}
		if y.exists {
			e.NewMode = y.mode
		}
		switch {
		case !x.exists && !y.exists:
			continue
		case !x.exists:
			e.Op = core.OpAdd
		case !y.exists:
			e.Op = core.OpDelete
		case x.blob != y.blob:
			e.Op = core.OpModify
		case x.mode != y.mode:
			e.Op = core.OpChmod
		default:
			continue
		}
		for _, bp := range []*core.Hash{e.OldBlob, e.NewBlob} {
			if bp != nil {
				hs = append(hs, *bp)
			}
		}
		out = append(out, e)
	}
	// A side whose object retention deleted (a closed draft's content, Q2,
	// G9) is marked the same way.
	metas, err := blobMetas(ctx, s.pool, hs)
	if err != nil {
		return nil, err
	}
	for i := range out {
		for _, bp := range []*core.Hash{out[i].OldBlob, out[i].NewBlob} {
			if bp != nil && metas[*bp].reclaimed {
				out[i].Pruned = true
			}
		}
	}
	slices.SortFunc(out, func(a, b core.DiffEntry) int { return strings.Compare(a.Path, b.Path) })
	return out, nil
}

// ResolveGit maps a git commit of a repo to a changeset (GET /resolve).
func (s *Service) ResolveGit(ctx context.Context, c core.Caller, repo string, gitSHA string) (core.GitResolution, error) {
	var res core.GitResolution
	if err := needRead(c); err != nil {
		return res, err
	}
	name := strings.Trim(repo, "/")
	lo, hi, ok := shaRange(gitSHA)
	if !ok {
		return res, cerr(apierr.InvalidArgument, "git sha must be 7 to 40 hex characters")
	}
	// A prefix is the byte range [prefix 00…, prefix ff…] on the primary key
	// (repo_id, git_sha); two rows mean it is ambiguous.
	rows, err := s.pool.Query(ctx, `SELECT r.prefix, g.git_sha, g.ref_id, g.seq, g.relation FROM repos r JOIN git_map g ON g.repo_id = r.repo_id
	 WHERE r.name = $1 AND g.git_sha BETWEEN $2 AND $3 ORDER BY g.git_sha LIMIT 2`, name, lo, hi)
	if err != nil {
		return res, internal(err, "resolve git")
	}
	type hit struct {
		prefix   string
		sha      []byte
		refID    int16
		seq      int64
		relation int16
	}
	var hits []hit
	for rows.Next() {
		var h hit
		if err := rows.Scan(&h.prefix, &h.sha, &h.refID, &h.seq, &h.relation); err != nil {
			rows.Close()
			return res, internal(err, "resolve git")
		}
		hits = append(hits, h)
	}
	if err := rows.Err(); err != nil {
		return res, internal(err, "resolve git")
	}
	// The repo's prefix is the same on every row, so one visibility check
	// covers both: a caller who cannot see the repo learns nothing, not even
	// that a prefix is ambiguous.
	if len(hits) == 0 || (!hasOp(c, core.OpAdmin) && !canSeePrefix(c, hits[0].prefix)) {
		return res, cerrf(apierr.NotFound, "git commit %s is not known in repo %s", gitSHA, name)
	}
	if len(hits) > 1 {
		return res, cerrf(apierr.InvalidArgument, "git sha %s matches more than one commit in repo %s; give more characters", gitSHA, name)
	}
	h := hits[0]
	raw, refID, seq, rel := h.sha, h.refID, h.seq, h.relation
	ref, err := s.refName(ctx, s.pool, refID)
	if err != nil {
		return res, err
	}
	copy(res.GitSHA[:], raw)
	res.Repo, res.Ref, res.Seq, res.Relation = name, ref, seq, core.GitRelation(rel)
	return res, nil
}

// ---------- active changes (7.9, Q7a/Q7b) ----------

// ActiveChanges returns live drafts other than excludeDraft that modified or
// declared the given paths (files, or directory prefixes ending with "/").
func (s *Service) ActiveChanges(ctx context.Context, c core.Caller, paths []string, excludeDraft string) ([]core.ActiveChange, error) {
	if err := needRead(c); err != nil {
		return nil, err
	}
	return s.activeChanges(ctx, s.pool, c, paths, excludeDraft)
}

func (s *Service) activeChanges(ctx context.Context, tx q, c core.Caller, paths []string, excludeDraft string) ([]core.ActiveChange, error) {
	out := []core.ActiveChange{}
	if len(paths) == 0 {
		return out, nil
	}
	var files, dirs []string
	for _, p := range paths {
		dir := strings.HasSuffix(p, "/")
		n := p
		if n != "/" {
			var err error
			if n, err = normPath(p, dir); err != nil {
				return nil, err
			}
		}
		if dir {
			dirs = append(dirs, n)
		} else {
			files = append(files, n)
		}
	}
	likes := make([]string, len(dirs))
	for i, d := range dirs {
		likes[i] = likePrefix(d)
	}
	since := s.now().Add(-core.ActiveHintTTL)
	const dcols = `d.draft_id, COALESCE(d.title, ''), d.owner, COALESCE(d.agent_session, ''), COALESCE(d.ticket, ''), d.rev, d.state, d.last_active_at`
	seen := map[string]bool{}
	add := func(rows interface {
		Next() bool
		Scan(...any) error
		Close()
		Err() error
	}, how string) error {
		defer rows.Close()
		for rows.Next() {
			var a core.ActiveChange
			var state int16
			if err := rows.Scan(&a.DraftID, &a.Title, &a.Owner, &a.AgentSession, &a.Ticket, &a.Rev, &state, &a.LastActiveAt, &a.Path, &a.Scope); err != nil {
				return internal(err, "scan active change")
			}
			// Only drafts working inside what the caller can read (7.9): a
			// changed file the key covers, or a declared scope that overlaps
			// the key's paths. The requested path alone isn't enough: asking
			// for "/" must not reveal scopes elsewhere.
			if how == "modified" && !auth.Covers(c.Paths, a.Path) {
				continue
			}
			if how == "declared" && !auth.Covers(c.Paths, a.Scope) && !(strings.HasSuffix(a.Scope, "/") && dirVisible(c, a.Scope)) {
				continue
			}
			k := a.DraftID + "\x00" + a.Path
			if seen[k] {
				continue
			}
			seen[k] = true
			a.State, a.How = core.DraftState(state), how
			a.LastActiveAt = a.LastActiveAt.UTC()
			a.ExpiresAt = a.LastActiveAt.Add(core.ActiveHintTTL)
			out = append(out, a)
		}
		return internal(rows.Err(), "read active changes")
	}
	rows, err := tx.Query(ctx, `SELECT `+dcols+`, p.path, '' FROM draft_files f
	  JOIN paths p ON p.path_id = f.path_id JOIN drafts d ON d.draft_id = f.draft_id
	 WHERE d.state IN (1, 4) AND d.last_active_at > $1 AND d.draft_id <> $2
	   AND (p.path = ANY($3) OR p.path LIKE ANY($4))
	 ORDER BY d.last_active_at DESC, p.path`, since, excludeDraft, files, likes)
	if err != nil {
		return nil, internal(err, "read active changes")
	}
	if err := add(rows, "modified"); err != nil {
		return nil, err
	}
	// declared: the scope covers a requested file, or lies inside / covers a
	// requested directory.
	rows, err = tx.Query(ctx, `SELECT `+dcols+`, q.p, sc.prefix FROM draft_scopes sc
	  JOIN drafts d ON d.draft_id = sc.draft_id
	  JOIN unnest($3::text[]) AS q(p) ON (sc.prefix = q.p
	       OR (right(sc.prefix, 1) = '/' AND starts_with(q.p, sc.prefix))
	       OR (right(q.p, 1) = '/' AND starts_with(sc.prefix, q.p)))
	 WHERE d.state IN (1, 4) AND d.last_active_at > $1 AND d.draft_id <> $2
	 ORDER BY d.last_active_at DESC, q.p`, since, excludeDraft, append(slices.Clone(files), dirs...))
	if err != nil {
		return nil, internal(err, "read active changes")
	}
	if err := add(rows, "declared"); err != nil {
		return nil, err
	}
	return out, nil
}

// ---------- retention (6.13) ----------

// Retention reports the rule that applies to a path at a version.
func (s *Service) Retention(ctx context.Context, c core.Caller, path string, version string) (core.RetentionInfo, error) {
	var info core.RetentionInfo
	p, err := normPath(path, false)
	if err != nil {
		return info, err
	}
	if auth.CheckPaths(scopeOf(c), auth.OpRead, p) != nil {
		return info, cerrf(apierr.NotFound, "%s not found", p)
	}
	rv, _, err := s.resolve(ctx, s.pool, c, version)
	if err != nil {
		return info, err
	}
	repos, err := s.loadRepos(ctx, s.pool)
	if err != nil {
		return info, err
	}
	info.Path, info.Keep = p, "all"
	r := repoOf(repos, p)
	if r == nil {
		return info, nil
	}
	info.Repo = r.prefix
	set, err := s.ruleSetAt(ctx, s.pool, *r, rv.Seq)
	if err != nil {
		return info, err
	}
	info.RuleSetSeq = set.SourceSeq
	if rule := matchRetention(set, *r, p); rule != nil {
		info.Keep, info.Rule = "limited", rule
	}
	ids, err := s.pathIDsOf(ctx, s.pool, []string{p})
	if err != nil {
		return info, err
	}
	if id, ok := ids[p]; ok {
		if info.OldestKept, err = oldestKept(ctx, s.pool, rv.RefID, rv.Ref, id); err != nil {
			return info, err
		}
		var changes int64
		if err := s.pool.QueryRow(ctx, `SELECT count(*), COALESCE(sum(change_count), 0) FROM pruned_ranges WHERE ref_id = $1 AND path_id = $2`,
			rv.RefID, id).Scan(&info.PrunedRanges, &changes); err != nil {
			return info, internal(err, "count pruned ranges")
		}
		info.PrunedChanges = changes
	}
	return info, nil
}

// ruleSetAt returns the retention rule set in force at seq for a repo.
func (s *Service) ruleSetAt(ctx context.Context, tx q, r repoRow, seq int64) (core.RetentionRuleSet, error) {
	set := core.RetentionRuleSet{Repo: r.prefix}
	err := tx.QueryRow(ctx, `SELECT source_seq, created_at FROM retention_rule_sets WHERE repo_id = $1 AND source_seq <= $2
	  ORDER BY source_seq DESC LIMIT 1`, r.id, seq).Scan(&set.SourceSeq, &set.CreatedAt)
	if isNoRows(err) {
		return set, nil
	}
	if err != nil {
		return set, internal(err, "read retention rule set")
	}
	rows, err := tx.Query(ctx, `SELECT ord, pattern, keep_versions, keep_days, export_mode FROM retention_rules
	  WHERE repo_id = $1 AND source_seq = $2 ORDER BY ord`, r.id, set.SourceSeq)
	if err != nil {
		return set, internal(err, "read retention rules")
	}
	defer rows.Close()
	for rows.Next() {
		var rr core.RetentionRule
		var kv, kd *int32
		var em int16
		if err := rows.Scan(&rr.Ord, &rr.Pattern, &kv, &kd, &em); err != nil {
			return set, internal(err, "scan retention rule")
		}
		if kv != nil {
			rr.KeepVersions = int(*kv)
		}
		if kd != nil {
			rr.KeepDays = int(*kd)
		}
		rr.Export = core.RetentionExport(em)
		set.Rules = append(set.Rules, rr)
	}
	set.CreatedAt = set.CreatedAt.UTC()
	return set, internal(rows.Err(), "read retention rules")
}

// shaRange turns a 7 to 40 character hex prefix of a git sha1 into the
// lowest and highest 20-byte ids that start with it.
func shaRange(prefix string) (lo, hi []byte, ok bool) {
	if len(prefix) < 7 || len(prefix) > 40 {
		return nil, nil, false
	}
	p := strings.ToLower(prefix)
	l, err := hex.DecodeString(p + strings.Repeat("0", 40-len(p)))
	if err != nil {
		return nil, nil, false
	}
	h, err := hex.DecodeString(p + strings.Repeat("f", 40-len(p)))
	if err != nil {
		return nil, nil, false
	}
	return l, h, true
}
