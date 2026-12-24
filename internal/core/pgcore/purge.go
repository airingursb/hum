package pgcore

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"golang.org/x/sync/errgroup"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/auth"
	"github.com/airingursb/hum/internal/core"
)

// Hard delete of content (13.9, core.Purger).
//
// A purge has three steps, because object deletes cannot be inside a
// PostgreSQL transaction:
//
//  1. mark (one transaction): take the purge lock of the hash (below),
//     check that the head of main does not hold it (CONTENT_IN_USE), set
//     purged_at on every blobs row of the hash, void its unattached
//     uploads, append the blob.purge audit entry, insert the purges row
//     (state 1) and emit blob.purged. From the commit on every read of the
//     content answers PURGED: readBlob looks at the row before the object.
//  2. objects (no transaction): delete every key hum can name for the
//     hash: the blob at every configured level in both compressions, older
//     versions of those keys in versioned buckets, staging uploads, and the
//     cold backup bundles that may hold it. Deleting a missing key is not
//     an error, so the step can run any number of times.
//  3. done (one transaction): state 2, the report, any blobs row of the
//     hash written meanwhile marked too, and the idempotent reply.
//
// A crash after 1 leaves state 1. Purging the same content again (the
// retry with the same Idempotency-Key, whose placeholder was never
// completed, or a new request) finds the row, skips 1 and runs 2 and 3.
//
// The purge lock. Writers check "is this content purged?" and then commit
// a reference to it; a purge checks "does main hold it?" and then commits
// the mark. Each must see the other's commit. So the check of a writer
// (lockPurges) takes pg_advisory_xact_lock_shared on the hash's stripe
// (purgeLockKey), and the mark takes pg_advisory_xact_lock on it, before
// reading anything: a
// writer that got the lock first commits before the purge reads main (and
// the purge then sees the reference), and a writer that comes after the
// purge took the lock waits for its commit and then reads the purges row.
// Writers take it before any blobs row lock (reviveBlobs takes it first),
// and the purge takes no lock a writer holds while waiting for it (no
// refs, drafts or blobs rows before its own UPDATE of the blobs rows), so
// the two cannot deadlock. Shared locks never wait for each other.
//
// Objects written outside a transaction (content stored before the write's
// transaction, a staging upload) can appear after step 2 ran. Whoever
// finds such a write refused deletes the hash's objects again
// (healPurged), and step 2 runs again on every later purge request.
// humverify reports any object left for a purged hash (purged_object).

var _ core.Purger = (*Service)(nil)

// The purge lock is striped: a hash maps to one of purgeLockStripes
// advisory keys (purgeLockSpace + its first byte mod the stripe count). Not
// one key per hash: a commit of 200,000 files would take 200,000 locks and
// run PostgreSQL's shared lock table out of memory. With stripes a writer
// takes at most purgeLockStripes shared locks, and a purge, which holds one
// stripe exclusively for its short mark transaction, makes only the writes
// that touch a hash of that stripe wait.
const (
	purgeLockSpace   int64 = 0x68756d7075726700 // "humpurg\x00"; keeps clear of outboxLock
	purgeLockStripes       = 16
)

func purgeLockKey(h core.Hash) int64 {
	return purgeLockSpace + int64(h[0]%purgeLockStripes)
}

// purgeHook, when set (tests only), runs at the purge's crash points:
// "purge:marked" after step 1 committed, "purge:objects" after step 2. An
// error stops the purge there, as if humd had exited.
type purgeHookFn func(stage string) error

// purgedSQL is true for a blobs row (alias b) whose content was purged: its
// purged_at, or a purges row for the hash (a row a writer inserted after
// the mark and before it saw the purge; healPurged marks it later).
const purgedSQL = `(b.purged_at IS NOT NULL OR EXISTS (SELECT 1 FROM purges pu WHERE pu.sha256 = b.sha256))`

// ---------- access and target ----------

// purgeAccess: op admin and a key covering "/". Content belongs to no repo
// (one hash can be under every repo), so only a key over everything may
// see where it is or remove it.
func purgeAccess(c core.Caller) error {
	if err := requireAdmin(c); err != nil {
		return err
	}
	if !auth.Covers(c.Paths, "/") {
		return withDetails(cerr(apierr.PathForbidden, "purge needs a key whose paths cover / (content is shared by every repo)"),
			&core.PathForbiddenDetails{Path: "/", Need: core.OpAdmin, KeyID: c.KeyID, KeyPaths: c.Paths, KeyOps: c.Ops})
	}
	return nil
}

