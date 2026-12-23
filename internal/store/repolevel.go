package store

import (
	"context"
	"strings"

	"github.com/airingursb/hum/internal/core"
)

// repoLevelSQL: the highest level of the blobs that interval rows (any line)
// of the files under a path prefix refer to; NULL when there is none.
//
// path_versions' only index on path_id is its primary key (ref_id, path_id,
// from_seq), so the join names every line's ref_id: each path is then a
// primary key probe per line instead of a scan of the whole table. A row
// whose ref_id has no refs row is not counted (every line has one).
const repoLevelSQL = `SELECT max(b.level)
FROM paths p
JOIN path_versions pv ON pv.ref_id = ANY (ARRAY(SELECT ref_id FROM refs)) AND pv.path_id = p.path_id
JOIN blobs b ON b.sha256 = pv.blob
WHERE p.path LIKE $1 ESCAPE '\' AND NOT p.is_dir`

// RepoLevel is the highest level of a repo's content, the level a cold
// backup bundle of the repo is stored at (design 13.4, 16.3): the highest
// blobs.level of the blobs that interval rows of any line, open or closed,
// of the files under prefix (the repo's paths prefix, e.g. "/hum/") refer
// to. path_versions names a blob by sha256 only, and the same content can
// be stored at several levels, so a blob counts with its highest level:
// this can put a repo higher than needed, never lower. The result is never
// below def (the level config's default level): content all under the
// default is still bundled at the default, and def is the answer when
// there is no such row.
//
// tools/humbundle (before the build and again before the upload) and the
// restore drill all decide a bundle's level with this; keep it the one
// place that does.
func RepoLevel(ctx context.Context, q Querier, prefix string, def core.Level) (core.Level, error) {
	var top *int16
	if err := q.QueryRow(ctx, repoLevelSQL, likePrefix(prefix)).Scan(&top); err != nil {
		return 0, err
	}
	if top == nil || core.Level(*top) < def {
		return def, nil
	}
	return core.Level(*top), nil
}

// likeEscaper escapes the LIKE wildcards and the escape character itself.
var likeEscaper = strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)

// likePrefix is a LIKE pattern (ESCAPE '\') matching every string that
// starts with s.
func likePrefix(s string) string { return likeEscaper.Replace(s) + "%" }
