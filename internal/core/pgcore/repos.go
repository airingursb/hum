package pgcore

import (
	"context"
	"regexp"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/auth"
	"github.com/airingursb/hum/internal/core"
	"github.com/airingursb/hum/internal/remoteurl"
)

var repoNameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,62}$`)

const repoColumns = `r.repo_id, r.name, r.prefix, r.mode, r.remote_url, r.default_branch, r.export_remote,
	l.name, r.cutover_seq, r.last_exported_seq, r.last_exported_sha, r.created_at`

func scanRepo(row scanner) (core.Repo, error) {
	var r core.Repo
	var mode int16
	var remote, branch, export, legacy *string
	var cutover, exported *int64
	var sha []byte
	if err := row.Scan(&r.ID, &r.Name, &r.Prefix, &mode, &remote, &branch, &export, &legacy, &cutover, &exported, &sha, &r.CreatedAt); err != nil {
		return r, err
	}
	r.Mode = core.RepoMode(mode)
	r.RemoteURL, r.DefaultBranch, r.ExportRemote, r.LegacyRef = strOr(remote), strOr(branch), strOr(export), strOr(legacy)
	if cutover != nil {
		r.CutoverSeq = *cutover
	}
	if exported != nil {
		r.LastExportedSeq = *exported
	}
	if len(sha) == 20 {
		var s core.SHA1
		copy(s[:], sha)
		r.LastExportedSHA = &s
	}
	r.CreatedAt = r.CreatedAt.UTC()
	return r, nil
}

// CreateRepo registers /<name>/ (D2). Admin only; no directory is created.
func (s *Service) CreateRepo(ctx context.Context, c core.Caller, req core.CreateRepoRequest) (core.Repo, error) {
	r, err := s.createRepo(ctx, c, req)
	if err != nil {
		s.auditDenied(ctx, c, "repo.create", "repo/"+req.Name, req.Idem, err)
	}
	return r, err
}

func (s *Service) createRepo(ctx context.Context, c core.Caller, req core.CreateRepoRequest) (core.Repo, error) {
	if err := requireAdmin(c); err != nil {
		return core.Repo{}, err
	}
	if !repoNameRE.MatchString(req.Name) {
		return core.Repo{}, cerr(apierr.InvalidArgument, "repo name must match [a-z0-9][a-z0-9._-]{0,62}")
	}
	if req.Name == ".git" || strings.HasPrefix(req.Name, ".") {
		return core.Repo{}, cerr(apierr.InvalidArgument, "repo name must not start with a dot")
	}
	// export_remote is echoed by GET /repos, so hold it to the same rule the
	// exporter applies at push time: no credentials in the address (#120).
	// The error names the problem, never the address.
	if req.ExportRemote != "" {
		if err := remoteurl.Validate(req.ExportRemote, true); err != nil {
			return core.Repo{}, err
		}
	}
	// export_max_level is stored and enforced with the export check of
	// #130; until then refuse it instead of creating a repo without it.
	if req.ExportMaxLevel != nil {
		return core.Repo{}, cerr(apierr.InvalidArgument, "export_max_level is not supported yet; leave it out")
	}
	now := s.now()
	var out core.Repo
	err := s.inTx(ctx, func(tx pgx.Tx, st *txState) error {
		// repo_id is a smallint without a sequence; serialise creation.
		if _, err := tx.Exec(ctx, `LOCK TABLE repos IN SHARE ROW EXCLUSIVE MODE`); err != nil {
			return internal(err, "lock repos")
		}
		var exists bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM repos WHERE name = $1 OR prefix = $2)`,
			req.Name, "/"+req.Name+"/").Scan(&exists); err != nil {
			return internal(err, "check repo")
		}
		if exists {
			return cerrf(apierr.AlreadyExists, "repo %s already exists", req.Name)
		}
		row := tx.QueryRow(ctx, `WITH ins AS (
		  INSERT INTO repos (repo_id, prefix, name, mode, export_remote, created_at)
		  SELECT COALESCE(max(repo_id), 0) + 1, $1, $2, 1, $3, $4 FROM repos
		  RETURNING *)
		SELECT `+repoColumns+` FROM ins r LEFT JOIN refs l ON l.ref_id = r.legacy_ref_id`,
			"/"+req.Name+"/", req.Name, nullStr(req.ExportRemote), now)
		r, err := scanRepo(row)
		if err != nil {
			if isUniqueViolation(err) {
				return cerrf(apierr.AlreadyExists, "repo %s already exists", req.Name)
			}
			return internal(err, "insert repo")
		}
		out = r
		if err := saveIdem(ctx, tx, req.Idem, out, nil); err != nil {
			return err
		}
		a := auditFor(c, now, "repo.create", "repo/"+req.Name, req.Idem)
		a.Detail = map[string]any{"prefix": out.Prefix, "repo_id": out.ID}
		_, err = appendAudit(ctx, tx, a)
		return err
	})
	return out, err
}

// ListRepos lists repos whose root the caller can list: a key path covers
// the repo prefix or a readable one lies inside it, and the root's level and
// agent condition pass (D43). Admins see every repo whose root's level and
// agent condition pass, whatever their paths (Q4: admin does not raise the
// level).
func (s *Service) ListRepos(ctx context.Context, c core.Caller) ([]core.Repo, error) {
	if !hasOp(c, core.OpRead) && !hasOp(c, core.OpAdmin) {
		return nil, denied(auth.CheckOp(scopeOf(c), auth.OpRead))
	}
	ra, err := s.readAuth(ctx, c)
	if err != nil {
		return nil, err
	}
	rows, err := s.pool.Query(ctx, `SELECT `+repoColumns+` FROM repos r LEFT JOIN refs l ON l.ref_id = r.legacy_ref_id ORDER BY r.prefix`)
	if err != nil {
		return nil, internal(err, "list repos")
	}
	defer rows.Close()
	out := []core.Repo{}
	for rows.Next() {
		r, err := scanRepo(rows)
		if err != nil {
			return nil, internal(err, "scan repo")
		}
		if ra.repoVisible(r.Prefix) {
			out = append(out, r)
		}
	}
	return out, internal(rows.Err(), "list repos")
}

// repoVisible decides whether a repo (its prefix, "/<name>/") shows in
// GET /repos and answers GET /resolve: the caller can list its root
// (policy.CanReadDir: paths, level, agent condition); an admin skips the
// paths but not the level and agent condition.
func (a readAuth) repoVisible(prefix string) bool {
	if hasOp(a.c, core.OpAdmin) {
		return a.levelOnly(prefix)
	}
	return a.dir(prefix).OK
}
