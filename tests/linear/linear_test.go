// Package linear is the concurrency test of design 17.1 ⑥ with conflicts
// mixed in: many writers merge into main at once, some on their own files and
// some rewriting the same one-line file. Afterwards it checks that versions
// are contiguous, nothing that was acknowledged is lost, nothing that was
// refused shows up, and that the successful merges of the shared file line up
// in one order consistent with what every version of main contains
// (linearizability of the shared file as a register).
//
// Needs HUM_TEST_PG_DSN like the other PostgreSQL tests; skipped without it.
package linear

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
	"github.com/airingursb/hum/internal/core/pgcore"
	"github.com/airingursb/hum/internal/merge"
	"github.com/airingursb/hum/internal/store"
	"github.com/airingursb/hum/internal/store/pgtest"
)

const (
	writers = 12
	rounds  = 4
	shared  = "/kb/shared.md"
	initial = "base\n"
)

// op is one merge attempt and what came of it.
type op struct {
	writer, round int
	shared        bool   // rewrites the shared file
	path, content string // what it writes
	base          int64  // draft base seq
	seq           int64  // merged seq, when ok
	ok            bool
	code          apierr.Code // when refused
	against       int64       // MERGE_CONFLICT: the main seq it conflicted with
	conflict      core.Conflict
	err           error // anything else

	draftID string // set by prepare
	rev     int
}

