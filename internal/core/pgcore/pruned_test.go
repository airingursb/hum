package pgcore

import (
	"context"
	"io"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
	"github.com/airingursb/hum/internal/merge"
)

// Reads of pruned versions (8.6, #119 4.5, G4, G9). The prune job is another
// change (R5), so these tests make the state it leaves behind by hand: the
// closed path_versions rows of a range are deleted and one pruned_ranges row
// stands for them.

// pruneFixture is /kb/state/a.json written five times (seq[1]..seq[5]) under
// a retention rule merged at ruleSeq, with [seq[2], seq[4]) pruned.
type pruneFixture struct {
	e       *env
	a       core.Caller
	ruleSeq int64
	seq     [6]int64
	id      int64
}

const prunePath = "/kb/state/a.json"

func content(i int) string { return "v" + strconv.Itoa(i) + "\n" }

func newPruneFixture(t *testing.T) *pruneFixture {
	e := newEnv(t)
	e.repo("kb")
	adm, _ := e.key(core.IssueKeyRequest{Paths: []string{"/"}, Ops: []core.Op{core.OpRead, core.OpWrite, core.OpMerge, core.OpAdmin}})
	f := &pruneFixture{e: e, a: e.agent("/kb/")}
	cfg := "retention:\n  - paths: [\"state/**\"]\n    keep_versions: 1\n  - paths: [\"**\"]\n    keep_days: 30\n"
	f.ruleSeq = e.commit(adm, put("/kb/.hum/merge.yaml", cfg)).Seq
	f.seq[1] = e.commit(f.a, put(prunePath, content(1)), put("/kb/state/b.json", "b\n")).Seq
	for i := 2; i <= 5; i++ {
		f.seq[i] = e.commit(f.a, modify(prunePath, h(content(i-1)), content(i))).Seq
	}
	must(t, e.pool.QueryRow(e.ctx, `SELECT path_id FROM paths WHERE path = $1 AND NOT is_dir`, prunePath).Scan(&f.id))
	f.prune(f.seq[2], f.seq[4], 2)
	return f
}

// prune does what the prune job does to the interval table for [from, to).
func (f *pruneFixture) prune(from, to int64, changes int) {
	f.e.t.Helper()
	pruneRange(f.e, f.id, from, to, changes, f.ruleSeq)
}

// pruneRange deletes the main line's closed interval rows of path id in
// [from, to) and writes the pruned_ranges row the prune job would.
func pruneRange(e *env, id, from, to int64, changes int, ruleSeq int64) {
	e.t.Helper()
	tag, err := e.pool.Exec(e.ctx, `DELETE FROM path_versions WHERE ref_id = 1 AND path_id = $1 AND from_seq >= $2 AND from_seq < $3 AND to_seq <= $3`, id, from, to)
	must(e.t, err)
	if int(tag.RowsAffected()) != changes {
		e.t.Fatalf("deleted %d rows, want %d", tag.RowsAffected(), changes)
	}
	_, err = e.pool.Exec(e.ctx, `INSERT INTO pruned_ranges (ref_id, path_id, from_seq, to_seq, parent_id, name_fold, change_count, first_at, last_at, rule_set_seq, pruned_at)
	  SELECT 1, p.path_id, $2, $3, p.parent_id, p.name_fold, $4, $5, $6, $7, $6 FROM paths p WHERE p.path_id = $1`,
		id, from, to, changes, time.Unix(1_700_000_000, 0), time.Unix(1_700_000_600, 0), ruleSeq)
	must(e.t, err)
}

func (f *pruneFixture) v(i int) string { return "main@" + strconv.FormatInt(f.seq[i], 10) }

