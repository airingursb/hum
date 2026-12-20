package backup

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/airingursb/hum/internal/core"
	"github.com/airingursb/hum/internal/store"
	"github.com/airingursb/hum/internal/store/pgtest"
)

// smallWorld is a database with a root key, one repo and three merges.
func smallWorld(t *testing.T, objects core.ObjectStore) *world {
	t.Helper()
	w := newWorld(t, pgtest.New(t), objects)
	issued, err := w.svc.Bootstrap(w.ctx, core.BootstrapRequest{Principal: "user:root", AuthorName: "Root", AuthorEmail: "root@example.com", Name: "root"})
	w.must(err)
	w.root = w.auth(issued.Secret)
	_, err = w.svc.CreateRepo(w.ctx, w.root, core.CreateRepoRequest{Name: "kb"})
	w.must(err)
	w.commit(w.root, put("/kb/a.md", "a\n"))
	w.commit(w.root, modify("/kb/a.md", "a\n", "a2\n"), put("/kb/b.md", "b\n"))
	w.commit(w.root, del("/kb/b.md", "b\n"))
	return w
}

// forge rewrites one table file of an export with edit and then fixes the
// manifest's sha256, size and row count, as someone with write access to
// the bucket can.
func forge(t *testing.T, objects core.ObjectStore, prefix, id, table string, edit func([]map[string]json.RawMessage) []map[string]json.RawMessage) {
	t.Helper()
	ctx := context.Background()
	key := tableKey(prefix, id, table)
	rc, err := objects.Get(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	br := bufio.NewReader(rc)
	hdr, err := br.ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	var rows []map[string]json.RawMessage
	for {
		line, err := br.ReadBytes('\n')
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		var r map[string]json.RawMessage
		if err := json.Unmarshal(line, &r); err != nil {
			t.Fatal(err)
		}
		rows = append(rows, r)
	}
	rc.Close()
	rows = edit(rows)
	var sb strings.Builder
	sb.WriteString(hdr)
	for _, r := range rows {
		b, err := json.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		sb.Write(b)
		sb.WriteByte('\n')
	}
	body := sb.String()
	if err := objects.Put(ctx, key, int64(len(body)), strings.NewReader(body)); err != nil {
		t.Fatal(err)
	}
	var m Manifest
	if err := getJSON(ctx, objects, manifestKey(prefix, id), &m); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(body))
	for i := range m.Tables {
		if m.Tables[i].Table == table {
			m.Tables[i].SHA256 = hex.EncodeToString(sum[:])
			m.Tables[i].Size = int64(len(body))
			m.Tables[i].Rows = int64(len(rows))
		}
	}
	if err := putJSON(ctx, objects, manifestKey(prefix, id), m); err != nil {
		t.Fatal(err)
	}
}

func setField(r map[string]json.RawMessage, k, v string) {
	b, _ := json.Marshal(v)
	r[k] = b
}

