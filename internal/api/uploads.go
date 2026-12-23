package api

import (
	"fmt"
	"net/http"
	"strings"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

// Upload endpoints (7.3, 9.2, D12). Neither takes an Idempotency-Key:
// uploads:check is a read-only POST and the PUT is content-addressed (9.6).
// Write permission on each path and the draft's owner and state are core's.

// MaxUploadChecks is the items limit of uploads:check (openapi maxItems).
const MaxUploadChecks = 1000

type uploadProbeReq struct {
	Path   string  `json:"path"`
	SHA256 *string `json:"sha256"`
	Size   *int64  `json:"size"`
}

type uploadCheckReq struct {
	Items []uploadProbeReq `json:"items"`
}

func (rc *reqCtx) checkUploads() (int, any, error) {
	var req uploadCheckReq
	if err := rc.decodeBody(&req); err != nil {
		return 0, nil, err
	}
	if len(req.Items) == 0 {
		return 0, nil, badArg("items must list at least one item")
	}
	if len(req.Items) > MaxUploadChecks {
		return 0, nil, badArg(fmt.Sprintf("at most %d items per check", MaxUploadChecks))
	}
	probes := make([]core.UploadProbe, 0, len(req.Items))
	for i, it := range req.Items {
		field := fmt.Sprintf("items[%d]", i)
		if it.Path == "" {
			return 0, nil, badArg(field + ".path is required")
		}
		if it.SHA256 == nil {
			return 0, nil, badArg(field + ".sha256 is required")
		}
		h, err := parseHash(*it.SHA256)
		if err != nil {
			return 0, nil, badArg(field + ".sha256: " + err.Error())
		}
		if it.Size == nil || *it.Size < 0 {
			return 0, nil, badArg(field + ".size is required (0 or more)")
		}
		probes = append(probes, core.UploadProbe{Path: it.Path, SHA256: h, Size: *it.Size})
	}
	res, err := rc.s.core.CheckUploads(rc.r.Context(), rc.caller, rc.r.PathValue("draft_id"), probes)
	if err != nil {
		return 0, nil, err
	}
	out := wireUploadCheck{Items: make([]wireUploadNeed, 0, len(res))}
	for _, r := range res {
		out.Items = append(out.Items, wireUploadNeed{Path: r.Path, SHA256: hashStr(r.SHA256), Need: r.Need})
	}
	return http.StatusOK, out, nil
}

type wireUploadNeed struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
	Need   bool   `json:"need"`
}

type wireUploadCheck struct {
	Items []wireUploadNeed `json:"items"`
}

// uploadContent streams the request body to core. The body is not read by
// the endpoint (route.body is false), so the 32 MiB request cap does not
// apply; core.MaxUploadSize does.
func (rc *reqCtx) uploadContent() (int, any, error) {
	// The segment is named {upload} because GET and DELETE share the path
	// with an upload id there; on PUT it is the content's sha256.
	raw := rc.r.PathValue("upload")
	if !strings.HasPrefix(raw, "sha256:") {
		raw = "sha256:" + raw
	}
	h, err := parseHash(raw)
	if err != nil {
		return 0, nil, badArg("sha256 in the path: " + err.Error())
	}
	size := rc.r.ContentLength
	if size < 0 {
		return 0, nil, badArg("Content-Length is required")
	}
	if size > core.MaxUploadSize {
		return 0, nil, &core.Error{Code: apierr.TooLarge, Message: "uploads are at most 100 MB in v0.1",
			Details: map[string]any{"limit": int64(core.MaxUploadSize), "actual": size}}
	}
	res, err := rc.s.core.Upload(rc.r.Context(), rc.caller, rc.r.PathValue("draft_id"), h, size, rc.r.Body)
	if err != nil {
		return 0, nil, err
	}
	// 9.2: 201 when the content was staged now, 200 when this draft already
	// had it verified.
	status := http.StatusCreated
	if res.AlreadyStaged {
		status = http.StatusOK
	}
	return status, wireUpload{
		UploadID: res.UploadID,
		SHA256:   hashStr(res.SHA256),
		Size:     res.Size,
		IsText:   res.IsText,
		State:    uploadStateStr(res.State),
	}, nil
}

type wireUpload struct {
	UploadID string `json:"upload_id"`
	SHA256   string `json:"sha256"`
	Size     int64  `json:"size"`
	IsText   bool   `json:"is_text"`
	State    string `json:"state"`
}

// uploadStateStr names uploads.state (migrations: 1 receiving, 2 received,
// 3 verified, 4 attached, 5 void). 0 (unset) is verified: Upload returns
// only after the hash was checked.
func uploadStateStr(s int16) string {
	switch s {
	case 1:
		return "receiving"
	case 2:
		return "received"
	case 3:
		return "verified"
	case 4:
		return "attached"
	case 5:
		return "void"
	}
	return "verified"
}
