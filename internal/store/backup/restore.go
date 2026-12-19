package backup

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/airingursb/hum/internal/core"
)

// restoreBatch is how many rows go into one INSERT.
const restoreBatch = 1000

// Restore rebuilds a database from the exports under prefix: the last full
// export in the index plus every incremental export after it.
//
// pool must point at an empty database that already ran the migrations of
// the exports' schema version (only the migrations' seed rows may be there;
// they are replaced). Everything runs in one transaction: the tables are loaded,
// policy_head must then hold exactly one row,
// the changeset chain of every line and the audit chain are recomputed
// and checked against refs and audit_chain_head (a bucket writer can forge
// a file and its manifest entry, not the chains), then path_versions and
// dir_versions are recomputed from changeset_files (Rebuild), pruned_ranges are applied, and the identity sequences of paths
// and outbox are moved past the restored ids. On error nothing is written.
func Restore(ctx context.Context, pool *pgxpool.Pool, objects core.ObjectStore, prefix string) error {
	idx, err := ReadIndex(ctx, objects, prefix)
	if err != nil {
		return err
	}
	chain, err := chainOf(idx)
	if err != nil {
		return err
	}
	manifests := make([]Manifest, len(chain))
	for i, e := range chain {
		if err := getJSON(ctx, objects, manifestKey(prefix, e.ID), &manifests[i]); err != nil {
			return err
		}
		m := manifests[i]
		if m.Format != Format || m.ID != e.ID || !m.Upto.Equal(e.Upto) || !m.Since.Equal(e.Since) {
			return fmt.Errorf("backup: manifest %s does not match the index", e.ID)
		}
		if m.SchemaVersion != manifests[0].SchemaVersion {
			return fmt.Errorf("backup: export %s has schema version %d, the chain started at %d; restore the chain before the migration",
				m.ID, m.SchemaVersion, manifests[0].SchemaVersion)
		}
	}
	last := manifests[len(manifests)-1]

	tx, err := pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("backup: begin: %w", err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()

	ver, err := schemaVersion(ctx, tx)
	if err != nil {
		return err
	}
	if ver != last.SchemaVersion {
		return fmt.Errorf("backup: target schema version is %d, the export has %d; migrate the target to %d first",
			ver, last.SchemaVersion, last.SchemaVersion)
	}
	if err := checkEmpty(ctx, tx); err != nil {
		return err
	}
	// The migrations seed some rows (seedTables); the export has its own
	// copies.
	for _, t := range seedTables {
		if _, err := tx.Exec(ctx, `DELETE FROM `+t); err != nil {
			return fmt.Errorf("backup: clear seed rows of %s: %w", t, err)
		}
	}
	for _, t := range tables {
		cols, err := columns(ctx, tx, t.name)
		if err != nil {
			return err
		}
		srcs := manifests
		if t.mode == ModeSnapshot {
			srcs = manifests[len(manifests)-1:]
		}
		for _, m := range srcs {
			tf, ok := findTable(m, t.name)
			if !ok {
				return fmt.Errorf("backup: export %s has no table %s", m.ID, t.name)
			}
			if tf.Mode != t.mode {
				return fmt.Errorf("backup: export %s exported %s as %s, want %s", m.ID, t.name, tf.Mode, t.mode)
			}
			if err := loadTable(ctx, tx, objects, m, tf, cols); err != nil {
				return err
			}
		}
	}
	if err := checkPolicyHead(ctx, tx); err != nil {
		return err
	}
	// The manifest sha256 only catches damage; recompute both hash chains
	// so rows rewritten together with their manifest entry are refused
	// (verify.go).
	if err := verifyChains(ctx, tx); err != nil {
		return err
	}
	if err := Rebuild(ctx, tx); err != nil {
		return err
	}
	if err := resetIdentities(ctx, tx, last.Upto); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("backup: commit: %w", err)
	}
	return nil
}

// chainOf returns the last full export and every export after it, checking
// that each one starts where the previous one ended.
func chainOf(idx Index) ([]IndexEntry, error) {
	start := -1
	for i, e := range idx.Exports {
		if e.Full {
			start = i
		}
	}
	if start < 0 {
		return nil, fmt.Errorf("backup: no full export in the index")
	}
	chain := idx.Exports[start:]
	for i := 1; i < len(chain); i++ {
		if chain[i].Full || !chain[i].Since.Equal(chain[i-1].Upto) {
			return nil, fmt.Errorf("%w: %s does not follow %s", ErrNotContiguous, chain[i].ID, chain[i-1].ID)
		}
	}
	return chain, nil
}

func findTable(m Manifest, name string) (TableFile, bool) {
	for _, t := range m.Tables {
		if t.Table == name {
			return t, true
		}
	}
	return TableFile{}, false
}

// checkEmpty refuses a database that already holds anything beyond the
// migration seed rows.
func checkEmpty(ctx context.Context, tx pgx.Tx) error {
	for _, t := range tables {
		if slices.Contains(seedTables, t.name) {
			continue
		}
		var n int64
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM (SELECT 1 FROM `+t.name+` LIMIT 1) x`).Scan(&n); err != nil {
			return fmt.Errorf("backup: check %s: %w", t.name, err)
		}
		if n > 0 {
			return fmt.Errorf("backup: target is not empty: %s has rows", t.name)
		}
	}
	for t := range skipped {
		var n int64
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM (SELECT 1 FROM `+t+` LIMIT 1) x`).Scan(&n); err != nil {
			return fmt.Errorf("backup: check %s: %w", t, err)
		}
		if n > 0 {
			return fmt.Errorf("backup: target is not empty: %s has rows", t)
		}
	}
	var refs, heads, paths, audit, policy int64
	err := tx.QueryRow(ctx, `SELECT (SELECT count(*) FROM refs), (SELECT COALESCE(sum(head_seq), 0) FROM refs),
	    (SELECT count(*) FROM paths), (SELECT COALESCE(sum(id), 0) FROM audit_chain_head),
	    (SELECT COALESCE(sum(version), 0) FROM policy_head)`).Scan(&refs, &heads, &paths, &audit, &policy)
	if err != nil {
		return fmt.Errorf("backup: check seed rows: %w", err)
	}
	if refs > 1 || heads != 0 || paths > 1 || audit != 0 || policy != 0 {
		return fmt.Errorf("backup: target is not empty: refs, paths, the audit chain or the policy head moved past the seed rows")
	}
	return nil
}