// purgeTarget resolves t to a hash. A path is read at its version under the
// caller's read rights (level, agent condition), like a read; a pruned
// version still names its hash (changeset_files), so it can be purged too.
func (s *Service) purgeTarget(ctx context.Context, c core.Caller, t core.PurgeTarget) (core.Hash, error) {
	switch {
	case t.Blob != nil && t.Path != "":
		return core.Hash{}, cerr(apierr.InvalidArgument, "give blob or path, not both")
	case t.Blob != nil:
		if t.Version != "" {
			return core.Hash{}, cerr(apierr.InvalidArgument, "ref goes with path, not with blob")
		}
		return *t.Blob, nil
	case t.Path == "":
		return core.Hash{}, cerr(apierr.InvalidArgument, "give blob (sha256:...) or path")
	}
	p, err := normPath(t.Path, false)
	if err != nil {
		return core.Hash{}, err
	}
	ra, err := s.readAuth(ctx, c)
	if err != nil {
		return core.Hash{}, err
	}
	if d := ra.file(p); !d.OK {
		return core.Hash{}, ra.deny(p, d)
	}
	version := t.Version
	if version == "" {
		version = "main"
	}
	v, err := s.openView(ctx, s.pool, c, version)
	if err != nil {
		return core.Hash{}, err
	}
	ids, err := s.pathIDsOf(ctx, s.pool, []string{p})
	if err != nil {
		return core.Hash{}, err
	}
	id, ok := ids[p]
	if !ok {
		return core.Hash{}, cerrf(apierr.NotFound, "%s does not exist at %s", p, versionName(v.rv))
	}
	sts, err := v.states(ctx, s.pool, []int64{id})
	if err != nil {
		return core.Hash{}, err
	}
	st := sts[id].asOf()
	if !st.exists {
		return core.Hash{}, cerrf(apierr.NotFound, "%s does not exist at %s", p, versionName(v.rv))
	}
	return st.blob, nil
}

// purgeLevels checks the caller may see content stored at these levels (13.4,
// D43: admin does not raise the level). A concealed level is NOT_FOUND, as
// for a read; another level is PATH_FORBIDDEN with the level needed.
func (s *Service) purgeLevels(c core.Caller, h core.Hash, lvs []core.Level) error {
	for _, l := range lvs {
		if l <= c.MaxLevel {
			continue
		}
		if d, ok := s.levelDef(l); !ok || d.Conceal {
			return cerrf(apierr.NotFound, "content %s not found", wHash(h))
		}
		need, at := l, l
		return withDetails(cerrf(apierr.PathForbidden, "content %s is stored at level %d, above the key's max_level %d", wHash(h), l, c.MaxLevel),
			&core.PathForbiddenDetails{Path: "/", Need: core.OpAdmin, KeyID: c.KeyID, KeyPaths: c.Paths, KeyOps: c.Ops, NeedLevel: &need, PathLevel: &at})
	}
	return nil
}

// ---------- the record ----------

func scanPurge(row pgx.Row) (*core.PurgeRecord, error) {
	var r core.PurgeRecord
	var h, git []byte
	var key *string
	var state int16
	if err := row.Scan(&h, &r.ID, &r.PurgedAt, &r.Principal, &key, &r.Reason, &r.Size, &git, &state, &r.DoneAt); err != nil {
		if isNoRows(err) {
			return nil, nil
		}
		return nil, internal(err, "read purge record")
	}
	r.Blob = mustHash(h)
	copy(r.GitSHA1[:], git)
	r.KeyID = strOr(key)
	r.Done = state == 2
	r.PurgedAt = r.PurgedAt.UTC()
	if r.DoneAt != nil {
		t := r.DoneAt.UTC()
		r.DoneAt = &t
	}
	return &r, nil
}

const purgeCols = `sha256, audit_id, purged_at, principal, key_id, reason, size, git_sha1, state, done_at`

// purgeRecord reads the purges row of h, or nil.
func purgeRecord(ctx context.Context, tx q, h core.Hash, lock bool) (*core.PurgeRecord, error) {
	sql := `SELECT ` + purgeCols + ` FROM purges WHERE sha256 = $1`
	if lock {
		sql += ` FOR UPDATE`
	}
	return scanPurge(tx.QueryRow(ctx, sql, h[:]))
}

// purgedDetails is PURGED's details for h, read at p and version (either
// may be empty).
func purgedDetails(r *core.PurgeRecord, p, version string) *core.PurgedDetails {
	return &core.PurgedDetails{Path: p, Version: version, Blob: r.Blob, PurgedAt: r.PurgedAt, Record: r.ID}
}

