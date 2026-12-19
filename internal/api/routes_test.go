package api

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"
)

// specOp is one operation of api/openapi.yaml.
type specOp struct {
	method, path string // path as written in openapi, e.g. /api/v1/drafts/{draft_id}
	ops          []string
	idem         bool // takes the Idempotency-Key header parameter
}

var httpMethods = []string{"get", "put", "post", "delete", "patch", "head", "options", "trace"}

func specOps(t *testing.T) map[string]specOp {
	t.Helper()
	spec := loadSpec(t)
	paths := asMap(spec["paths"])
	if len(paths) == 0 {
		t.Fatal("openapi has no paths")
	}
	out := map[string]specOp{}
	for p, item := range paths {
		im := asMap(item)
		shared, _ := im["parameters"].([]any)
		for _, m := range httpMethods {
			op := asMap(im[m])
			if op == nil {
				continue
			}
			so := specOp{method: strings.ToUpper(m), path: p}
			raw, ok := op["x-hum-ops"].([]any)
			if !ok {
				t.Errorf("%s %s has no x-hum-ops", so.method, p)
			}
			for _, o := range raw {
				so.ops = append(so.ops, fmt.Sprint(o))
			}
			params, _ := op["parameters"].([]any)
			for _, prm := range append(slices.Clone(shared), params...) {
				if asMap(prm)["$ref"] == "#/components/parameters/IdempotencyKey" || asMap(prm)["name"] == "Idempotency-Key" {
					so.idem = true
				}
			}
			out[so.method+" "+p] = so
		}
	}
	return out
}

// serverRoutes lists the routes the server registers, as "METHOD /path",
// with the route for each.
func serverRoutes(s *Server) map[string]route {
	out := map[string]route{
		"GET /healthz": {method: "GET", path: "/healthz"},
		"GET /readyz":  {method: "GET", path: "/readyz"},
	}
	for _, rt := range s.table() {
		out[rt.method+" "+apiPrefix+rt.path] = rt
	}
	return out
}

var pathParam = regexp.MustCompile(`\{[^}/]+\}`)

// TestRoutesMatchOpenAPI guards drift between api/openapi.yaml and the
// router: every operation is served by its own pattern (not the NOT_FOUND
// catch-all), every route is in openapi, and x-hum-ops and Idempotency-Key
// agree with the route table.
func TestRoutesMatchOpenAPI(t *testing.T) {
	ops := specOps(t)
	h := newHarness(t)
	mux, ok := h.srv.routes().(*http.ServeMux)
	if !ok {
		t.Fatalf("routes() is %T, want *http.ServeMux", h.srv.routes())
	}
	pattern := func(method, path string) string {
		_, p := mux.Handler(httptest.NewRequest(method, path, nil))
		return p
	}
	// The catch-alls this test tells apart from real routes.
	catchAll := map[string]bool{pattern("GET", apiPrefix+"/no-such-endpoint"): true, pattern("GET", "/no-such-endpoint"): true}
	if !catchAll[apiPrefix+"/"] || !catchAll["/"] || len(catchAll) != 2 {
		t.Fatalf("catch-all patterns changed: %v", catchAll)
	}
	if p := pattern("PUT", apiPrefix+"/refs"); !catchAll[p] {
		t.Fatalf("a method a path does not take should hit the catch-all, got %q", p)
	}

	routes := serverRoutes(h.srv)
	keys := make([]string, 0, len(ops))
	for k := range ops {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		op := ops[k]
		target := pathParam.ReplaceAllString(op.path, "x1")
		got := pattern(op.method, target)
		if catchAll[got] {
			t.Errorf("%s: openapi operation has no route (request %s %s fell through to %q)", k, op.method, target, got)
			continue
		}
		if got != k {
			t.Errorf("%s: served by pattern %q", k, got)
		}
		rt, ok := routes[k]
		if !ok {
			continue
		}
		var rops []string
		for _, o := range rt.ops {
			rops = append(rops, string(o))
		}
		if !slices.Equal(rops, op.ops) && !(len(rops) == 0 && len(op.ops) == 0) {
			t.Errorf("%s: route checks ops %v, openapi x-hum-ops is %v", k, rops, op.ops)
		}
		if (rt.write != nil) != op.idem {
			t.Errorf("%s: route is a write (needs Idempotency-Key) = %v, openapi lists Idempotency-Key = %v", k, rt.write != nil, op.idem)
		}
	}
	for k := range routes {
		if _, ok := ops[k]; !ok {
			t.Errorf("%s: the server has a route that api/openapi.yaml does not list", k)
		}
	}
	if len(routes) != len(ops) {
		t.Errorf("server has %d routes, openapi %d operations", len(routes), len(ops))
	}
}

// The same holds end to end: a request to every operation answers from its
// handler, never from the catch-all's "no such endpoint".
func TestEveryOperationAnswers(t *testing.T) {
	h, _ := newFeatureHarness(t)
	for k, op := range specOps(t) {
		target := pathParam.ReplaceAllString(op.path, "x1")
		r := h.do(op.method, target, secretAdmin, "routes-"+k, "{}")
		if r.status == 404 && strings.Contains(string(r.body), "no such endpoint") {
			t.Errorf("%s: %d %s", k, r.status, r.body)
		}
	}
}