// checkPolicyHead: policy_head is a single row every request reads (13.3).
// The seed row was cleared above, so an export without the row would leave
// a database where no request can compare its policy version.
func checkPolicyHead(ctx context.Context, tx pgx.Tx) error {
	var n int64
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM policy_head`).Scan(&n); err != nil {
		return fmt.Errorf("backup: check policy_head: %w", err)
	}
	if n != 1 {
		return fmt.Errorf("backup: policy_head has %d rows after loading, want exactly 1", n)
	}
	return nil
}

// loadTable streams one table file into its table.
func loadTable(ctx context.Context, tx pgx.Tx, objects core.ObjectStore, m Manifest, tf TableFile, cols []string) error {
	rc, err := objects.Get(ctx, tf.Key)
	if err != nil {
		return fmt.Errorf("backup: get %s: %w", tf.Key, err)
	}
	defer rc.Close()
	sum := sha256.New()
	br := bufio.NewReaderSize(io.TeeReader(rc, sum), 1<<20)
	line, err := readLine(br)
	if err != nil {
		return fmt.Errorf("backup: %s: header: %w", tf.Key, err)
	}
	var h Header
	if err := json.Unmarshal(line, &h); err != nil {
		return fmt.Errorf("backup: %s: header: %w", tf.Key, err)
	}
	if h.Format != Format || h.Table != tf.Table || h.Mode != tf.Mode || h.SchemaVersion != m.SchemaVersion {
		return fmt.Errorf("backup: %s: header %+v does not match the manifest", tf.Key, h)
	}
	if !slices.Equal(h.Columns, cols) {
		return fmt.Errorf("backup: %s: columns %v, the target table has %v", tf.Key, h.Columns, cols)
	}
	ins := `INSERT INTO ` + tf.Table + ` SELECT * FROM json_populate_recordset(NULL::` + tf.Table + `, $1::json)`
	if tf.Table == "paths" {
		// paths.path_id is an identity column; incremental exports may
		// repeat rows (see selectFor).
		ins = `INSERT INTO paths OVERRIDING SYSTEM VALUE SELECT * FROM json_populate_recordset(NULL::paths, $1::json) ON CONFLICT (path_id) DO NOTHING`
	}
	var batch strings.Builder
	n, rows := 0, int64(0)
	flush := func() error {
		if n == 0 {
			return nil
		}
		batch.WriteByte(']')
		if _, err := tx.Exec(ctx, ins, batch.String()); err != nil {
			return fmt.Errorf("backup: load %s: %w", tf.Key, err)
		}
		batch.Reset()
		n = 0
		return nil
	}
	for {
		line, err := readLine(br)
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("backup: read %s: %w", tf.Key, err)
		}
		if n == 0 {
			batch.WriteByte('[')
		} else {
			batch.WriteByte(',')
		}
		batch.Write(line)
		n++
		rows++
		if n == restoreBatch {
			if err := flush(); err != nil {
				return err
			}
		}
	}
	if err := flush(); err != nil {
		return err
	}
	if got := hex.EncodeToString(sum.Sum(nil)); got != tf.SHA256 {
		return fmt.Errorf("backup: %s: sha256 %s, manifest says %s", tf.Key, got, tf.SHA256)
	}
	if rows != tf.Rows {
		return fmt.Errorf("backup: %s: %d rows, manifest says %d", tf.Key, rows, tf.Rows)
	}
	return nil
}

// readLine returns the next line without its newline; io.EOF at the end.
func readLine(br *bufio.Reader) ([]byte, error) {
	line, err := br.ReadBytes('\n')
	if err == io.EOF && len(line) > 0 {
		return nil, fmt.Errorf("truncated file: last line has no newline")
	}
	if err != nil {
		return nil, err
	}
	return line[:len(line)-1], nil
}

// resetIdentities moves the identity sequences of paths and outbox past
// the restored ids, so new rows do not reuse them.
func resetIdentities(ctx context.Context, tx pgx.Tx, w Watermark) error {
	var maxPath int64
	if err := tx.QueryRow(ctx, `SELECT COALESCE(max(path_id), 0) FROM paths`).Scan(&maxPath); err != nil {
		return fmt.Errorf("backup: max path id: %w", err)
	}
	if maxPath > 0 {
		if _, err := tx.Exec(ctx, `SELECT setval(pg_get_serial_sequence('paths', 'path_id'), $1)`, maxPath); err != nil {
			return fmt.Errorf("backup: paths identity: %w", err)
		}
	}
	var maxEvent int64
	if err := tx.QueryRow(ctx, `SELECT GREATEST($1::bigint, COALESCE((SELECT max(cursor) FROM webhooks), 0))`, w.OutboxID).Scan(&maxEvent); err != nil {
		return fmt.Errorf("backup: max event id: %w", err)
	}
	if maxEvent > 0 {
		if _, err := tx.Exec(ctx, `SELECT setval(pg_get_serial_sequence('outbox', 'event_id'), $1)`, maxEvent); err != nil {
			return fmt.Errorf("backup: outbox identity: %w", err)
		}
	}
	return nil
}
