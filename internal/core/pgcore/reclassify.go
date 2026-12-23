package pgcore

import (
	"context"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

// The reclassify job (4.7 of #118, 13.4, DECISIONS D43): after a merge
// changes the level of a prefix (K-1 writes one reclassify_jobs row per
// changed prefix), every content under the prefix is stored again at the
// level of its path under the current policy.
//
// One ReclassifyStep is one batch of the oldest open job (state 1 or 2):
//
//   - phase 1, history: the next file paths under the prefix after
//     cursor_path (paths.path_id order), every blob of every path_versions
//     row of those paths on every line (main, legacy/*);
//   - phase 2, drafts: the next drafts after cursor_text (draft_id order)
//     that touch the prefix, every blob column of their draft_files,
//     draft_file_revs and draft_conflicts rows under it;
//   - done: state 3, finished_at, a reclassify.done event and audit row.
//
// The target of each content is the level of its path under the current
// policy, not the job's to_level: a job on a parent prefix also covers
// sub-prefixes that kept a level of their own, and a later policy change
// may have moved a path again. A (sha256, level) pair that already has a
// blobs row is skipped, whatever its state; a pair whose content has no
// live row left (reclaimed by retention or purged, 13.11) is skipped too,
// since there is nothing to copy.
//
// Counts. A reference is one content of one place: in phase 1 a
// (path, content) on any line, in phase 2 a (draft, path, content). Every
// reference under the prefix is looked at exactly once per run, since the
// cursors split the paths and the drafts into disjoint batches and only a
// committed batch adds to the counts. copied is the number of blobs rows
// the job inserted; skipped is every other reference looked at (its pair
// was already there, possibly copied for an earlier reference of the same
// content, or had nothing live to copy from). So copied + skipped is the
// number of references under the prefix, the same on every run whatever
// crashes, retries or lease takeovers happened; a second run has copied 0.
// The same content at the same level in two places counts once in copied
// and once in skipped.
//
// Objects are copied from a live row at another level outside any
// transaction (storeObjects). The batch transaction then renews the
// reclassify lease and checks it is still ours, checks the job is still
// running at the cursor this batch started from and that the policy did
// not change since the batch read it, locks the source rows and inserts
// the blobs rows (ON CONFLICT DO NOTHING) and moves the cursor. Any
// failure leaves the cursor where it was, writes last_error, and the next
// step redoes the batch: copies are content addressed and rows are
// inserted idempotently. A redone batch copies its objects again (at most
// once more per pair and failure); it never adds a row twice.
//
// Lock order with the retention jobs (#119). The batch transaction locks,
// in this order: the leases row, the reclassify_jobs row, then the blobs
// rows it copied from, FOR SHARE, in one statement in (sha256, level)
// order, the order reviveBlobs (R4) locks blobs rows in, and only then
// inserts levels_used and blobs rows. Under the lock it reads each source
// again: a source that the reclaim job (R5) reclaimed, or that was purged,
// after the copy is not registered, and its pairs count as skipped. The
// object copied from it stays at the target key without a row; nothing
// reads an object without a row, and a later archive of the pair writes it
// again. Registering it would bring back content that retention or a purge
// took away. R5 takes its blobs row locks FOR UPDATE SKIP LOCKED, so it
// skips a source this transaction holds and never waits on it; this
// transaction may wait for R5 or a writer to commit, and they wait on
// nothing it holds, so there is no cycle. Writers keep that true as long
// as they lock blobs rows before they insert any blobs row in the same
// transaction.
//
// Uploads that are not attached to a path yet are not moved (4.7 step 4):
// an upload is archived at its path's level under the current policy when
// a change attaches it (promoteUploads), and its staging object goes when
// the draft ends. Rewriting staging_key without moving the object would
// lose it, so phase 2 leaves uploads alone.
//
// A job that a newer job on the same prefix superseded (state 4, set by
// the merge, 4.2 step 7) stops where it is; copies already made stay.

const (
	// reclassifyLease is the leases row the job runs under (6.8).
	reclassifyLease = "reclassify"
	// ReclassifyLeaseTTL is how long the lease lasts without a batch
	// renewing it. A batch longer than this may lose the lease to another
	// instance; its transaction then finds the lease gone and rolls back.
	ReclassifyLeaseTTL = 2 * time.Minute
	// ReclassifyBatch is the number of paths (phase 1) or drafts (phase 2)
	// one step reads, and the default budget.
	ReclassifyBatch = 500
)

// errLeaseLost: another instance holds the reclassify lease now.
var errLeaseLost = errors.New("reclassify lease lost")

// errBatchStale: the job or the policy changed while the batch ran; the
// next step starts over from the table.
var errBatchStale = errors.New("reclassify batch is stale")

type reclassifyJob struct {
	id         string
	prefix     string
	from, to   core.Level
	sourceSeq  int64
	state      core.ReclassifyState
	phase      int16
	cursorPath int64
	cursorText *string
	copied     int64
	skipped    int64
}

// defaultHolder is "<host>-<8 random hex>" (Config.LeaseHolder).
func defaultHolder(r io.Reader) string {
	host, _ := os.Hostname()
	if host == "" {
		host = "humd"
	}
	var b [4]byte
	_, _ = io.ReadFull(r, b[:])
	return host + "-" + hex.EncodeToString(b[:])
}

// ReclassifyStep does one batch of the oldest open job (see above) and
// reports done when there is nothing for this instance to do now: no open
// job, or another instance holds the reclassify lease. budget caps the
// (content, level) pairs one batch looks at; a single path or draft with
// more is still done in one batch. budget <= 0 means ReclassifyBatch.
func (s *Service) ReclassifyStep(ctx context.Context, now time.Time, budget int) (bool, error) {
	// clock is the step's now moved on by the time the step has taken
	// (monotonic), so a batch transaction that runs after a long copy
	// renews the lease from when it runs, not from when the step began.
	start := time.Now()
	clock := func() time.Time { return now.Add(time.Since(start)).UTC().Truncate(time.Microsecond) }
	now = now.UTC().Truncate(time.Microsecond)
	if budget <= 0 {
		budget = ReclassifyBatch
	}
	ok, err := s.acquireReclassifyLease(ctx, now)
	if err != nil || !ok {
		return true, err
	}
	j, found, err := s.startReclassifyJob(ctx, now)
	switch {
	case errors.Is(err, errLeaseLost):
		return true, nil
	case err != nil:
		return false, err
	case !found:
		_, err := s.pool.Exec(ctx, `DELETE FROM leases WHERE name = $1 AND holder = $2`, reclassifyLease, s.holder)
		return true, internal(err, "release reclassify lease")
	}
	err = s.reclassifyBatch(ctx, clock, j, budget)
	switch {
	case errors.Is(err, errLeaseLost):
		return true, nil
	case errors.Is(err, errBatchStale):
		return false, nil
	case err != nil:
		s.noteReclassifyError(ctx, j.id, err)
		return false, err
	}
	return false, nil
}

// acquireReclassifyLease takes or renews the lease until now+TTL: the upsert
// of internal/store's acquireLease, with the step's now instead of the
// database clock.
func (s *Service) acquireReclassifyLease(ctx context.Context, now time.Time) (bool, error) {
	var one int
	err := s.pool.QueryRow(ctx, `INSERT INTO leases AS l (name, holder, until) VALUES ($1, $2, $3)
	  ON CONFLICT (name) DO UPDATE SET holder = EXCLUDED.holder, until = EXCLUDED.until, version = l.version + 1
	  WHERE l.holder = EXCLUDED.holder OR l.until <= $4
	  RETURNING 1`, reclassifyLease, s.holder, now.Add(ReclassifyLeaseTTL), now).Scan(&one)
	if isNoRows(err) {
		return false, nil
	}
	if err != nil {
		return false, internal(err, "acquire reclassify lease")
	}
	return true, nil
}

// renewReclassifyLease is the first statement of every job transaction
// (the #79 job-lease check): renew, and fail when another holder took
// over. The row lock it takes lasts until commit, so a takeover waits for
// this batch.
func (s *Service) renewReclassifyLease(ctx context.Context, tx pgx.Tx, now time.Time) error {
	tag, err := tx.Exec(ctx, `UPDATE leases SET until = $3, version = version + 1 WHERE name = $1 AND holder = $2`,
		reclassifyLease, s.holder, now.Add(ReclassifyLeaseTTL))
	if err != nil {
		return internal(err, "renew reclassify lease")
	}
	if tag.RowsAffected() != 1 {
		return errLeaseLost
	}
	return nil
}

const reclassifyColumns = `job_id, prefix, from_level, to_level, source_seq, state, phase, cursor_path, cursor_text, copied, skipped`

func scanReclassify(r pgx.Row) (reclassifyJob, error) {
	var j reclassifyJob
	var from, to, state int16
	err := r.Scan(&j.id, &j.prefix, &from, &to, &j.sourceSeq, &state, &j.phase, &j.cursorPath, &j.cursorText, &j.copied, &j.skipped)
	j.from, j.to, j.state = core.Level(from), core.Level(to), core.ReclassifyState(state)
	return j, err
}

// startReclassifyJob takes the oldest open job and marks it running. Jobs
// of one merge share created_at and go in prefix order.
func (s *Service) startReclassifyJob(ctx context.Context, now time.Time) (reclassifyJob, bool, error) {
	var j reclassifyJob
	found := false
	err := s.inTx(ctx, func(tx pgx.Tx, _ *txState) error {
		if err := s.renewReclassifyLease(ctx, tx, now); err != nil {
			return err
		}
		var err error
		j, err = scanReclassify(tx.QueryRow(ctx, `UPDATE reclassify_jobs SET state = 2
		  WHERE job_id = (SELECT job_id FROM reclassify_jobs WHERE state IN (1, 2) ORDER BY created_at, prefix, job_id LIMIT 1 FOR UPDATE)
		  RETURNING `+reclassifyColumns))
		if isNoRows(err) {
			return nil
		}
		if err != nil {
			return internal(err, "start reclassify job")
		}
		found = true
		return nil
	})
	return j, found, err
}

// noteReclassifyError keeps a short reason on the job for GET
// /admin/reclassifications; the job stays open and resumes from its cursor.
// The reason is the code and message of the core.Error, never its cause,
// which may carry object store keys, endpoints or SQL; the step returns the
// whole error, and humd's reclassify loop logs it. A step cut short by
// shutdown (the context ended) records nothing: it is not a failure of
// the job.
func (s *Service) noteReclassifyError(ctx context.Context, jobID string, cause error) {
	if ctx.Err() != nil || errors.Is(cause, context.Canceled) || errors.Is(cause, context.DeadlineExceeded) {
		return
	}
	_, _ = s.pool.Exec(context.WithoutCancel(ctx), `UPDATE reclassify_jobs SET last_error = $2 WHERE job_id = $1 AND state IN (1, 2)`,
		jobID, reclassifyReason(cause))
}

// reclassifyReason is what last_error shows for err: "CODE: message" of a
// core.Error, cut to 200 bytes; any other error is an internal error.
func reclassifyReason(err error) string {
	var ce *core.Error
	if !errors.As(err, &ce) {
		return string(apierr.Internal) + ": internal error"
	}
	msg := string(ce.Code) + ": " + ce.Message
	if len(msg) > 200 {
		msg = msg[:200]
		for !utf8.ValidString(msg) {
			msg = msg[:len(msg)-1]
		}
	}
	return msg
}

// reclassifyBatch is one batch of job j (phase 1, phase 2, or finishing).
// clock gives the time the batch transaction renews the lease from.
func (s *Service) reclassifyBatch(ctx context.Context, clock func() time.Time, j reclassifyJob, budget int) error {
	snap, err := s.Policy(ctx)
	if err != nil {
		return err
	}
	var b reclassifyWork
	if j.phase == 1 {
		b, err = s.historyBatch(ctx, snap, j, budget)
	} else {
		b, err = s.draftBatch(ctx, snap, j, budget)
	}
	if err != nil {
		return err
	}
	items, err := s.reclassifyPlan(ctx, b.pairs)
	if err != nil {
		return err
	}
	// storeObjects sets meta.level to the target; keep the source level.
	src := make(map[blobAt]int16, len(items))
	for _, it := range items {
		src[it.at] = it.meta.level
	}
	_, register, err := s.storeObjects(ctx, s.pool, items)
	if err != nil {
		return err
	}
	if s.afterReclassifyCopy != nil {
		s.afterReclassifyCopy()
	}
	now := clock()
	return s.inTx(ctx, func(tx pgx.Tx, st *txState) error {
		if err := s.renewReclassifyLease(ctx, tx, now); err != nil {
			return err
		}
		cur, err := scanReclassify(tx.QueryRow(ctx, `SELECT `+reclassifyColumns+` FROM reclassify_jobs WHERE job_id = $1 FOR UPDATE`, j.id))
		if err != nil {
			return internal(err, "lock reclassify job")
		}
		if cur.state != core.ReclassifyRunning || cur.phase != j.phase || cur.cursorPath != j.cursorPath || !sameText(cur.cursorText, j.cursorText) {
			return errBatchStale // superseded, or another batch moved it
		}
		if moved, err := policyMoved(ctx, tx, snap.Version()); err != nil {
			return err
		} else if moved {
			return errBatchStale // targets were judged on an older policy
		}
		register, err = lockLiveSources(ctx, tx, register, src)
		if err != nil {
			return err
		}
		if s.afterReclassifyLock != nil {
			s.afterReclassifyLock()
		}
		n, err := s.registerBlobs(ctx, tx, register)
		if err != nil {
			return err
		}
		// Every other reference is skipped: pairs the plan left out, those
		// whose source went before the lock, and rows a concurrent archive
		// inserted first (see Counts above).
		copied, skip := n, b.refs-n
		switch {
		case !b.end && j.phase == 1:
			_, err = tx.Exec(ctx, `UPDATE reclassify_jobs SET cursor_path = $2, copied = copied + $3, skipped = skipped + $4, last_error = NULL WHERE job_id = $1`,
				j.id, b.cursorPath, copied, skip)
		case !b.end:
			_, err = tx.Exec(ctx, `UPDATE reclassify_jobs SET cursor_text = $2, copied = copied + $3, skipped = skipped + $4, last_error = NULL WHERE job_id = $1`,
				j.id, b.cursorText, copied, skip)
		case j.phase == 1:
			_, err = tx.Exec(ctx, `UPDATE reclassify_jobs SET phase = 2, cursor_text = NULL, last_error = NULL WHERE job_id = $1`, j.id)
		default:
			return s.finishReclassify(ctx, tx, st, cur, now)
		}
		return internal(err, "advance reclassify job")
	})
}

func sameText(a, b *string) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

// finishReclassify is the last transaction of a job (4.7 step 5).
func (s *Service) finishReclassify(ctx context.Context, tx pgx.Tx, st *txState, j reclassifyJob, now time.Time) error {
	if _, err := tx.Exec(ctx, `UPDATE reclassify_jobs SET state = 3, finished_at = $2, last_error = NULL WHERE job_id = $1`, j.id, now); err != nil {
		return internal(err, "finish reclassify job")
	}
	a := auditFor(systemCaller, now, "reclassify.done", j.prefix, nil)
	a.Detail = map[string]any{"job_id": j.id, "from": int(j.from), "to": int(j.to), "source_seq": j.sourceSeq,
		"copied": j.copied, "skipped": j.skipped}
	if _, err := appendAudit(ctx, tx, a); err != nil {
		return err
	}
	// Filtered by the prefix like every event (D38).
	return s.emit(ctx, tx, st, systemCaller, now, outboxEvent{typ: core.EventReclassifyDone, paths: []string{j.prefix},
		payload: map[string]any{"job_id": j.id, "prefix": j.prefix, "to": int(j.to)}})
}

// reclassifyWork is what one batch looks at.
type reclassifyWork struct {
	pairs      []blobAt // distinct (content, target level)
	refs       int64    // references the pairs stand for (see Counts above)
	end        bool     // nothing left in this phase: pairs is empty
	cursorPath int64    // phase 1: last path_id of the batch
	cursorText string   // phase 2: last draft_id of the batch
}

// pairBudget collects the pairs of groups (a path, a draft) in order while
// they fit in budget; the first group always goes in, so every batch moves
// the cursor.
type pairBudget struct {
	budget int
	seen   map[blobAt]bool
	pairs  []blobAt
}

func (p *pairBudget) fits(group []blobAt) bool {
	if len(p.pairs) == 0 {
		return true
	}
	n := 0
	for _, at := range group {
		if !p.seen[at] {
			n++
		}
	}
	return len(p.pairs)+n <= p.budget
}

func (p *pairBudget) add(group []blobAt) {
	for _, at := range group {
		if !p.seen[at] {
			p.seen[at] = true
			p.pairs = append(p.pairs, at)
		}
	}
}

// historyBatch is phase 1: the next paths under the prefix and their
// contents on every line.
func (s *Service) historyBatch(ctx context.Context, snap core.PolicySnapshot, j reclassifyJob, budget int) (reclassifyWork, error) {
	var w reclassifyWork
	rows, err := s.pool.Query(ctx, `SELECT path_id, path FROM paths
	  WHERE NOT is_dir AND path LIKE $1 AND path_id > $2 ORDER BY path_id LIMIT $3`,
		likePrefix(j.prefix), j.cursorPath, min(budget, ReclassifyBatch))
	if err != nil {
		return w, internal(err, "list reclassify paths")
	}
	type pathRow struct {
		id   int64
		path string
	}
	var ps []pathRow
	for rows.Next() {
		var p pathRow
		if err := rows.Scan(&p.id, &p.path); err != nil {
			rows.Close()
			return w, internal(err, "scan path")
		}
		ps = append(ps, p)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return w, internal(err, "list reclassify paths")
	}
	if len(ps) == 0 {
		w.end = true
		return w, nil
	}
	ids := make([]int64, len(ps))
	for i, p := range ps {
		ids[i] = p.id
	}
	// Every line: legacy/* history is read with the current policy too.
	rows, err = s.pool.Query(ctx, `SELECT DISTINCT pv.path_id, pv.blob FROM refs r
	  JOIN path_versions pv ON pv.ref_id = r.ref_id AND pv.path_id = ANY($1)`, ids)
	if err != nil {
		return w, internal(err, "read reclassify versions")
	}
	blobs := map[int64][]core.Hash{}
	for rows.Next() {
		var id int64
		var b []byte
		if err := rows.Scan(&id, &b); err != nil {
			rows.Close()
			return w, internal(err, "scan version")
		}
		blobs[id] = append(blobs[id], mustHash(b))
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return w, internal(err, "read reclassify versions")
	}
	pb := &pairBudget{budget: budget, seen: map[blobAt]bool{}}
	for _, p := range ps {
		lv := snap.LevelOf(p.path)
		group := make([]blobAt, 0, len(blobs[p.id]))
		for _, h := range blobs[p.id] {
			group = append(group, blobAt{h, lv})
		}
		if !pb.fits(group) {
			break
		}
		pb.add(group)
		w.refs += int64(len(group))
		w.cursorPath = p.id
	}
	w.pairs = pb.pairs
	return w, nil
}

// draftBatch is phase 2: the next drafts that touch the prefix and their
// contents under it, in every revision and conflict.
func (s *Service) draftBatch(ctx context.Context, snap core.PolicySnapshot, j reclassifyJob, budget int) (reclassifyWork, error) {
	var w reclassifyWork
	after := ""
	if j.cursorText != nil {
		after = *j.cursorText
	}
	like := likePrefix(j.prefix)
	rows, err := s.pool.Query(ctx, `SELECT draft_id FROM (
	    SELECT f.draft_id FROM draft_files f JOIN paths p ON p.path_id = f.path_id WHERE p.path LIKE $1 AND f.draft_id > $2
	    UNION SELECT r.draft_id FROM draft_file_revs r JOIN paths p ON p.path_id = r.path_id WHERE p.path LIKE $1 AND r.draft_id > $2
	    UNION SELECT c.draft_id FROM draft_conflicts c JOIN paths p ON p.path_id = c.path_id WHERE p.path LIKE $1 AND c.draft_id > $2
	  ) x ORDER BY draft_id LIMIT $3`, like, after, min(budget, ReclassifyBatch))
	if err != nil {
		return w, internal(err, "list reclassify drafts")
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return w, internal(err, "scan draft")
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return w, internal(err, "list reclassify drafts")
	}
	if len(ids) == 0 {
		w.end = true
		return w, nil
	}
	rows, err = s.pool.Query(ctx, `SELECT DISTINCT x.draft_id, p.path, x.h FROM (
	    SELECT draft_id, path_id, unnest(ARRAY[base_blob, new_blob]) AS h FROM draft_files WHERE draft_id = ANY($1)
	    UNION ALL SELECT draft_id, path_id, unnest(ARRAY[base_blob, new_blob]) FROM draft_file_revs WHERE draft_id = ANY($1)
	    UNION ALL SELECT draft_id, path_id, unnest(ARRAY[base_blob, target_blob, draft_blob]) FROM draft_conflicts WHERE draft_id = ANY($1)
	  ) x JOIN paths p ON p.path_id = x.path_id
	  WHERE x.h IS NOT NULL AND p.path LIKE $2`, ids, like)
	if err != nil {
		return w, internal(err, "read reclassify drafts")
	}
	groups := map[string][]blobAt{}
	for rows.Next() {
		var id, path string
		var b []byte
		if err := rows.Scan(&id, &path, &b); err != nil {
			rows.Close()
			return w, internal(err, "scan draft content")
		}
		groups[id] = append(groups[id], blobAt{mustHash(b), snap.LevelOf(path)})
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return w, internal(err, "read reclassify drafts")
	}
	pb := &pairBudget{budget: budget, seen: map[blobAt]bool{}}
	for _, id := range ids {
		if !pb.fits(groups[id]) {
			break
		}
		pb.add(groups[id])
		w.refs += int64(len(groups[id]))
		w.cursorText = id
	}
	w.pairs = pb.pairs
	return w, nil
}

// reclassifyPlan decides each pair: skip it when a row (h, L) exists in
// any state (a reclaimed or purged row at L is left to the retention job,
// as in ensureBlobsAt), or when no live row of h is left to copy from;
// otherwise copy from a live row at another level (the highest).
func (s *Service) reclassifyPlan(ctx context.Context, pairs []blobAt) ([]archiveItem, error) {
	if len(pairs) == 0 {
		return nil, nil
	}
	var raw [][]byte
	seen := map[core.Hash]bool{}
	for _, at := range pairs {
		if !seen[at.h] {
			seen[at.h] = true
			raw = append(raw, append([]byte(nil), at.h[:]...))
		}
	}
	rows, err := s.pool.Query(ctx, `SELECT sha256, level, size, stored_size, is_text, compression, git_sha1,
	    reclaimed_at IS NULL AND purged_at IS NULL
	  FROM blobs WHERE sha256 = ANY($1) ORDER BY sha256, level DESC`, raw)
	if err != nil {
		return nil, internal(err, "read blobs")
	}
	type row struct {
		m    blobMeta
		live bool
	}
	byHash := map[core.Hash][]row{}
	for rows.Next() {
		var h []byte
		var r row
		if err := rows.Scan(&h, &r.m.level, &r.m.size, &r.m.storedSize, &r.m.isText, &r.m.compression, &r.m.gitSHA1, &r.live); err != nil {
			rows.Close()
			return nil, internal(err, "scan blob")
		}
		byHash[mustHash(h)] = append(byHash[mustHash(h)], r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, internal(err, "read blobs")
	}
	var items []archiveItem
	for _, at := range pairs {
		var src *blobMeta
		present := false
		for _, r := range byHash[at.h] {
			if core.Level(r.m.level) == at.lv {
				present = true
				break
			}
			if r.live && src == nil {
				m := r.m
				src = &m
			}
		}
		if present || src == nil {
			continue
		}
		items = append(items, archiveItem{at: at, src: blobKey(at.h, src.level, src.compression), meta: *src})
	}
	return items, nil
}

// lockLiveSources locks the blobs rows the batch copied from (src: the
// source level of each pair) FOR SHARE, in one statement in (sha256, level)
// order, and returns the items whose source row is still live under the
// lock (see Lock order above). A source the reclaim job holds is waited
// for; once it commits, READ COMMITTED reads the row as it left it.
func lockLiveSources(ctx context.Context, tx q, register []archiveItem, src map[blobAt]int16) ([]archiveItem, error) {
	if len(register) == 0 {
		return register, nil
	}
	type rowKey struct {
		h     core.Hash
		level int16
	}
	seen := map[rowKey]bool{}
	var raw [][]byte
	var lvs []int16
	for _, it := range register {
		k := rowKey{it.at.h, src[it.at]}
		if !seen[k] {
			seen[k] = true
			raw, lvs = append(raw, append([]byte(nil), k.h[:]...)), append(lvs, k.level)
		}
	}
	// ORDER BY is applied before FOR SHARE, so rows are locked in this order.
	rows, err := tx.Query(ctx, `SELECT b.sha256, b.level FROM blobs b
	  JOIN unnest($1::bytea[], $2::int2[]) AS x(h, l) ON b.sha256 = x.h AND b.level = x.l
	  WHERE b.reclaimed_at IS NULL AND b.purged_at IS NULL
	  ORDER BY b.sha256, b.level FOR SHARE OF b`, raw, lvs)
	if err != nil {
		return nil, internal(err, "lock reclassify sources")
	}
	live := map[rowKey]bool{}
	for rows.Next() {
		var h []byte
		var l int16
		if err := rows.Scan(&h, &l); err != nil {
			rows.Close()
			return nil, internal(err, "scan blob")
		}
		live[rowKey{mustHash(h), l}] = true
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, internal(err, "lock reclassify sources")
	}
	out := register[:0:0]
	for _, it := range register {
		if live[rowKey{it.at.h, src[it.at]}] {
			out = append(out, it)
		}
	}
	return out, nil
}
