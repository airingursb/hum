package verify_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/airingursb/hum/internal/core"
	"github.com/airingursb/hum/internal/store/verify"
)

// After a purge (13.9) the run is clean: purged rows are not part of the
// content population and the tree check accepts versions naming them. An
// object written again for the purged hash (a write that raced the purge)
// is reported as purged_object.
func TestPurgedContent(t *testing.T) {
	e := newEnv(t)
	secret := "api_key = made-up-0123456789\n"
	e.commit(add("/kb/conf.txt", secret), add("/kb/keep.md", "k\n"))
	e.commit(modify("/kb/conf.txt", secret, "api_key = <env>\n"))
	x := h(secret)
	if _, err := e.svc.Purge(e.ctx, e.admin, core.PurgeRequest{Target: core.PurgeTarget{Blob: &x}, Reason: "made-up secret"}); err != nil {
		t.Fatal(err)
	}
	full := verify.Options{Full: true, Checks: []string{verify.CheckContent, verify.CheckAudit, verify.CheckTree}, Versions: -1}
	wantOK(t, e.run(full))

	f := e.objectFile(secret)
	if err := os.MkdirAll(filepath.Dir(f), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f, []byte(secret), 0o644); err != nil {
		t.Fatal(err)
	}
	rep := e.run(full)
	if rep.OK || len(findProblem(rep, verify.CheckContent, verify.ProblemPurgedObject, func(p verify.Problem) bool { return p.Blob == blobText(secret) })) != 1 {
		t.Fatalf("want purged_object: %s", dump(t, rep))
	}
	// Purging again deletes it.
	if _, err := e.svc.Purge(e.ctx, e.admin, core.PurgeRequest{Target: core.PurgeTarget{Blob: &x}, Reason: "again"}); err != nil {
		t.Fatal(err)
	}
	wantOK(t, e.run(full))
}