func TestPrunedReadFiles(t *testing.T) {
	f := newPruneFixture(t)
	e := f.e
	// present
	if r := e.read(f.a, f.v(1), prunePath); !r.Exists || string(r.Content) != content(1) || r.Pruned != nil {
		t.Fatalf("v1 %+v", r)
	}
	if r := e.read(f.a, f.v(4), prunePath); string(r.Content) != content(4) || r.Pruned != nil {
		t.Fatalf("v4 %+v", r)
	}
	// pruned
	for _, i := range []int{2, 3} {
		r := e.read(f.a, f.v(i), prunePath)
		if !r.Exists || r.Pruned == nil || r.Content != nil || r.Blob != (core.Hash{}) {
			t.Fatalf("v%d %+v", i, r)
		}
		d := r.Pruned
		want := core.VersionPrunedDetails{Path: prunePath, Version: f.v(i),
			Pruned:     core.PrunedRange{From: f.v(2), To: f.v(4), Changes: 2, FirstAt: time.Unix(1_700_000_000, 0).UTC(), LastAt: time.Unix(1_700_000_600, 0).UTC()},
			OldestKept: f.v(1),
			Rule:       core.RetentionRuleRef{Repo: "/kb/", Pattern: "state/**", KeepVersions: 1}}
		if *d != want {
			t.Fatalf("v%d details\n got %+v\nwant %+v", i, *d, want)
		}
	}
	// absent: before the file was added
	if r := e.read(f.a, "main@"+strconv.FormatInt(f.ruleSeq, 10), prunePath); r.Exists || r.Pruned != nil {
		t.Fatalf("before add %+v", r)
	}
	// batch: one call, items marked one by one
	res, err := e.svc.ReadFiles(e.ctx, f.a, core.ReadFilesRequest{Version: f.v(3), Files: []core.FileReadSpec{
		{Path: prunePath}, {Path: "/kb/state/b.json"}, {Path: "/kb/state/none.json"}, {Path: prunePath, Lines: []core.LineRange{{From: 1, To: 1}}}}})
	must(t, err)
	if r := res.Files; r[0].Pruned == nil || r[1].Pruned != nil || string(r[1].Content) != "b\n" || r[2].Exists || r[3].Pruned == nil || r[3].Ranges != nil {
		t.Fatalf("batch %+v", r)
	}
}

func TestPrunedListTree(t *testing.T) {
	f := newPruneFixture(t)
	e := f.e
	find := func(es []core.TreeEntry, name string) *core.TreeEntry {
		for i := range es {
			if es[i].Name == name {
				return &es[i]
			}
		}
		return nil
	}
	for _, i := range []int{1, 3} {
		// depth 1 on a line version walks the path index (treepage.go)
		pg, err := e.svc.ListTree(e.ctx, f.a, core.ListTreeRequest{Version: f.v(i), Path: "/kb/state/"})
		must(t, err)
		a := find(pg.Entries, "a.json")
		if a == nil || len(pg.Entries) != 2 {
			t.Fatalf("v%d entries %+v", i, pg.Entries)
		}
		if i == 3 && (!a.Pruned || a.Blob != (core.Hash{}) || a.Size != 0 || a.Type != core.EntryFile || a.Mode != core.ModeFile) {
			t.Fatalf("pruned entry %+v", *a)
		}
		if i == 1 && (a.Pruned || a.Blob != h(content(1))) {
			t.Fatalf("present entry %+v", *a)
		}
		// depth 2 goes through listDir
		pg, err = e.svc.ListTree(e.ctx, f.a, core.ListTreeRequest{Version: f.v(i), Path: "/kb/", Depth: 2})
		must(t, err)
		st := find(pg.Entries, "state")
		if st == nil {
			t.Fatalf("v%d depth 2 %+v", i, pg.Entries)
		}
		if a := find(st.Children, "a.json"); a == nil || a.Pruned != (i == 3) || (i == 3 && a.Blob != (core.Hash{})) {
			t.Fatalf("v%d depth 2 a.json %+v", i, a)
		}
	}
	// absent: before the add neither listing has it
	pg, err := e.svc.ListTree(e.ctx, f.a, core.ListTreeRequest{Version: "main@" + strconv.FormatInt(f.ruleSeq, 10), Path: "/kb/"})
	must(t, err)
	if find(pg.Entries, "state") != nil {
		t.Fatalf("before add %+v", pg.Entries)
	}
	// a draft based on a pruned version lists it in its overlay listing too
	d, err := e.svc.OpenDraft(e.ctx, f.a, core.OpenDraftRequest{Title: "old", Base: f.v(3)})
	must(t, err)
	e.write(f.a, d.Draft.ID, 0, put("/kb/state/c.json", "c\n"))
	pg, err = e.svc.ListTree(e.ctx, f.a, core.ListTreeRequest{Version: "draft/" + d.Draft.ID, Path: "/kb/state/"})
	must(t, err)
	if a := find(pg.Entries, "a.json"); a == nil || !a.Pruned || len(pg.Entries) != 3 {
		t.Fatalf("draft listing %+v", pg.Entries)
	}
}