// purgedError is 410 PURGED.
func purgedError(det *core.PurgedDetails) error {
	what := "content " + wHash(det.Blob)
	if det.Path != "" {
		what = det.Path
		if det.Version != "" {
			what += " at " + det.Version
		}
	}
	next := []string{"hum audit list --action blob.purge"}
	if det.Path != "" {
		next = append([]string{"hum log " + det.Path}, next...)
	}
	return withDetails(&core.Error{Code: apierr.Purged, Next: next,
		Message: fmt.Sprintf("%s was purged at %s (record %d); its content is gone", what, det.PurgedAt.UTC().Format(time.RFC3339), det.Record)}, det)
}

// errPurged is readBlob's answer for purged content: 410 PURGED with the
// record. The caller that knows the path reports it through a
// FileResult.Purged mark instead.
func (s *Service) errPurged(ctx context.Context, h core.Hash) error {
	r, err := purgeRecord(ctx, s.pool, h, false)
	if err != nil {
		return err
	}
	if r == nil {
		// purged_at without a record: a row purged by hand. Still gone.
		r = &core.PurgeRecord{Blob: h}
	}
	return purgedError(purgedDetails(r, "", ""))
}

// isPurged reports whether err is a PURGED error.
func isPurged(err error) bool {
	var ce *core.Error
	return errors.As(err, &ce) && ce.Code == apierr.Purged
}

// purgedLookup answers FileResult.Purged for many hashes of one request,
// reading each record once.
type purgedLookup struct {
	s   *Service
	got map[core.Hash]*core.PurgeRecord
}

func (l *purgedLookup) details(ctx context.Context, h core.Hash, p, version string) (*core.PurgedDetails, error) {
	if l.got == nil {
		l.got = map[core.Hash]*core.PurgeRecord{}
	}
	r, ok := l.got[h]
	if !ok {
		var err error
		if r, err = purgeRecord(ctx, l.s.pool, h, false); err != nil {
			return nil, err
		}
		if r == nil {
			r = &core.PurgeRecord{Blob: h}
		}
		l.got[h] = r
	}
	return purgedDetails(r, p, version), nil
}

// ---------- writers: refusing purged content ----------

// lockPurges is the writers' side of the purge lock (top of this file):
// inside tx, it takes the shared purge lock of every hash in hs. The check
// itself is the caller's next read of the hashes' blobs rows, which carries
// purgedSQL: it runs after the lock was granted, so it sees a mark that
// committed before, and every purged hash keeps its blobs rows (none is
// ever deleted), so the read finds it. Folding the check into that read
// keeps a write at one more statement (the access-count gate, 17.1 ⑨).
func lockPurges(ctx context.Context, tx q, hs []core.Hash) error {
	if len(hs) == 0 {
		return nil
	}
	keys := make([]int64, 0, purgeLockStripes)
	seenKey := map[int64]bool{}
	for _, h := range hs {
		if k := purgeLockKey(h); !seenKey[k] {
			seenKey[k] = true
			keys = append(keys, k)
		}
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i] < keys[j] })
	if _, err := tx.Exec(ctx, `SELECT count(pg_advisory_xact_lock_shared(k)) FROM (SELECT k FROM unnest($1::int8[]) AS k ORDER BY k) x`, keys); err != nil {
		return internal(err, "take purge locks")
	}
	return nil
}

// refusePurged refuses a write with PURGED for hits, the purged hashes its
// blobs read found (after lockPurges). pathOf names the path a hash is
// written to, for the error (nil or "" when unknown). A refused write's
// objects may already be stored: they are deleted again once tx is gone
// (healPurged, in the background, since it waits for tx's row locks).
func (s *Service) refusePurged(ctx context.Context, tx q, hits []core.Hash, pathOf func(core.Hash) string) error {
	if len(hits) == 0 {
		return nil
	}
	sort.Slice(hits, func(i, j int) bool { return bytes.Compare(hits[i][:], hits[j][:]) < 0 })
	s.healLater(hits)
	p := ""
	if pathOf != nil {
		p = pathOf(hits[0])
	}
	r, err := purgeRecord(ctx, tx, hits[0], false)
	if err != nil {
		return err
	}
	if r == nil {
		// Only purged_at without a purges row, which no code writes.
		r = &core.PurgeRecord{Blob: hits[0]}
	}
	return purgedError(purgedDetails(r, p, ""))
}

