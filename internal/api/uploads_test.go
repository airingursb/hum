package api

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

func TestCheckUploads(t *testing.T) {
	h := newHarness(t)
	var got []core.UploadProbe
	h.core.checkUploads = func(c core.Caller, id string, probes []core.UploadProbe) ([]core.UploadProbeResult, error) {
		got = probes
		if id != draftID {
			return nil, notFoundDraft(id)
		}
		out := make([]core.UploadProbeResult, 0, len(probes))
		for i, p := range probes {
			if strings.HasPrefix(p.Path, "/etc/") {
				return nil, &core.Error{Code: apierr.PathForbidden, Message: "no", Details: &core.PathForbiddenDetails{Path: p.Path, Need: core.OpWrite}}
			}
			out = append(out, core.UploadProbeResult{Path: p.Path, SHA256: p.SHA256, Need: i == 0})
		}
		return out, nil
	}
	path := "/api/v1/drafts/" + draftID + "/uploads:check"
	body := map[string]any{"items": []map[string]any{
		{"path": "/hum/big.bin", "sha256": hashStr(hashOf(9)), "size": 5 << 20},
		{"path": "/hum/small.txt", "sha256": hashStr(hashOf(8)), "size": 0},
	}}
	// Read-only POST: no Idempotency-Key needed.
	r := h.do("POST", path, secretWriter, "", body)
	m := r.json(t)
	items := m["items"].([]any)
	if r.status != 200 || len(items) != 2 || items[0].(map[string]any)["need"] != true || items[1].(map[string]any)["need"] != false ||
		items[0].(map[string]any)["sha256"] != hashStr(hashOf(9)) {
		t.Fatalf("check: %d %s", r.status, r.body)
	}
	if len(got) != 2 || got[0].Size != 5<<20 || got[1].SHA256 != hashOf(8) {
		t.Fatalf("core got %+v", got)
	}
	for _, b := range []any{
		map[string]any{"items": []any{}},
		map[string]any{"items": []map[string]any{{"sha256": hashStr(hashOf(1)), "size": 1}}},
		map[string]any{"items": []map[string]any{{"path": "/hum/a", "sha256": "abc", "size": 1}}},
		map[string]any{"items": []map[string]any{{"path": "/hum/a", "sha256": hashStr(hashOf(1))}}},
		map[string]any{"items": []map[string]any{{"path": "/hum/a", "sha256": hashStr(hashOf(1)), "size": -1}}},
		"not json",
	} {
		h.do("POST", path, secretWriter, "", b).errObj(t, 400, apierr.InvalidArgument)
	}
	many := make([]map[string]any, MaxUploadChecks+1)
	for i := range many {
		many[i] = map[string]any{"path": "/hum/a", "sha256": hashStr(hashOf(1)), "size": 1}
	}
	h.do("POST", path, secretWriter, "", map[string]any{"items": many}).errObj(t, 400, apierr.InvalidArgument)
	h.do("POST", path, secretReadOnly, "", body).errObj(t, 403, apierr.OpForbidden)
	if n := h.core.count("CheckUploads"); n != 1 {
		t.Fatalf("bad requests reached core: %d", n)
	}
	h.do("POST", path, secretWriter, "", map[string]any{"items": []map[string]any{{"path": "/etc/x", "sha256": hashStr(hashOf(1)), "size": 1}}}).errObj(t, 403, apierr.PathForbidden)
	h.do("POST", "/api/v1/drafts/d_gone/uploads:check", secretWriter, "", body).errObj(t, 404, apierr.NotFound)
}

func TestUploadContent(t *testing.T) {
	h := newHarness(t)
	staged := map[core.Hash]bool{}
	h.core.upload = func(c core.Caller, id string, sha core.Hash, size int64, body io.Reader) (core.UploadResult, error) {
		if id != draftID {
			return core.UploadResult{}, notFoundDraft(id)
		}
		b, err := io.ReadAll(body)
		if err != nil {
			return core.UploadResult{}, err
		}
		actual := core.Hash(sha256.Sum256(b))
		if actual != sha || int64(len(b)) != size {
			return core.UploadResult{}, &core.Error{Code: apierr.HashMismatch, Message: "mismatch", Details: &core.HashMismatchDetails{Declared: sha, Actual: actual, Size: int64(len(b))}}
		}
		res := core.UploadResult{UploadID: "u_01JFR2K9Q8AB3CD4EF5GH6JK7M", SHA256: sha, Size: size, IsText: true, State: 3}
		res.AlreadyStaged = staged[sha]
		staged[sha] = true
		return res, nil
	}
	content := "hello upload\n"
	sum := sha256.Sum256([]byte(content))
	hexSum := hex.EncodeToString(sum[:])
	base := "/api/v1/drafts/" + draftID + "/uploads/"

	// The first upload stages the content (201); the same content again is
	// already staged in this draft (200), with or without the sha256: prefix.
	for i, p := range []string{base + "sha256:" + hexSum, base + hexSum} {
		want := 201
		if i > 0 {
			want = 200
		}
		r := h.do("PUT", p, secretWriter, "", content, "Content-Type", "application/octet-stream")
		m := r.json(t)
		if r.status != want || m["upload_id"] != "u_01JFR2K9Q8AB3CD4EF5GH6JK7M" || m["sha256"] != "sha256:"+hexSum ||
			m["size"] != float64(len(content)) || m["state"] != "verified" || m["is_text"] != true {
			t.Fatalf("upload %s: %d %s", p, r.status, r.body)
		}
	}
	r := h.do("PUT", base+hexSum, secretWriter, "", "something else")
	if d := r.errObj(t, 422, apierr.HashMismatch)["details"].(map[string]any); d["expected"] != "sha256:"+hexSum {
		t.Fatalf("mismatch details: %s", r.body)
	}
	h.do("PUT", "/api/v1/drafts/d_gone/uploads/"+hexSum, secretWriter, "", content).errObj(t, 404, apierr.NotFound)

	calls := h.core.count("Upload")
	h.do("PUT", base+"sha256:"+strings.ToUpper(hexSum), secretWriter, "", content).errObj(t, 400, apierr.InvalidArgument)
	h.do("PUT", base+"abc", secretWriter, "", content).errObj(t, 400, apierr.InvalidArgument)
	h.do("PUT", base+hexSum, secretReadOnly, "", content).errObj(t, 403, apierr.OpForbidden)

	// No Content-Length (unknown-length body) and over the 100 MB limit.
	send := func(length int64) resp {
		req := httptest.NewRequest("PUT", base+hexSum, io.NopCloser(strings.NewReader(content)))
		req.Header.Set("Authorization", "Bearer "+secretWriter)
		req.ContentLength = length
		rec := httptest.NewRecorder()
		h.srv.Handler().ServeHTTP(rec, req)
		return resp{status: rec.Code, header: rec.Header(), body: rec.Body.Bytes()}
	}
	send(-1).errObj(t, 400, apierr.InvalidArgument)
	r = send(core.MaxUploadSize + 1)
	if d := r.errObj(t, 413, apierr.TooLarge)["details"].(map[string]any); d["limit"] != float64(core.MaxUploadSize) {
		t.Fatalf("too large details: %s", r.body)
	}
	if h.core.count("Upload") != calls {
		t.Fatal("bad uploads reached core")
	}
}