func TestPrunedHistory(t *testing.T) {
	f := newPruneFixture(t)
	e := f.e
	hist := func(expand bool, limit int, cursor string) core.HistoryPage {
		t.Helper()
		p, err := e.svc.History(e.ctx, f.a, core.HistoryRequest{Path: prunePath, Expand: expand, Page: core.Page{Limit: limit, Cursor: cursor}})
		must(t, err)
		return p
	}
	kinds := func(p core.HistoryPage) string {
		var out []string
		for _, x := range p.Entries {
			if x.Kind == core.HistoryPruned {
				out = append(out, "pruned["+x.Pruned.From+","+x.Pruned.To+")")
			} else {
				out = append(out, strconv.FormatInt(x.Seq, 10))
			}
		}
		return strings.Join(out, " ")
	}
	s := func(i int) string { return strconv.FormatInt(f.seq[i], 10) }
	folded := s(5) + " " + s(4) + " pruned[" + f.v(2) + "," + f.v(4) + ") " + s(1)
	if got := kinds(hist(false, 0, "")); got != folded {
		t.Fatalf("folded %q, want %q", got, folded)
	}
	p := hist(false, 0, "")
	if pr := p.Entries[2].Pruned; pr.Changes != 2 || p.Entries[2].Ref != "main" || p.Entries[2].Seq != 0 {
		t.Fatalf("pruned entry %+v", p.Entries[2])
	}
	if got := kinds(hist(true, 0, "")); got != s(5)+" "+s(4)+" "+s(3)+" "+s(2)+" "+s(1) {
		t.Fatalf("expanded %q", got)
	}
	// pages: the range counts as one entry and is never split
	p1 := hist(false, 3, "")
	if kinds(p1) != s(5)+" "+s(4)+" pruned["+f.v(2)+","+f.v(4)+")" || p1.NextCursor != s(2) {
		t.Fatalf("page 1 %q cursor %q", kinds(p1), p1.NextCursor)
	}
	p2 := hist(false, 3, p1.NextCursor)
	if kinds(p2) != s(1) || p2.NextCursor != "" {
		t.Fatalf("page 2 %q cursor %q", kinds(p2), p2.NextCursor)
	}
	p1 = hist(false, 2, "")
	p2 = hist(false, 2, p1.NextCursor)
	if kinds(p1) != s(5)+" "+s(4) || kinds(p2) != "pruned["+f.v(2)+","+f.v(4)+") "+s(1) || p2.NextCursor != "" {
		t.Fatalf("limit 2: %q / %q (%q)", kinds(p1), kinds(p2), p2.NextCursor)
	}
	// history at a pruned version still shows the whole range
	p, err := e.svc.History(e.ctx, f.a, core.HistoryRequest{Path: prunePath, Version: f.v(3)})
	must(t, err)
	if kinds(p) != "pruned["+f.v(2)+","+f.v(4)+") "+s(1) {
		t.Fatalf("at v3 %q", kinds(p))
	}
}

func TestPrunedDiff(t *testing.T) {
	f := newPruneFixture(t)
	e := f.e
	diff := func(from, to string) []core.DiffEntry {
		t.Helper()
		r, err := e.svc.Diff(e.ctx, f.a, core.DiffRequest{From: from, To: to, Prefix: "/kb/state/"})
		must(t, err)
		return r.Entries
	}
	// pruned to present: the hash of the pruned side comes from the changeset
	d := diff(f.v(3), f.v(5))
	if len(d) != 1 || d[0].Op != core.OpModify || !d[0].Pruned || *d[0].OldBlob != h(content(3)) || *d[0].NewBlob != h(content(5)) || d[0].OldMode != core.ModeFile {
		t.Fatalf("v3..v5 %+v", d)
	}
	// present to present across the range: not marked
	d = diff(f.v(1), f.v(4))
	if len(d) != 1 || d[0].Pruned || *d[0].OldBlob != h(content(1)) {
		t.Fatalf("v1..v4 %+v", d)
	}
	// absent to pruned: an add, marked
	d = diff("main@"+strconv.FormatInt(f.ruleSeq, 10), f.v(2))
	var a *core.DiffEntry
	for i := range d {
		if d[i].Path == prunePath {
			a = &d[i]
		}
	}
	if a == nil || a.Op != core.OpAdd || !a.Pruned || *a.NewBlob != h(content(2)) {
		t.Fatalf("before..v2 %+v", d)
	}
	// both sides in the same range: no change
	if d = diff(f.v(2), f.v(3)); len(d) != 1 || d[0].Op != core.OpModify || !d[0].Pruned {
		t.Fatalf("v2..v3 %+v", d)
	}
}