// checkPurged reads the purges rows of hs without the lock, for a write
// about to store objects outside any transaction (an upload body): it
// saves writing content that would be refused (and deleted) anyway. The
// locked check (lockPurges) still decides.
func (s *Service) checkPurged(ctx context.Context, tx q, hs []core.Hash) error {
	if len(hs) == 0 {
		return nil
	}
	raw := make([][]byte, len(hs))
	for i := range hs {
		raw[i] = append([]byte(nil), hs[i][:]...)
	}
	r, err := scanPurge(tx.QueryRow(ctx, `SELECT `+purgeCols+` FROM purges WHERE sha256 = ANY($1) ORDER BY sha256 LIMIT 1`, raw))
	if err != nil || r == nil {
		return err
	}
	return purgedError(purgedDetails(r, "", ""))
}

// healLater runs healPurged for hs in the background, detached from the
// request, so a refused writer's transaction can roll back first.
func (s *Service) healLater(hs []core.Hash) {
	s.healWG.Add(1)
	go func() {
		defer s.healWG.Done()
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		for _, h := range hs {
			_, _ = s.deletePurgedObjects(ctx, h, nil)
			_, _ = s.pool.Exec(ctx, `UPDATE blobs b SET purged_at = pu.purged_at, reclaim_after = NULL
			  FROM purges pu WHERE b.sha256 = $1 AND pu.sha256 = b.sha256 AND b.purged_at IS NULL`, h[:])
		}
	}()
}

// WaitHeals waits for background heals (tests).
func (s *Service) WaitHeals() { s.healWG.Wait() }

// ---------- the plan ----------

