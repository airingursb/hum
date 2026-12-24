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
	"sync"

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
	// Level and agent condition (D43): on a concealed level the path is
	// answered exactly like a missing one and nothing about it is looked up;
	// on another level the whole call fails.
	ra, err := s.readAuth(ctx, c)
	if err != nil {
		return res, err
	}
	hidden := make([]bool, len(paths))
	var visible []string
	for i, p := range paths {
		d := ra.file(p)
		switch {
		case d.OK:
			visible = append(visible, p)
		case d.Conceal:
			hidden[i] = true
		default:
			return res, ra.deny(p, d)
		}
	}
	v, err := s.openView(ctx, s.pool, c, req.Version)
	if err != nil {
		return res, err
	}
	res.Version = v.rv
	ids, err := s.pathIDsOf(ctx, s.pool, visible)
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
	// content is read from the row at the path's level (4.9 of #130),
	// under the snapshot the read was decided on
	var ats []blobAt
	for _, p := range paths {
		if st := states[ids[p]]; st.exists {
			ats = append(ats, blobAt{st.blob, ra.fileLevel(p)})
		}
	}
	metas, err := blobMetasAt(ctx, s.pool, ats)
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
	// The contents the loop below will read come from object storage at
	// once (readMany); the loop still goes item by item, so the answer and
	// the first error it reports are what a one-by-one read gives.
	var want []readWant
	for i, spec := range req.Files {
		id, ok := ids[paths[i]]
		st := states[id]
		if hidden[i] || !ok || st.pruned != nil || !st.exists {
			continue
		}
		at := blobAt{st.blob, ra.fileLevel(paths[i])}
		m, ok := metas[at]
		// Larger contents are only read for line ranges; they stay one at
		// a time so a batch holds at most MaxBatchGetFiles x 1 MB at once.
		if !ok || m.reclaimed || m.purged || m.size > core.InlineContentLimit || (len(spec.Lines) > 0 && !m.isText) {
			continue
		}
		want = append(want, readWant{at, m})
	}
	fetched := s.readMany(ctx, want)
	pg := &purgedLookup{s: s}
	for i, spec := range req.Files {
		p := paths[i]
		fr := core.FileResult{Path: p}
		id, ok := ids[p]
		st := states[id]
		if hidden[i] || !ok {
			res.Files = append(res.Files, fr)
			continue
		}
		if st.pruned != nil {
			// The version is inside a pruned range (8.6): the file existed,
			// its content is gone. GET /files answers 410, batchGet marks it.
			if fr.Pruned, err = pl.details(ctx, v.rv, p, id, st.pruned); err != nil {
				return res, err
			}
			fr.Exists, fr.Level = true, ra.fileLevel(p)
			res.Files = append(res.Files, fr)
			continue
		}
		if !st.exists {
			res.Files = append(res.Files, fr)
			continue
		}
		fr.Level = ra.fileLevel(p)
		m := metas[blobAt{st.blob, fr.Level}]
		if m.purged {
			// Hard-deleted (13.9): the file is there, its content is gone.
			// GET /files answers 410 PURGED, batchGet marks it.
			if fr.Purged, err = pg.details(ctx, st.blob, p, versionName(v.rv)); err != nil {
				return res, err
			}
			fr.Exists = true
			res.Files = append(res.Files, fr)
			continue
		}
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
		content, err := fetched.get(ctx, s, blobAt{st.blob, fr.Level}, m)
		if isPurged(err) {
			// Purged after metas was read: marked like the case above.
			m.purged = true
			metas[blobAt{st.blob, fr.Level}] = m
			det, derr := pg.details(ctx, st.blob, p, versionName(v.rv))
			if derr != nil {
				return res, derr
			}
			res.Files = append(res.Files, core.FileResult{Path: p, Exists: true, Level: fr.Level, Purged: det})
			continue
		}
		if isReclaimed(err) {
			// Reclaimed after metas was read: marked like the case above,
			// and so are later items naming the same content.
			m.reclaimed = true
			metas[blobAt{st.blob, fr.Level}] = m
			res.Files = append(res.Files, core.FileResult{Path: p, Exists: true, Level: fr.Level, Pruned: reclaimedDetails(p, v.rv)})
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
		res.Active, err = s.activeChangesWith(ctx, s.pool, &ra, visible, exclude)
		if err != nil {
			return res, err
		}
	}
	return res, nil
}

