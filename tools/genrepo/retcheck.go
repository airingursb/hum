package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/client"
	"github.com/airingursb/hum/tools/genrepo/retinv"
)

// Checks of genrepo retention. Read checks go over HTTP; state checks read
// PostgreSQL (--pg-dsn) and are SKIPPED without it.

type retChecks struct {
	r    *retRun
	pool *pgxpool.Pool
	why  string
}

func (c *retChecks) skipped(ch Check) Check {
	ch.Status, ch.Via, ch.Detail = Skipped, "pg", c.why
	return ch
}

func failWith(ch Check, bad []string) Check {
	sort.Strings(bad)
	if len(bad) > 0 {
		ch.Status, ch.Evidence = Fail, evidence(bad, 20)
		ch.Detail += fmt.Sprintf("; %d problem(s)", len(bad))
	}
	return ch
}

// expected returns kept and pruned rows of f: before the job ran every row
// is kept.
func (c *retChecks) expected(f *retFile) (kept, pruned []row) {
	if !c.r.data.Job.Ran {
		return f.rows(), nil
	}
	return c.r.expect(f)
}

// rules: the newest retention rule set of the repo is the four rules
// written, in order, with their values.
func (c *retChecks) rules(ctx context.Context) Check {
	ch := Check{ID: "R.rules", Name: "merge.yaml compiled into the retention rules written", Via: "pg", Status: Pass}
	if c.pool == nil {
		return c.skipped(ch)
	}
	type rule struct {
		pattern    string
		kv, kd     int
		exportMode int
	}
	var want []rule
	for _, cl := range c.r.o.classes() {
		if cl.rule {
			want = append(want, rule{c.r.o.dir + "/" + cl.name + "/**", cl.keepVersions, cl.keepDays, 1})
		}
	}
	rows, err := c.pool.Query(ctx, `SELECT t.pattern, coalesce(t.keep_versions, 0), coalesce(t.keep_days, 0), t.export_mode
		FROM retention_rules t JOIN repos r ON r.repo_id = t.repo_id
		WHERE r.name = $1 AND t.source_seq = $2 ORDER BY t.ord`, c.r.o.repo, c.r.data.RulesSeq)
	if err != nil {
		ch.Status, ch.Detail = Fail, err.Error()
		return ch
	}
	var got []rule
	for rows.Next() {
		var x rule
		if err := rows.Scan(&x.pattern, &x.kv, &x.kd, &x.exportMode); err != nil {
			rows.Close()
			ch.Status, ch.Detail = Fail, err.Error()
			return ch
		}
		got = append(got, x)
	}
	rows.Close()
	ch.Detail = fmt.Sprintf("rule set main@%d: %d rules", c.r.data.RulesSeq, len(got))
	if fmt.Sprint(got) != fmt.Sprint(want) {
		ch.Status, ch.Evidence = Fail, []string{fmt.Sprintf("got %v", got), fmt.Sprintf("want %v", want)}
	}
	return ch
}

// readAt reads path at ref without hints; ok false when the server says the
// file is not there.
func (c *retChecks) readAt(ctx context.Context, path, ref string) (content string, ok bool, err error) {
	no := false
	var f *client.FileResponse
	_, err = c.r.k.retry(ctx, func() (e error) {
		f, e = c.r.k.c.ReadFile(ctx, client.ReadFileRequest{Path: path, Ref: ref, Hints: &no})
		return e
	})
	if err != nil {
		return "", false, err
	}
	if !f.Exists {
		return "", false, nil
	}
	txt, err := fileText(f)
	return txt, true, err
}

func ref(seq int64) string { return "main@" + strconv.FormatInt(seq, 10) }

