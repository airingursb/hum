// Package backup is the logical export of hum's change log and the rebuild
// of a database from it (design 16.3, issue #101).
//
// Export writes the tables a rebuild needs as JSON Lines objects into object
// storage, incrementally against a Watermark; Restore loads them into an
// empty, migrated database and recomputes the interval tables
// (path_versions, dir_versions) by replaying changeset_files, the same way
// the merge path writes them. Which tables are exported and why is in
// README.md next to this file.
//
// Layout under prefix (object keys, no listing needed):
//
//	<prefix>/index.json                   ordered list of exports (the chain)
//	<prefix>/<export id>/manifest.json    tables, row counts, sha256, watermarks
//	<prefix>/<export id>/<table>.jsonl    header line + one row_to_json per row
//
// One writer at a time: Export reads, extends and rewrites index.json, so
// it holds the session-level advisory lock exportLock on the database for
// its whole run and refuses to start when another export holds it.
package backup

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/airingursb/hum/internal/core"
)

// Format names the on-disk format; bump it when the layout changes.
const Format = "hum-backup-v1"

// Watermark is how far an export got. Every append-only table is exported
// up to it; the next incremental export starts after it. The zero value
// means "nothing exported yet" (a full export).
type Watermark struct {
	// Refs is the highest changeset seq per line (refs.ref_id).
	Refs map[int16]int64 `json:"refs,omitempty"`
	// AuditID is the highest audit_log.id.
	AuditID int64 `json:"audit_id"`
	// PathID is the highest paths.path_id.
	PathID int64 `json:"path_id"`
	// OutboxID is the highest outbox.event_id at export time. The outbox is
	// not exported; Restore starts new event ids after it so event cursors
	// held by clients and webhooks stay valid.
	OutboxID int64 `json:"outbox_id"`
}

// IsZero reports whether w is the empty watermark.
func (w Watermark) IsZero() bool {
	return len(w.Refs) == 0 && w.AuditID == 0 && w.PathID == 0 && w.OutboxID == 0
}

// Equal compares two watermarks (nil and empty Refs are equal).
func (w Watermark) Equal(o Watermark) bool {
	return maps.Equal(w.Refs, o.Refs) && w.AuditID == o.AuditID && w.PathID == o.PathID && w.OutboxID == o.OutboxID
}

func (w Watermark) seqOf(ref int16) int64 { return w.Refs[ref] }

// Table modes.
const (
	// ModeSnapshot tables are dumped whole in every export; Restore uses the
	// newest export's copy.
	ModeSnapshot = "snapshot"
	// ModeAppend tables are append-only; each export carries only rows past
	// the previous watermark and Restore loads every export in the chain.
	ModeAppend = "append"
)

// tableSpec is one exported table.
type tableSpec struct {
	name  string
	mode  string
	order string // ORDER BY, for stable files
}

