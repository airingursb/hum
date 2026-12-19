package pgcore

import (
	"context"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

// RecordExport stores the exporter's progress in one transaction (12.4 step
// 7): git_map relation 3, export_trees rows and repos.last_exported_*. It is
// idempotent for a commit already recorded at the same seq, and never moves
// last_exported_* backwards. Conventions for ExportRecord are on its type.
func (s *Service) RecordExport(ctx context.Context, rec core.ExportRecord) error {
	var zero core.SHA1
	version := rec.RuleVersion
	if version == 0 {
		version = 1
	}
	return s.inTx(ctx, func(tx pgx.Tx, _ *txState) error {
		r, err := bridgeRepo(ctx, tx, rec.Repo, true)
		if err != nil {
			return err
		}
		var last int64
		if r.lastSeq != nil {
			last = *r.lastSeq
		}
		if r.ruleVersion != nil && *r.ruleVersion != version {
			return cerrf(apierr.InvalidArgument, "repo %s exports with rule version %d, not %d (12.4: frozen at the first export)", r.name, *r.ruleVersion, version)
		}
		var head int64
		if err := tx.QueryRow(ctx, `SELECT head_seq FROM refs WHERE ref_id = 1`).Scan(&head); err != nil {
			return internal(err, "read main head")
		}
		through := max(rec.SkippedThrough, rec.Seq)
		if through > head {
			return cerrf(apierr.InvalidArgument, "main@%d does not exist (head is main@%d)", through, head)
		}
		if rec.CommitSHA == zero {
			if through < last {
				return cerrf(apierr.InvalidArgument, "repo %s is already exported through main@%d", r.name, last)
			}
			_, err := tx.Exec(ctx, `UPDATE repos SET last_exported_seq = $2, export_rule_version = COALESCE(export_rule_version, $3) WHERE repo_id = $1`,
				r.id, through, version)
			return internal(err, "record export progress")
		}
		refID, seq, rel, mapped, err := gitMapped(ctx, tx, r.id, rec.CommitSHA)
		if err != nil {
			return err
		}
		if mapped {
			if rel != int16(core.GitExported) || refID != mainRefID || seq != rec.Seq {
				return cerrf(apierr.AlreadyExists, "git commit %s is already mapped in repo %s (relation %d, seq %d)", shaHex(rec.CommitSHA), r.name, rel, seq)
			}
			if through < last {
				return nil // replay of an older export (re-push of a commit already recorded)
			}
		} else {
			if rec.Seq <= last {
				return cerrf(apierr.InvalidArgument, "repo %s is already exported through main@%d; main@%d comes too late", r.name, last, rec.Seq)
			}
			var n int
			if err := tx.QueryRow(ctx, `SELECT count(*) FROM changesets WHERE ref_id = 1 AND seq = $1`, rec.Seq).Scan(&n); err != nil {
				return internal(err, "read changeset")
			}
			if n == 0 {
				return cerrf(apierr.InvalidArgument, "main@%d does not exist", rec.Seq)
			}
			if _, err := tx.Exec(ctx, `INSERT INTO git_map (repo_id, git_sha, ref_id, seq, relation) VALUES ($1, $2, 1, $3, 3)`,
				r.id, rec.CommitSHA[:], rec.Seq); err != nil {
				return internal(err, "map exported commit")
			}
		}
		trees := rec.ChangedTrees
		if _, ok := trees[r.prefix]; !ok && rec.RootTreeSHA != zero {
			trees = make(map[string]core.SHA1, len(rec.ChangedTrees)+1)
			for k, v := range rec.ChangedTrees {
				trees[k] = v
			}
			trees[r.prefix] = rec.RootTreeSHA
		}
		for dir, sha := range trees {
			if !strings.HasSuffix(dir, "/") || !strings.HasPrefix(dir, r.prefix) {
				return cerrf(apierr.InvalidArgument, "export tree %q is not a directory under %s", dir, r.prefix)
			}
			id, err := s.dirIDOf(ctx, tx, dir)
			if err != nil {
				return err
			}
			if id == 0 {
				return cerrf(apierr.InvalidArgument, "export tree %s is not a known directory", dir)
			}
			n, hasN := rec.TreeEntries[dir]
			if sha == zero || (hasN && n == 0) {
				if _, err := tx.Exec(ctx, `DELETE FROM export_trees WHERE repo_id = $1 AND dir_id = $2`, r.id, id); err != nil {
					return internal(err, "drop export tree")
				}
				continue
			}
			if _, err := tx.Exec(ctx, `INSERT INTO export_trees (repo_id, dir_id, tree_sha1, entries) VALUES ($1, $2, $3, $4)
			  ON CONFLICT (repo_id, dir_id) DO UPDATE SET tree_sha1 = EXCLUDED.tree_sha1,
			    entries = CASE WHEN $5 THEN EXCLUDED.entries ELSE export_trees.entries END`,
				r.id, id, sha[:], n, hasN); err != nil {
				return internal(err, "write export tree")
			}
		}
		_, err = tx.Exec(ctx, `UPDATE repos SET last_exported_seq = $2, last_exported_sha = $3, export_rule_version = COALESCE(export_rule_version, $4)
		  WHERE repo_id = $1`, r.id, through, rec.CommitSHA[:], version)
		return internal(err, "record export")
	})
}