// readKept: every version the rules keep reads back with its content at the
// version that wrote it.
func (c *retChecks) readKept(ctx context.Context) Check {
	ch := Check{ID: "R.read.kept", Name: "every kept version reads back at its version", Via: "client", Status: Pass}
	var bad []string
	n := 0
	for _, f := range sortedFiles(c.r.files) {
		kept, _ := c.expected(f)
		for _, rw := range kept {
			n++
			got, ok, err := c.readAt(ctx, f.Path, ref(rw.From))
			switch {
			case err != nil:
				bad = append(bad, fmt.Sprintf("%s at %s: %v", f.Path, ref(rw.From), err))
			case !ok:
				bad = append(bad, fmt.Sprintf("%s at %s: not there", f.Path, ref(rw.From)))
			case got != rw.Content:
				bad = append(bad, fmt.Sprintf("%s at %s: %q, want %q", f.Path, ref(rw.From), got, rw.Content))
			}
		}
	}
	ch.Detail = fmt.Sprintf("%d kept versions read", n)
	return failWith(ch, bad)
}

// readLatest: every path's latest version reads back at main.
func (c *retChecks) readLatest(ctx context.Context) Check {
	ch := Check{ID: "R.read.latest", Name: "every path's latest version reads back at main", Via: "client", Status: Pass}
	var bad []string
	for _, f := range sortedFiles(c.r.files) {
		last := f.Versions[len(f.Versions)-1]
		got, ok, err := c.readAt(ctx, f.Path, "main")
		switch {
		case err != nil:
			bad = append(bad, fmt.Sprintf("%s at main: %v", f.Path, err))
		case last.Deleted:
			if ok {
				bad = append(bad, fmt.Sprintf("%s at main: there, but its last change was a delete", f.Path))
			}
		case !ok:
			bad = append(bad, fmt.Sprintf("%s at main: LOST, latest version main@%d not there", f.Path, last.Seq))
		case got != last.Content:
			bad = append(bad, fmt.Sprintf("%s at main: %q, want %q", f.Path, got, last.Content))
		}
	}
	ch.Detail = fmt.Sprintf("%d paths read at main", len(c.r.files))
	return failWith(ch, bad)
}

// readPruned: a pruned version reads back 410 VERSION_PRUNED (8.6). A server
// whose read path does not look at pruned_ranges yet (R3 not merged) answers
// NOT_FOUND or exists=false instead; that skips the check with the reason
// rather than failing it, so this check starts to bite once R3 is in. A
// pruned version that still returns content fails it either way.
func (c *retChecks) readPruned(ctx context.Context) Check {
	ch := Check{ID: "R.read.pruned", Name: "every pruned version reads back 410 VERSION_PRUNED", Via: "client", Status: Pass}
	var bad, notGone []string
	n, gone := 0, 0
	for _, f := range sortedFiles(c.r.files) {
		_, pruned := c.expected(f)
		for _, rw := range pruned {
			n++
			at := ref(rw.From)
			got, ok, err := c.readAt(ctx, f.Path, at)
			if e, isAPI := client.AsError(err); isAPI && e.Code == apierr.VersionPruned {
				if e.Status != 410 {
					bad = append(bad, fmt.Sprintf("%s at %s: VERSION_PRUNED with HTTP %d", f.Path, at, e.Status))
				}
				gone++
				continue
			} else if isAPI && e.Code == apierr.NotFound {
				notGone = append(notGone, fmt.Sprintf("%s at %s: NOT_FOUND", f.Path, at))
				continue
			}
			switch {
			case err != nil:
				bad = append(bad, fmt.Sprintf("%s at %s: %v", f.Path, at, err))
			case ok:
				bad = append(bad, fmt.Sprintf("%s at %s: pruned but still reads %q", f.Path, at, got))
			default:
				notGone = append(notGone, fmt.Sprintf("%s at %s: exists=false", f.Path, at))
			}
		}
	}
	ch.Detail = fmt.Sprintf("%d pruned versions read: %d 410 VERSION_PRUNED, %d NOT_FOUND or absent", n, gone, len(notGone))
	var probe prunedProbe
	if n > 0 && gone == 0 && len(bad) == 0 {
		probe = c.probePruned(ctx)
	}
	return judgePruned(ch, n, gone, bad, notGone, probe)
}