// purgePlan reads where h is named. Not under any lock: the mark reads it
// again under the purge lock.
func (s *Service) purgePlan(ctx context.Context, tx q, h core.Hash) (core.PurgePlan, bool, error) {
	plan := core.PurgePlan{Blob: h}
	rows, err := tx.Query(ctx, `SELECT level, size, git_sha1, is_text FROM blobs WHERE sha256 = $1 ORDER BY level`, h[:])
	if err != nil {
		return plan, false, internal(err, "read blobs")
	}
	found := false
	for rows.Next() {
		var l int16
		var git []byte
		if err := rows.Scan(&l, &plan.Size, &git, &plan.IsText); err != nil {
			rows.Close()
			return plan, false, internal(err, "scan blob")
		}
		copy(plan.GitSHA1[:], git)
		plan.Levels = append(plan.Levels, core.Level(l))
		found = true
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return plan, false, internal(err, "read blobs")
	}
	lim := core.PurgeListLimit
	trunc := func(n int) bool {
		if n > lim {
			plan.Truncated = true
			return true
		}
		return false
	}
	// Head of main.
	rows, err = tx.Query(ctx, `SELECT p.path FROM path_versions pv JOIN paths p ON p.path_id = pv.path_id
	  WHERE pv.blob = $1 AND pv.ref_id = $2 AND pv.to_seq IS NULL ORDER BY p.path LIMIT $3`, h[:], mainRefID, lim+1)
	if err != nil {
		return plan, false, internal(err, "read head of main")
	}
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			rows.Close()
			return plan, false, internal(err, "scan path")
		}
		plan.Blocked = append(plan.Blocked, p)
	}
	rows.Close()
	if trunc(len(plan.Blocked)) {
		plan.Blocked = plan.Blocked[:lim]
	}
	// Every line's intervals.
	rows, err = tx.Query(ctx, `SELECT r.name, p.path, pv.from_seq, coalesce(pv.to_seq, 0)
	  FROM path_versions pv JOIN paths p ON p.path_id = pv.path_id JOIN refs r ON r.ref_id = pv.ref_id
	  WHERE pv.blob = $1 ORDER BY r.name, p.path, pv.from_seq LIMIT $2`, h[:], lim+1)
	if err != nil {
		return plan, false, internal(err, "read versions")
	}
	for rows.Next() {
		var v core.PurgeVersion
		if err := rows.Scan(&v.Ref, &v.Path, &v.FromSeq, &v.ToSeq); err != nil {
			rows.Close()
			return plan, false, internal(err, "scan version")
		}
		plan.Versions = append(plan.Versions, v)
	}
	rows.Close()
	if trunc(len(plan.Versions)) {
		plan.Versions = plan.Versions[:lim]
	}
	// Drafts: current file and its base, earlier revisions, open
	// conflicts, uploads. No index on these hash columns (0003): a purge
	// scans them, which is fine for a rare admin call.
	rows, err = tx.Query(ctx, `SELECT draft_id, state, path, rev, wh FROM (
	    SELECT df.draft_id, d.state, p.path, df.rev, CASE WHEN df.new_blob = $1 THEN 'current' ELSE 'base' END AS wh
	      FROM draft_files df JOIN drafts d ON d.draft_id = df.draft_id JOIN paths p ON p.path_id = df.path_id
	     WHERE df.new_blob = $1 OR df.base_blob = $1
	    UNION ALL
	    SELECT DISTINCT ON (r.draft_id, r.path_id) r.draft_id, d.state, p.path, r.rev, 'revision'
	      FROM draft_file_revs r JOIN drafts d ON d.draft_id = r.draft_id JOIN paths p ON p.path_id = r.path_id
	     WHERE (r.new_blob = $1 OR r.base_blob = $1)
	       AND NOT EXISTS (SELECT 1 FROM draft_files df WHERE df.draft_id = r.draft_id AND df.path_id = r.path_id AND (df.new_blob = $1 OR df.base_blob = $1))
	    UNION ALL
	    SELECT x.draft_id, d.state, p.path, x.rev, 'conflict'
	      FROM draft_conflicts x JOIN drafts d ON d.draft_id = x.draft_id JOIN paths p ON p.path_id = x.path_id
	     WHERE x.base_blob = $1 OR x.target_blob = $1 OR x.draft_blob = $1
	    UNION ALL
	    SELECT u.draft_id, coalesce(d.state, 0), '', 0, 'upload'
	      FROM uploads u LEFT JOIN drafts d ON d.draft_id = u.draft_id
	     WHERE u.sha256 = $1 AND u.state <> 4
	  ) z ORDER BY draft_id, path, wh LIMIT $2`, h[:], lim+1)
	if err != nil {
		return plan, false, internal(err, "read drafts")
	}
	for rows.Next() {
		var r core.PurgeDraftRef
		var st int16
		if err := rows.Scan(&r.DraftID, &st, &r.Path, &r.Rev, &r.Where); err != nil {
			rows.Close()
			return plan, false, internal(err, "scan draft reference")
		}
		r.State = core.DraftState(st)
		plan.Drafts = append(plan.Drafts, r)
	}
	rows.Close()
	if trunc(len(plan.Drafts)) {
		plan.Drafts = plan.Drafts[:lim]
	}
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM uploads WHERE sha256 = $1`, h[:]).Scan(&plan.Uploads); err != nil {
		return plan, false, internal(err, "count uploads")
	}
	// git commits whose tree holds the content: git_map rows of a line at a
	// version inside one of its intervals.
	rows, err = tx.Query(ctx, `SELECT DISTINCT re.name, g.git_sha, r.name, g.seq, g.relation
	  FROM path_versions pv JOIN git_map g ON g.ref_id = pv.ref_id AND g.seq >= pv.from_seq AND (pv.to_seq IS NULL OR g.seq < pv.to_seq)
	  JOIN refs r ON r.ref_id = g.ref_id JOIN repos re ON re.repo_id = g.repo_id
	  WHERE pv.blob = $1 ORDER BY g.seq, re.name, g.git_sha LIMIT $2`, h[:], lim+1)
	if err != nil {
		return plan, false, internal(err, "read git commits")
	}
	for rows.Next() {
		var gc core.PurgeGitCommit
		var sha []byte
		var rel int16
		if err := rows.Scan(&gc.Repo, &sha, &gc.Ref, &gc.Seq, &rel); err != nil {
			rows.Close()
			return plan, false, internal(err, "scan git commit")
		}
		copy(gc.GitSHA[:], sha)
		gc.Relation = core.GitRelation(rel)
		plan.GitCommits = append(plan.GitCommits, gc)
	}
	rows.Close()
	if trunc(len(plan.GitCommits)) {
		plan.GitCommits = plan.GitCommits[:lim]
	}
	if err := rows.Err(); err != nil {
		return plan, false, internal(err, "read git commits")
	}
	return plan, found, nil
}

// bundleKeys are the cold backup bundle keys (gitbridge.BundleKey and
// LegacyBundleKey: backup/bundles/[l{level}/]<repo>/<UTC date>.bundle) of
// the repos h was in, one per level and day from the day it first entered
// a line to today. Bundles have no listing (the object store interface has
// none), so the days are tried one by one.
func (s *Service) bundleKeys(ctx context.Context, h core.Hash, plan core.PurgePlan) ([]string, error) {
	if len(plan.Versions) == 0 {
		return nil, nil
	}
	var first *time.Time
	if err := s.pool.QueryRow(ctx, `SELECT min(c.created_at) FROM path_versions pv
	  JOIN changesets c ON c.ref_id = pv.ref_id AND c.seq = pv.from_seq WHERE pv.blob = $1`, h[:]).Scan(&first); err != nil {
		return nil, internal(err, "first version")
	}
	if first == nil {
		return nil, nil
	}
	repos, err := s.loadRepos(ctx, s.pool)
	if err != nil {
		return nil, err
	}
	names := map[string]bool{}
	for _, v := range plan.Versions {
		if r := repoOf(repos, v.Path); r != nil {
			names[r.name] = true
		}
	}
	const maxDays = 3660
	day := first.UTC().Truncate(24 * time.Hour)
	today := s.now().Truncate(24 * time.Hour)
	if today.Sub(day) > maxDays*24*time.Hour {
		day = today.Add(-maxDays * 24 * time.Hour)
	}
	var keys []string
	for name := range names {
		for d := day; !d.After(today); d = d.Add(24 * time.Hour) {
			date := d.Format("2006-01-02")
			keys = append(keys, "backup/bundles/"+name+"/"+date+".bundle")
			for _, ld := range s.levels.Levels {
				keys = append(keys, "backup/bundles/l"+strconv.Itoa(int(ld.ID))+"/"+name+"/"+date+".bundle")
			}
		}
	}
	sort.Strings(keys)
	return keys, nil
}

// existing keeps the keys that exist, checking putParallel at a time.
func (s *Service) existing(ctx context.Context, keys []string) ([]string, error) {
	if s.objects == nil || len(keys) == 0 {
		return nil, nil
	}
	ok := make([]bool, len(keys))
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(putParallel)
	for i, k := range keys {
		g.Go(func() error {
			e, err := s.objects.Exists(gctx, k)
			ok[i] = e
			return err
		})
	}
	if err := g.Wait(); err != nil {
		return nil, &core.Error{Code: apierr.Unavailable, Message: "object storage check failed", Cause: err}
	}
	var out []string
	for i, k := range keys {
		if ok[i] {
			out = append(out, k)
		}
	}
	return out, nil
}

// withBundles fills plan.Bundles.
func (s *Service) withBundles(ctx context.Context, plan *core.PurgePlan) error {
	keys, err := s.bundleKeys(ctx, plan.Blob, *plan)
	if err != nil {
		return err
	}
	found, err := s.existing(ctx, keys)
	if err != nil {
		return err
	}
	plan.Bundles = found
	return nil
}

// ---------- PreviewPurge ----------

// PreviewPurge implements core.Purger.
func (s *Service) PreviewPurge(ctx context.Context, c core.Caller, t core.PurgeTarget) (core.PurgePlan, error) {
	if err := purgeAccess(c); err != nil {
		return core.PurgePlan{}, err
	}
	h, err := s.purgeTarget(ctx, c, t)
	if err != nil {
		return core.PurgePlan{}, err
	}
	plan, found, err := s.purgePlan(ctx, s.pool, h)
	if err != nil {
		return plan, err
	}
	if plan.Purged, err = purgeRecord(ctx, s.pool, h, false); err != nil {
		return plan, err
	}
	if !found && plan.Purged == nil {
		return core.PurgePlan{}, cerrf(apierr.NotFound, "content %s is not stored here", wHash(h))
	}
	if err := s.purgeLevels(c, h, plan.Levels); err != nil {
		return core.PurgePlan{}, err
	}
	if err := s.withBundles(ctx, &plan); err != nil {
		return plan, err
	}
	return plan, nil
}

// ---------- Purge ----------

// Purge implements core.Purger.
func (s *Service) Purge(ctx context.Context, c core.Caller, req core.PurgeRequest) (core.PurgeResult, error) {
	target := "blob"
	if req.Target.Blob != nil {
		target = "blob/" + wHash(*req.Target.Blob)
	}
	res, err := s.purge(ctx, c, req)
	if err != nil {
		if req.Target.Blob == nil && res.Record.Blob != (core.Hash{}) {
			target = "blob/" + wHash(res.Record.Blob)
		}
		s.auditDenied(ctx, c, "blob.purge", target, req.Idem, err)
	}
	return res, err
}

func (s *Service) purge(ctx context.Context, c core.Caller, req core.PurgeRequest) (core.PurgeResult, error) {
	var res core.PurgeResult
	if err := purgeAccess(c); err != nil {
		return res, err
	}
	reason := strings.TrimSpace(req.Reason)
	switch {
	case reason == "":
		return res, cerr(apierr.InvalidArgument, "reason is required: say why this content must go")
	case !utf8.ValidString(reason):
		return res, cerr(apierr.InvalidArgument, "reason must be UTF-8")
	case utf8.RuneCountInString(reason) > core.MaxPurgeReason:
		return res, cerrf(apierr.InvalidArgument, "reason must be at most %d characters", core.MaxPurgeReason)
	}
	h, err := s.purgeTarget(ctx, c, req.Target)
	if err != nil {
		return res, err
	}
	res.Record.Blob = h

	// Step 1: mark.
	var rec *core.PurgeRecord
	now := s.now()
	err = s.inTx(ctx, func(tx pgx.Tx, st *txState) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, purgeLockKey(h)); err != nil {
			return internal(err, "take purge lock")
		}
		var err error
		if rec, err = purgeRecord(ctx, tx, h, true); err != nil {
			return err
		}
		plan, found, err := s.purgePlan(ctx, tx, h)
		if err != nil {
			return err
		}
		res.Plan = plan
		if rec != nil {
			// Purged before: finished (Already), or marked by a purge that
			// stopped before its object step, which this one completes.
			res.Already = rec.Done
			plan.Purged = rec
			res.Plan = plan
			return s.purgeLevels(c, h, plan.Levels)
		}
		if !found {
			return cerrf(apierr.NotFound, "content %s is not stored here", wHash(h))
		}
		if err := s.purgeLevels(c, h, plan.Levels); err != nil {
			return err
		}
		if len(plan.Blocked) > 0 {
			return withDetails(cerrf(apierr.ContentInUse, "content %s is still at the head of main in %d file(s), first %s: change or delete them on main, then purge again",
				wHash(h), len(plan.Blocked), plan.Blocked[0]), &core.ContentInUseDetails{Blob: h, Paths: plan.Blocked, Truncated: plan.Truncated})
		}
		if _, err := tx.Exec(ctx, `UPDATE blobs SET purged_at = $2, reclaim_after = NULL WHERE sha256 = $1 AND purged_at IS NULL`, h[:], now); err != nil {
			return internal(err, "mark blobs purged")
		}
		if _, err := tx.Exec(ctx, `UPDATE uploads SET state = 5 WHERE sha256 = $1 AND state IN (1, 2, 3)`, h[:]); err != nil {
			return internal(err, "void uploads")
		}
		levels := make([]any, len(plan.Levels))
		for i, l := range plan.Levels {
			levels[i] = int(l)
		}
		a := auditFor(c, now, "blob.purge", "blob/"+wHash(h), req.Idem)
		// No paths: they may name restricted directories (13.11 does the
		// same for retention.prune); counts and the hash only.
		a.Detail = map[string]any{"reason": reason, "size": plan.Size, "git_sha1": hex.EncodeToString(plan.GitSHA1[:]),
			"levels": levels, "versions": len(plan.Versions), "drafts": len(plan.Drafts), "uploads": plan.Uploads,
			"git_commits": len(plan.GitCommits), "truncated": plan.Truncated}
		id, err := appendAudit(ctx, tx, a)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO purges (sha256, audit_id, purged_at, principal, key_id, reason, size, git_sha1, state)
		  VALUES ($1, $2, $3, $4, $5, $6, $7, $8, 1)`, h[:], id, now, c.Principal, nullStr(c.KeyID), reason, plan.Size, plan.GitSHA1[:]); err != nil {
			return internal(err, "record purge")
		}
		rec = &core.PurgeRecord{ID: id, Blob: h, Size: plan.Size, GitSHA1: plan.GitSHA1, PurgedAt: now, Principal: c.Principal, KeyID: c.KeyID, Reason: reason}
		paths := purgeEventPaths(plan)
		truncated := len(paths) > core.EventFilesLimit
		if truncated {
			paths = paths[:core.EventFilesLimit]
		}
		return s.emit(ctx, tx, st, c, now, outboxEvent{typ: core.EventBlobPurged, paths: paths,
			payload: map[string]any{"blob": wHash(h), "record": id, "purged_at": wTime(now), "paths": paths, "paths_truncated": truncated}})
	})
	if err != nil {
		return res, err
	}
	res.Record = *rec
	if err := s.purgePoint("purge:marked"); err != nil {
		return res, err
	}

	// Step 2: objects. The plan's bundles are looked up now, after the
	// mark: nothing new can be bundled with the content from here on
	// (export of it fails with PURGED).
	if err := s.withBundles(ctx, &res.Plan); err != nil {
		return res, err
	}
	del, err := s.deletePurgedObjects(ctx, h, res.Plan.Bundles)
	res.Deleted = del
	if err != nil {
		return res, err
	}
	if err := s.purgePoint("purge:objects"); err != nil {
		return res, err
	}

	// Step 3: done.
	report, _ := json.Marshal(map[string]any{"objects": del.Objects, "versions": del.Versions, "bundles": del.Bundles})
	done := s.now()
	err = s.inTx(ctx, func(tx pgx.Tx, _ *txState) error {
		if _, err := tx.Exec(ctx, `UPDATE blobs b SET purged_at = pu.purged_at, reclaim_after = NULL
		  FROM purges pu WHERE b.sha256 = $1 AND pu.sha256 = b.sha256 AND b.purged_at IS NULL`, h[:]); err != nil {
			return internal(err, "mark blobs purged")
		}
		if !rec.Done {
			if _, err := tx.Exec(ctx, `UPDATE purges SET state = 2, done_at = $2, report = $3::jsonb WHERE sha256 = $1 AND state = 1`, h[:], done, string(report)); err != nil {
				return internal(err, "finish purge")
			}
			rec.Done, rec.DoneAt = true, &done
		}
		res.Record = *rec
		if err := saveIdem(ctx, tx, req.Idem, res, nil); err != nil {
			return err
		}
		if !res.Already {
			return nil
		}
		// A purge of purged content is logged too, as unchanged (7.14).
		a := auditFor(c, done, "blob.purge", "blob/"+wHash(h), req.Idem)
		a.Result = core.AuditUnchanged
		a.Detail = map[string]any{"record": rec.ID, "objects": del.Objects, "bundles": len(del.Bundles)}
		_, err := appendAudit(ctx, tx, a)
		return err
	})
	if err != nil {
		return res, err
	}
	return res, nil
}

