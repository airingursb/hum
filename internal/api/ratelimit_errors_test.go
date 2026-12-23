package api

import (
	"fmt"
	"net/http/httptest"
	"slices"
	"sort"
	"strings"
	"testing"
)

// TestRateLimitErrorsInOpenAPI holds x-hum-errors to what the rate limiter
// can answer (9.8, D47): every route it charges lists RATE_LIMITED, every
// route whose cost a write pause stops (write, merge or upload_bytes)
// lists SESSION_PAUSED too, and no other route lists SESSION_PAUSED (a
// free route may still list RATE_LIMITED). New
// write routes come with each contract PR; this keeps them from missing
// the two codes.
func TestRateLimitErrorsInOpenAPI(t *testing.T) {
	spec := loadSpec(t)
	paths := asMap(spec["paths"])
	h := newHarness(t)
	var keys []string
	routes := map[string]route{}
	for _, rt := range h.srv.table() {
		k := rt.method + " " + apiPrefix + rt.path
		keys = append(keys, k)
		routes[k] = rt
	}
	sort.Strings(keys)
	for _, k := range keys {
		rt := routes[k]
		op := asMap(asMap(paths[apiPrefix+rt.path])[strings.ToLower(rt.method)])
		if op == nil {
			continue // TestRoutesMatchOpenAPI reports it
		}
		var errs []string
		raw, _ := op["x-hum-errors"].([]any)
		for _, e := range raw {
			errs = append(errs, fmt.Sprint(e))
		}
		// Route costs read the request only for its body or length; an
		// empty one gives the cost of the smallest request.
		rc := &reqCtx{r: httptest.NewRequest(rt.method, apiPrefix+rt.path, nil)}
		costs := rt.costs(rc)
		limited, paused := len(costs) > 0, writes(costs)
		// A free route may list RATE_LIMITED anyway: openapi says every
		// authenticated request may answer it.
		if limited && !slices.Contains(errs, "RATE_LIMITED") {
			t.Errorf("%s: charged by the rate limiter, but x-hum-errors does not list RATE_LIMITED", k)
		}
		if has := slices.Contains(errs, "SESSION_PAUSED"); has != paused {
			t.Errorf("%s: stopped by a write pause = %v, x-hum-errors lists SESSION_PAUSED = %v", k, paused, has)
		}
	}
}