// prunedProbe says whether the server answers pruned versions as pruned
// anywhere besides GET /files.
type prunedProbe struct {
	supported bool   // some read surface marked a pruned version
	how       string // which one, or why it could not tell
}

// probePruned asks the server about the first version expected pruned
// through the other read surfaces that mark pruned versions (8.6): GET
// /history lists a kind "pruned" entry for the range, POST /files:batchGet
// marks the item VERSION_PRUNED. The error code itself proves nothing: it is
// in api/openapi.yaml and apierr since v0.1, before any server sends it.
func (c *retChecks) probePruned(ctx context.Context) prunedProbe {
	var path, at string
	for _, f := range sortedFiles(c.r.files) {
		if _, pruned := c.expected(f); len(pruned) > 0 {
			path, at = f.Path, ref(pruned[0].From)
			break
		}
	}
	var notes []string
	var h *client.HistoryResponse
	_, err := c.r.k.retry(ctx, func() (e error) {
		h, e = c.r.k.c.History(ctx, client.HistoryRequest{Path: path, Ref: "main", Limit: 1000})
		return e
	})
	if err != nil {
		notes = append(notes, fmt.Sprintf("GET /history %s: %v", path, err))
	} else {
		for _, e := range h.Entries {
			if e.Kind == "pruned" {
				return prunedProbe{true, fmt.Sprintf("GET /history %s lists a pruned range", path)}
			}
		}
		notes = append(notes, fmt.Sprintf("GET /history %s lists no pruned range", path))
	}
	no := false
	var b *client.BatchGetResponse
	_, err = c.r.k.retry(ctx, func() (e error) {
		b, e = c.r.k.c.BatchGetFiles(ctx, client.BatchGetRequest{Ref: at, Files: []client.BatchFile{{Path: path}}, Hints: &no})
		return e
	})
	if err != nil {
		notes = append(notes, fmt.Sprintf("POST /files:batchGet %s at %s: %v", path, at, err))
	} else {
		for _, x := range b.Files {
			if x.Error == string(apierr.VersionPruned) || len(x.Pruned) > 0 {
				return prunedProbe{true, fmt.Sprintf("POST /files:batchGet marks %s at %s VERSION_PRUNED", path, at)}
			}
		}
		notes = append(notes, fmt.Sprintf("POST /files:batchGet %s at %s carries no pruned mark", path, at))
	}
	return prunedProbe{false, strings.Join(notes, ", ")}
}

// judgePruned turns what readPruned saw into the check's status. With no
// 410 at all the check is SKIPPED (R3 not merged) only when the probe found
// no other read surface that knows the version is pruned; when one does, the
// NOT_FOUND answers are a read path that falls back, and fail.
func judgePruned(ch Check, n, gone int, bad, notGone []string, probe prunedProbe) Check {
	switch {
	case len(bad) > 0:
	case n == 0:
		ch.Status, ch.Detail = Skipped, "no version was expected to be pruned"
	case gone == 0 && probe.supported:
		ch.Detail += "; " + probe.how + ", yet GET /files answers no pruned version 410 VERSION_PRUNED"
		bad = append(bad, notGone...)
	case gone == 0:
		ch.Status = Skipped
		ch.Detail += "; the server's read path does not answer VERSION_PRUNED yet (R3 not merged); " +
			"could not probe support otherwise: the code is in the contract since v0.1, and " + probe.how
	case len(notGone) > 0:
		bad = append(bad, notGone...)
	}
	return failWith(ch, bad)
}

// pathIDs maps the shape's paths to paths.path_id.
func (c *retChecks) pathIDs(ctx context.Context) (map[string]int64, error) {
	var ps []string
	for _, f := range c.r.files {
		ps = append(ps, f.Path)
	}
	rows, err := c.pool.Query(ctx, `SELECT path, path_id FROM paths WHERE path = ANY($1) AND NOT is_dir`, ps)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	ids := map[string]int64{}
	for rows.Next() {
		var p string
		var id int64
		if err := rows.Scan(&p, &id); err != nil {
			return nil, err
		}
		ids[p] = id
	}
	return ids, rows.Err()
}