func TestPrunedDraftWriteAndCopy(t *testing.T) {
	f := newPruneFixture(t)
	e := f.e
	// a draft opened on an explicit old base: writing the pruned path is
	// 410, not an add that would conflict at merge (G4)
	d, err := e.svc.OpenDraft(e.ctx, f.a, core.OpenDraftRequest{Title: "old", Base: f.v(3)})
	must(t, err)
	_, err = e.svc.WriteChanges(e.ctx, f.a, core.WriteChangesRequest{DraftID: d.Draft.ID, Changes: []core.Change{put(prunePath, "new\n")}})
	ce := wantCode(t, err, apierr.VersionPruned)
	det := ce.Details.(*core.VersionPrunedDetails)
	if det.Path != prunePath || det.Pruned.From != f.v(2) || det.OldestKept != f.v(1) || det.Rule.Pattern != "state/**" ||
		len(ce.Next) == 0 || ce.Next[0] != "hum sync "+d.Draft.ID {
		t.Fatalf("write details %+v next %v", det, ce.Next)
	}
	// a file below the pruned file's path still collides with it
	_, err = e.svc.WriteChanges(e.ctx, f.a, core.WriteChangesRequest{DraftID: d.Draft.ID, Changes: []core.Change{put(prunePath+"/x", "x\n")}})
	wantCode(t, err, apierr.FileDirConflict)
	// copy from a pruned version is 410, not NOT_FOUND
	d2 := e.open(f.a, "copy")
	_, err = e.svc.WriteChanges(e.ctx, f.a, core.WriteChangesRequest{DraftID: d2.Draft.ID, Changes: []core.Change{
		{Path: "/kb/restored.json", Op: core.OpAdd, CopyFrom: &core.CopySource{Path: prunePath, Version: f.v(2)}}}})
	ce = wantCode(t, err, apierr.VersionPruned)
	if det := ce.Details.(*core.VersionPrunedDetails); det.Version != f.v(2) || det.Pruned.To != f.v(4) {
		t.Fatalf("copy details %+v", det)
	}
	// copy from a kept version still works
	w := e.write(f.a, d2.Draft.ID, 0, core.Change{Path: "/kb/restored.json", Op: core.OpAdd, CopyFrom: &core.CopySource{Path: prunePath, Version: f.v(1)}})
	if r := e.read(f.a, "draft/"+d2.Draft.ID, "/kb/restored.json"); string(r.Content) != content(1) || w.Rev != 1 {
		t.Fatalf("copy from v1 %+v", r)
	}
	// rebasing an open draft onto a version where its path is pruned
	d3, err := e.svc.OpenDraft(e.ctx, f.a, core.OpenDraftRequest{Title: "rebase", Base: f.v(1)})
	must(t, err)
	e.write(f.a, d3.Draft.ID, 0, modify(prunePath, h(content(1)), "mine\n"))
	_, err = e.svc.Rebase(e.ctx, f.a, core.RebaseRequest{DraftID: d3.Draft.ID, ExpectedRev: 1, To: f.v(3)})
	if ce := wantCode(t, err, apierr.InvalidArgument); !strings.Contains(ce.Message, "pruned") {
		t.Fatalf("rebase onto a pruned version: %s", ce.Message)
	}
}

// D50 (review of #161): when a draft's base has the path pruned, the
// details name the main version the draft is based on, not draft/<id>@rN,
// and are otherwise the details of reading main at that base: the same
// range, oldest kept version and rule. That holds for a write, a copy_from
// whose source is the draft, a read of the draft and of one of its
// revisions.
func TestPrunedDraftBaseVersion(t *testing.T) {
	f := newPruneFixture(t)
	e := f.e
	base := f.v(3)
	main := e.read(f.a, base, prunePath).Pruned
	if main == nil || main.Version != base || main.Pruned.From != f.v(2) || main.Pruned.To != f.v(4) || main.OldestKept != f.v(1) ||
		main.Rule != (core.RetentionRuleRef{Repo: "/kb/", Pattern: "state/**", KeepVersions: 1}) {
		t.Fatalf("main read at the base %+v", main)
	}
	d, err := e.svc.OpenDraft(e.ctx, f.a, core.OpenDraftRequest{Title: "old", Base: base})
	must(t, err)
	check := func(what string, det *core.VersionPrunedDetails) {
		t.Helper()
		if det == nil || *det != *main {
			t.Fatalf("%s details\n got %+v\nwant %+v", what, det, *main)
		}
	}
	// write at r0
	_, err = e.svc.WriteChanges(e.ctx, f.a, core.WriteChangesRequest{DraftID: d.Draft.ID, Changes: []core.Change{put(prunePath, "new\n")}})
	ce := wantCode(t, err, apierr.VersionPruned)
	check("write", ce.Details.(*core.VersionPrunedDetails))
	if want := prunePath + " at " + base + " was pruned by retention"; ce.Message != want || ce.Next[0] != "hum sync "+d.Draft.ID {
		t.Fatalf("write message %q next %v", ce.Message, ce.Next)
	}
	// write at r1, after a revision that did not touch the path
	e.write(f.a, d.Draft.ID, 0, put("/kb/state/c.json", "c\n"))
	_, err = e.svc.WriteChanges(e.ctx, f.a, core.WriteChangesRequest{DraftID: d.Draft.ID, ExpectedRev: 1, Changes: []core.Change{put(prunePath, "new\n")}})
	check("write at r1", wantCode(t, err, apierr.VersionPruned).Details.(*core.VersionPrunedDetails))
	// reads of the draft and of its revision
	check("draft read", e.read(f.a, "draft/"+d.Draft.ID, prunePath).Pruned)
	check("revision read", e.read(f.a, "draft/"+d.Draft.ID+"@r1", prunePath).Pruned)
	res, err := e.svc.ReadFiles(e.ctx, f.a, core.ReadFilesRequest{Version: "draft/" + d.Draft.ID, Files: []core.FileReadSpec{{Path: prunePath}}})
	must(t, err)
	check("batch read", res.Files[0].Pruned)
	// copy_from another draft's view whose base has the source pruned
	d2 := e.open(f.a, "copy")
	_, err = e.svc.WriteChanges(e.ctx, f.a, core.WriteChangesRequest{DraftID: d2.Draft.ID, Changes: []core.Change{
		{Path: "/kb/restored.json", Op: core.OpAdd, CopyFrom: &core.CopySource{Path: prunePath, Version: "draft/" + d.Draft.ID}}}})
	check("copy_from the draft", wantCode(t, err, apierr.VersionPruned).Details.(*core.VersionPrunedDetails))
}

