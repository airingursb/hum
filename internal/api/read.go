package api

import (
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

// Per-path authorisation of reads is core's (8.3, Reader comments); the
// HTTP layer only checks the read op before getting here.

func (rc *reqCtx) listRefs() (int, any, error) {
	refs, err := rc.s.core.Refs(rc.r.Context(), rc.caller)
	if err != nil {
		return 0, nil, err
	}
	return http.StatusOK, toRefList(refs), nil
}

func (rc *reqCtx) listTree() (int, any, error) {
	q := rc.r.URL.Query()
	path, err := required(q, "path")
	if err != nil {
		return 0, nil, err
	}
	depth, err := intParam(q, "depth", 1, 1, core.MaxTreeDepth)
	if err != nil {
		return 0, nil, err
	}
	page, err := pageParams(q)
	if err != nil {
		return 0, nil, err
	}
	recursive, err := boolParam(q, "recursive", false)
	if err != nil {
		return 0, nil, err
	}
	lastChange, err := boolParam(q, "last_change", false)
	if err != nil {
		return 0, nil, err
	}
	gitSHA1, err := boolParam(q, "git_sha1", false)
	if err != nil {
		return 0, nil, err
	}
	res, err := rc.s.core.ListTree(rc.r.Context(), rc.caller, core.ListTreeRequest{Version: refParam(q, "ref"), Path: path, Depth: depth, Page: page,
		Recursive: recursive, LastChange: lastChange, GitSHA1: gitSHA1})
	if err != nil {
		return 0, nil, err
	}
	setVersionHeaders(rc.w, res.Version)
	if res.Path != "" {
		path = res.Path
	}
	return http.StatusOK, wireTree{
		Ref:        versionRef(res.Version),
		Seq:        res.Version.Seq,
		DraftRev:   draftRevPtr(res.Version),
		Path:       path,
		Entries:    toTreeEntries(res.Entries),
		NextCursor: cursor(res.NextCursor),
		Changes:    toChangeInfos(res.Changes, lastChange),
	}, nil
}

func (rc *reqCtx) readFile() (int, any, error) {
	q := rc.r.URL.Query()
	path, err := required(q, "path")
	if err != nil {
		return 0, nil, err
	}
	lines, err := parseLines(q.Get("lines"))
	if err != nil {
		return 0, nil, err
	}
	hints, err := boolParam(q, "hints", true)
	if err != nil {
		return 0, nil, err
	}
	res, err := rc.s.core.ReadFiles(rc.r.Context(), rc.caller, core.ReadFilesRequest{
		Version: refParam(q, "ref"),
		Files:   []core.FileReadSpec{{Path: path, Lines: lines}},
		Hints:   hints,
	})
	if err != nil {
		return 0, nil, err
	}
	if len(res.Files) != 1 {
		return 0, nil, &core.Error{Code: apierr.Internal, Message: "internal error"}
	}
	f := res.Files[0]
	if f.Purged != nil {
		// 13.9: GET /files of hard-deleted content is 410 PURGED.
		return 0, nil, &core.Error{Code: apierr.Purged, Message: f.Path + " at " + f.Purged.Version + " was purged; its content is gone", Details: f.Purged}
	}
	if f.Pruned != nil {
		// 8.6: GET /files turns a pruned item into 410 VERSION_PRUNED.
		return 0, nil, &core.Error{Code: apierr.VersionPruned, Message: f.Path + " at " + f.Pruned.Version + " was pruned by retention", Details: f.Pruned}
	}
	if !f.Exists {
		// 9.7 / openapi getFile: a single read of a missing path is 404
		// NOT_FOUND (batch reads keep exists:false). Core answers a path
		// on a concealed level the key may not read with the same
		// exists:false, so this one reply covers both and says nothing
		// that tells them apart (13.4, D43).
		return 0, nil, &core.Error{Code: apierr.NotFound, Message: path + " does not exist at " + versionPinned(res.Version)}
	}
	setVersionHeaders(rc.w, res.Version)
	return http.StatusOK, wireFileResponse{
		Ref:            versionRef(res.Version),
		Seq:            res.Version.Seq,
		DraftRev:       draftRevPtr(res.Version),
		wireFileResult: toFileResult(f, len(lines) > 0),
		ActiveChanges:  toActive(res.Active),
	}, nil
}

// MaxBatchGetFiles is the batchGet limit (9.2, initial value).
const MaxBatchGetFiles = 100

type batchGetReq struct {
	Ref   string `json:"ref"`
	Files []struct {
		Path  string `json:"path"`
		Lines string `json:"lines"`
	} `json:"files"`
	Hints *bool `json:"hints"`
}

func (rc *reqCtx) batchGetFiles() (int, any, error) {
	var req batchGetReq
	if err := rc.decodeBody(&req); err != nil {
		return 0, nil, err
	}
	if len(req.Files) == 0 {
		return 0, nil, badArg("files must list at least one file")
	}
	if len(req.Files) > MaxBatchGetFiles {
		return 0, nil, tooLarge("at most 100 files per batchGet", MaxBatchGetFiles, int64(len(req.Files)))
	}
	specs := make([]core.FileReadSpec, 0, len(req.Files))
	withLines := make([]bool, 0, len(req.Files))
	for i, f := range req.Files {
		if f.Path == "" {
			return 0, nil, badArg("files[" + strconv.Itoa(i) + "].path is required")
		}
		lines, err := parseLines(f.Lines)
		if err != nil {
			return 0, nil, err
		}
		specs = append(specs, core.FileReadSpec{Path: f.Path, Lines: lines})
		withLines = append(withLines, len(lines) > 0)
	}
	version := req.Ref
	if version == "" {
		version = "main"
	}
	hints := req.Hints == nil || *req.Hints
	res, err := rc.s.core.ReadFiles(rc.r.Context(), rc.caller, core.ReadFilesRequest{Version: version, Files: specs, Hints: hints})
	if err != nil {
		return 0, nil, err
	}
	out := wireBatchGetResponse{
		Ref:           versionRef(res.Version),
		Seq:           res.Version.Seq,
		DraftRev:      draftRevPtr(res.Version),
		Files:         make([]wireFileResult, 0, len(res.Files)),
		ActiveChanges: toActive(res.Active),
	}
	for i, f := range res.Files {
		out.Files = append(out.Files, toFileResult(f, i < len(withLines) && withLines[i]))
	}
	setVersionHeaders(rc.w, res.Version)
	return http.StatusOK, out, nil
}

func (rc *reqCtx) fileHistory() (int, any, error) {
	q := rc.r.URL.Query()
	path, err := required(q, "path")
	if err != nil {
		return 0, nil, err
	}
	expand, err := boolParam(q, "expand", false)
	if err != nil {
		return 0, nil, err
	}
	page, err := pageParams(q)
	if err != nil {
		return 0, nil, err
	}
	req := core.HistoryRequest{Version: refParam(q, "ref"), Path: path, Expand: expand, Page: page}
	// Directory history only (path ends with "/"); a file history rejects
	// them rather than ignoring them.
	dir := strings.HasSuffix(path, "/")
	for _, name := range []string{"since", "after", "files", "files_limit"} {
		if !dir && q.Get(name) != "" {
			return 0, nil, badArg("query parameter " + name + " needs a directory path (ending with /)")
		}
	}
	if v := q.Get("since"); v != "" {
		t, err := time.Parse(time.RFC3339, v)
		if err != nil {
			return 0, nil, badArg("query parameter since must be an RFC 3339 time")
		}
		req.Since = t
	}
	req.After = q.Get("after")
	if req.Files, err = boolParam(q, "files", false); err != nil {
		return 0, nil, err
	}
	if req.FilesLimit, err = intParam(q, "files_limit", core.DefaultPageLimit, 1, core.MaxPageLimit); err != nil {
		return 0, nil, err
	}
	res, err := rc.s.core.History(rc.r.Context(), rc.caller, req)
	if err != nil {
		return 0, nil, err
	}
	return http.StatusOK, toHistory(path, res), nil
}

func (rc *reqCtx) diffVersions() (int, any, error) {
	q := rc.r.URL.Query()
	from, err := required(q, "from")
	if err != nil {
		return 0, nil, err
	}
	to, err := required(q, "to")
	if err != nil {
		return 0, nil, err
	}
	prefix, err := required(q, "prefix")
	if err != nil {
		return 0, nil, err
	}
	unified, err := diffFormat(q)
	if err != nil {
		return 0, nil, err
	}
	res, err := rc.s.core.Diff(rc.r.Context(), rc.caller, core.DiffRequest{From: from, To: to, Prefix: prefix})
	if err != nil {
		return 0, nil, err
	}
	return rc.diffReply(res, unified)
}

// MaxActivePaths is the paths limit of GET /active-changes (9.2).
const MaxActivePaths = 100

func (rc *reqCtx) activeChanges() (int, any, error) {
	q := rc.r.URL.Query()
	raw, err := required(q, "paths")
	if err != nil {
		return 0, nil, err
	}
	var paths []string
	for _, p := range strings.Split(raw, ",") {
		if p != "" {
			paths = append(paths, p)
		}
	}
	if len(paths) == 0 {
		return 0, nil, badArg("paths must list at least one path")
	}
	if len(paths) > MaxActivePaths {
		return 0, nil, badArg("at most 100 paths")
	}
	items, err := rc.s.core.ActiveChanges(rc.r.Context(), rc.caller, paths, q.Get("exclude_draft"))
	if err != nil {
		return 0, nil, err
	}
	return http.StatusOK, wireActiveChanges{Items: toActive(items)}, nil
}
