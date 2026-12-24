package clienttest

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/airingursb/hum/internal/apierr"
)

// Repos, draft list/scope/restore, retention, git resolve, bridge jobs,
// events and webhooks, in the shapes internal/api renders them.

// modeOf is a path's mode in a view: "file", or nil when it is absent.
func modeOf(view map[string]string, path string) any {
	if _, ok := view[path]; ok {
		return "file"
	}
	return nil
}

// provenance is the fake key's Provenance object.
func provenance() map[string]any {
	return map[string]any{"author": "user:tester", "on_behalf_of": nil, "actor_kind": "person",
		"key_id": fakeKeyID, "agent_session": nil, "agent_runtime": nil, "agent_model": nil, "ticket": nil}
}

func restoreUntil(closed string) string {
	if closed == "" {
		return ""
	}
	return "2027-01-17T02:00:00Z"
}

// fakeID makes an id with a 26-character Crockford tail, like a ULID.
func fakeID(prefix string, n int) string {
	return fmt.Sprintf("%s01JFR5%020d", prefix, n)
}

func isAdminRoute(method, path string) bool {
	switch {
	case method == http.MethodPost && path == "/repos",
		path == "/imports", path == "/exports",
		strings.HasPrefix(path, "/imports/"), strings.HasPrefix(path, "/exports/"),
		path == "/webhooks", strings.HasPrefix(path, "/webhooks/"),
		strings.HasPrefix(path, "/admin/"):
		return true
	}
	return false
}

var repoNameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,62}$`)

func (s *Server) addRepo(name, exportRemote string) map[string]any {
	r := map[string]any{"name": name, "prefix": "/" + name + "/", "mode": "normal", "remote_url": nil,
		"default_branch": nil, "export_remote": nullable(exportRemote), "legacy_ref": nil, "cutover_seq": nil,
		"last_exported_seq": nil, "last_exported_sha": nil, "export_max_level": nil,
		"created_at": "2026-12-18T00:00:00Z"}
	s.repos[name] = r
	s.repoOrder = append(s.repoOrder, name)
	return r
}

func (s *Server) listRepos(w http.ResponseWriter) {
	repos := []any{}
	for _, n := range s.repoOrder {
		repos = append(repos, s.repos[n])
	}
	writeJSON(w, 200, map[string]any{"repos": repos})
}

func (s *Server) createRepo(w http.ResponseWriter, body []byte) {
	var req struct {
		Name           *string         `json:"name"`
		ExportRemote   string          `json:"export_remote"`
		ExportMaxLevel json.RawMessage `json:"export_max_level"`
	}
	if err := json.Unmarshal(body, &req); err != nil || req.Name == nil {
		s.writeError(w, 400, apierr.InvalidArgument, "name is required", nil)
		return
	}
	if !repoNameRE.MatchString(*req.Name) {
		s.writeError(w, 400, apierr.InvalidArgument, "name must match [a-z0-9][a-z0-9._-]{0,62}", nil)
		return
	}
	// export_max_level as humd checks it: a level id, configured; null
	// or omitted is the deployment default (D43 Q10).
	var maxLevel any
	if raw := req.ExportMaxLevel; len(raw) != 0 && string(raw) != "null" {
		var n int
		if err := json.Unmarshal(raw, &n); err != nil || n < 0 || n > 32767 {
			s.writeError(w, 400, apierr.InvalidArgument, "export_max_level must be a level id from 0 to 32767 (GET /levels)", nil)
			return
		}
		if n > highestLevel {
			s.writeError(w, 400, apierr.InvalidArgument, "export_max_level "+strconv.Itoa(n)+" is not a configured level", []string{"hum levels"})
			return
		}
		maxLevel = n
	}
	if _, ok := s.repos[*req.Name]; ok {
		s.writeError(w, 409, apierr.AlreadyExists, "repo "+*req.Name+" already exists", []string{"hum repo list"})
		return
	}
	r := s.addRepo(*req.Name, req.ExportRemote)
	r["export_max_level"] = maxLevel
	writeJSON(w, 201, r)
}

var nonTerminal = map[string]bool{"open": true, "in_review": true, "mergeable": true, "conflicted": true}

// listDrafts serves GET /drafts: the caller's drafts (owner user:tester),
// newest first, filtered by state (default non-terminal) and prefix.
func (s *Server) listDrafts(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	states := map[string]bool{}
	if raw := q.Get("state"); raw != "" {
		for _, st := range strings.Split(raw, ",") {
			switch st {
			case "open", "in_review", "mergeable", "conflicted", "merged", "abandoned", "expired", "folded":
				states[st] = true
			default:
				s.writeError(w, 400, apierr.InvalidArgument, fmt.Sprintf("state %q is not a draft state", st), nil)
				return
			}
		}
	} else {
		states = nonTerminal
	}
	prefix := q.Get("prefix")
	if prefix != "" && !strings.HasPrefix(prefix, "/") {
		s.writeError(w, 400, apierr.InvalidArgument, "query parameter prefix must be an absolute path starting with /", nil)
		return
	}
	ids := make([]string, 0, len(s.drafts))
	for id := range s.drafts {
		ids = append(ids, id)
	}
	sort.Sort(sort.Reverse(sort.StringSlice(ids)))
	drafts := []any{}
	for _, id := range ids {
		d := s.drafts[id]
		if owner := q.Get("owner"); owner != "" && owner != "user:tester" {
			continue
		}
		if !states[d.state] || (prefix != "" && !overlaps(prefix, d.paths)) {
			continue
		}
		drafts = append(drafts, s.draftListJSON(d))
	}
	writeJSON(w, 200, map[string]any{"drafts": drafts, "next_cursor": nil})
}

// overlaps reports whether prefix covers or is covered by one of paths.
func overlaps(prefix string, paths []string) bool {
	for _, p := range paths {
		if strings.HasPrefix(p, prefix) || inScope(prefix, []string{p}) {
			return true
		}
	}
	return false
}

// scope serves POST /drafts/{id}/scope.
func (s *Server) scope(w http.ResponseWriter, d *draft, body []byte) {
	var req struct {
		ExpectedRev *int     `json:"expected_rev"`
		Add         []string `json:"add"`
		Remove      []string `json:"remove"`
	}
	if err := json.Unmarshal(body, &req); err != nil || req.ExpectedRev == nil {
		s.writeError(w, 400, apierr.InvalidArgument, "expected_rev is required (0 or more)", nil)
		return
	}
	if len(req.Add)+len(req.Remove) == 0 {
		s.writeError(w, 400, apierr.InvalidArgument, "add or remove must list at least one path", nil)
		return
	}
	if !d.live() {
		s.writeError(w, 409, apierr.DraftClosed, "draft is "+d.state, nil)
		return
	}
	if *req.ExpectedRev != d.rev {
		s.writeErrorDetails(w, 412, apierr.RevMismatch, "draft is at another revision",
			[]string{"hum draft show " + d.id}, map[string]any{"expected": *req.ExpectedRev, "current": d.rev})
		return
	}
	for _, p := range req.Add {
		if !strings.HasPrefix(p, "/hum/") {
			s.writeErrorDetails(w, 403, apierr.PathForbidden, "key cannot write "+p, []string{"hum key show"},
				map[string]any{"paths": []string{p}})
			return
		}
	}
	keep := []string{}
	for _, p := range d.paths {
		drop := false
		for _, r := range req.Remove {
			drop = drop || r == p
		}
		if !drop {
			keep = append(keep, p)
		}
	}
	for path := range d.changed {
		if inScope(path, d.paths) && !inScope(path, append(append([]string{}, keep...), req.Add...)) {
			s.writeError(w, 400, apierr.InvalidArgument, "removing the scope of changed file "+path, nil)
			return
		}
	}
	for _, p := range req.Add {
		if !contains(keep, p) {
			keep = append(keep, p)
		}
	}
	d.paths = keep
	writeJSON(w, 200, map[string]any{"draft_id": d.id, "rev": d.rev, "paths": d.paths, "active_changes": []any{}})
}

// restore serves POST /drafts/{id}/restore.
func (s *Server) restore(w http.ResponseWriter, d *draft) {
	if d.state != "abandoned" && d.state != "expired" {
		s.writeErrorDetails(w, 409, apierr.DraftClosed, "only abandoned or expired drafts can be restored; this one is "+d.state,
			[]string{"hum draft show " + d.id}, map[string]any{"state": d.state})
		return
	}
	d.state, d.closed = "open", ""
	if len(d.conflicts) > 0 {
		d.state = "conflicted"
	}
	writeJSON(w, 200, s.draftJSON(d))
}

// SetRetention makes paths under prefix "limited" in GET /retention with
// keep_versions n.
func (s *Server) SetRetention(prefix string, n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.retention[prefix] = n
}

func (s *Server) getRetention(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Query().Get("path")
	if path == "" {
		s.writeError(w, 400, apierr.InvalidArgument, "query parameter path is required", nil)
		return
	}
	if !strings.HasPrefix(path, "/hum/") {
		s.writeError(w, 404, apierr.NotFound, path+" does not exist", nil)
		return
	}
	for prefix, n := range s.retention {
		if strings.HasPrefix(path, prefix) {
			writeJSON(w, 200, map[string]any{"path": path, "keep": "limited", "repo": "/hum/",
				"rule":         map[string]any{"pattern": strings.TrimPrefix(prefix, "/hum/") + "**", "keep_versions": n, "keep_days": nil, "export": "skip"},
				"rule_set_seq": 1, "oldest_kept": "main@1", "pruned_ranges": 0, "pruned_changes": 0})
			return
		}
	}
	writeJSON(w, 200, map[string]any{"path": path, "keep": "all"})
}

// MapGit records that git commit sha (40 hex) of repo hum became main@seq.
func (s *Server) MapGit(sha string, seq int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.gitMap[sha] = seq
}

var gitPrefixRE = regexp.MustCompile(`^[0-9a-f]{7,40}$`)

func (s *Server) resolveGit(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	repo, git := q.Get("repo"), q.Get("git")
	if !repoNameRE.MatchString(repo) || !gitPrefixRE.MatchString(git) {
		s.writeError(w, 400, apierr.InvalidArgument, "repo is a repo name and git is 7 to 40 lowercase hex characters", nil)
		return
	}
	if _, ok := s.repos[repo]; !ok {
		s.writeError(w, 404, apierr.NotFound, "no repo "+repo, []string{"hum repo list"})
		return
	}
	var hits []string
	for sha := range s.gitMap {
		if strings.HasPrefix(sha, git) {
			hits = append(hits, sha)
		}
	}
	switch len(hits) {
	case 0:
		s.writeError(w, 404, apierr.NotFound, "no changeset for git "+git+" in "+repo, nil)
	case 1:
		writeJSON(w, 200, map[string]any{"repo": repo, "git": hits[0], "ref": "main", "seq": s.gitMap[hits[0]], "relation": "one_to_one"})
	default:
		s.writeError(w, 400, apierr.InvalidArgument, "git "+git+" is ambiguous in "+repo+"; give more characters", nil)
	}
}

// job is a git import or export job. Each GET moves it one state on:
// queued, running, then succeeded (or failed with JobFailure).
type job struct {
	body map[string]any
}

func (s *Server) startJob(w http.ResponseWriter, kind string, body []byte) {
	var req struct {
		Repo      *string `json:"repo"`
		RemoteURL *string `json:"remote_url"`
		Branch    string  `json:"branch"`
		Push      *bool   `json:"push"`
		Remote    string  `json:"remote"`
	}
	if err := json.Unmarshal(body, &req); err != nil || req.Repo == nil {
		s.writeError(w, 400, apierr.InvalidArgument, "repo is required", nil)
		return
	}
	if !repoNameRE.MatchString(*req.Repo) {
		s.writeError(w, 400, apierr.InvalidArgument, "repo must match [a-z0-9][a-z0-9._-]{0,62}", nil)
		return
	}
	if kind == "import" && (req.RemoteURL == nil || *req.RemoteURL == "") {
		s.writeError(w, 400, apierr.InvalidArgument, "remote_url is required", nil)
		return
	}
	if _, ok := s.repos[*req.Repo]; !ok {
		s.writeError(w, 404, apierr.NotFound, "no repo "+*req.Repo, []string{"hum repo create " + *req.Repo})
		return
	}
	s.nextID++
	b := map[string]any{"job_id": fakeID("j_", s.nextID), "kind": kind, "repo": *req.Repo, "state": "queued",
		"progress": map[string]any{"done": 0, "total": nil, "last_git_sha": nil}, "result": nil, "error": nil,
		"created_by": "user:tester", "created_at": "2026-12-18T00:00:00Z", "started_at": nil, "finished_at": nil}
	if kind == "export" {
		push := req.Push == nil || *req.Push
		b["request"] = map[string]any{"push": push, "remote": req.Remote}
	}
	s.jobs[b["job_id"].(string)] = &job{body: b}
	writeJSON(w, 202, publicJob(b))
}

// publicJob drops the fake's own bookkeeping.
func publicJob(b map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range b {
		if k != "request" {
			out[k] = v
		}
	}
	return out
}

func (s *Server) getJob(w http.ResponseWriter, kind, id string) {
	j, ok := s.jobs[id]
	if !ok || j.body["kind"] != kind {
		s.writeError(w, 404, apierr.NotFound, "no "+kind+" job "+id, nil)
		return
	}
	b := j.body
	switch b["state"] {
	case "queued":
		b["state"], b["started_at"] = "running", "2026-12-18T00:00:01Z"
		b["progress"] = map[string]any{"done": 1, "total": 2, "last_git_sha": nil}
	case "running":
		b["finished_at"] = "2026-12-18T00:00:02Z"
		if s.JobFailure != "" {
			b["state"] = "failed"
			b["error"] = map[string]any{"code": s.JobFailure, "message": "injected job failure",
				"next": apierr.Specs[s.JobFailure].Next, "details": map[string]any{}, "retryable": apierr.Specs[s.JobFailure].Retryable}
			break
		}
		b["state"] = "succeeded"
		b["progress"] = map[string]any{"done": 2, "total": 2, "last_git_sha": strings.Repeat("a", 40)}
		if kind == "import" {
			b["result"] = map[string]any{"commits_imported": 2, "side_commits_mapped": 0, "files_verified": len(s.main),
				"tree_mismatches": 0, "legacy_ref": "legacy/" + b["repo"].(string), "legacy_head_seq": 2,
				"snapshot_seq": s.seq, "source_head": strings.Repeat("a", 40)}
		} else {
			req := b["request"].(map[string]any)
			b["result"] = map[string]any{"commits_written": s.seq, "from_seq": 1, "to_seq": s.seq,
				"head": strings.Repeat("b", 40), "pushed": req["push"], "remote": nullable(req["remote"].(string))}
		}
	}
	writeJSON(w, 200, publicJob(b))
}

// recordEvent appends the event a successful write makes (15.3).
func (s *Server) recordEvent(method, path string, status int, body []byte) {
	if status >= 300 || method != http.MethodPost {
		return
	}
	var resp map[string]any
	_ = json.Unmarshal(body, &resp)
	var typ string
	data := map[string]any{}
	switch {
	case path == "/drafts":
		typ = "draft.created"
		data = map[string]any{"draft_id": resp["draft_id"], "paths": resp["paths"]}
	case strings.HasPrefix(path, "/drafts/"):
		id, action, _ := strings.Cut(strings.TrimPrefix(path, "/drafts/"), "/")
		switch action {
		case "changes", "resolve", "rebase":
			typ = "draft.revised"
			data = map[string]any{"draft_id": id, "rev": resp["rev"]}
		case "merge":
			typ = "changeset.merged"
			data = map[string]any{"ref": "main", "seq": resp["seq"], "draft_id": id, "paths": s.mergedPaths(resp["seq"])}
		case "abandon", "restore":
			typ = "draft.state_changed"
			data = map[string]any{"draft_id": id, "state": resp["state"]}
		}
	}
	if typ == "" {
		return
	}
	s.events = append(s.events, map[string]any{"id": int64(len(s.events) + 1), "type": typ, "schema": 1,
		"at": "2026-12-18T00:00:00Z", "actor": map[string]any{"principal": "user:tester", "key_id": fakeKeyID},
		"data": data})
}

func (s *Server) mergedPaths(seq any) []any {
	n, _ := seq.(float64)
	paths := []any{}
	for _, f := range s.csets[int64(n)].files {
		paths = append(paths, f["path"])
	}
	return paths
}

func eventPaths(e map[string]any) []string {
	var out []string
	if ps, ok := e["data"].(map[string]any)["paths"].([]any); ok {
		for _, p := range ps {
			if s, ok := p.(string); ok {
				out = append(out, s)
			}
		}
	}
	if ps, ok := e["data"].(map[string]any)["paths"].([]string); ok {
		out = append(out, ps...)
	}
	// policy.changed lists changed_prefixes, reclassify.done one prefix.
	switch ps := e["data"].(map[string]any)["changed_prefixes"].(type) {
	case []string:
		out = append(out, ps...)
	case []any:
		for _, p := range ps {
			if s, ok := p.(string); ok {
				out = append(out, s)
			}
		}
	}
	if p, ok := e["data"].(map[string]any)["prefix"].(string); ok {
		out = append(out, p)
	}
	// retention.pruned lists its paths as files (D42).
	if ps, ok := e["data"].(map[string]any)["files"].([]string); ok {
		out = append(out, ps...)
	}
	return out
}

func eventMatches(e map[string]any, types map[string]bool, prefix string) bool {
	if len(types) > 0 && !types[e["type"].(string)] {
		return false
	}
	if prefix == "" {
		return true
	}
	return overlaps(prefix, eventPaths(e))
}

// listEvents serves GET /events. With wait > 0 and nothing to return it
// pauses briefly (not the whole wait) and returns an empty page.
func (s *Server) listEvents(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	after, ok1 := intQuery(q, "after", 0)
	limit, ok2 := intQuery(q, "limit", 100)
	wait, ok3 := intQuery(q, "wait", 0)
	if !ok1 || !ok2 || !ok3 || limit < 1 || limit > 1000 || wait > 60 {
		s.writeError(w, 400, apierr.InvalidArgument, "bad after, limit or wait", nil)
		return
	}
	types := map[string]bool{}
	if raw := q.Get("types"); raw != "" {
		for _, t := range strings.Split(raw, ",") {
			if !eventTypes[t] {
				s.writeError(w, 400, apierr.InvalidArgument, "types: "+t+" is not an event type", nil)
				return
			}
			types[t] = true
		}
	}
	if after > 0 && after < s.eventFloor {
		// the cursor points into events already cleaned up (ExpireEvents)
		s.writeError(w, 410, CursorExpired, fmt.Sprintf("events up to %d are cleaned up", s.eventFloor), nil)
		return
	}
	events, next := []any{}, after
	for _, e := range s.events {
		id := e["id"].(int64)
		if id <= after {
			continue
		}
		if int64(len(events)) == limit {
			break
		}
		next = id
		if eventMatches(e, types, q.Get("prefix")) && s.eventReadable(e) {
			events = append(events, e)
		}
	}
	if len(events) == 0 && wait > 0 {
		s.mu.Unlock()
		time.Sleep(5 * time.Millisecond)
		s.mu.Lock()
	}
	writeJSON(w, 200, map[string]any{"events": events, "next_after": next})
}

var hookIDRE = regexp.MustCompile(`^wh_[0-9A-HJKMNP-TV-Z]{26}$`)

// webhooksRoute serves POST and GET /webhooks and DELETE /webhooks/{id}.
func (s *Server) webhooksRoute(w http.ResponseWriter, r *http.Request, path string, body []byte) {
	switch {
	case r.Method == http.MethodGet && path == "/webhooks":
		hooks := []any{}
		for _, id := range s.hookOrder {
			hooks = append(hooks, s.hooks[id])
		}
		writeJSON(w, 200, map[string]any{"webhooks": hooks})
	case r.Method == http.MethodPost && path == "/webhooks":
		var req struct {
			URL      *string  `json:"url"`
			Types    []string `json:"types"`
			Prefixes []string `json:"prefixes"`
		}
		if err := json.Unmarshal(body, &req); err != nil || req.URL == nil {
			s.writeError(w, 400, apierr.InvalidArgument, "url is required", nil)
			return
		}
		u, err := url.Parse(*req.URL)
		if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.User != nil {
			s.writeError(w, 400, apierr.InvalidArgument, "url must be an absolute http or https URL without credentials", nil)
			return
		}
		for _, t := range req.Types {
			if !eventTypes[t] {
				s.writeError(w, 400, apierr.InvalidArgument, "types: "+t+" is not an event type", nil)
				return
			}
		}
		types, prefixes := req.Types, req.Prefixes
		if types == nil {
			types = []string{}
		}
		if prefixes == nil {
			prefixes = []string{}
		}
		s.nextID++
		id := fakeID("wh_", s.nextID)
		h := map[string]any{"hook_id": id, "url": *req.URL, "types": types, "prefixes": prefixes, "key_id": fakeKeyID,
			"owner": "user:tester", "state": "active", "cursor": int64(len(s.events)), "attempts": 0,
			"next_attempt_at": nil, "last_status": nil, "last_error": nil, "created_at": "2026-12-18T00:00:00Z"}
		s.hooks[id] = h
		s.hookOrder = append(s.hookOrder, id)
		writeJSON(w, 201, map[string]any{"webhook": h, "secret": "whsec_" + strconv.Itoa(s.nextID)})
	case r.Method == http.MethodDelete && strings.HasPrefix(path, "/webhooks/"):
		id := strings.TrimPrefix(path, "/webhooks/")
		if _, ok := s.hooks[id]; !ok || !hookIDRE.MatchString(id) {
			s.writeError(w, 404, apierr.NotFound, "no webhook "+id, []string{"hum webhook list"})
			return
		}
		delete(s.hooks, id)
		for i, h := range s.hookOrder {
			if h == id {
				s.hookOrder = append(s.hookOrder[:i], s.hookOrder[i+1:]...)
				break
			}
		}
		w.WriteHeader(http.StatusNoContent)
	default:
		s.writeError(w, 404, apierr.NotFound, "no route "+r.Method+" "+path, nil)
	}
}