// tables is every exported table, in restore order. Kept in step with
// README.md; TestTablesCoverSchema fails when a migration adds a table that
// is in neither this list nor skipped.
var tables = []tableSpec{
	{"refs", ModeSnapshot, "ref_id"},
	{"repos", ModeSnapshot, "repo_id"},
	{"paths", ModeAppend, "path_id"},
	{"changesets", ModeAppend, "ref_id, seq"},
	{"changeset_files", ModeAppend, "ref_id, seq, path_id"},
	{"blobs", ModeSnapshot, "sha256, level"},
	{"uploads", ModeSnapshot, "upload_id"},
	{"drafts", ModeSnapshot, "draft_id"},
	{"draft_scopes", ModeSnapshot, "draft_id, prefix"},
	{"draft_files", ModeSnapshot, "draft_id, path_id"},
	{"draft_revisions", ModeSnapshot, "draft_id, rev"},
	{"draft_file_revs", ModeSnapshot, "draft_id, path_id, rev"},
	{"draft_conflicts", ModeSnapshot, "draft_id, path_id"},
	{"access_keys", ModeSnapshot, "key_id"},
	{"idempotency_keys", ModeSnapshot, "scope_hash"},
	{"audit_log", ModeAppend, "id"},
	{"audit_chain_head", ModeSnapshot, "one"},
	{"webhooks", ModeSnapshot, "hook_id"},
	{"merge_rules", ModeSnapshot, "repo_id, ord"},
	{"git_map", ModeSnapshot, "repo_id, git_sha"},
	{"git_commits", ModeSnapshot, "repo_id, git_sha"},
	{"retention_rule_sets", ModeSnapshot, "repo_id, source_seq"},
	{"retention_rules", ModeSnapshot, "repo_id, source_seq, ord"},
	{"pruned_ranges", ModeSnapshot, "ref_id, path_id, from_seq"},
	{"retention_progress", ModeSnapshot, "repo_id"},
	// The prune job's work list goes with its cursor (same snapshot):
	// without it, paths queued but not yet due before the backup would
	// never be pruned after a restore.
	{"retention_queue", ModeSnapshot, "repo_id, path_id"},
	{"bridge_jobs", ModeSnapshot, "job_id"},
	// Confidentiality levels (0004). policy_head goes with the policy sets
	// it versions; reclassify_jobs keeps its cursor so a restored instance
	// resumes the backfill instead of leaving old versions at the old level.
	{"policy_sets", ModeSnapshot, "repo_id, source_seq"},
	{"policy_rules", ModeSnapshot, "repo_id, source_seq, ord"},
	{"policy_head", ModeSnapshot, "one"},
	{"levels_used", ModeSnapshot, "level"},
	{"reclassify_jobs", ModeSnapshot, "job_id"},
	// Green line and verification evidence (0005, 16.3). main-green is
	// protected from retention like a draft base, so it must survive a
	// restore; evidence rows are the record of what was checked.
	{"pointers", ModeSnapshot, "repo_id, name"},
	{"attestations", ModeSnapshot, "attestation_id"},
	// Purge records (0006): with blobs.purged_at they keep purged content
	// refused and reading 410 PURGED after a restore. A backup taken before
	// a purge does not have them; see README.md.
	{"purges", ModeSnapshot, "sha256"},
}

// seedTables hold rows the migrations insert (0001: main, the root path,
// the audit chain head; 0004: the policy head). Restore accepts a target
// with only those rows and replaces them with the exported ones.
var seedTables = []string{"refs", "paths", "audit_chain_head", "policy_head"}

// skipped tables are deliberately not exported (see README.md).
var skipped = map[string]string{
	"path_versions": "recomputed from changeset_files",
	"dir_versions":  "recomputed from changeset_files",
	"export_trees":  "exporter cache, rewritten by the next git export",
	"outbox":        "events are transient (30 days); ids continue after the watermark",
	"leases":        "runtime locks of live instances",
}

// Header is the first line of every table file, so a file describes itself.
type Header struct {
	Format        string    `json:"format"`
	Table         string    `json:"table"`
	Mode          string    `json:"mode"`
	SchemaVersion int64     `json:"schema_version"`
	ExportedAt    time.Time `json:"exported_at"`
	Columns       []string  `json:"columns"`
}