// G9: content a closed draft's revision names, deleted by retention, reads
// as VERSION_PRUNED with only path and version (Q2), never as 503.
func TestReclaimedDraftContent(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	a := e.agent("/kb/")
	d := e.open(a, "tmp")
	e.write(a, d.Draft.ID, 0, put("/kb/x.md", "first draft\n"))
	w := e.write(a, d.Draft.ID, 1, modify("/kb/x.md", h("first draft\n"), "final\n"))
	_, err := e.svc.Merge(e.ctx, a, core.MergeRequest{DraftID: d.Draft.ID, Rev: w.Rev})
	must(t, err)
	gone := h("first draft\n")
	_, err = e.pool.Exec(e.ctx, `UPDATE blobs SET reclaim_after = now(), reclaimed_at = now() WHERE sha256 = $1`, gone[:])
	must(t, err)
	must(t, e.obj.Delete(e.ctx, blobKey(gone, 1, 0)))

	r1 := "draft/" + d.Draft.ID + "@r1"
	r := e.read(a, r1, "/kb/x.md")
	if !r.Exists || r.Pruned == nil || r.Content != nil || r.Pruned.Path != "/kb/x.md" || r.Pruned.Version != r1 ||
		r.Pruned.Pruned != (core.PrunedRange{}) || r.Pruned.OldestKept != "" {
		t.Fatalf("reclaimed read %+v", r)
	}
	if r := e.read(a, "draft/"+d.Draft.ID+"@r2", "/kb/x.md"); string(r.Content) != "final\n" {
		t.Fatalf("r2 %+v", r)
	}
	dd, err := e.svc.DraftDiff(e.ctx, a, core.DraftDiffRequest{DraftID: d.Draft.ID, Rev: 1})
	must(t, err)
	if len(dd.Entries) != 1 || !dd.Entries[0].Pruned {
		t.Fatalf("draft diff %+v", dd.Entries)
	}
	dd, err = e.svc.DraftDiff(e.ctx, a, core.DraftDiffRequest{DraftID: d.Draft.ID, Rev: 2, Against: 1})
	must(t, err)
	if len(dd.Entries) != 1 || !dd.Entries[0].Pruned || *dd.Entries[0].NewBlob != h("final\n") {
		t.Fatalf("draft diff r1..r2 %+v", dd.Entries)
	}
	_, _, err = e.svc.contentOf(e.ctx, e.pool, gone)
	// contentOf alone does not know the path; callers name it (#216).
	if ce := wantCode(t, err, apierr.VersionPruned); ce.Details != nil {
		t.Fatalf("contentOf details %+v", ce.Details)
	}
	wantPrunedAt(t, reclaimedAt(err, "/kb/x.md", r1), "/kb/x.md", r1)
	d2 := e.open(a, "copy")
	_, err = e.svc.WriteChanges(e.ctx, a, core.WriteChangesRequest{DraftID: d2.Draft.ID, Changes: []core.Change{
		{Path: "/kb/y.md", Op: core.OpAdd, CopyFrom: &core.CopySource{Path: "/kb/x.md", Version: r1}}}})
	ce := wantCode(t, err, apierr.VersionPruned)
	if det := ce.Details.(*core.VersionPrunedDetails); det.Version != r1 || det.OldestKept != "" || ce.Next[0] != "hum draft show "+d.Draft.ID {
		t.Fatalf("copy %+v %v", det, ce.Next)
	}
}