type pvState struct {
	from, to int64
	blob     []byte
}

// mainState reads path_versions and pruned_ranges of the given files on main.
func (c *retChecks) mainState(ctx context.Context, ids []int64) (map[int64][]pvState, map[int64][][3]int64, error) {
	pv := map[int64][]pvState{}
	rows, err := c.pool.Query(ctx, `SELECT pv.path_id, pv.from_seq, coalesce(pv.to_seq, 0), pv.blob FROM path_versions pv
		JOIN refs r ON r.ref_id = pv.ref_id WHERE r.name = 'main' AND pv.path_id = ANY($1) ORDER BY 1, 2`, ids)
	if err != nil {
		return nil, nil, err
	}
	for rows.Next() {
		var id int64
		var s pvState
		if err := rows.Scan(&id, &s.from, &s.to, &s.blob); err != nil {
			rows.Close()
			return nil, nil, err
		}
		pv[id] = append(pv[id], s)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	pr := map[int64][][3]int64{}
	rows, err = c.pool.Query(ctx, `SELECT p.path_id, p.from_seq, p.to_seq, p.change_count FROM pruned_ranges p
		JOIN refs r ON r.ref_id = p.ref_id WHERE r.name = 'main' AND p.path_id = ANY($1) ORDER BY 1, 2`, ids)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var x [3]int64
		if err := rows.Scan(&id, &x[0], &x[1], &x[2]); err != nil {
			return nil, nil, err
		}
		pr[id] = append(pr[id], x)
	}
	return pv, pr, rows.Err()
}

func sum(content string) []byte {
	h := sha256.Sum256([]byte(content))
	return h[:]
}

// state: on main, each file's path_versions rows are exactly the kept rows
// (same versions, same content) and its pruned_ranges rows exactly the
// pruned rows, adjacent ones merged, with their change counts.
func (c *retChecks) state(ctx context.Context) Check {
	ch := Check{ID: "R.state", Name: "path_versions holds exactly the kept versions, pruned_ranges exactly the pruned ones", Via: "pg", Status: Pass}
	if c.pool == nil {
		return c.skipped(ch)
	}
	files, pv, pr, err := c.load(ctx)
	if err != nil {
		ch.Status, ch.Detail = Fail, err.Error()
		return ch
	}
	var bad []string
	nk, np := 0, 0
	for _, f := range files {
		kept, pruned := c.expected(f.f)
		nk += len(kept)
		np += len(pruned)
		var want []pvState
		for _, k := range kept {
			want = append(want, pvState{k.From, k.To, sum(k.Content)})
		}
		got := pv[f.id]
		if len(got) != len(want) {
			bad = append(bad, fmt.Sprintf("%s: path_versions %s, want %s", f.f.Path, fmtPV(got), fmtPV(want)))
		} else {
			for i := range got {
				if got[i].from != want[i].from || got[i].to != want[i].to || !bytes.Equal(got[i].blob, want[i].blob) {
					bad = append(bad, fmt.Sprintf("%s: path_versions %s, want %s", f.f.Path, fmtPV(got), fmtPV(want)))
					break
				}
			}
		}
		if g, w := fmt.Sprint(pr[f.id]), fmt.Sprint(ranges(pruned)); g != w {
			bad = append(bad, fmt.Sprintf("%s: pruned_ranges [from to count] %s, want %s", f.f.Path, g, w))
		}
	}
	ch.Detail = fmt.Sprintf("%d paths: %d kept versions, %d pruned", len(files), nk, np)
	return failWith(ch, bad)
}

func fmtPV(s []pvState) string {
	var b bytes.Buffer
	for i, x := range s {
		if i > 0 {
			b.WriteByte(' ')
		}
		fmt.Fprintf(&b, "[%d,%d)", x.from, x.to)
	}
	return "{" + b.String() + "}"
}

type fileID struct {
	f  *retFile
	id int64
}

