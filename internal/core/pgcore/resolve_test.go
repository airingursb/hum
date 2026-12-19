package pgcore

import (
	"testing"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

// GET /resolve takes 7 to 40 hex characters that are unique in the repo
// (9.x resolveGitCommit), the way people copy a short sha from git log.
func TestResolveGitPrefix(t *testing.T) {
	e := newEnv(t)
	e.importChain()
	c2 := fakeSHA("c2")
	full := shaHex(c2)

	want, err := e.svc.ResolveGit(e.ctx, e.admin, "kb", full)
	must(t, err)
	for _, p := range []string{full[:7], full[:8], full[:23], full} {
		got, err := e.svc.ResolveGit(e.ctx, e.admin, "kb", p)
		must(t, err)
		if got != want {
			t.Fatalf("prefix %s: %+v, want %+v", p, got, want)
		}
	}

	// A second commit sharing the first 8 characters makes 7 and 8 ambiguous;
	// 9 still names one. Same repo, so it is the same git_map row shape.
	twin := c2
	twin[4] ^= 0x01 // differs in the 9th/10th hex character
	_, err = e.pool.Exec(e.ctx, `INSERT INTO git_map (repo_id, git_sha, ref_id, seq, relation)
	  SELECT repo_id, $2, ref_id, seq, relation FROM git_map WHERE git_sha = $1`, c2[:], twin[:])
	must(t, err)
	for _, p := range []string{full[:7], full[:8]} {
		wantCode(t, ignoreRes(e.svc.ResolveGit(e.ctx, e.admin, "kb", p)), apierr.InvalidArgument)
	}
	got, err := e.svc.ResolveGit(e.ctx, e.admin, "kb", full[:10])
	must(t, err)
	if got.GitSHA != c2 {
		t.Fatalf("10 chars resolved to %x", got.GitSHA)
	}

	// Someone who cannot see /kb/ gets not found, not "ambiguous".
	e.repo("ops")
	other := e.agent("/ops/")
	wantCode(t, ignoreRes(e.svc.ResolveGit(e.ctx, other, "kb", full[:7])), apierr.NotFound)

	for _, bad := range []string{full[:6], full + "0", "zzzzzzz", ""} {
		wantCode(t, ignoreRes(e.svc.ResolveGit(e.ctx, e.admin, "kb", bad)), apierr.InvalidArgument)
	}
	wantCode(t, ignoreRes(e.svc.ResolveGit(e.ctx, e.admin, "kb", "0000000")), apierr.NotFound)
}

func ignoreRes(_ core.GitResolution, err error) error { return err }
