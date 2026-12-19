package api

import (
	"encoding/json"
	"testing"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

const jobID = "j_01JFR3ZB8W1V2Q6X7Y8Z9A0B1C"

func testJob(kind JobKind) Job {
	return Job{ID: jobID, Kind: kind, Repo: "hum", State: JobQueued, CreatedBy: "user:alice", CreatedAt: t0}
}

func TestStartImport(t *testing.T) {
	h, ff := newFeatureHarness(t)
	var got ImportRequest
	ff.startImport = func(c core.Caller, r ImportRequest) (Job, error) {
		got = r
		if r.Repo == "missing" {
			return Job{}, &core.Error{Code: apierr.NotFound, Message: "no repo missing"}
		}
		return testJob(JobImport), nil
	}
	body := map[string]any{"repo": "hum", "remote_url": "https://git.example.com/hum.git", "branch": "trunk"}
	r := writeTwice(t, h, "StartImport", "POST", "/api/v1/imports", secretAdmin, "imp-1", body, 202)
	m := r.json(t)
	if m["job_id"] != jobID || m["kind"] != "import" || m["state"] != "queued" || m["repo"] != "hum" || m["result"] != nil ||
		m["error"] != nil || m["started_at"] != nil || got.RemoteURL != "https://git.example.com/hum.git" || got.Branch != "trunk" {
		t.Fatalf("import: %s %+v", r.body, got)
	}
	if _, ok := m["progress"]; ok {
		t.Fatalf("progress without data: %s", r.body)
	}
	h.do("POST", "/api/v1/imports", secretAdmin, "imp-2", map[string]any{"repo": "missing", "remote_url": "/srv/git/x"}).errObj(t, 404, apierr.NotFound)
	calls := h.core.count("StartImport")
	for i, b := range []any{
		map[string]any{"remote_url": "/srv/git/x"},
		map[string]any{"repo": "Hum", "remote_url": "/srv/git/x"},
		map[string]any{"repo": "hum"},
		map[string]any{"repo": "hum", "remote_url": ""},
		"[]",
	} {
		h.do("POST", "/api/v1/imports", secretAdmin, "bad-"+string(rune('a'+i)), b).errObj(t, 400, apierr.InvalidArgument)
	}
	h.do("POST", "/api/v1/imports", secretAdmin, "", body).errObj(t, 400, apierr.IdemKeyRequired)
	h.do("POST", "/api/v1/imports", secretWriter, "imp-3", body).errObj(t, 403, apierr.OpForbidden)
	if h.core.count("StartImport") != calls {
		t.Fatal("bad requests reached the job runner")
	}
}

func TestStartExport(t *testing.T) {
	h, ff := newFeatureHarness(t)
	var got ExportRequest
	ff.startExport = func(c core.Caller, r ExportRequest) (Job, error) {
		got = r
		return testJob(JobExport), nil
	}
	r := writeTwice(t, h, "StartExport", "POST", "/api/v1/exports", secretAdmin, "exp-1", map[string]any{"repo": "hum"}, 202)
	if m := r.json(t); m["kind"] != "export" || !got.Push || got.Remote != "" {
		t.Fatalf("export: %s %+v", r.body, got)
	}
	writeTwice(t, h, "StartExport", "POST", "/api/v1/exports", secretAdmin, "exp-2",
		map[string]any{"repo": "hum", "push": false, "remote": "git@git.example.com:hum.git"}, 202)
	if got.Push || got.Remote != "git@git.example.com:hum.git" {
		t.Fatalf("export options: %+v", got)
	}
	calls := h.core.count("StartExport")
	h.do("POST", "/api/v1/exports", secretAdmin, "exp-3", map[string]any{}).errObj(t, 400, apierr.InvalidArgument)
	h.do("POST", "/api/v1/exports", secretAdmin, "exp-4", map[string]any{"repo": "hum", "push": "yes"}).errObj(t, 400, apierr.InvalidArgument)
	h.do("POST", "/api/v1/exports", secretWriter, "exp-5", map[string]any{"repo": "hum"}).errObj(t, 403, apierr.OpForbidden)
	if h.core.count("StartExport") != calls {
		t.Fatal("bad requests reached the job runner")
	}
}

func TestGetJob(t *testing.T) {
	h, ff := newFeatureHarness(t)
	ff.job = func(c core.Caller, id string) (Job, error) {
		if id != jobID {
			return Job{}, &core.Error{Code: apierr.NotFound, Message: "no job " + id}
		}
		j := testJob(JobImport)
		j.State, j.StartedAt, j.FinishedAt = JobFailed, t0, t0
		j.Progress = json.RawMessage(`{"done":10,"total":null,"last_git_sha":null}`)
		j.ErrorCode, j.ErrorMessage = apierr.HashMismatch, "tree of abc1234 does not match"
		return j, nil
	}
	r := h.do("GET", "/api/v1/imports/"+jobID, secretAdmin, "", nil)
	m := r.json(t)
	e, _ := m["error"].(map[string]any)
	if r.status != 200 || m["state"] != "failed" || m["progress"].(map[string]any)["done"] != float64(10) ||
		m["finished_at"] != "2026-12-19T10:00:00Z" || e["code"] != "HASH_MISMATCH" || e["message"] != "tree of abc1234 does not match" {
		t.Fatalf("job: %d %s", r.status, r.body)
	}
	if _, ok := e["request_id"]; ok {
		t.Fatalf("job error carries a request id: %s", r.body)
	}
	h.do("GET", "/api/v1/exports/"+jobID, secretAdmin, "", nil).errObj(t, 404, apierr.NotFound)
	h.do("GET", "/api/v1/imports/j_01JFR3ZB8W1V2Q6X7Y8Z9A0B9Z", secretAdmin, "", nil).errObj(t, 404, apierr.NotFound)
	calls := h.core.count("Job")
	h.do("GET", "/api/v1/imports/job-1", secretAdmin, "", nil).errObj(t, 404, apierr.NotFound)
	h.do("GET", "/api/v1/imports/"+jobID, secretWriter, "", nil).errObj(t, 403, apierr.OpForbidden)
	if h.core.count("Job") != calls {
		t.Fatal("bad requests reached the job runner")
	}
}
