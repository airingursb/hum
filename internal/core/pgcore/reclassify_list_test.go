package pgcore

import (
	"slices"
	"strings"
	"testing"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

// GET /admin/reclassifications: admin only, newest first, filtered by
// prefix and state, paged; jobs on prefixes the caller may not read are
// left out (admin does not pass levels, D43 Q4).
func TestListReclassify(t *testing.T) {
	p := newPolicyEnv(t)
	_, err := p.mergePolicyFile(p.a3, vaultAt3+"  - prefix: /kb/secret/\n    classification: restricted\n")
	must(t, err)
	reader := p.leveled(3, core.IssueKeyRequest{Paths: []string{"/kb/"}, Ops: []core.Op{core.OpRead}})
	_, err = p.svc.ListReclassify(p.ctx, reader, core.ListReclassifyRequest{})
	wantCode(t, err, apierr.OpForbidden)

	prefixes := func(pg core.ReclassifyPage) []string {
		var out []string
		for _, j := range pg.Jobs {
			out = append(out, j.Prefix)
		}
		return out
	}
	all, err := p.svc.ListReclassify(p.ctx, p.a3, core.ListReclassifyRequest{})
	must(t, err)
	// newest first by job id; one merge's jobs share created_at
	if got := slices.Sorted(slices.Values(prefixes(all))); !slices.Equal(got, []string{"/kb/.hum/", "/kb/secret/", "/kb/vault/"}) || all.NextCursor != "" {
		t.Fatalf("jobs %v next %q", got, all.NextCursor)
	}
	if !slices.IsSortedFunc(all.Jobs, func(a, b core.ReclassifyJob) int { return strings.Compare(b.JobID, a.JobID) }) {
		t.Fatalf("not newest first: %+v", all.Jobs)
	}
	v := all.Jobs[slices.IndexFunc(all.Jobs, func(j core.ReclassifyJob) bool { return j.Prefix == "/kb/vault/" })]
	if v.From != 1 || v.To != 3 || v.State != core.ReclassifyPending || v.CreatedAt.IsZero() || v.FinishedAt != nil {
		t.Fatalf("vault job %+v", v)
	}
	var got []string
	cursor := ""
	for {
		pg, err := p.svc.ListReclassify(p.ctx, p.a3, core.ListReclassifyRequest{Page: core.Page{Cursor: cursor, Limit: 1}})
		must(t, err)
		got = append(got, prefixes(pg)...)
		if pg.NextCursor == "" {
			break
		}
		cursor = pg.NextCursor
	}
	if !slices.Equal(got, prefixes(all)) {
		t.Fatalf("paged %v", got)
	}
	pg, err := p.svc.ListReclassify(p.ctx, p.a3, core.ListReclassifyRequest{Prefix: "/kb/v"})
	must(t, err)
	if !slices.Equal(prefixes(pg), []string{"/kb/vault/"}) {
		t.Fatalf("prefix filter %v", prefixes(pg))
	}

	p.runJobs(0)
	pg, err = p.svc.ListReclassify(p.ctx, p.a3, core.ListReclassifyRequest{State: core.ReclassifyDone})
	must(t, err)
	if len(pg.Jobs) != 3 {
		t.Fatalf("done jobs %+v", pg.Jobs)
	}
	for _, j := range pg.Jobs {
		// the policy file was archived at 3 by its merge: .hum/ copies nothing
		if j.FinishedAt == nil || (j.Prefix != "/kb/.hum/") != (j.Copied == 1) {
			t.Fatalf("done job %+v", j)
		}
	}
	pg, err = p.svc.ListReclassify(p.ctx, p.a3, core.ListReclassifyRequest{State: core.ReclassifyPending})
	must(t, err)
	if len(pg.Jobs) != 0 {
		t.Fatalf("pending jobs %+v", pg.Jobs)
	}

	// an admin at level 2 does not see the level-3 prefix; .hum/ itself
	// is at the repo's level, only the files in it are higher
	a2 := p.leveled(2, core.IssueKeyRequest{Paths: []string{"/"}, Ops: []core.Op{core.OpRead, core.OpAdmin}})
	pg, err = p.svc.ListReclassify(p.ctx, a2, core.ListReclassifyRequest{})
	must(t, err)
	if got := slices.Sorted(slices.Values(prefixes(pg))); !slices.Equal(got, []string{"/kb/.hum/", "/kb/secret/"}) {
		t.Fatalf("level-2 admin sees %v", got)
	}
	a1 := p.leveled(1, core.IssueKeyRequest{Paths: []string{"/"}, Ops: []core.Op{core.OpRead, core.OpAdmin}})
	pg, err = p.svc.ListReclassify(p.ctx, a1, core.ListReclassifyRequest{Prefix: "/kb/secret/"})
	must(t, err)
	if len(pg.Jobs) != 0 {
		t.Fatalf("level-1 admin sees %v", prefixes(pg))
	}
	// an admin whose paths cover only something below a job's prefix does
	// not see that job (#196): /kb/vault/ is not listed for /kb/vault/inner/
	inner := p.leveled(3, core.IssueKeyRequest{Paths: []string{"/kb/vault/inner/"}, Ops: []core.Op{core.OpRead, core.OpAdmin}})
	pg, err = p.svc.ListReclassify(p.ctx, inner, core.ListReclassifyRequest{})
	must(t, err)
	if len(pg.Jobs) != 0 {
		t.Fatalf("admin on /kb/vault/inner/ sees %v", prefixes(pg))
	}
	_, err = p.svc.ListReclassify(p.ctx, p.a3, core.ListReclassifyRequest{Page: core.Page{Cursor: "nope"}})
	wantCode(t, err, apierr.InvalidArgument)
}