func TestRetentionCountsPruned(t *testing.T) {
	f := newPruneFixture(t)
	e := f.e
	info, err := e.svc.Retention(e.ctx, f.a, prunePath, "")
	must(t, err)
	if info.Keep != "limited" || info.Rule.Pattern != "state/**" || info.PrunedRanges != 1 || info.PrunedChanges != 2 || info.OldestKept != f.v(1) {
		t.Fatalf("retention %+v", info)
	}
	// a second range adds up; oldest_kept moves with the interval rows
	f.prune(f.seq[1], f.seq[2], 1)
	info, err = e.svc.Retention(e.ctx, f.a, prunePath, "")
	must(t, err)
	if info.PrunedRanges != 2 || info.PrunedChanges != 3 || info.OldestKept != f.v(4) {
		t.Fatalf("retention after second prune %+v", info)
	}
	// the 410 details agree with GET /retention on oldest_kept
	if r := e.read(f.a, f.v(1), prunePath); r.Pruned == nil || r.Pruned.OldestKept != info.OldestKept {
		t.Fatalf("read v1 %+v", r)
	}
	// a path with nothing pruned
	info, err = e.svc.Retention(e.ctx, f.a, "/kb/state/b.json", "")
	must(t, err)
	if info.PrunedRanges != 0 || info.PrunedChanges != 0 || info.OldestKept != f.v(1) {
		t.Fatalf("retention b %+v", info)
	}
}

// GET /retention, the 410 details and the prune job all go through
// merge.RetentionMatcher (D42): lowest Ord wins whatever the slice order,
// and a trailing ** needs at least one segment.
func TestRetentionMatcherAgreement(t *testing.T) {
	rules := []core.RetentionRule{
		{Ord: 3, Pattern: "**", KeepDays: 30},
		{Ord: 1, Pattern: "state/**", KeepVersions: 1},
		{Ord: 2, Pattern: "state/*/owners.json", KeepVersions: 5},
		{Ord: 0, Pattern: "logs/*.log", KeepVersions: 2},
	}
	reversed := append([]core.RetentionRule(nil), rules...)
	for i, j := 0, len(reversed)-1; i < j; i, j = i+1, j-1 {
		reversed[i], reversed[j] = reversed[j], reversed[i]
	}
	cases := []struct {
		path string
		want string // pattern, "" = no rule
	}{
		{"/kb/state/a.json", "state/**"},
		{"/kb/state/x/owners.json", "state/**"}, // ord 1 beats ord 2
		{"/kb/state", "**"},                     // a file named state: state/** needs a segment
		{"/kb/logs/a.log", "logs/*.log"},
		{"/kb/logs/x/a.log", "**"},
		{"/kb/readme.md", "**"},
		{"/other/state/a.json", ""}, // outside the repo
	}
	r := repoRow{id: 1, name: "kb", prefix: "/kb/"}
	for _, set := range [][]core.RetentionRule{rules, reversed} {
		rs := core.RetentionRuleSet{Repo: "/kb/", Rules: set}
		for _, c := range cases {
			got := matchRetention(rs, r, c.path)
			var ref *core.RetentionRule
			if rel, ok := merge.RelPath("/kb/", c.path); ok {
				ref = merge.RetentionMatcher{}.Match(rs, rel)
			}
			pat := func(x *core.RetentionRule) string {
				if x == nil {
					return ""
				}
				return x.Pattern
			}
			if pat(got) != c.want || pat(ref) != c.want {
				t.Errorf("%s: pgcore %q, merge %q, want %q", c.path, pat(got), pat(ref), c.want)
			}
		}
	}
	// and through the service: rules stored by the config merge
	e := newEnv(t)
	e.repo("kb")
	adm, _ := e.key(core.IssueKeyRequest{Paths: []string{"/"}, Ops: []core.Op{core.OpRead, core.OpWrite, core.OpMerge, core.OpAdmin}})
	e.commit(adm, put("/kb/.hum/merge.yaml", "retention:\n  - paths: [\"logs/*.log\"]\n    keep_versions: 2\n  - paths: [\"state/**\"]\n    keep_versions: 1\n  - paths: [\"state/*/owners.json\"]\n    keep_versions: 5\n"))
	for path, want := range map[string]string{"/kb/state/x/owners.json": "state/**", "/kb/state": "", "/kb/logs/a.log": "logs/*.log"} {
		info, err := e.svc.Retention(e.ctx, adm, path, "")
		must(t, err)
		got := ""
		if info.Rule != nil {
			got = info.Rule.Pattern
		}
		if got != want {
			t.Errorf("Retention(%s) = %q, want %q", path, got, want)
		}
	}
}