// readConcurrency caps the object-storage reads one ReadFiles call has in
// flight (readMany).
const readConcurrency = 16

type readWant struct {
	at blobAt
	m  blobMeta
}

type readGot struct {
	b   []byte
	err error
}

// readResults are readMany's contents by blobAt.
type readResults map[blobAt]readGot

// readMany reads the distinct contents of want from object storage,
// readConcurrency at a time, and keeps each one's bytes or error. Each
// content is read once however many items name it.
func (s *Service) readMany(ctx context.Context, want []readWant) readResults {
	out := readResults{}
	todo := make([]readWant, 0, len(want))
	for _, w := range want {
		if _, ok := out[w.at]; !ok {
			out[w.at] = readGot{}
			todo = append(todo, w)
		}
	}
	if len(todo) < 2 {
		// One read needs no goroutine; get reads it in order.
		for _, w := range todo {
			delete(out, w.at)
		}
		return out
	}
	got := make([]readGot, len(todo))
	sem := make(chan struct{}, readConcurrency)
	var wg sync.WaitGroup
	for i, w := range todo {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			b, err := s.readBlob(ctx, w.at.h, w.m)
			got[i] = readGot{b, err}
		}()
	}
	wg.Wait()
	for i, w := range todo {
		out[w.at] = got[i]
	}
	return out
}

// get is the content at at: what readMany read, or a read now for what it
// did not (larger contents, a single read). Content already marked
// reclaimed is not read again.
func (r readResults) get(ctx context.Context, s *Service, at blobAt, m blobMeta) ([]byte, error) {
	if g, ok := r[at]; ok && !m.reclaimed && !m.purged {
		return g.b, g.err
	}
	return s.readBlob(ctx, at.h, m)
}

// ---------- tree ----------

type treeCursor struct {
	V     string `json:"v"`
	After string `json:"a"`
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
	page, err := s.listTree(ctx, c, req)
	if err != nil || !req.GitSHA1 {
		return page, err
	}
	return page, s.withGitSHA1(ctx, &page)
}