func TestConcurrentMergesAreLinearizable(t *testing.T) {
	ctx := context.Background()
	svc, admin := newService(t)
	if _, err := svc.CreateRepo(ctx, admin, core.CreateRepoRequest{Name: "kb"}); err != nil {
		t.Fatal(err)
	}
	seed := mergeOnce(ctx, t, svc, admin, core.Change{Path: shared, Op: core.OpAdd, Content: []byte(initial)})
	if !seed.ok {
		t.Fatalf("seed: %v", seed.err)
	}

	callers := make([]core.Caller, writers)
	for i := range callers {
		callers[i] = agent(t, svc, admin)
	}
	ops := make([][]*op, writers)
	// Round 0 waits for every writer to have its draft written before anyone
	// merges, so the six shared drafts of round 0 share one base: exactly one
	// of them can merge cleanly and the rest must conflict. Later rounds run
	// free.
	var ready sync.WaitGroup
	ready.Add(writers)
	var wg sync.WaitGroup
	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for r := 0; r < rounds; r++ {
				o := &op{writer: w, round: r, shared: (w+r)%2 == 1}
				if o.shared {
					o.path, o.content = shared, fmt.Sprintf("w%02d-r%d\n", w, r)
				} else {
					o.path, o.content = fmt.Sprintf("/kb/own/w%02d/r%d.md", w, r), fmt.Sprintf("own w%02d r%d\n", w, r)
				}
				prepare(ctx, svc, callers[w], o)
				if r == 0 {
					ready.Done()
					ready.Wait()
				}
				if o.err == nil {
					mergeOp(ctx, svc, callers[w], o)
				}
				ops[w] = append(ops[w], o)
			}
		}(w)
	}
	wg.Wait()

	var all, okShared, refused []*op
	for _, list := range ops {
		for _, o := range list {
			all = append(all, o)
			switch {
			case o.err != nil:
				t.Fatalf("w%02d r%d: unexpected error: %v", o.writer, o.round, o.err)
			case o.ok && o.shared:
				okShared = append(okShared, o)
			case !o.ok:
				refused = append(refused, o)
			}
		}
	}
	// Refused merges: conflicts (shared file only) and, rarely, merges that
	// lost the CAS race on every retry (REF_MOVED, either kind of file).
	// Neither was acknowledged: its draft is not merged and its content never
	// shows up (checked for own files here, for the shared file in 3).
	var conflicts, moved []*op
	for _, o := range refused {
		switch {
		case o.code == apierr.MergeConflict && o.shared:
			conflicts = append(conflicts, o)
		case o.code == apierr.RefMoved:
			moved = append(moved, o)
		default:
			t.Fatalf("w%02d r%d refused with %s (shared=%v); only shared-file merges may conflict", o.writer, o.round, o.code, o.shared)
		}
		dr, err := svc.GetDraft(ctx, admin, o.draftID)
		if err != nil || dr.State == core.DraftMerged || dr.MergedSeq != 0 {
			t.Fatalf("w%02d r%d refused (%s) but its draft is merged: state %v merged_seq %d %v", o.writer, o.round, o.code, dr.State, dr.MergedSeq, err)
		}
		if !o.shared {
			if got := readAt(ctx, t, svc, admin, "main", o.path); got.exists {
				t.Fatalf("w%02d r%d refused (%s) but %s is at head", o.writer, o.round, o.code, o.path)
			}
		}
	}
	if len(okShared) == 0 || len(conflicts) == 0 {
		t.Fatalf("want both outcomes on the shared file to test anything: %d merged, %d conflicts", len(okShared), len(conflicts))
	}

	// 1. Versions: every acknowledged merge has its own seq, and together with
	// the seed they are exactly 1..head.
	seqs := map[int64]*op{seed.seq: seed}
	for _, o := range all {
		if !o.ok {
			continue
		}
		if prev, dup := seqs[o.seq]; dup {
			t.Fatalf("seq %d acknowledged twice: w%02d r%d and w%02d r%d", o.seq, prev.writer, prev.round, o.writer, o.round)
		}
		seqs[o.seq] = o
	}
	head := int64(len(seqs))
	for s := int64(1); s <= head; s++ {
		if seqs[s] == nil {
			t.Fatalf("seq %d missing; acknowledged seqs are not 1..%d", s, head)
		}
	}
	if got := readAt(ctx, t, svc, admin, "main", shared); got.version != head {
		t.Fatalf("main head %d, acknowledged merges %d", got.version, head)
	}

	// 2. Nothing acknowledged is lost: every own file is at head with its content.
	for _, o := range all {
		if o.ok && !o.shared {
			if got := readAt(ctx, t, svc, admin, "main", o.path); !got.exists || got.content != o.content {
				t.Fatalf("w%02d r%d: %s at head is %+v, want %q", o.writer, o.round, o.path, got, o.content)
			}
		}
	}

	// 3. The shared file as a register: at every version it holds the content
	// of the last acknowledged shared merge at or before that version. Refused
	// contents therefore never appear.
	sort.Slice(okShared, func(i, j int) bool { return okShared[i].seq < okShared[j].seq })
	want, next := initial, 0
	for v := int64(1); v <= head; v++ {
		for next < len(okShared) && okShared[next].seq <= v {
			want = okShared[next].content
			next++
		}
		got := readAt(ctx, t, svc, admin, "main@"+strconv.FormatInt(v, 10), shared)
		if !got.exists || got.content != want {
			t.Fatalf("main@%d %s = %q, want %q", v, shared, got.content, want)
		}
	}

	// 4. Each acknowledged shared merge acted as if alone: no other
	// acknowledged shared merge landed between its draft base and its seq.
	// Each conflict had a reason: some acknowledged shared merge landed after
	// its base.
	for _, o := range okShared {
		for _, x := range okShared {
			if x != o && x.seq > o.base && x.seq < o.seq {
				t.Fatalf("w%02d r%d merged at %d from base %d over w%02d r%d at %d without a conflict",
					o.writer, o.round, o.seq, o.base, x.writer, x.round, x.seq)
			}
		}
	}
	for _, o := range conflicts {
		if o.conflict.Path != shared || o.conflict.Kind != core.ConflictBothModified || o.against <= o.base {
			t.Fatalf("w%02d r%d: conflict %+v against main@%d from base %d; want both_modified on %s after the base",
				o.writer, o.round, o.conflict, o.against, o.base, shared)
		}
		reason := false
		for _, x := range okShared {
			reason = reason || (x.seq > o.base && x.seq <= o.against)
		}
		if !reason {
			t.Fatalf("w%02d r%d: conflict against main@%d from base %d, but no shared merge landed in between", o.writer, o.round, o.against, o.base)
		}
	}

	// 5. The audit chain still verifies after the burst.
	rep, err := svc.VerifyAudit(ctx, admin, core.VerifyOptions{})
	if err != nil || !rep.OK {
		t.Fatalf("audit verify: %v %+v", err, rep.FirstFailure)
	}
	t.Logf("%d merges: %d own, %d shared merged, %d shared conflicts, %d REF_MOVED after retries",
		len(all), len(all)-len(okShared)-len(refused), len(okShared), len(conflicts), len(moved))
}

// prepare opens a draft on main and writes the op's file.
func prepare(ctx context.Context, svc *pgcore.Service, c core.Caller, o *op) {
	d, err := svc.OpenDraft(ctx, c, core.OpenDraftRequest{Title: fmt.Sprintf("w%02d r%d", o.writer, o.round)})
	if err != nil {
		o.err = fmt.Errorf("open: %w", err)
		return
	}
	o.base = d.Draft.BaseSeq
	ch := core.Change{Path: o.path, Op: core.OpAdd, Content: []byte(o.content)}
	if o.shared {
		r, err := svc.ReadFiles(ctx, c, core.ReadFilesRequest{Version: "main@" + strconv.FormatInt(o.base, 10), Files: []core.FileReadSpec{{Path: shared}}})
		if err != nil {
			o.err = fmt.Errorf("read base: %w", err)
			return
		}
		if len(r.Files) != 1 || !r.Files[0].Exists {
			o.err = fmt.Errorf("read base: %+v", r.Files)
			return
		}
		ch.Op, ch.BaseBlob = core.OpModify, &r.Files[0].Blob
	}
	w, err := svc.WriteChanges(ctx, c, core.WriteChangesRequest{DraftID: d.Draft.ID, Changes: []core.Change{ch}})
	if err != nil {
		o.err = fmt.Errorf("write: %w", err)
		return
	}
	o.draftID, o.rev = d.Draft.ID, w.Rev
}