// reclaimOnGet stands in for the reclaim job (R5) committing between a
// reader's blobMetas and its object read: the first Get of key deletes the
// object and, if mark is set, fills reclaimed_at, then fails as a missing
// object does.
type reclaimOnGet struct {
	*memStore
	e    *env
	key  string
	h    core.Hash
	mark bool
	hits int
}

func (s *reclaimOnGet) Get(ctx context.Context, key string) (io.ReadCloser, error) {
	if key == s.key {
		s.hits++
		_ = s.memStore.Delete(ctx, key)
		if s.mark {
			_, err := s.e.pool.Exec(ctx, `UPDATE blobs SET reclaim_after = NULL, reclaimed_at = now() WHERE sha256 = $1`, s.h[:])
			must(s.e.t, err)
		}
	}
	return s.memStore.Get(ctx, key)
}

// Review of #161: a reader that saw reclaimed_at empty and then finds the
// object gone answers 410 once the reclaim is committed, 503 before.
func TestReclaimedDuringRead(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	a := e.agent("/kb/")
	d := e.open(a, "tmp")
	e.write(a, d.Draft.ID, 0, put("/kb/x.md", "first draft\n"))
	w := e.write(a, d.Draft.ID, 1, modify("/kb/x.md", h("first draft\n"), "final\n"))
	_, err := e.svc.Merge(e.ctx, a, core.MergeRequest{DraftID: d.Draft.ID, Rev: w.Rev})
	must(t, err)
	gone := h("first draft\n")
	key := blobKey(gone, 1, 0)
	r1 := "draft/" + d.Draft.ID + "@r1"
	read := func() (core.ReadFilesResult, error) {
		return e.svc.ReadFiles(e.ctx, a, core.ReadFilesRequest{Version: r1, Files: []core.FileReadSpec{
			{Path: "/kb/x.md"}, {Path: "/kb/x.md", Lines: []core.LineRange{{From: 1, To: 1}}}}})
	}

	// Object gone, reclaimed_at still empty (the job's transaction is open,
	// or its commit failed after the delete): retryable 503.
	st := &reclaimOnGet{memStore: e.obj, e: e, key: key, h: gone}
	e.svc.objects = st
	_, err = read()
	wantCode(t, err, apierr.Unavailable)
	_, _, err = e.svc.contentOf(e.ctx, e.pool, gone)
	wantCode(t, err, apierr.Unavailable)

	// Put the object back; this time the reclaim commits between the
	// metadata read and the object read: 410, marked like reclaimed content.
	must(t, e.obj.Put(e.ctx, key, int64(len("first draft\n")), strings.NewReader("first draft\n")))
	st.mark, st.hits = true, 0
	res, err := read()
	must(t, err)
	if st.hits != 1 {
		t.Fatalf("object reads %d, want 1 (the second item sees reclaimed_at)", st.hits)
	}
	// Both items carry the path's level, the one a live read reports: the
	// first went through the mid-read branch, the second saw reclaimed_at.
	live := e.read(a, "main", "/kb/x.md")
	for i, r := range res.Files {
		if !r.Exists || r.Pruned == nil || r.Content != nil || r.Ranges != nil || r.Blob != (core.Hash{}) ||
			*r.Pruned != *reclaimedDetails("/kb/x.md", res.Version) || r.Level != live.Level {
			t.Fatalf("item %d %+v (live level %d)", i, r, live.Level)
		}
	}
	// contentOf (merge, import) gives the bare 410 too
	_, err = e.pool.Exec(e.ctx, `UPDATE blobs SET reclaimed_at = NULL WHERE sha256 = $1`, gone[:])
	must(t, err)
	must(t, e.obj.Put(e.ctx, key, int64(len("first draft\n")), strings.NewReader("first draft\n")))
	_, _, err = e.svc.contentOf(e.ctx, e.pool, gone)
	wantCode(t, err, apierr.VersionPruned)
}

// countingQ counts the statements a prunedLookup sends.
type countingQ struct {
	q
	n int
}

func (c *countingQ) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	c.n++
	return c.q.Query(ctx, sql, args...)
}

func (c *countingQ) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	c.n++
	return c.q.QueryRow(ctx, sql, args...)
}

