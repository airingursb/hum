package pgcore

import (
	"context"
	"encoding/hex"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

// Git import onto legacy/<repo> (12.2). The git bridge computes the diff of
// each first-parent commit; core stores it as one changeset of kind import on
// the legacy line, maps the commit in git_map and keeps its raw metadata in
// git_commits, all in one transaction.

// bridgeRepoRow is the repos columns the bridge methods need.
type bridgeRepoRow struct {
	id          int16
	name        string
	prefix      string
	legacyRefID *int16
	cutoverSeq  *int64
	lastSeq     *int64
	lastSHA     []byte
	ruleVersion *int16
}

// bridgeRepo reads a repo named by name or prefix; lock takes FOR UPDATE.
func bridgeRepo(ctx context.Context, tx q, repo string, lock bool) (bridgeRepoRow, error) {
	var r bridgeRepoRow
	name := strings.Trim(repo, "/")
	sql := `SELECT repo_id, name, prefix, legacy_ref_id, cutover_seq, last_exported_seq, last_exported_sha, export_rule_version
	  FROM repos WHERE name = $1 OR prefix = $2`
	if lock {
		sql += ` FOR UPDATE`
	}
	err := tx.QueryRow(ctx, sql, name, "/"+name+"/").Scan(&r.id, &r.name, &r.prefix, &r.legacyRefID, &r.cutoverSeq, &r.lastSeq, &r.lastSHA, &r.ruleVersion)
	if isNoRows(err) {
		return r, cerrf(apierr.NotFound, "repo %s not found", repo)
	}
	if err != nil {
		return r, internal(err, "read repo")
	}
	return r, nil
}

// cleanText makes git bytes storable as PG text: valid UTF-8, no NUL.
func cleanText(b []byte) string {
	return strings.ReplaceAll(strings.ToValidUTF8(string(b), "\uFFFD"), "\x00", "\uFFFD")
}

func shaHex(s core.SHA1) string { return hex.EncodeToString(s[:]) }

// gitMapped returns the line and seq a commit is mapped to, if any.
func gitMapped(ctx context.Context, tx q, repoID int16, sha core.SHA1) (refID int16, seq int64, rel int16, ok bool, err error) {
	err = tx.QueryRow(ctx, `SELECT ref_id, seq, relation FROM git_map WHERE repo_id = $1 AND git_sha = $2`, repoID, sha[:]).Scan(&refID, &seq, &rel)
	if isNoRows(err) {
		return 0, 0, 0, false, nil
	}
	if err != nil {
		return 0, 0, 0, false, internal(err, "read git map")
	}
	return refID, seq, rel, true, nil
}

func (s *Service) changesetRefAt(ctx context.Context, tx q, refID int16, seq int64) (core.ChangesetRef, error) {
	name, err := s.refName(ctx, tx, refID)
	if err != nil {
		return core.ChangesetRef{}, err
	}
	var hash []byte
	if err := tx.QueryRow(ctx, `SELECT hash FROM changesets WHERE ref_id = $1 AND seq = $2`, refID, seq).Scan(&hash); err != nil {
		return core.ChangesetRef{}, internal(err, "read changeset")
	}
	return core.ChangesetRef{Ref: name, Seq: seq, Hash: mustHash(hash)}, nil
}

func (s *Service) AppendImported(ctx context.Context, c core.Caller, req core.ImportedChangeset) (core.ChangesetRef, error) {
	r, err := s.appendImported(ctx, c, req)
	if err != nil {
		s.auditDenied(ctx, c, "import.commit", "repo/"+strings.Trim(req.Repo, "/"), nil, err)
	}
	return r, err
}

func (s *Service) appendImported(ctx context.Context, c core.Caller, req core.ImportedChangeset) (core.ChangesetRef, error) {
	var out core.ChangesetRef
	if err := requireAdmin(c); err != nil {
		return out, err
	}
	repo, err := bridgeRepo(ctx, s.pool, req.Repo, false)
	if err != nil {
		return out, err
	}
	if repo.legacyRefID == nil {
		return out, cerrf(apierr.InvalidArgument, "repo %s has no legacy line; call EnsureLegacyRef first", repo.name)
	}
	if _, seq, _, ok, err := gitMapped(ctx, s.pool, repo.id, req.GitSHA); err != nil {
		return out, err
	} else if ok {
		return s.importedRef(ctx, repo, req.GitSHA, seq)
	}
	if len(req.Parents) > 0 && req.Parents[0] == req.GitSHA {
		return out, cerrf(apierr.InvalidArgument, "commit %s lists itself as parent", shaHex(req.GitSHA))
	}
	side := map[core.SHA1]bool{}
	for _, sc := range req.SideCommits {
		side[sc] = true
	}
	for _, m := range req.SideCommitMeta {
		if !side[m.GitSHA] {
			return out, cerrf(apierr.InvalidArgument, "side commit metadata for %s, which is not in SideCommits", shaHex(m.GitSHA))
		}
	}
	// files: normalise, check they are under the repo, register paths
	type want struct {
		path string
		out  fileState
	}
	var wants []want
	var paths []string
	seen := map[string]bool{}
	var need []core.Hash
	for _, f := range req.Files {
		p, err := normPath(f.Path, false)
		if err != nil {
			return out, err
		}
		if !strings.HasPrefix(p, repo.prefix) {
			return out, invalidPath(p, "outside_repo", "commit "+shaHex(req.GitSHA)+" changes "+p+", outside "+repo.prefix)
		}
		if seen[p] {
			return out, cerrf(apierr.InvalidArgument, "commit %s lists %s twice", shaHex(req.GitSHA), p)
		}
		seen[p] = true
		w := want{path: p}
		if f.Op != core.OpDelete {
			if f.Blob == nil {
				return out, cerrf(apierr.InvalidArgument, "%s in commit %s has no blob", p, shaHex(req.GitSHA))
			}
			if f.Mode < core.ModeFile || f.Mode > core.ModeGitlink {
				return out, cerrf(apierr.InvalidArgument, "%s in commit %s has an unknown mode %d", p, shaHex(req.GitSHA), f.Mode)
			}
			w.out = fileState{exists: true, blob: *f.Blob, mode: f.Mode}
			need = append(need, *f.Blob)
		}
		wants = append(wants, w)
		paths = append(paths, p)
	}
	if len(need) > 0 {
		metas, err := blobMetas(ctx, s.pool, need)
		if err != nil {
			return out, err
		}
		var missing []core.UploadProbe
		for _, w := range wants {
			if w.out.exists {
				if _, ok := metas[w.out.blob]; !ok {
					missing = append(missing, core.UploadProbe{Path: w.path, SHA256: w.out.blob})
				}
			}
		}
		if len(missing) > 0 {
			return out, withDetails(cerrf(apierr.BlobMissing, "content for %s has not been stored with PutBlob", missing[0].Path),
				&core.BlobMissingDetails{Missing: missing})
		}
	}
	entries, err := s.ensurePaths(ctx, paths)
	if err != nil {
		return out, err
	}

	err = s.inTx(ctx, func(tx pgx.Tx, st *txState) error {
		var refName string
		var head, version int64
		var headHash []byte
		if err := tx.QueryRow(ctx, `SELECT name, head_seq, version, head_hash FROM refs WHERE ref_id = $1 FOR UPDATE`, *repo.legacyRefID).
			Scan(&refName, &head, &version, &headHash); err != nil {
			return internal(err, "lock legacy line")
		}
		// a concurrent call may have imported it meanwhile
		if _, seq, _, ok, err := gitMapped(ctx, tx, repo.id, req.GitSHA); err != nil {
			return err
		} else if ok {
			out, err = s.importedRef(ctx, repo, req.GitSHA, seq)
			return err
		}
		// first-parent chain: the parent must be the line head (12.2 step 2)
		if head == 0 {
			if len(req.Parents) > 0 {
				return cerrf(apierr.InvalidArgument, "%s is empty, so the first imported commit must be a root commit; %s has parent %s",
					refName, shaHex(req.GitSHA), shaHex(req.Parents[0]))
			}
		} else {
			var headSHA []byte
			err := tx.QueryRow(ctx, `SELECT git_sha FROM git_map WHERE repo_id = $1 AND ref_id = $2 AND seq = $3 AND relation = 1`,
				repo.id, *repo.legacyRefID, head).Scan(&headSHA)
			if err != nil && !isNoRows(err) {
				return internal(err, "read legacy head commit")
			}
			if len(req.Parents) == 0 || len(headSHA) != 20 || string(req.Parents[0][:]) != string(headSHA) {
				return cerrf(apierr.InvalidArgument, "the first parent of %s is not the head of %s (%s@%d is %s)",
					shaHex(req.GitSHA), refName, refName, head, hex.EncodeToString(headSHA))
			}
		}
		ids := make([]int64, len(wants))
		for i, w := range wants {
			ids[i] = entries[pathKey(w.path, false)].id
		}
		cur, err := lineStates(ctx, tx, *repo.legacyRefID, head, ids)
		if err != nil {
			return err
		}
		var ds []decision
		for i, w := range wants {
			x := decision{path: w.path, pathID: ids[i], cur: cur[ids[i]], out: w.out}
			if !x.cur.exists && !x.out.exists {
				return cerrf(apierr.InvalidArgument, "commit %s deletes %s, which %s@%d does not have", shaHex(req.GitSHA), w.path, refName, head)
			}
			if x.out.same(x.cur) {
				continue
			}
			ds = append(ds, x)
		}
		seq := head + 1
		author := strings.TrimSpace(cleanText([]byte(req.AuthorEmail)))
		if author == "" {
			author = strings.TrimSpace(cleanText([]byte(req.AuthorName)))
		}
		at := req.CommitterTime
		if at.IsZero() {
			at = req.AuthorTime
		}
		if at.IsZero() {
			at = s.now()
		}
		at = at.UTC().Truncate(time.Microsecond)
		files := make([]core.ChangesetFile, 0, len(ds))
		for _, x := range ds {
			f := core.ChangesetFile{Path: x.path, Op: opOf(x.cur, x.out), OldBlob: x.cur.blobPtr(), NewBlob: x.out.blobPtr()}
			if x.cur.exists {
				f.OldMode = x.cur.mode
			}
			if x.out.exists {
				f.NewMode = x.out.mode
			}
			files = append(files, f)
		}
		cs := core.Changeset{Ref: refName, Seq: seq, ParentHash: mustHash(headHash), Kind: core.ChangesetImport,
			Message: normMessage(cleanText(req.RawMessage)),
			By: core.Provenance{Author: "import:" + author, AuthorName: cleanText([]byte(req.AuthorName)), AuthorEmail: cleanText([]byte(req.AuthorEmail)),
				ActorKind: core.ActorImport},
			FileCount: len(files), Files: files, CreatedAt: at}
		cs.Hash = changesetHash(cs.ParentHash, cs)
		if _, err := tx.Exec(ctx, `UPDATE refs SET head_seq = $2, head_hash = $3, version = version + 1 WHERE ref_id = $1`,
			*repo.legacyRefID, seq, cs.Hash[:]); err != nil {
			return internal(err, "advance legacy line")
		}
		if _, err := tx.Exec(ctx, `INSERT INTO changesets (ref_id, seq, hash, parent_hash, kind, message, author, author_name, author_email,
		    actor_kind, file_count, created_at)
		  VALUES ($1, $2, $3, $4, 3, $5, $6, $7, $8, 4, $9, $10)`,
			*repo.legacyRefID, seq, cs.Hash[:], headHash, cs.Message, cs.By.Author, cs.By.AuthorName, cs.By.AuthorEmail, len(files), at); err != nil {
			return internal(err, "insert changeset")
		}
		if err := s.writeLineFiles(ctx, tx, *repo.legacyRefID, head, seq, entries, ds); err != nil {
			if ce, ok := err.(*core.Error); ok && ce.Code == apierr.CaseCollision {
				ce.Message = "commit " + shaHex(req.GitSHA) + ": " + ce.Message
			}
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO git_map (repo_id, git_sha, ref_id, seq, relation) VALUES ($1, $2, $3, $4, 1)`,
			repo.id, req.GitSHA[:], *repo.legacyRefID, seq); err != nil {
			return internal(err, "map imported commit")
		}
		for _, sc := range req.SideCommits {
			if _, err := tx.Exec(ctx, `INSERT INTO git_map (repo_id, git_sha, ref_id, seq, relation) VALUES ($1, $2, $3, $4, 2)
			  ON CONFLICT (repo_id, git_sha) DO NOTHING`, repo.id, sc[:], *repo.legacyRefID, seq); err != nil {
				return internal(err, "map side commit")
			}
		}
		metas := append([]core.GitCommitMeta{{GitSHA: req.GitSHA, TreeSHA: req.TreeSHA, Parents: req.Parents,
			AuthorName: req.AuthorName, AuthorEmail: req.AuthorEmail, AuthorTime: req.AuthorTime, AuthorTZ: req.AuthorTZ,
			CommitterName: req.CommitterName, CommitterEmail: req.CommitterEmail, CommitterTime: req.CommitterTime, CommitterTZ: req.CommitterTZ,
			RawMessage: req.RawMessage, ExtraHeaders: req.ExtraHeaders}}, req.SideCommitMeta...)
		for _, m := range metas {
			if err := insertGitCommit(ctx, tx, repo.id, m); err != nil {
				return err
			}
		}
		out = core.ChangesetRef{Ref: refName, Seq: seq, Hash: cs.Hash}
		return nil
	})
	return out, err
}

// importedRef answers a repeated AppendImported: relation 1 rows return
// their changeset; a side commit (relation 2) cannot be appended.
func (s *Service) importedRef(ctx context.Context, repo bridgeRepoRow, sha core.SHA1, seq int64) (core.ChangesetRef, error) {
	refID, _, rel, _, err := gitMapped(ctx, s.pool, repo.id, sha)
	if err != nil {
		return core.ChangesetRef{}, err
	}
	if rel != 1 {
		return core.ChangesetRef{}, cerrf(apierr.AlreadyExists, "commit %s is already mapped in repo %s with relation %d", shaHex(sha), repo.name, rel)
	}
	return s.changesetRefAt(ctx, s.pool, refID, seq)
}

// insertGitCommit stores the raw commit metadata (12.2), byte-exact.
func insertGitCommit(ctx context.Context, tx q, repoID int16, m core.GitCommitMeta) error {
	parents := make([][]byte, len(m.Parents))
	for i, p := range m.Parents {
		parents[i] = append([]byte(nil), p[:]...)
	}
	msg := m.RawMessage
	if msg == nil {
		msg = []byte{}
	}
	_, err := tx.Exec(ctx, `INSERT INTO git_commits (repo_id, git_sha, tree_sha, parents, author_name, author_email, author_time, author_tz,
	    committer_name, committer_email, committer_time, committer_tz, message, extra_headers)
	  VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14) ON CONFLICT (repo_id, git_sha) DO NOTHING`,
		repoID, m.GitSHA[:], m.TreeSHA[:], parents, cleanText([]byte(m.AuthorName)), cleanText([]byte(m.AuthorEmail)), m.AuthorTime.UTC(), m.AuthorTZ,
		cleanText([]byte(m.CommitterName)), cleanText([]byte(m.CommitterEmail)), m.CommitterTime.UTC(), m.CommitterTZ, msg, m.ExtraHeaders)
	return internal(err, "store git commit")
}