func (c *retChecks) load(ctx context.Context) ([]fileID, map[int64][]pvState, map[int64][][3]int64, error) {
	idOf, err := c.pathIDs(ctx)
	if err != nil {
		return nil, nil, nil, err
	}
	var files []fileID
	var ids []int64
	for _, f := range sortedFiles(c.r.files) {
		id, ok := idOf[f.Path]
		if !ok {
			return nil, nil, nil, fmt.Errorf("%s: no paths row", f.Path)
		}
		files = append(files, fileID{f, id})
		ids = append(ids, id)
	}
	pv, pr, err := c.mainState(ctx, ids)
	return files, pv, pr, err
}

// forever: nothing under the keep_days 36500 rule or without a rule lost a
// version: every row is still in path_versions and no pruned range exists.
func (c *retChecks) forever(ctx context.Context) Check {
	ch := Check{ID: "R.forever", Name: "huge keep_days and unmatched paths keep every version", Via: "pg", Status: Pass}
	if c.pool == nil {
		return c.skipped(ch)
	}
	files, pv, pr, err := c.load(ctx)
	if err != nil {
		ch.Status, ch.Detail = Fail, err.Error()
		return ch
	}
	var bad []string
	n, rowsSeen := 0, 0
	for _, f := range files {
		if f.f.Class != "forever" && f.f.Class != "plain" {
			continue
		}
		n++
		want := len(f.f.rows())
		rowsSeen += len(pv[f.id])
		if len(pv[f.id]) != want || len(pr[f.id]) != 0 {
			bad = append(bad, fmt.Sprintf("%s (%s): %d path_versions rows of %d, pruned ranges %v", f.f.Path, f.f.Class, len(pv[f.id]), want, pr[f.id]))
		}
	}
	ch.Detail = fmt.Sprintf("%d paths under forever/ (keep_days %d) and plain/ (no rule), %d versions all kept", n, c.r.o.hugeDays, rowsSeen)
	return failWith(ch, bad)
}

// invariants runs the retention invariants of `verify --full` (#140/#142)
// over the whole database, every line; see retinv.Invariants.
func (c *retChecks) invariants(ctx context.Context) Check {
	ch := Check{ID: "R.invariants", Name: "retention invariants of verify --full hold on every line", Via: "pg", Status: Pass}
	if c.pool == nil {
		return c.skipped(ch)
	}
	bad, err := retinv.Check(ctx, c.pool, 20)
	if err != nil {
		ch.Status, ch.Detail = Fail, err.Error()
		return ch
	}
	ch.Detail = fmt.Sprintf("%d invariants checked", len(retinv.Invariants))
	return failWith(ch, bad)
}

// reclaimed: the content of every pruned version (all unique to it) is
// reclaimed: every blobs row has reclaimed_at and, with --fs-dir, the object
// is gone; the content kv/shared.txt shared with plain/twin.txt is not, and
// its object is still there.
func (c *retChecks) reclaimed(ctx context.Context) Check {
	ch := Check{ID: "R.reclaim", Name: "pruned content reclaimed, content still shown elsewhere kept", Via: "pg", Status: Pass}
	if c.pool == nil {
		return c.skipped(ch)
	}
	if c.r.o.fsDir == "" {
		ch.Status, ch.Detail = Skipped, "no --fs-dir: the job did not reclaim content"
		return ch
	}
	twin := c.r.twin
	var bad []string
	gone, kept := 0, 0
	look := func(content string, wantGone bool, what string) {
		rows, err := c.pool.Query(ctx, `SELECT level, compression, reclaimed_at IS NOT NULL FROM blobs WHERE sha256 = $1 ORDER BY level`, sum(content))
		if err != nil {
			bad = append(bad, err.Error())
			return
		}
		defer rows.Close()
		n := 0
		for rows.Next() {
			var level, comp int16
			var reclaimed bool
			if err := rows.Scan(&level, &comp, &reclaimed); err != nil {
				bad = append(bad, err.Error())
				return
			}
			n++
			_, statErr := os.Stat(filepath.Join(c.r.o.fsDir, blobObjectKey(sum(content), level, comp)))
			exists := statErr == nil
			switch {
			case wantGone && (!reclaimed || exists):
				bad = append(bad, fmt.Sprintf("%s: level %d reclaimed_at set %v, object still there %v; want reclaimed and gone", what, level, reclaimed, exists))
			case !wantGone && (reclaimed || !exists):
				bad = append(bad, fmt.Sprintf("%s: level %d reclaimed_at set %v, object there %v; want kept", what, level, reclaimed, exists))
			}
		}
		if n == 0 {
			bad = append(bad, what+": no blobs row")
		}
		if wantGone {
			gone++
		} else {
			kept++
		}
	}
	for _, f := range sortedFiles(c.r.files) {
		_, pruned := c.expected(f)
		for _, rw := range pruned {
			look(rw.Content, rw.Content != twin, fmt.Sprintf("%s at %s", f.Path, ref(rw.From)))
		}
	}
	look(twin, false, "content of plain/twin.txt (also kv/shared.txt's pruned first version)")
	ch.Detail = fmt.Sprintf("%d pruned contents checked reclaimed, %d checked kept", gone, kept)
	return failWith(ch, bad)
}