// Review of #161: a batch read of many pruned files reads repos, the rule
// set and the oldest kept versions once, with the same details as one read
// per file.
func TestPrunedReadFilesBatch(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	adm, _ := e.key(core.IssueKeyRequest{Paths: []string{"/"}, Ops: []core.Op{core.OpRead, core.OpWrite, core.OpMerge, core.OpAdmin}})
	a := e.agent("/kb/")
	ruleSeq := e.commit(adm, put("/kb/.hum/merge.yaml", "retention:\n  - paths: [\"state/**\"]\n    keep_versions: 1\n  - paths: [\"**\"]\n    keep_days: 30\n")).Seq
	const n = 12
	paths := make([]string, n)
	var first []core.Change
	for i := range paths {
		paths[i] = "/kb/state/f" + strconv.Itoa(i) + ".json"
		if i%2 == 1 {
			paths[i] = "/kb/other/f" + strconv.Itoa(i) + ".json" // the ** rule
		}
		first = append(first, put(paths[i], "1\n"))
	}
	s1 := e.commit(a, first...).Seq
	var second, third []core.Change
	for _, p := range paths {
		second = append(second, modify(p, h("1\n"), "2\n"))
		third = append(third, modify(p, h("2\n"), "3\n"))
	}
	s2 := e.commit(a, second...).Seq
	s3 := e.commit(a, third...).Seq
	ids, err := e.svc.pathIDsOf(e.ctx, e.pool, paths)
	must(t, err)
	for _, p := range paths {
		pruneRange(e, ids[p], s1, s2, 1, ruleSeq)
	}
	v := "main@" + strconv.FormatInt(s1, 10)
	specs := make([]core.FileReadSpec, 0, n+1)
	for _, p := range paths {
		specs = append(specs, core.FileReadSpec{Path: p})
	}
	specs = append(specs, core.FileReadSpec{Path: paths[0]}) // a repeat
	res, err := e.svc.ReadFiles(e.ctx, a, core.ReadFilesRequest{Version: v, Files: specs})
	must(t, err)
	if len(res.Files) != n+1 {
		t.Fatalf("files %d", len(res.Files))
	}
	for i, r := range res.Files {
		p := specs[i].Path
		one := e.read(a, v, p) // one file per call: the unbatched path
		want := core.VersionPrunedDetails{Path: p, Version: v,
			Pruned:     core.PrunedRange{From: v, To: "main@" + strconv.FormatInt(s2, 10), Changes: 1, FirstAt: time.Unix(1_700_000_000, 0).UTC(), LastAt: time.Unix(1_700_000_600, 0).UTC()},
			OldestKept: "main@" + strconv.FormatInt(s2, 10),
			Rule:       core.RetentionRuleRef{Repo: "/kb/", Pattern: "state/**", KeepVersions: 1}}
		if strings.HasPrefix(p, "/kb/other/") {
			want.Rule = core.RetentionRuleRef{Repo: "/kb/", Pattern: "**", KeepDays: 30}
		}
		if !r.Exists || r.Pruned == nil || *r.Pruned != want || one.Pruned == nil || *one.Pruned != want {
			t.Fatalf("%s batch %+v single %+v want %+v", p, r.Pruned, one.Pruned, want)
		}
	}
	if r := e.read(a, "main@"+strconv.FormatInt(s3, 10), paths[0]); string(r.Content) != "3\n" {
		t.Fatalf("head %+v", r)
	}

	// The lookup itself: one query each for oldest versions, repos and the
	// rule set (two: the set and its rules), whatever the number of files.
	states, err := lineStates(e.ctx, e.pool, 1, s1, idsOf(ids))
	must(t, err)
	cq := &countingQ{q: e.pool}
	l := e.svc.newPrunedLookup(cq)
	must(t, l.prefetchOldest(e.ctx, 1, "main", idsOf(ids)))
	rv := res.Version
	for _, p := range paths {
		if _, err := l.details(e.ctx, rv, p, ids[p], states[ids[p]].pruned); err != nil {
			t.Fatal(err)
		}
	}
	if cq.n != 4 {
		t.Fatalf("lookup sent %d queries for %d files, want 4", cq.n, n)
	}
	// without the prefetch, still one oldest query per path but repos and
	// the rule set once
	cq.n = 0
	l = e.svc.newPrunedLookup(cq)
	for _, p := range paths {
		if _, err := l.details(e.ctx, rv, p, ids[p], states[ids[p]].pruned); err != nil {
			t.Fatal(err)
		}
	}
	if cq.n != n+3 {
		t.Fatalf("lookup without prefetch sent %d queries, want %d", cq.n, n+3)
	}
}

func idsOf(m map[string]int64) []int64 {
	out := make([]int64, 0, len(m))
	for _, id := range m {
		out = append(out, id)
	}
	return out
}
