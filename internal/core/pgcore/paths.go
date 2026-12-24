package pgcore

import (
	"context"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

// Path limits (6.2).
const (
	maxPathBytes    = 4096
	maxSegmentBytes = 255
)

func invalidPath(path, reason, msg string) error {
	return withDetails(cerr(apierr.InvalidPath, msg), &core.InvalidPathDetails{Path: path, Reason: reason})
}

// normPath NFC-normalises an absolute path and checks the 6.2 rules. dir
// means a directory prefix: it must end with "/" and keeps it. The root "/"
// is only valid as a directory.
func normPath(p string, dir bool) (string, error) {
	if !utf8.ValidString(p) {
		return "", invalidPath(p, "control_char", "path is not valid UTF-8")
	}
	n := norm.NFC.String(p)
	if !strings.HasPrefix(n, "/") {
		return "", invalidPath(p, "empty_segment", "path must be absolute (start with /)")
	}
	if dir {
		if n == "/" {
			return n, nil
		}
		if !strings.HasSuffix(n, "/") {
			return "", invalidPath(p, "empty_segment", "directory prefix must end with /")
		}
	} else if strings.HasSuffix(n, "/") {
		return "", invalidPath(p, "empty_segment", "file path must not end with /")
	}
	if len(n) > maxPathBytes {
		return "", invalidPath(p, "too_long", "path is longer than 4096 bytes")
	}
	body := strings.TrimSuffix(n[1:], "/")
	if body == "" {
		return "", invalidPath(p, "empty_segment", "path has no name")
	}
	for _, seg := range strings.Split(body, "/") {
		switch {
		case seg == "":
			return "", invalidPath(p, "empty_segment", "path has an empty segment")
		case seg == "..":
			return "", invalidPath(p, "dotdot", "path must not contain ..")
		case seg == ".":
			return "", invalidPath(p, "dotdot", "path must not contain .")
		case len(seg) > maxSegmentBytes:
			return "", invalidPath(p, "segment_too_long", "a path segment is longer than 255 bytes")
		case strings.EqualFold(seg, ".git"):
			return "", invalidPath(p, "reserved", ".git is reserved")
		case strings.ContainsRune(seg, '\\'):
			return "", invalidPath(p, "backslash", "path must not contain a backslash")
		}
		for _, r := range seg {
			if unicode.IsControl(r) {
				return "", invalidPath(p, "control_char", "path must not contain control characters")
			}
		}
	}
	return n, nil
}

// nameFold is NFC(casefold(NFC(name))) (6.2), stored in paths.name_fold.
// It builds a new Caser per call: cases.Caser may be stateful and must not be
// shared between goroutines (#128).
func nameFold(name string) string {
	return norm.NFC.String(cases.Fold().String(norm.NFC.String(name)))
}

// baseName is the last segment of a path without a trailing slash.
func baseName(p string) string {
	p = strings.TrimSuffix(p, "/")
	return p[strings.LastIndexByte(p, '/')+1:]
}

// parentDir is the containing directory of a path, without a trailing slash
// ("/" for a top-level entry).
func parentDir(p string) string {
	p = strings.TrimSuffix(p, "/")
	i := strings.LastIndexByte(p, '/')
	if i <= 0 {
		return "/"
	}
	return p[:i]
}

// ancestorDirs lists the directories containing p, outermost first, without
// the root and without trailing slashes: /a/b/c -> [/a, /a/b].
func ancestorDirs(p string) []string {
	p = strings.TrimSuffix(p, "/")
	var out []string
	for i := 1; i < len(p); i++ {
		if p[i] == '/' {
			out = append(out, p[:i])
		}
	}
	return out
}

// ancestorPrefixes lists every directory prefix above p ("/" first): used for
// active-change hints on declared scopes (Q7b).
func ancestorPrefixes(p string) []string {
	out := []string{"/"}
	for _, d := range ancestorDirs(p) {
		out = append(out, d+"/")
	}
	return out
}

func depthOf(p string) int {
	p = strings.TrimSuffix(p, "/")
	if p == "" || p == "/" {
		return 0
	}
	return strings.Count(p, "/")
}

// topPrefixes returns the top-level and second-level directory prefixes the
// paths touch (outbox.prefixes, 6.7).
func topPrefixes(paths []string) []string {
	set := map[string]bool{}
	for _, p := range paths {
		ds := ancestorDirs(p)
		for i, d := range ds {
			if i >= 2 {
				break
			}
			set[d+"/"] = true
		}
	}
	out := make([]string, 0, len(set))
	for p := range set {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

// ---------- repos ----------

type repoRow struct {
	id     int16
	name   string
	prefix string
}

func (s *Service) loadRepos(ctx context.Context, tx q) ([]repoRow, error) {
	rows, err := tx.Query(ctx, `SELECT repo_id, name, prefix FROM repos ORDER BY prefix`)
	if err != nil {
		return nil, internal(err, "load repos")
	}
	defer rows.Close()
	var out []repoRow
	for rows.Next() {
		var r repoRow
		if err := rows.Scan(&r.id, &r.name, &r.prefix); err != nil {
			return nil, internal(err, "scan repo")
		}
		out = append(out, r)
	}
	return out, internal(rows.Err(), "load repos")
}

// repoOf returns the repo whose prefix contains p (a file path or a
// directory prefix strictly inside or equal to the repo prefix).
func repoOf(repos []repoRow, p string) *repoRow {
	for i := range repos {
		if strings.HasPrefix(p, repos[i].prefix) {
			return &repos[i]
		}
	}
	return nil
}

// requireRepos checks that every path (file or directory prefix) falls under
// a registered repo (D2); a prefix equal to the repo prefix is fine.
func requireRepos(repos []repoRow, paths []string) error {
	for _, p := range paths {
		if repoOf(repos, p) == nil {
			return invalidPath(p, "outside_repo", "path "+p+" is not inside a registered repo")
		}
	}
	return nil
}

// ---------- paths registry ----------

func pathKey(p string, dir bool) string {
	if dir {
		return "d:" + p
	}
	return "f:" + p
}

// pathIDsOf looks up registered file ids without registering; unknown paths
// are absent from the map.
func (s *Service) pathIDsOf(ctx context.Context, tx q, files []string) (map[string]int64, error) {
	out := make(map[string]int64, len(files))
	var miss []string
	for _, f := range files {
		if v, ok := s.pathIDs.Load(pathKey(f, false)); ok {
			out[f] = v.(int64)
		} else {
			miss = append(miss, f)
		}
	}
	if len(miss) == 0 {
		return out, nil
	}
	rows, err := tx.Query(ctx, `SELECT path, path_id FROM paths WHERE is_dir = false AND path = ANY($1)`, miss)
	if err != nil {
		return nil, internal(err, "look up paths")
	}
	defer rows.Close()
	for rows.Next() {
		var p string
		var id int64
		if err := rows.Scan(&p, &id); err != nil {
			return nil, internal(err, "scan path")
		}
		out[p] = id
		s.pathIDs.Store(pathKey(p, false), id)
	}
	return out, internal(rows.Err(), "look up paths")
}

// dirIDOf returns the path_id of a directory ("/" is the root), or 0.
func (s *Service) dirIDOf(ctx context.Context, tx q, dir string) (int64, error) {
	dir = strings.TrimSuffix(dir, "/")
	if dir == "" {
		dir = "/"
	}
	if v, ok := s.pathIDs.Load(pathKey(dir, true)); ok {
		return v.(int64), nil
	}
	var id int64
	err := tx.QueryRow(ctx, `SELECT path_id FROM paths WHERE is_dir AND path = $1`, dir).Scan(&id)
	if err != nil {
		if isNoRows(err) {
			return 0, nil
		}
		return 0, internal(err, "look up directory")
	}
	s.pathIDs.Store(pathKey(dir, true), id)
	return id, nil
}

// pathEntry is one registered row.
type pathEntry struct {
	id       int64
	parentID int64
	fold     string
	dir      bool
}

// ensurePaths registers files and their directories in paths (append-only,
// outside the merge transaction, 7.4 step 2) and returns every entry keyed by
// pathKey.
func (s *Service) ensurePaths(ctx context.Context, files []string) (map[string]pathEntry, error) {
	type want struct {
		path  string
		dir   bool
		depth int
	}
	seen := map[string]bool{}
	var ws []want
	add := func(p string, dir bool) {
		k := pathKey(p, dir)
		if !seen[k] {
			seen[k] = true
			ws = append(ws, want{p, dir, depthOf(p)})
		}
	}
	for _, f := range files {
		for _, d := range ancestorDirs(f) {
			add(d, true)
		}
		add(f, false)
	}
	sort.Slice(ws, func(i, j int) bool {
		if ws[i].depth != ws[j].depth {
			return ws[i].depth < ws[j].depth
		}
		return ws[i].path < ws[j].path
	})
	out := make(map[string]pathEntry, len(ws))
	rootID, err := s.dirIDOf(ctx, s.pool, "/")
	if err != nil {
		return nil, err
	}
	ids := map[string]int64{pathKey("/", true): rootID}
	// One depth at a time: a row needs the id of its parent.
	for lo := 0; lo < len(ws); {
		hi := lo
		for hi < len(ws) && ws[hi].depth == ws[lo].depth {
			hi++
		}
		level := ws[lo:hi]
		lo = hi
		got := make([]int64, len(level)) // 0 = no row came back
		err := sendMany(ctx, s.pool, len(level), func(b *pgx.Batch, i int) {
			w := level[i]
			name := baseName(w.path)
			b.Queue(`WITH ins AS (
		    INSERT INTO paths (path, is_dir, parent_id, name, name_fold, depth)
		    VALUES ($1, $2, $3, $4, $5, $6)
		    ON CONFLICT (path, is_dir) DO NOTHING
		    RETURNING path_id)
		  SELECT path_id FROM ins
		  UNION ALL
		  SELECT path_id FROM paths WHERE path = $1 AND is_dir = $2
		  LIMIT 1`, w.path, w.dir, ids[pathKey(parentDir(w.path), true)], name, nameFold(name), int16(w.depth))
		}, func(br pgx.BatchResults, i int) error {
			if err := br.QueryRow().Scan(&got[i]); err != nil && !isNoRows(err) {
				return err
			}
			return nil
		}, func(_ int, err error) error { return internal(err, "register path") })
		if err != nil {
			return nil, err
		}
		for i, w := range level {
			if got[i] == 0 {
				// A concurrent insert committed after this statement's snapshot.
				if err := s.pool.QueryRow(ctx, `SELECT path_id FROM paths WHERE path = $1 AND is_dir = $2`, w.path, w.dir).Scan(&got[i]); err != nil {
					return nil, internal(err, "register path")
				}
			}
			k := pathKey(w.path, w.dir)
			ids[k] = got[i]
			s.pathIDs.Store(k, got[i])
			out[k] = pathEntry{id: got[i], parentID: ids[pathKey(parentDir(w.path), true)], fold: nameFold(baseName(w.path)), dir: w.dir}
		}
	}
	return out, nil
}