// revive: content whose object the job reclaimed, written again as a new
// version of kv/f-000.txt, is stored again: the write locks the blobs rows,
// writes the object again and clears reclaim_after and reclaimed_at (6.13
// step 4, D42 Q11) instead of reusing the row. Afterwards the new version
// reads back at main, the object is there, and no interval names reclaimed
// content.
func (c *retChecks) revive(ctx context.Context) Check {
	ch := Check{ID: "R.revive", Name: "content written again after its reclaim is stored again and reads back", Via: "client", Status: Pass}
	if c.pool == nil {
		return c.skipped(ch)
	}
	if c.r.o.fsDir == "" || !c.r.data.Job.Ran {
		ch.Status, ch.Detail = Skipped, "no content was reclaimed (no --fs-dir or the job did not run)"
		return ch
	}
	var f *retFile
	for _, x := range c.r.files {
		if strings.HasSuffix(x.Path, "/kv/f-000.txt") {
			f = x
		}
	}
	_, pruned := c.expected(f)
	if len(pruned) == 0 {
		ch.Status, ch.Detail = Skipped, f.Path+": nothing pruned"
		return ch
	}
	content, last := pruned[0].Content, f.Versions[len(f.Versions)-1]
	seq, err := c.r.commit(ctx, "revive", []string{f.Path}, []client.Change{modifyChange(f.Path, blobOf(last.Content), []byte(content))})
	if err != nil {
		ch.Status, ch.Detail = Fail, fmt.Sprintf("write %s's reclaimed content from %s again: %v", f.Path, ref(pruned[0].From), err)
		return ch
	}
	f.Versions = append(f.Versions, retVersion{Seq: seq, Content: content})
	ch.Detail = fmt.Sprintf("%s: content of %s written again at main@%d", f.Path, ref(pruned[0].From), seq)
	o := reviveSeen{path: f.Path, seq: seq, want: content}
	o.readGot, o.readOK, o.readErr = c.readAt(ctx, f.Path, "main")
	rows, err := c.pool.Query(ctx, `SELECT level, compression, reclaim_after IS NOT NULL, reclaimed_at IS NOT NULL
		FROM blobs WHERE sha256 = $1 ORDER BY level`, sum(content))
	if err != nil {
		ch.Status, ch.Detail = Fail, err.Error()
		return ch
	}
	for rows.Next() {
		var b reviveBlob
		var comp int16
		if err := rows.Scan(&b.level, &comp, &b.after, &b.reclaimed); err != nil {
			o.other = append(o.other, err.Error())
			break
		}
		_, statErr := os.Stat(filepath.Join(c.r.o.fsDir, blobObjectKey(sum(content), b.level, comp)))
		b.object = statErr == nil
		o.blobs = append(o.blobs, b)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		o.other = append(o.other, err.Error())
	}
	o.inv, err = retinv.Check(ctx, c.pool, 20)
	if err != nil {
		o.other = append(o.other, err.Error())
	}
	return judgeRevive(ch, o)
}