func (s *Service) listTree(ctx context.Context, c core.Caller, req core.ListTreeRequest) (core.TreePage, error) {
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
	ra, err := s.readAuth(ctx, c)
	if err != nil {
		return page, err
	}
	// A directory on a concealed level the key may not read lists like one
	// that does not exist: empty, no cursor (D43). Anything else it may not
	// read is 403.
	d := ra.dir(dir)
	if !d.OK && !d.Conceal {
		return page, ra.deny(dir, d)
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
	if (req.Recursive || req.LastChange) && v.overlay != nil {
		return page, cerr(apierr.InvalidArgument, "recursive and last_change list a line version (main, main@N), not a draft")
	}
	if req.LastChange {
		page.Changes = []core.ChangeInfo{}
	}
	if !d.OK {
		page.Entries = []core.TreeEntry{}
		return page, nil
	}
	limit := clampLimit(req.Page.Limit)
	if req.Recursive {
		entries, more, err := s.pageRecursive(ctx, ra, v, dir, after, limit)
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
		return page, s.withLastChange(ctx, req, v, dir, &page)
	}
	if v.overlay == nil && depth == 1 {
		entries, more, err := s.pageLineDir(ctx, ra, v, dir, after, limit)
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
		return page, s.withLastChange(ctx, req, v, dir, &page)
	}
	entries, err := s.listDir(ctx, ra, v, dir, depth)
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
	return page, s.withLastChange(ctx, req, v, dir, &page)
}

// listDir returns the visible direct children of dir (and deeper levels up
// to depth), sorted by name bytes.
func (s *Service) listDir(ctx context.Context, ra readAuth, v *view, dir string, depth int) ([]core.TreeEntry, error) {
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
		snap := ra.snap
		var sizes []blobAt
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
			sizes = append(sizes, blobAt{*o.newBlob, snap.LevelOf(p)})
			byName[rest] = &ent{e: core.TreeEntry{Name: rest, Type: entryType(o.newMode), Mode: o.newMode, Blob: *o.newBlob}, path: p}
		}
		metas, err := blobMetasAt(ctx, s.pool, sizes)
		if err != nil {
			return nil, err
		}
		for _, e := range byName {
			if m, ok := metas[blobAt{e.e.Blob, snap.LevelOf(e.path)}]; ok && e.e.Type != core.EntryDir {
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
		if !visibleEntry(ra, e.path, &e.e) {
			continue
		}
		if e.e.Type == core.EntryDir && depth > 1 {
			kids, err := s.listDir(ctx, ra, v, e.path, depth-1)
			if err != nil {
				return nil, err
			}
			e.e.Children = kids
		}
		out = append(out, e.e)
	}
	slices.SortFunc(out, func(a, b core.TreeEntry) int { return strings.Compare(a.Name, b.Name) })
	return out, nil
}

// ---------- history, changesets, diff ----------

// History lists a file's changes, newest first (Q4).
func (s *Service) History(ctx context.Context, c core.Caller, req core.HistoryRequest) (core.HistoryPage, error) {
	if isDirPath(req.Path) {
		return s.dirHistory(ctx, c, req)
	}
	var page core.HistoryPage
	p, err := normPath(req.Path, false)
	if err != nil {
		return page, err
	}
	if d := auth.CheckPaths(scopeOf(c), auth.OpRead, p); d != nil {
		return page, denied(d)
	}
	ra, err := s.readAuth(ctx, c)
	if err != nil {
		return page, err
	}
	if d := ra.file(p); !d.OK {
		return page, ra.deny(p, d)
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
	ra, err := s.readAuth(ctx, c)
	if err != nil {
		return core.Changeset{}, err
	}
	// Files lists what the caller may read. The counts leave out files on a
	// concealed level the caller may not read, so a mixed changeset does
	// not tell how many hidden files it touched (D43); a file denied for
	// another reason still counts ("N of M files shown"), as it did before
	// levels.
	var files []core.ChangesetFile
	concealed, concealedAuto := 0, 0
	for _, f := range cs.Files {
		switch d := ra.file(f.Path); {
		case d.OK:
			files = append(files, f)
		case d.Conceal:
			concealed++
			if f.MergeKind == core.MergeDiff3 || f.MergeKind == core.MergeAppend {
				concealedAuto++
			}
		}
	}
	if len(files) == 0 && cs.FileCount > 0 {
		// The version number is visible anyway (refs); say only that there
		// was a change the caller cannot see (13.4, D43 Q5).
		return core.Changeset{Hidden: true, Ref: cs.Ref, Seq: cs.Seq, CreatedAt: cs.CreatedAt}, nil
	}
	cs.Files = files
	cs.FileCount = max(cs.FileCount-concealed, len(files))
	cs.AutoMergedFiles = max(cs.AutoMergedFiles-concealedAuto, 0)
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
	// The prefix is decided like GET /tree or GET /files (D43): one the
	// caller may not read on a concealed level diffs like a missing one
	// (no entries); any other denial is 403, with the levels when the level
	// is the reason.
	ra, err := s.readAuth(ctx, c)
	if err != nil {
		return res, err
	}
	d := ra.path(prefix)
	if !d.OK && !d.Conceal {
		return res, ra.deny(prefix, d)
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
	if !d.OK {
		res.Entries = []core.DiffEntry{}
		return res, nil
	}
	res.Entries, err = s.diffViews(ctx, ra, from, to, prefix)
	return res, err
}

// diffViews compares two views on the same line: candidate paths are those
// touched by changesets between the two seqs plus both drafts' overlays.
// ra is the caller's read check, built once per request.
func (s *Service) diffViews(ctx context.Context, ra readAuth, from, to *view, prefix string) ([]core.DiffEntry, error) {
	var err error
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
	// Paths the caller may not read (paths, level, agent condition) are
	// left out without a trace (D43).
	for p := range cand {
		if !ra.file(p).OK {
			delete(cand, p)
		}
	}
	var ids []int64
	for _, id := range cand {
		ids = append(ids, id)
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
			if bp != nil && metas[*bp].purged {
				out[i].Purged = true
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
	// (repo_id, git_sha); two rows the caller may see mean it is ambiguous.
	// All rows are read (a 7+ hex prefix matches few): a commit the caller
	// may not see must not make the prefix ambiguous either.
	rows, err := s.pool.Query(ctx, `SELECT r.prefix, g.git_sha, g.ref_id, g.seq, g.relation FROM repos r JOIN git_map g ON g.repo_id = r.repo_id
	 WHERE r.name = $1 AND g.git_sha BETWEEN $2 AND $3 ORDER BY g.git_sha`, name, lo, hi)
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
	if len(hits) == 0 {
		return res, cerrf(apierr.NotFound, "git commit %s is not known in repo %s", gitSHA, name)
	}
	ra, err := s.readAuth(ctx, c)
	if err != nil {
		return res, err
	}
	if !ra.repoVisible(hits[0].prefix) {
		return res, cerrf(apierr.NotFound, "git commit %s is not known in repo %s", gitSHA, name)
	}
	// A commit whose changeset touched only files on concealed levels the
	// caller may not read is not known to it either: its seq and relation
	// would place a hidden change (D43).
	var seen []hit
	for _, h := range hits {
		hidden, err := s.changesetConcealed(ctx, ra, h.refID, h.seq)
		if err != nil {
			return res, err
		}
		if hidden {
			continue
		}
		if seen = append(seen, h); len(seen) > 1 {
			return res, cerrf(apierr.InvalidArgument, "git sha %s matches more than one commit in repo %s; give more characters", gitSHA, name)
		}
	}
	if len(seen) == 0 {
		return res, cerrf(apierr.NotFound, "git commit %s is not known in repo %s", gitSHA, name)
	}
	h := seen[0]
	raw, refID, seq, rel := h.sha, h.refID, h.seq, h.relation
	ref, err := s.refName(ctx, s.pool, refID)
	if err != nil {
		return res, err
	}
	copy(res.GitSHA[:], raw)
	res.Repo, res.Ref, res.Seq, res.Relation = name, ref, seq, core.GitRelation(rel)
	return res, nil
}

// changesetConcealed reports whether ref_id@seq touched files and every one
// of them is on a concealed level the caller may not read. A changeset with
// no files, or with a file the caller is denied for another reason, is not
// concealed: GET /changesets answers it (in full, in part or as the Hidden
// placeholder).
func (s *Service) changesetConcealed(ctx context.Context, ra readAuth, refID int16, seq int64) (bool, error) {
	rows, err := s.pool.Query(ctx, `SELECT p.path FROM changeset_files f JOIN paths p ON p.path_id = f.path_id
	 WHERE f.ref_id = $1 AND f.seq = $2`, refID, seq)
	if err != nil {
		return false, internal(err, "read changeset files")
	}
	defer rows.Close()
	touched := false
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return false, internal(err, "scan changeset file")
		}
		if d := ra.file(p); d.OK || !d.Conceal {
			return false, nil
		}
		touched = true
	}
	return touched, internal(rows.Err(), "read changeset files")
}

// ---------- active changes (7.9, Q7a/Q7b) ----------

// ActiveChanges returns live drafts other than excludeDraft that modified or
// declared the given paths (files, or directory prefixes ending with "/").
// A temporary draft of POST /commit is left out while its commit is in
// flight (kind 2 with commit_request set, D45): it lasts one request and
// was never announced. Once handed over (a kept conflict) it is shown.
func (s *Service) ActiveChanges(ctx context.Context, c core.Caller, paths []string, excludeDraft string) ([]core.ActiveChange, error) {
	if err := needRead(c); err != nil {
		return nil, err
	}
	return s.activeChanges(ctx, s.pool, c, paths, excludeDraft)
}

func (s *Service) activeChanges(ctx context.Context, tx q, c core.Caller, paths []string, excludeDraft string) ([]core.ActiveChange, error) {
	if len(paths) == 0 {
		return []core.ActiveChange{}, nil
	}
	ra, err := s.readAuthOn(ctx, tx, c)
	if err != nil {
		return nil, err
	}
	return s.activeChangesWith(ctx, tx, &ra, paths, excludeDraft)
}

// activeChangesWith is activeChanges with the caller's read check already
// built, so a read that also returns hints builds the policy snapshot once.
func (s *Service) activeChangesWith(ctx context.Context, tx q, ra *readAuth, paths []string, excludeDraft string) ([]core.ActiveChange, error) {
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
			// Only drafts working inside what the caller can read (7.9, D43):
			// a changed file the caller may read, or a declared scope it may
			// read or list (paths, level and agent condition). The requested
			// path alone isn't enough: asking for "/" must not reveal scopes
			// elsewhere.
			if how == "modified" && !ra.file(a.Path).OK {
				continue
			}
			if how == "declared" && !ra.path(a.Scope).OK {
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
	   AND NOT (d.kind = 2 AND d.commit_request IS NOT NULL)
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
	   AND NOT (d.kind = 2 AND d.commit_request IS NOT NULL)
	 ORDER BY d.last_active_at DESC, q.p`, since, excludeDraft, append(slices.Clone(files), dirs...))
	if err != nil {
		return nil, internal(err, "read active changes")
	}
	if err := add(rows, "declared"); err != nil {
		return nil, err
	}
	// A draft that also works on paths above the caller's level is left
	// out whole, as canSeeDraft hides it whole: its title, rev and
	// last_active_at would otherwise move with the hidden files.
	hidden := map[string]bool{}
	kept := out[:0]
	for _, a := range out {
		h, ok := hidden[a.DraftID]
		if !ok {
			var err error
			if h, err = s.draftAboveLevel(ctx, tx, *ra, a.DraftID); err != nil {
				return nil, err
			}
			hidden[a.DraftID] = h
		}
		if !h {
			kept = append(kept, a)
		}
	}
	return kept, nil
}

// draftAboveLevel reports whether a draft's declared scope or changed
// files include a path ra may not read for its level or agent condition.
func (s *Service) draftAboveLevel(ctx context.Context, tx q, ra readAuth, id string) (bool, error) {
	files, err := s.draftPaths(ctx, tx, id)
	if err != nil {
		return false, err
	}
	rows, err := tx.Query(ctx, `SELECT prefix FROM draft_scopes WHERE draft_id = $1`, id)
	if err != nil {
		return false, internal(err, "read draft scope")
	}
	defer rows.Close()
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return false, internal(err, "scan draft scope")
		}
		files = append(files, p)
	}
	if err := rows.Err(); err != nil {
		return false, internal(err, "read draft scope")
	}
	for _, p := range files {
		if !ra.levelOnly(p) {
			return true, nil
		}
	}
	return false, nil
}

// ---------- retention (6.13) ----------

// Retention reports the rule that applies to a path at a version.
func (s *Service) Retention(ctx context.Context, c core.Caller, path string, version string) (core.RetentionInfo, error) {
	var info core.RetentionInfo
	p, err := normPath(path, false)
	if err != nil {
		return info, err
	}
	// Anything the caller may not read is 404 here, on every level (#9,
	// 13.11): paths, level and agent condition alike.
	if auth.CheckPaths(scopeOf(c), auth.OpRead, p) != nil {
		return info, cerrf(apierr.NotFound, "%s not found", p)
	}
	ra, err := s.readAuth(ctx, c)
	if err != nil {
		return info, err
	}
	if !ra.file(p).OK {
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