// mergeTries bounds the REF_MOVED retries. The CLI retries 3 times (D24);
// this test starts many merges at once, so it retries more, with jitter, and
// treats a merge still at REF_MOVED after that as refused, not as an error.
const mergeTries = 8

// mergeOp merges the prepared draft, retrying REF_MOVED, and records a
// conflict's details.
func mergeOp(ctx context.Context, svc *pgcore.Service, c core.Caller, o *op) {
	for try := 0; try < mergeTries; try++ {
		if try > 0 {
			time.Sleep(time.Duration(rand.Intn(20*try)) * time.Millisecond)
		}
		m, err := svc.Merge(ctx, c, core.MergeRequest{DraftID: o.draftID, Rev: o.rev})
		if err == nil {
			if m.Unchanged {
				o.err = errors.New("merge came back unchanged")
				return
			}
			o.ok, o.seq = true, m.Seq
			return
		}
		var ce *core.Error
		if !errors.As(err, &ce) {
			o.err = err
			return
		}
		if ce.Code == apierr.RefMoved {
			o.code = apierr.RefMoved
			continue
		}
		o.code = ce.Code
		if cd, ok := ce.Details.(*core.ConflictDetails); ok && ce.Code == apierr.MergeConflict {
			n, perr := strconv.ParseInt(strings.TrimPrefix(cd.Against, "main@"), 10, 64)
			if perr != nil || len(cd.Conflicts) != 1 {
				o.err = fmt.Errorf("conflict details %+v", cd)
				return
			}
			o.against, o.conflict = n, cd.Conflicts[0]
		}
		return
	}
	// still REF_MOVED: refused, o.code says so
}

func mergeOnce(ctx context.Context, t *testing.T, svc *pgcore.Service, c core.Caller, ch core.Change) *op {
	t.Helper()
	o := &op{path: ch.Path, content: string(ch.Content)}
	d, err := svc.OpenDraft(ctx, c, core.OpenDraftRequest{Title: "seed"})
	if err != nil {
		t.Fatal(err)
	}
	w, err := svc.WriteChanges(ctx, c, core.WriteChangesRequest{DraftID: d.Draft.ID, Changes: []core.Change{ch}})
	if err != nil {
		t.Fatal(err)
	}
	m, err := svc.Merge(ctx, c, core.MergeRequest{DraftID: d.Draft.ID, Rev: w.Rev})
	o.ok, o.seq, o.err = err == nil, m.Seq, err
	return o
}

type fileAt struct {
	version int64
	exists  bool
	content string
}

func readAt(ctx context.Context, t *testing.T, svc *pgcore.Service, c core.Caller, version, path string) fileAt {
	t.Helper()
	r, err := svc.ReadFiles(ctx, c, core.ReadFilesRequest{Version: version, Files: []core.FileReadSpec{{Path: path}}})
	if err != nil || len(r.Files) != 1 {
		t.Fatalf("read %s at %s: %v", path, version, err)
	}
	return fileAt{version: r.Version.Seq, exists: r.Files[0].Exists, content: string(r.Files[0].Content)}
}

func newService(t *testing.T) (*pgcore.Service, core.Caller) {
	t.Helper()
	ctx := context.Background()
	db := pgtest.New(t)
	objects, err := store.NewFSStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	svc, err := pgcore.New(pgcore.Config{Pool: db.Pool, Objects: objects, Merger: merge.Merger{}})
	if err != nil {
		t.Fatal(err)
	}
	issued, err := svc.Bootstrap(ctx, core.BootstrapRequest{Principal: "user:root", AuthorName: "Root", AuthorEmail: "root@example.com", Name: "root"})
	if err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	admin, err := svc.Authenticate(ctx, issued.Secret)
	if err != nil {
		t.Fatal(err)
	}
	return svc, admin
}

func agent(t *testing.T, svc *pgcore.Service, admin core.Caller) core.Caller {
	t.Helper()
	ctx := context.Background()
	k, err := svc.IssueKey(ctx, admin, core.IssueKeyRequest{Name: "writer", Kind: core.KeyService, Paths: []string{"/kb/"},
		Ops: []core.Op{core.OpRead, core.OpWrite, core.OpMerge}})
	if err != nil {
		t.Fatal(err)
	}
	c, err := svc.Authenticate(ctx, k.Secret)
	if err != nil {
		t.Fatal(err)
	}
	return c
}