func (s *Service) purgePoint(stage string) error {
	if s.purgeHook == nil {
		return nil
	}
	return s.purgeHook(stage)
}

// purgeEventPaths are the paths of plan, sorted and once each.
func purgeEventPaths(plan core.PurgePlan) []string {
	set := map[string]bool{}
	for _, v := range plan.Versions {
		set[v.Path] = true
	}
	for _, d := range plan.Drafts {
		if d.Path != "" {
			set[d.Path] = true
		}
	}
	out := make([]string, 0, len(set))
	for p := range set {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

// deletePurgedObjects deletes every key hum can name for h: the blob at
// every configured level in both compressions (and their older versions in
// versioned buckets), every staging upload of h, and bundles. It counts
// keys that existed. The first failure is returned as UNAVAILABLE after
// the rest were tried; the purge stays unfinished and a retry runs this
// again.
func (s *Service) deletePurgedObjects(ctx context.Context, h core.Hash, bundles []string) (core.PurgeDeleted, error) {
	var out core.PurgeDeleted
	if s.objects == nil {
		return out, nil
	}
	var keys []string
	for _, ld := range s.levels.Levels {
		keys = append(keys, blobKey(h, int16(ld.ID), 0), blobKey(h, int16(ld.ID), 1))
	}
	rows, err := s.pool.Query(ctx, `SELECT staging_key FROM uploads WHERE sha256 = $1 ORDER BY staging_key`, h[:])
	if err != nil {
		return out, internal(err, "read uploads")
	}
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			rows.Close()
			return out, internal(err, "scan upload")
		}
		keys = append(keys, k)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return out, internal(err, "read uploads")
	}
	isBundle := map[string]bool{}
	for _, b := range bundles {
		isBundle[b] = true
		keys = append(keys, b)
	}
	vd, _ := s.objects.(core.ObjectVersionDeleter)
	var mu sync.Mutex
	var firstErr error
	g, gctx := errgroup.WithContext(context.WithoutCancel(ctx))
	g.SetLimit(putParallel)
	for _, k := range keys {
		g.Go(func() error {
			fail := func(err error) {
				mu.Lock()
				if firstErr == nil {
					firstErr = fmt.Errorf("%s: %w", k, err)
				}
				mu.Unlock()
			}
			ok, err := s.objects.Exists(gctx, k)
			if err != nil {
				fail(err)
				return nil
			}
			if err := s.objects.Delete(gctx, k); err != nil {
				fail(err)
				return nil
			}
			n := 0
			if vd != nil {
				if n, err = vd.DeleteVersions(gctx, k); err != nil {
					fail(err)
					return nil
				}
			}
			mu.Lock()
			out.Versions += n
			switch {
			case ok && isBundle[k]:
				out.Bundles = append(out.Bundles, k)
			case ok:
				out.Objects++
			}
			mu.Unlock()
			return nil
		})
	}
	_ = g.Wait()
	sort.Strings(out.Bundles)
	if firstErr != nil {
		return out, &core.Error{Code: apierr.Unavailable, Message: "some objects of the purged content could not be deleted; purge again to finish", Cause: firstErr}
	}
	return out, nil
}