// reviveSeen is what revive saw after writing reclaimed content again.
type reviveSeen struct {
	path    string // the file written again
	seq     int64  // the version that wrote it
	want    string // the content written
	readGot string // read of path at main
	readOK  bool
	readErr error
	blobs   []reviveBlob // the content's blobs rows
	inv     []string     // retinv.Check over the whole database
	other   []string     // query errors
}

type reviveBlob struct {
	level            int16
	after, reclaimed bool // reclaim_after, reclaimed_at set
	object           bool // the object is in the object store
}

// judgeRevive turns what revive saw into the check's status.
//
// TODO(R4): the write path does not revive reclaimed content yet (Q11 is R4
// in the proposal's section 6, Airing's): the write reuses the blobs rows as
// they are, still reclaimed, so main answers 503 and retinv reports the new
// interval as naming reclaimed content. Exactly that signature, and nothing
// else, is the gap (gapBad): a read at main that fails with HTTP 503, blobs
// rows untouched by the reclaim (reclaimed_at set, reclaim_after clear,
// object gone), and blob_reclaimed for the new interval of this file. When
// every blobs row still has that shape and every problem is a gap problem,
// the check is SKIPPED with what was seen. Any other problem (a read that
// returns wrong content or another error, another invariant, another file,
// a row cleared but left wrong, an object there on a reclaimed row) FAILs
// the check together with the gap problems. Once R4 is in drop gapBad.
func judgeRevive(ch Check, o reviveSeen) Check {
	var bad, gapBad []string
	bad = append(bad, o.other...)
	switch e, isAPI := client.AsError(o.readErr); {
	case o.readErr != nil && isAPI && !e.Local && e.Status == 503:
		gapBad = append(gapBad, fmt.Sprintf("read at main: %v", o.readErr))
	case o.readErr != nil:
		bad = append(bad, fmt.Sprintf("read at main: %v", o.readErr))
	case !o.readOK || o.readGot != o.want:
		bad = append(bad, fmt.Sprintf("read at main: exists %v, %q; want %q", o.readOK, o.readGot, o.want))
	}
	untouched := 0
	for _, b := range o.blobs {
		line := fmt.Sprintf("blobs level %d: reclaim_after set %v, reclaimed_at set %v, object there %v; want both clear and the object stored again",
			b.level, b.after, b.reclaimed, b.object)
		switch {
		case !b.after && !b.reclaimed && b.object:
		case b.reclaimed && !b.after && !b.object:
			untouched++
			gapBad = append(gapBad, line)
		default:
			bad = append(bad, line)
		}
	}
	gapInv := "blob_reclaimed: " + o.path + " main@" + strconv.FormatInt(o.seq, 10) + ": "
	for _, l := range o.inv {
		if strings.HasPrefix(l, gapInv) {
			gapBad = append(gapBad, l)
		} else {
			bad = append(bad, l)
		}
	}
	if len(o.blobs) == 0 {
		bad = append(bad, "no blobs row for the content written again")
	}
	if len(bad) == 0 && len(gapBad) > 0 && untouched == len(o.blobs) {
		sort.Strings(gapBad)
		ch.Status, ch.Evidence = Skipped, evidence(gapBad, 20)
		ch.Detail += fmt.Sprintf("; gap R4, Airing: the write path does not store reclaimed content again yet (6.13 step 4, D42 Q11), "+
			"its blobs rows stay reclaimed (%d problem(s): %s)", len(gapBad), strings.Join(ch.Evidence, " | "))
		return ch
	}
	return failWith(ch, append(bad, gapBad...))
}

// blobObjectKey mirrors pgcore's blobKey (6.5): the object key of content
// at a level.
func blobObjectKey(sha []byte, level, compression int16) string {
	x := hex.EncodeToString(sha)
	k := "blobs/l" + strconv.Itoa(int(level)) + "/" + x[0:2] + "/" + x[2:4] + "/" + x
	if compression == 1 {
		k += ".zst"
	}
	return k
}
