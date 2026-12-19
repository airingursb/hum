package api

import (
	"net/url"
	"strings"
	"testing"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

// openapi's maxLength counts characters, not bytes: a title of 200 Chinese
// characters (600 bytes) is valid, 201 is not.
func TestTextLimitsCountCharacters(t *testing.T) {
	h := newHarness(t)
	h.core.openDraft = func(c core.Caller, req core.OpenDraftRequest) (core.OpenDraftResult, error) {
		return core.OpenDraftResult{Draft: core.Draft{ID: draftID, Ref: "main", State: core.DraftOpen, Paths: req.Paths}}, nil
	}
	h.core.writeChanges = func(c core.Caller, req core.WriteChangesRequest) (core.WriteChangesResult, error) {
		return core.WriteChangesResult{DraftID: draftID, Rev: 1, State: core.DraftOpen}, nil
	}
	h.core.abandon = func(c core.Caller, id string) (core.Draft, error) {
		return core.Draft{ID: id, Ref: "main", State: core.DraftAbandoned}, nil
	}
	zh := func(n int) string { return strings.Repeat("改", n) } // 3 bytes each

	cases := []struct {
		name   string
		limit  int
		status int // for limit characters
		send   func(s, key string) resp
	}{
		{"draft title", MaxTitleLen, 201, func(s, key string) resp {
			return h.do("POST", "/api/v1/drafts", secretWriter, key, map[string]any{"title": s, "paths": []string{"/hum/"}})
		}},
		{"changes message", MaxMessageLen, 200, func(s, key string) resp {
			return h.do("POST", "/api/v1/drafts/"+draftID+"/changes", secretWriter, key, map[string]any{"expected_rev": 0, "message": s,
				"changes": []map[string]any{{"path": "/hum/a.md", "op": "add", "content_b64": "eA=="}}})
		}},
		{"abandon reason", MaxReasonLen, 200, func(s, key string) resp {
			return h.do("POST", "/api/v1/drafts/"+draftID+"/abandon", secretWriter, key, map[string]any{"reason": s})
		}},
		{"key name", MaxKeyNameLen, 201, func(s, key string) resp {
			return h.do("POST", "/api/v1/keys", secretAdmin, key, map[string]any{"name": s, "kind": "service", "paths": []string{"/hum/"}, "ops": []string{"read"}})
		}},
		{"revoke reason", MaxReasonLen, 200, func(s, key string) resp {
			return h.do("DELETE", "/api/v1/keys/k_01JFR3ZB8W1V2Q6X7Y8Z9A0B9Z?reason="+url.QueryEscape(s), secretAdmin, key, nil)
		}},
	}
	for _, c := range cases {
		if r := c.send(zh(c.limit), c.name+"-ok"); r.status != c.status {
			t.Errorf("%s: %d characters (%d bytes) gave %d %s", c.name, c.limit, 3*c.limit, r.status, r.body)
		}
		c.send(zh(c.limit+1), c.name+"-long").errObj(t, 400, apierr.InvalidArgument)
		c.send(strings.Repeat("x", c.limit+1), c.name+"-ascii").errObj(t, 400, apierr.InvalidArgument)
	}
}
