package pgcore

import (
	"bytes"
	"sort"
	"testing"

	"github.com/airingursb/hum/internal/core"
)

// 12.12 item 5: a changeset lists the git commits git_map ties to it.
func TestChangesetGitCommits(t *testing.T) {
	e := newEnv(t)
	e.importChain()

	want := func(ref string, seq int64, shas ...core.SHA1) {
		t.Helper()
		sort.Slice(shas, func(i, j int) bool { return bytes.Compare(shas[i][:], shas[j][:]) < 0 })
		cs, err := e.svc.Changeset(e.ctx, e.admin, ref, seq)
		must(t, err)
		if cs.GitCommits == nil || len(cs.GitCommits) != len(shas) {
			t.Fatalf("%s@%d git commits %x, want %x", ref, seq, cs.GitCommits, shas)
		}
		for i := range shas {
			if cs.GitCommits[i] != shas[i] {
				t.Fatalf("%s@%d git commits %x, want %x", ref, seq, cs.GitCommits, shas)
			}
		}
	}
	want("legacy/kb", 2, fakeSHA("c2"))                // relation 1
	want("legacy/kb", 3, fakeSHA("c3"), fakeSHA("s1")) // the merge and the side commit it brought in

	// on main: the commit export generated (3) is listed, a draft preview (4)
	// is not, and a changeset with no row has an empty list
	a := e.agent("/kb/")
	m := e.commit(a, put("/kb/new.md", "n\n"))
	e.commit(a, put("/kb/later.md", "l\n"))
	var repoID int16
	must(t, e.pool.QueryRow(e.ctx, `SELECT repo_id FROM repos WHERE name = 'kb'`).Scan(&repoID))
	_, err := e.pool.Exec(e.ctx, `INSERT INTO git_map (repo_id, git_sha, ref_id, seq, relation) VALUES ($1, $2, 1, $3, 3), ($1, $4, 1, $3, 4)`,
		repoID, shaBytes("export"), m.Seq, shaBytes("preview"))
	must(t, err)
	want("main", m.Seq, fakeSHA("export"))
	want("main", m.Seq+1)
}