// A table file rewritten together with its manifest entry passes the
// sha256 and row checks; the recomputed hash chains must still refuse it
// and leave the target empty.
func TestRestoreRejectsForgedChains(t *testing.T) {
	ctx := context.Background()
	objects, err := store.NewFSStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	src := smallWorld(t, objects)
	cases := []struct {
		name, table, want string
		edit              func([]map[string]json.RawMessage) []map[string]json.RawMessage
	}{
		{"changeset message", "changesets", "content does not match its hash", func(rs []map[string]json.RawMessage) []map[string]json.RawMessage {
			setField(rs[1], "message", "forged message")
			return rs
		}},
		{"changeset author", "changesets", "content does not match its hash", func(rs []map[string]json.RawMessage) []map[string]json.RawMessage {
			setField(rs[0], "author", "user:mallory")
			return rs
		}},
		{"changeset dropped", "changesets", "line main", func(rs []map[string]json.RawMessage) []map[string]json.RawMessage {
			return rs[:len(rs)-1]
		}},
		{"changeset file blob", "changeset_files", "content does not match its hash", func(rs []map[string]json.RawMessage) []map[string]json.RawMessage {
			for _, r := range rs {
				if string(r["new_blob"]) != "null" {
					setField(r, "new_blob", `\x`+strings.Repeat("ab", 32))
					break
				}
			}
			return rs
		}},
		{"audit target", "audit_log", "audit id", func(rs []map[string]json.RawMessage) []map[string]json.RawMessage {
			setField(rs[len(rs)/2], "target", "repo/forged")
			return rs
		}},
		{"audit dropped", "audit_log", "audit chain", func(rs []map[string]json.RawMessage) []map[string]json.RawMessage {
			return append(rs[:1], rs[2:]...)
		}},
	}
	for i, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			prefix := "forged/" + string(rune('a'+i))
			if _, err := Export(ctx, src.db.Pool, objects, prefix, Watermark{}); err != nil {
				t.Fatal(err)
			}
			idx, err := ReadIndex(ctx, objects, prefix)
			if err != nil {
				t.Fatal(err)
			}
			forge(t, objects, prefix, idx.Exports[0].ID, c.table, c.edit)
			dst := newWorld(t, pgtest.New(t), objects)
			err = Restore(ctx, dst.db.Pool, objects, prefix)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("forged %s: want error containing %q, got %v", c.table, c.want, err)
			}
			var n int64
			if err := dst.db.Pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM changesets) + (SELECT count(*) FROM audit_log)`).Scan(&n); err != nil || n != 0 {
				t.Fatalf("failed restore left %d rows (%v)", n, err)
			}
		})
	}
	// The unforged export of the same database restores.
	if _, err := Export(ctx, src.db.Pool, objects, "forged/clean", Watermark{}); err != nil {
		t.Fatal(err)
	}
	if err := Restore(ctx, newWorld(t, pgtest.New(t), objects).db.Pool, objects, "forged/clean"); err != nil {
		t.Fatal(err)
	}
}

// hookStore runs onPut once, before the first table file is written; by
// then Export's snapshot is taken.
type hookStore struct {
	core.ObjectStore
	once  sync.Once
	onPut func()
}

func (h *hookStore) Put(ctx context.Context, key string, size int64, body io.Reader) error {
	if strings.HasSuffix(key, ".jsonl") {
		h.once.Do(h.onPut)
	}
	return h.ObjectStore.Put(ctx, key, size, body)
}

// A second Export while one is running is refused; the lock is released
// when the first one ends.
func TestExportRefusesConcurrentExport(t *testing.T) {
	ctx := context.Background()
	objects, err := store.NewFSStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	src := smallWorld(t, objects)
	started, release := make(chan struct{}), make(chan struct{})
	hs := &hookStore{ObjectStore: objects, onPut: func() { close(started); <-release }}
	done := make(chan error, 1)
	go func() {
		_, err := Export(ctx, src.db.Pool, hs, "bk", Watermark{})
		done <- err
	}()
	<-started
	if _, err := Export(ctx, src.db.Pool, objects, "bk", Watermark{}); !errors.Is(err, ErrExportRunning) {
		close(release)
		<-done
		t.Fatalf("second export while one runs: %v", err)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	idx, err := ReadIndex(ctx, objects, "bk")
	if err != nil || len(idx.Exports) != 1 {
		t.Fatalf("index after the refused export: %+v %v", idx, err)
	}
	// the lock is free again
	if _, err := Export(ctx, src.db.Pool, objects, "bk", idx.Exports[0].Upto); err != nil {
		t.Fatal(err)
	}
	var free bool
	err = pgx.BeginFunc(ctx, src.db.Pool, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock(`+exportLockSQL+`)`, exportLock).Scan(&free); err != nil {
			return err
		}
		return nil
	})
	if err != nil || !free {
		t.Fatalf("export lock still held after Export returned: %v %v", free, err)
	}
}

// A merge that commits while Export is reading is not in that export:
// the restore equals the database as it was when the export's snapshot was
// taken, and the next incremental export carries the merge.
func TestExportSnapshotUnderConcurrentMerge(t *testing.T) {
	ctx := context.Background()
	objects, err := store.NewFSStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	src := newWorld(t, pgtest.New(t), objects)
	s := buildHistory(t, src)
	a := src.auth(s.a)

	before := map[string]string{}
	all := []string{"path_versions", "dir_versions"}
	for _, tb := range tables {
		all = append(all, tb.name)
	}
	for _, tb := range all {
		before[tb] = tableDump(t, src.db.Pool, tb)
	}
	headBefore := lines(t, src.db.Pool)["main"]
	var mergedSeq int64
	hs := &hookStore{ObjectStore: objects, onPut: func() {
		// a new path, a deletion, a new directory, a new audit row
		mergedSeq = src.commit(a, put("/kb/during/export.md", "late\n"), del("/kb/conc/1/f.md", "file 1\n"))
	}}
	w1, err := Export(ctx, src.db.Pool, hs, "bk", Watermark{})
	if err != nil {
		t.Fatal(err)
	}
	if mergedSeq != headBefore+1 {
		t.Fatalf("concurrent merge got main@%d, head was %d", mergedSeq, headBefore)
	}
	if w1.Refs[1] != headBefore {
		t.Fatalf("export watermark main@%d includes the concurrent merge (head before %d)", w1.Refs[1], headBefore)
	}
	dst1 := newWorld(t, pgtest.New(t), objects)
	if err := Restore(ctx, dst1.db.Pool, objects, "bk"); err != nil {
		t.Fatal(err)
	}
	for _, tb := range all {
		if got := tableDump(t, dst1.db.Pool, tb); got != before[tb] {
			t.Errorf("%s: snapshot %s, restored %s", tb, before[tb], got)
		}
	}
	if t.Failed() {
		t.FailNow()
	}

	w2, err := Export(ctx, src.db.Pool, objects, "bk", w1)
	if err != nil {
		t.Fatal(err)
	}
	if w2.Refs[1] != mergedSeq {
		t.Fatalf("incremental watermark main@%d, want %d", w2.Refs[1], mergedSeq)
	}
	dst2 := newWorld(t, pgtest.New(t), objects)
	if err := Restore(ctx, dst2.db.Pool, objects, "bk"); err != nil {
		t.Fatal(err)
	}
	compare(t, src, dst2, s)
}

