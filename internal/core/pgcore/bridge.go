package pgcore

import (
	"bytes"
	"context"
	"io"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

// Bridge methods for the git importer and exporter (12). EnsureLegacyRef,
// PutBlob, BlobInfo, ChangesetsSince and RetentionRulesAt are here;
// AppendImported and SnapshotToMain are in import.go, RecordExport in
// export.go.

// PutBlob stores content at level and registers it in blobs (13.4: per
// level, no dedup across levels). A level not in the level config is
// INVALID_ARGUMENT.
func (s *Service) PutBlob(ctx context.Context, level core.Level, size int64, body io.Reader) (core.BlobInfo, error) {
	if _, ok := s.levelDef(level); !ok {
		return core.BlobInfo{}, cerrf(apierr.InvalidArgument, "level %d is not in the level config", level)
	}
	if size < 0 {
		return core.BlobInfo{}, cerr(apierr.InvalidArgument, "size must not be negative")
	}
	if size > core.MaxUploadSize {
		return core.BlobInfo{}, cerrf(apierr.TooLarge, "blob of %d bytes is over the %d byte limit", size, core.MaxUploadSize)
	}
	var buf bytes.Buffer
	n, err := io.Copy(&buf, io.LimitReader(body, size+1))
	if err != nil {
		return core.BlobInfo{}, cerrf(apierr.InvalidArgument, "read blob body: %v", err)
	}
	if n != size {
		return core.BlobInfo{}, cerrf(apierr.InvalidArgument, "blob body has %d bytes, size says %d", n, size)
	}
	h, m, err := s.putBlob(ctx, s.pool, buf.Bytes(), level)
	if err != nil {
		return core.BlobInfo{}, err
	}
	return blobInfoOf(h, m), nil
}

// BlobInfo returns metadata for the hashes that are registered; unknown
// hashes are left out of the map. The interface carries no path, so no
// level: size and git sha1 are the same at every level, and blobMetas
// answers from a row whose object is still there. No content is read.
func (s *Service) BlobInfo(ctx context.Context, hashes []core.Hash) (map[core.Hash]core.BlobInfo, error) {
	metas, err := blobMetas(ctx, s.pool, hashes)
	if err != nil {
		return nil, err
	}
	out := make(map[core.Hash]core.BlobInfo, len(metas))
	for h, m := range metas {
		out[h] = blobInfoOf(h, m)
	}
	return out, nil
}

func blobInfoOf(h core.Hash, m blobMeta) core.BlobInfo {
	info := core.BlobInfo{SHA256: h, Size: m.size, IsText: m.isText}
	copy(info.GitSHA1[:], m.gitSHA1)
	return info
}

// EnsureLegacyRef creates legacy/<repo> (kind 3, empty) if the repo has no
// legacy line yet and links it in repos.legacy_ref_id. Admin only. Until the
// import snapshot is written (repos.cutover_seq set) the line is frozen
// (12.2: writes answer 423 FROZEN); AppendImported writes through the freeze.
func (s *Service) EnsureLegacyRef(ctx context.Context, c core.Caller, repo string) (core.RefInfo, error) {
	info, err := s.ensureLegacyRef(ctx, c, repo)
	if err != nil {
		s.auditDenied(ctx, c, "import.start", "repo/"+repo, nil, err)
	}
	return info, err
}

func (s *Service) ensureLegacyRef(ctx context.Context, c core.Caller, repo string) (core.RefInfo, error) {
	if err := requireAdmin(c); err != nil {
		return core.RefInfo{}, err
	}
	var out core.RefInfo
	now := s.now()
	err := s.inTx(ctx, func(tx pgx.Tx, _ *txState) error {
		var repoID int16
		var name string
		var legacy *int16
		var cutover *int64
		err := tx.QueryRow(ctx, `SELECT repo_id, name, legacy_ref_id, cutover_seq FROM repos WHERE name = $1 OR prefix = $2 FOR UPDATE`,
			strings.Trim(repo, "/"), "/"+strings.Trim(repo, "/")+"/").Scan(&repoID, &name, &legacy, &cutover)
		if isNoRows(err) {
			return cerrf(apierr.NotFound, "repo %s not found", repo)
		}
		if err != nil {
			return internal(err, "read repo")
		}
		refName := "legacy/" + name
		if legacy != nil {
			if cutover == nil {
				if _, err := tx.Exec(ctx, `UPDATE refs SET frozen = true, frozen_reason = $2, version = version + 1 WHERE ref_id = $1 AND NOT frozen`,
					*legacy, importFrozenReason); err != nil {
					return internal(err, "freeze legacy line")
				}
			}
			_, info, err := s.refByID(ctx, tx, *legacy)
			out = info
			return err
		}
		// ref_id is a smallint without a sequence; serialise creation.
		if _, err := tx.Exec(ctx, `LOCK TABLE refs IN SHARE ROW EXCLUSIVE MODE`); err != nil {
			return internal(err, "lock refs")
		}
		var refID int16
		err = tx.QueryRow(ctx, `INSERT INTO refs (ref_id, name, kind, head_seq, head_hash, frozen, frozen_reason, created_at)
		  SELECT COALESCE(max(ref_id), 0) + 1, $1, 3, 0, $2, $4, $5, $3 FROM refs RETURNING ref_id`,
			refName, make([]byte, 32), now, cutover == nil, importFrozenReasonOrNil(cutover == nil)).Scan(&refID)
		if isUniqueViolation(err) {
			return cerrf(apierr.AlreadyExists, "line %s exists but is not linked to repo %s", refName, name)
		}
		if err != nil {
			return internal(err, "insert legacy ref")
		}
		if _, err := tx.Exec(ctx, `UPDATE repos SET legacy_ref_id = $1 WHERE repo_id = $2`, refID, repoID); err != nil {
			return internal(err, "link legacy ref")
		}
		_, info, err := s.refByID(ctx, tx, refID)
		if err != nil {
			return err
		}
		out = info
		a := auditFor(c, now, "import.start", "repo/"+name, nil)
		a.Detail = map[string]any{"ref": refName}
		_, err = appendAudit(ctx, tx, a)
		return err
	})
	return out, err
}

// importFrozenReason is refs.frozen_reason of a legacy line while its import
// runs (12.2).
const importFrozenReason = "git import in progress"

func importFrozenReasonOrNil(frozen bool) *string {
	if !frozen {
		return nil
	}
	r := importFrozenReason
	return &r
}

func (s *Service) refByID(ctx context.Context, tx q, id int16) (int16, core.RefInfo, error) {
	var name string
	if err := tx.QueryRow(ctx, `SELECT name FROM refs WHERE ref_id = $1`, id).Scan(&name); err != nil {
		return 0, core.RefInfo{}, internal(err, "read ref")
	}
	return s.refByName(ctx, tx, name)
}

// ChangesetsSince lists changesets of ref after afterSeq that touch prefix
// (a directory such as /notes/, or "" for everything), each with only the
// files under prefix. Retention is not applied here (12.11).
func (s *Service) ChangesetsSince(ctx context.Context, ref string, afterSeq int64, prefix string, limit int) ([]core.Changeset, error) {
	if ref == "" {
		ref = "main"
	}
	limit = clampLimit(limit)
	if prefix != "" {
		if !strings.HasSuffix(prefix, "/") {
			prefix += "/"
		}
		p, err := normPath(prefix, true)
		if err != nil {
			return nil, err
		}
		prefix = p
	}
	refID, _, err := s.refByName(ctx, s.pool, ref)
	if err != nil {
		return nil, err
	}
	batch := limit
	if batch < 200 {
		batch = 200
	}
	var out []core.Changeset
	for len(out) < limit {
		page, err := s.loadChangesets(ctx, s.pool, refID, ref, afterSeq, batch)
		if err != nil {
			return nil, err
		}
		for _, cs := range page {
			afterSeq = cs.Seq
			if prefix != "" {
				files := cs.Files[:0:0]
				for _, f := range cs.Files {
					if strings.HasPrefix(f.Path, prefix) {
						files = append(files, f)
					}
				}
				if len(files) == 0 {
					continue
				}
				cs.Files = files
			}
			out = append(out, cs)
			if len(out) == limit {
				break
			}
		}
		if len(page) < batch {
			break
		}
	}
	return out, nil
}

// RetentionRulesAt returns the rule set in force at main@seq for a repo,
// named by name or prefix.
func (s *Service) RetentionRulesAt(ctx context.Context, repo string, seq int64) (core.RetentionRuleSet, error) {
	repos, err := s.loadRepos(ctx, s.pool)
	if err != nil {
		return core.RetentionRuleSet{}, err
	}
	name := strings.Trim(repo, "/")
	for _, r := range repos {
		if r.name == name || r.prefix == "/"+name+"/" {
			return s.ruleSetAt(ctx, s.pool, r, seq)
		}
	}
	return core.RetentionRuleSet{}, cerrf(apierr.NotFound, "repo %s not found", repo)
}