// TableFile describes one table file in a manifest.
type TableFile struct {
	Table  string `json:"table"`
	Mode   string `json:"mode"`
	Key    string `json:"key"`
	Rows   int64  `json:"rows"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

// Manifest describes one export.
type Manifest struct {
	Format        string      `json:"format"`
	ID            string      `json:"id"`
	SchemaVersion int64       `json:"schema_version"`
	ExportedAt    time.Time   `json:"exported_at"`
	Full          bool        `json:"full"`
	Since         Watermark   `json:"since"`
	Upto          Watermark   `json:"upto"`
	Tables        []TableFile `json:"tables"`
}

// IndexEntry is one export in index.json.
type IndexEntry struct {
	ID         string    `json:"id"`
	Full       bool      `json:"full"`
	ExportedAt time.Time `json:"exported_at"`
	Since      Watermark `json:"since"`
	Upto       Watermark `json:"upto"`
}

// Index is index.json.
type Index struct {
	Format  string       `json:"format"`
	Exports []IndexEntry `json:"exports"`
}

// exportLock is the first key of the session-level advisory lock Export
// holds while it runs: pg_try_advisory_lock(exportLock,
// hashtext(current_schema())). The constant is "hbak" in ASCII; the second
// key scopes the lock to the schema hum's tables live in, so two hum
// databases sharing one PostgreSQL database (the tests do) do not block
// each other. The two-int4 key space does not overlap the bigint keys used
// elsewhere ("humoutbx", "humbrjob", goose's). The lock is taken on a
// connection of its own, separate from the export's snapshot transaction,
// and goes away with that session if the exporter dies.
const exportLock int32 = 0x6862616b

// exportLockSQL is the lock key as SQL arguments: $1 is exportLock.
const exportLockSQL = `$1::int4, hashtext(current_schema())`

// ErrExportRunning: another Export holds exportLock on this database.
var ErrExportRunning = errors.New("backup: another export is running against this database")

// ErrNotContiguous: an incremental export's since is not the last
// export's watermark, so rows in between would be missing.
var ErrNotContiguous = errors.New("backup: since does not continue the last export in the index")

func indexKey(prefix string) string            { return prefix + "/index.json" }
func manifestKey(prefix, id string) string     { return prefix + "/" + id + "/manifest.json" }
func tableKey(prefix, id, table string) string { return prefix + "/" + id + "/" + table + ".jsonl" }

func checkPrefix(prefix string) error {
	if prefix == "" || strings.HasPrefix(prefix, "/") || strings.HasSuffix(prefix, "/") || strings.Contains(prefix, "..") {
		return fmt.Errorf("backup: prefix %q must be a relative path without leading or trailing slash", prefix)
	}
	return nil
}

// ReadIndex reads <prefix>/index.json; a missing index is an empty one.
func ReadIndex(ctx context.Context, objects core.ObjectStore, prefix string) (Index, error) {
	idx := Index{Format: Format}
	if err := checkPrefix(prefix); err != nil {
		return idx, err
	}
	ok, err := objects.Exists(ctx, indexKey(prefix))
	if err != nil {
		return idx, fmt.Errorf("backup: read index: %w", err)
	}
	if !ok {
		return idx, nil
	}
	if err := getJSON(ctx, objects, indexKey(prefix), &idx); err != nil {
		return idx, err
	}
	if idx.Format != Format {
		return idx, fmt.Errorf("backup: index format %q, want %q", idx.Format, Format)
	}
	return idx, nil
}

func getJSON(ctx context.Context, objects core.ObjectStore, key string, v any) error {
	rc, err := objects.Get(ctx, key)
	if err != nil {
		return fmt.Errorf("backup: get %s: %w", key, err)
	}
	defer rc.Close()
	if err := json.NewDecoder(rc).Decode(v); err != nil {
		return fmt.Errorf("backup: decode %s: %w", key, err)
	}
	return nil
}

func putJSON(ctx context.Context, objects core.ObjectStore, key string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	if err := objects.Put(ctx, key, int64(len(b)), bytes.NewReader(b)); err != nil {
		return fmt.Errorf("backup: put %s: %w", key, err)
	}
	return nil
}

// schemaVersion is the goose version of the database.
func schemaVersion(ctx context.Context, tx pgx.Tx) (int64, error) {
	var v int64
	err := tx.QueryRow(ctx, `SELECT COALESCE(max(version_id), 0) FROM goose_db_version WHERE is_applied`).Scan(&v)
	if err != nil {
		return 0, fmt.Errorf("backup: read schema version: %w", err)
	}
	return v, nil
}

// columns lists a table's columns in definition order (the order
// row_to_json and json_populate_recordset use).
func columns(ctx context.Context, tx pgx.Tx, table string) ([]string, error) {
	rows, err := tx.Query(ctx, `SELECT a.attname FROM pg_attribute a
	  WHERE a.attrelid = $1::regclass AND a.attnum > 0 AND NOT a.attisdropped ORDER BY a.attnum`, table)
	if err != nil {
		return nil, fmt.Errorf("backup: columns of %s: %w", table, err)
	}
	cols, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("backup: columns of %s: %w", table, err)
	}
	return cols, nil
}

// Export writes one export of the database behind pool into objects under
// prefix and returns its watermark, to be passed as since next time.
//
// A zero since writes a full export and starts a new chain in the index.
// A non-zero since must equal the watermark of the last export in the index
// (ErrNotContiguous otherwise); only rows past it are written for the
// append-only tables, the rest are dumped whole. Everything is read in one
// REPEATABLE READ snapshot, so the files agree with each other.
func Export(ctx context.Context, pool *pgxpool.Pool, objects core.ObjectStore, prefix string, since Watermark) (Watermark, error) {
	unlock, err := lockExport(ctx, pool)
	if err != nil {
		return Watermark{}, err
	}
	defer unlock()
	idx, err := ReadIndex(ctx, objects, prefix)
	if err != nil {
		return Watermark{}, err
	}
	full := since.IsZero()
	if !full {
		if len(idx.Exports) == 0 || !idx.Exports[len(idx.Exports)-1].Upto.Equal(since) {
			return Watermark{}, ErrNotContiguous
		}
	}
	tx, err := pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return Watermark{}, fmt.Errorf("backup: begin: %w", err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()

	ver, err := schemaVersion(ctx, tx)
	if err != nil {
		return Watermark{}, err
	}
	upto, err := currentWatermark(ctx, tx)
	if err != nil {
		return Watermark{}, err
	}
	now := time.Now().UTC()
	id := fmt.Sprintf("%06d-%s", len(idx.Exports)+1, now.Format("20060102T150405.000000Z"))
	m := Manifest{Format: Format, ID: id, SchemaVersion: ver, ExportedAt: now, Full: full, Since: since, Upto: upto}
	for _, t := range tables {
		tf, err := exportTable(ctx, tx, objects, prefix, id, t, ver, now, since)
		if err != nil {
			return Watermark{}, err
		}
		m.Tables = append(m.Tables, tf)
	}
	if err := putJSON(ctx, objects, manifestKey(prefix, id), m); err != nil {
		return Watermark{}, err
	}
	// The index is written last: an export that failed half way is never
	// part of the chain.
	idx.Format = Format
	idx.Exports = append(idx.Exports, IndexEntry{ID: id, Full: full, ExportedAt: now, Since: since, Upto: upto})
	if err := putJSON(ctx, objects, indexKey(prefix), idx); err != nil {
		return Watermark{}, err
	}
	return upto, nil
}

// lockExport takes exportLock on a dedicated pool connection and returns
// the function that releases it; ErrExportRunning when someone else has it.
func lockExport(ctx context.Context, pool *pgxpool.Pool) (func(), error) {
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return nil, fmt.Errorf("backup: acquire lock connection: %w", err)
	}
	var ok bool
	if err := conn.QueryRow(ctx, `SELECT pg_try_advisory_lock(`+exportLockSQL+`)`, exportLock).Scan(&ok); err != nil {
		conn.Release()
		return nil, fmt.Errorf("backup: take export lock: %w", err)
	}
	if !ok {
		conn.Release()
		return nil, ErrExportRunning
	}
	return func() {
		uctx := context.WithoutCancel(ctx)
		if _, err := conn.Exec(uctx, `SELECT pg_advisory_unlock(`+exportLockSQL+`)`, exportLock); err != nil {
			// Closing the session drops the lock; the pool discards the
			// closed connection.
			_ = conn.Conn().Close(uctx)
		}
		conn.Release()
	}, nil
}

func currentWatermark(ctx context.Context, tx pgx.Tx) (Watermark, error) {
	w := Watermark{Refs: map[int16]int64{}}
	rows, err := tx.Query(ctx, `SELECT ref_id, max(seq) FROM changesets GROUP BY ref_id`)
	if err != nil {
		return w, fmt.Errorf("backup: watermark: %w", err)
	}
	for rows.Next() {
		var r int16
		var s int64
		if err := rows.Scan(&r, &s); err != nil {
			rows.Close()
			return w, fmt.Errorf("backup: watermark: %w", err)
		}
		w.Refs[r] = s
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return w, fmt.Errorf("backup: watermark: %w", err)
	}
	err = tx.QueryRow(ctx, `SELECT (SELECT COALESCE(max(id), 0) FROM audit_log), (SELECT COALESCE(max(path_id), 0) FROM paths),
	    (SELECT COALESCE(max(event_id), 0) FROM outbox)`).Scan(&w.AuditID, &w.PathID, &w.OutboxID)
	if err != nil {
		return w, fmt.Errorf("backup: watermark: %w", err)
	}
	if len(w.Refs) == 0 {
		w.Refs = nil
	}
	return w, nil
}

// refBounds turns a watermark into two parallel arrays for unnest.
func refBounds(w Watermark) ([]int16, []int64) {
	ids := slices.Sorted(maps.Keys(w.Refs))
	seqs := make([]int64, len(ids))
	for i, r := range ids {
		seqs[i] = w.Refs[r]
	}
	return ids, seqs
}

// selectFor returns the query producing one JSON text per exported row.
func selectFor(t tableSpec, since Watermark) (string, []any) {
	base := `SELECT row_to_json(t)::text FROM ` + t.name + ` t`
	if t.mode == ModeSnapshot || since.IsZero() {
		return base + ` ORDER BY ` + t.order, nil
	}
	ids, seqs := refBounds(since)
	afterSeq := `t.seq > COALESCE((SELECT w.s FROM unnest($1::smallint[], $2::bigint[]) AS w(r, s) WHERE w.r = t.ref_id), 0)`
	switch t.name {
	case "changesets", "changeset_files":
		return base + ` WHERE ` + afterSeq + ` ORDER BY ` + t.order, []any{ids, seqs}
	case "audit_log":
		return base + ` WHERE t.id > $1 ORDER BY ` + t.order, []any{since.AuditID}
	case "paths":
		// paths rows are inserted outside the merge transaction, so a row
		// with a lower id can commit after the previous export. Besides
		// every row past the watermark, take every path (and its parent
		// directories) used by a new changeset or by any draft; Restore
		// ignores the duplicates.
		q := `WITH RECURSIVE need AS (
		    SELECT path_id FROM paths WHERE path_id > $3
		    UNION SELECT cf.path_id FROM changeset_files cf
		      WHERE cf.seq > COALESCE((SELECT w.s FROM unnest($1::smallint[], $2::bigint[]) AS w(r, s) WHERE w.r = cf.ref_id), 0)
		    UNION SELECT path_id FROM draft_files
		    UNION SELECT path_id FROM draft_file_revs
		    UNION SELECT path_id FROM draft_conflicts
		    UNION SELECT path_id FROM pruned_ranges
		  ), anc AS (
		    SELECT p.path_id, p.parent_id FROM paths p JOIN need USING (path_id)
		    UNION SELECT p.path_id, p.parent_id FROM paths p JOIN anc ON p.path_id = anc.parent_id
		  )
		  SELECT row_to_json(t)::text FROM paths t WHERE t.path_id IN (SELECT path_id FROM anc) ORDER BY ` + t.order
		return q, []any{ids, seqs, since.PathID}
	}
	return base + ` ORDER BY ` + t.order, nil
}

func exportTable(ctx context.Context, tx pgx.Tx, objects core.ObjectStore, prefix, id string, t tableSpec, ver int64, now time.Time, since Watermark) (TableFile, error) {
	cols, err := columns(ctx, tx, t.name)
	if err != nil {
		return TableFile{}, err
	}
	mode := t.mode
	tf := TableFile{Table: t.name, Mode: mode, Key: tableKey(prefix, id, t.name)}
	f, err := os.CreateTemp("", "humbackup-*.jsonl")
	if err != nil {
		return tf, fmt.Errorf("backup: temp file: %w", err)
	}
	defer func() {
		f.Close()
		os.Remove(f.Name())
	}()
	sum := sha256.New()
	// Buffered: one write per row straight to the file is a syscall per
	// row, which dominated a 200k-file export.
	bw := bufio.NewWriterSize(f, 1<<20)
	w := io.MultiWriter(bw, sum)
	hdr, _ := json.Marshal(Header{Format: Format, Table: t.name, Mode: mode, SchemaVersion: ver, ExportedAt: now, Columns: cols})
	if _, err := w.Write(append(hdr, '\n')); err != nil {
		return tf, fmt.Errorf("backup: write %s: %w", t.name, err)
	}
	q, args := selectFor(t, since)
	rows, err := tx.Query(ctx, q, args...)
	if err != nil {
		return tf, fmt.Errorf("backup: read %s: %w", t.name, err)
	}
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			rows.Close()
			return tf, fmt.Errorf("backup: read %s: %w", t.name, err)
		}
		if strings.ContainsRune(line, '\n') {
			// row_to_json escapes newlines inside strings; a raw one
			// would break the line format.
			rows.Close()
			return tf, fmt.Errorf("backup: %s: row JSON contains a newline", t.name)
		}
		if _, err := io.WriteString(w, line+"\n"); err != nil {
			rows.Close()
			return tf, fmt.Errorf("backup: write %s: %w", t.name, err)
		}
		tf.Rows++
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return tf, fmt.Errorf("backup: read %s: %w", t.name, err)
	}
	if err := bw.Flush(); err != nil {
		return tf, fmt.Errorf("backup: write %s: %w", t.name, err)
	}
	size, err := f.Seek(0, io.SeekCurrent)
	if err != nil {
		return tf, err
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return tf, err
	}
	if err := objects.Put(ctx, tf.Key, size, f); err != nil {
		return tf, fmt.Errorf("backup: put %s: %w", tf.Key, err)
	}
	tf.Size = size
	tf.SHA256 = hex.EncodeToString(sum.Sum(nil))
	return tf, nil
}