// Rebuild drops the closed intervals pruned_ranges covers (6.13) and keeps
// the rest; Restore carries the pruned state over.
func TestRebuildAppliesPrunedRanges(t *testing.T) {
	ctx := context.Background()
	objects, err := store.NewFSStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	w := newWorld(t, pgtest.New(t), objects)
	buildHistory(t, w)
	var total int64
	if err := w.db.Pool.QueryRow(ctx, `SELECT count(*) FROM path_versions`).Scan(&total); err != nil {
		t.Fatal(err)
	}
	// Prune one closed interval the way the v0.2 job would: record the
	// range and delete its interval row. /kb/x.md was modified by merge
	// "A", so its first interval is closed.
	tag, err := w.db.Pool.Exec(ctx, `WITH pv AS (
	    SELECT pv.* FROM path_versions pv JOIN paths p USING (path_id)
	     WHERE p.path = '/kb/x.md' AND pv.ref_id = 1 AND pv.to_seq IS NOT NULL ORDER BY pv.from_seq LIMIT 1
	  ), ins AS (
	    INSERT INTO pruned_ranges (ref_id, path_id, from_seq, to_seq, parent_id, name_fold, change_count, first_at, last_at, rule_set_seq, pruned_at)
	    SELECT ref_id, path_id, from_seq, to_seq, parent_id, name_fold, 1, now(), now(), 0, now() FROM pv
	  )
	  DELETE FROM path_versions d USING pv WHERE d.ref_id = pv.ref_id AND d.path_id = pv.path_id AND d.from_seq = pv.from_seq`)
	if err != nil {
		t.Fatal(err)
	}
	if tag.RowsAffected() != 1 {
		t.Fatalf("pruned %d intervals, want 1", tag.RowsAffected())
	}
	want := tableDump(t, w.db.Pool, "path_versions")
	if !strings.HasPrefix(want, strings.TrimSpace(strings.Repeat(" ", 0))+itoa(total-1)+" rows") {
		t.Fatalf("after pruning: %s, had %d rows", want, total)
	}
	wantDirs := tableDump(t, w.db.Pool, "dir_versions")
	if err := pgx.BeginFunc(ctx, w.db.Pool, func(tx pgx.Tx) error { return Rebuild(ctx, tx) }); err != nil {
		t.Fatal(err)
	}
	if got := tableDump(t, w.db.Pool, "path_versions"); got != want {
		t.Fatalf("path_versions: pruned %s, rebuilt %s", want, got)
	}
	if got := tableDump(t, w.db.Pool, "dir_versions"); got != wantDirs {
		t.Fatalf("dir_versions: before %s, rebuilt %s", wantDirs, got)
	}

	if _, err := Export(ctx, w.db.Pool, objects, "bk", Watermark{}); err != nil {
		t.Fatal(err)
	}
	dst := newWorld(t, pgtest.New(t), objects)
	if err := Restore(ctx, dst.db.Pool, objects, "bk"); err != nil {
		t.Fatal(err)
	}
	for _, tb := range []string{"pruned_ranges", "path_versions", "dir_versions"} {
		if a, b := tableDump(t, w.db.Pool, tb), tableDump(t, dst.db.Pool, tb); a != b {
			t.Errorf("%s: source %s, restored %s", tb, a, b)
		}
	}
}

func itoa(n int64) string { return strings.TrimSpace(strings.Replace(jsonNum(n), "\n", "", -1)) }

func jsonNum(n int64) string { b, _ := json.Marshal(n); return string(b) }
