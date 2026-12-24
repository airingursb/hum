package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"log/slog"
	"slices"
	"time"

	"github.com/airingursb/hum/internal/core"
	"github.com/airingursb/hum/internal/core/pgcore"
)

// The retention prune loop (6.13, D42, proposal #119 4.1), started only when
// HUM_RETENTION=on. One round per tick:
//
//  1. take or renew lease retention-prune (store.Leases); not ours: wait
//     for the next tick
//  2. EnqueueRetention
//  3. for each repo from RetentionRepos: PruneBatch until Drained, Held
//     or a batch that deleted no rows, all repos together within
//     retentionStepBudget. The walk starts where the last round ran out of
//     budget (next), so a repo with a large backlog early in the list
//     cannot keep the ones after it waiting forever
//  4. ReclaimBlobs until nothing more is due, SkippedHeld, or
//     retentionStepBudget
//
// with retentionPause between batches. Every job call renews the lease in
// its own transaction (pgcore); ErrRetentionLeaseLost ends the round at
// once. Other errors are logged and end the step, never humd: a
// RetentionRepos or PruneBatch error still lets step 4 run. The exception
// is step 2: an EnqueueRetention error ends the round, since the queue the
// later steps read is not known to be current. On exit the
// lease is released so another instance can take over without waiting for
// it to expire; Release only deletes the row while this instance is the
// holder, so it is called whether or not the lease was ever taken.

const (
	retentionStepBudget = 30 * time.Second       // prune step, then reclaim step, per round
	retentionPause      = 100 * time.Millisecond // between batches, to spare the database
)

// retentionLeases is the part of store.Leases the loop uses.
type retentionLeases interface {
	Acquire(ctx context.Context, name, holder string, ttl time.Duration) (bool, error)
	Release(ctx context.Context, name, holder string) error
}

// retentionLoop runs core.RetentionJobs for one humd instance.
type retentionLoop struct {
	jobs   core.RetentionJobs
	leases retentionLeases
	holder string // instance id in the leases row
	log    *slog.Logger
	// mask renders an error for the log (the API server's MaskError, set
	// by serve): a retention error can name a concealed path.
	mask errText

	now    func() time.Time
	tick   time.Duration
	ttl    time.Duration
	budget time.Duration
	pause  time.Duration

	enqueueSeqs, pruneLimit, reclaimLimit int

	// next is the repo the next round's prune step starts at: the first
	// repo whose name sorts >= next, wrapping round. Empty: the first.
	next string
}

// newRetentionLoop returns the loop with the D26 initial values and a holder
// that is random per process, like the git bridge runner's.
func newRetentionLoop(jobs core.RetentionJobs, leases retentionLeases, log *slog.Logger) *retentionLoop {
	var rb [8]byte
	_, _ = rand.Read(rb[:])
	return &retentionLoop{
		jobs: jobs, leases: leases, holder: "humd:" + hex.EncodeToString(rb[:]), log: log,
		now: time.Now, tick: core.RetentionTick, ttl: core.RetentionLeaseTTL,
		budget: retentionStepBudget, pause: retentionPause,
		enqueueSeqs: core.RetentionEnqueueSeqs, pruneLimit: core.RetentionBatchPaths, reclaimLimit: core.RetentionReclaimBatch,
	}
}

// Run does a round now and then one per tick until ctx ends, then releases
// the lease. It returns ctx.Err().
func (l *retentionLoop) Run(ctx context.Context) error {
	defer l.release(ctx)
	t := time.NewTicker(l.tick)
	defer t.Stop()
	for {
		l.round(ctx)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
		}
	}
}

// release gives the lease up. It is called even when no Acquire reported
// success: an Acquire can commit and still return an error (ctx cancelled
// as it returned), and Release is a no-op unless this instance is the
// holder.
func (l *retentionLoop) release(ctx context.Context) {
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := l.leases.Release(rctx, pgcore.RetentionLeaseName, l.holder); err != nil {
		l.log.Warn("retention: release lease failed", "holder", l.holder, "err", l.mask.of(err))
	}
}

func (l *retentionLoop) run() core.RetentionRun {
	return core.RetentionRun{Holder: l.holder, Now: l.now(), LeaseTTL: l.ttl}
}

// stop reports whether err ends the round, logging it unless ctx ended.
func (l *retentionLoop) stop(ctx context.Context, what string, err error) bool {
	switch {
	case err == nil:
		return false
	case ctx.Err() != nil:
	case errors.Is(err, core.ErrRetentionLeaseLost):
		l.log.Info("retention: lease lost, round stopped", "step", what, "holder", l.holder)
	default:
		l.log.Warn("retention: step failed", "step", what, "err", l.mask.of(err))
	}
	return true
}

// sleep waits d; false when ctx ended first.
func sleep(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// round is one pass of steps 1-4. Errors end the round (or the step) and
// are logged; the next tick starts over.
func (l *retentionLoop) round(ctx context.Context) {
	ok, err := l.leases.Acquire(ctx, pgcore.RetentionLeaseName, l.holder, l.ttl)
	if err != nil {
		if ctx.Err() == nil {
			l.log.Warn("retention: acquire lease failed", "err", l.mask.of(err))
		}
		return
	}
	if !ok {
		l.log.Debug("retention: lease held by another instance")
		return
	}

	enq, err := l.jobs.EnqueueRetention(ctx, l.run(), l.enqueueSeqs)
	if l.stop(ctx, "enqueue", err) {
		return
	}
	if enq.Paths > 0 || enq.SweptPaths > 0 {
		l.log.Info("retention: enqueued", "changesets", enq.Changesets, "paths", enq.Paths, "swept", enq.SweptPaths, "last_seq", enq.LastSeq)
	}

	if lost := l.prune(ctx); lost || ctx.Err() != nil {
		return
	}
	l.reclaim(ctx)
}

// prune is step 3; true when the round must stop (lease lost or ctx
// ended). Any other error ends only this step.
//
// All repos share one budget. When it runs out, the next round starts at
// the repo after the one being pruned (at that repo if it got no batch
// yet), so every due repo gets its turn even when one has more than a
// budget's worth of queue rows: at worst each is visited once every
// len(repos) rounds. A walk that reaches every repo resets the start to
// the first one.
func (l *retentionLoop) prune(ctx context.Context) bool {
	repos, err := l.jobs.RetentionRepos(ctx, l.run())
	if l.stop(ctx, "repos", err) {
		// Only the prune step ends: reclaim does not depend on the repo
		// list, so it still runs unless the lease was lost.
		return errors.Is(err, core.ErrRetentionLeaseLost)
	}
	// RetentionRepos sorts by the database collation, which need not agree
	// with Go's byte order for names with '.', '_' or '-'. The start search
	// below compares with <, so sort the same way first.
	repos = slices.Sorted(slices.Values(repos))
	start := 0
	for start < len(repos) && repos[start] < l.next {
		start++
	}
	if start == len(repos) {
		start = 0
	}
	deadline := l.now().Add(l.budget)
	for i := range repos {
		at := (start + i) % len(repos)
		repo := repos[at]
		for batches := 0; ; batches++ {
			if !l.now().Before(deadline) {
				if batches > 0 {
					at = (at + 1) % len(repos)
				}
				l.next = repos[at]
				l.log.Info("retention: prune budget used, rest next round", "repo", repo, "next", l.next)
				return false
			}
			r, err := l.jobs.PruneBatch(ctx, l.run(), repo, l.pruneLimit)
			if errors.Is(err, core.ErrRetentionLeaseLost) || ctx.Err() != nil {
				l.stop(ctx, "prune", err)
				return true
			}
			if l.stop(ctx, "prune "+repo, err) {
				break // next repo
			}
			if r.Rows > 0 {
				l.log.Info("retention: pruned", "repo", repo, "paths", r.Paths, "rows", r.Rows, "ranges", r.Ranges, "bytes", r.Bytes)
			}
			// Not drained but nothing deleted: the batch only requeued or
			// dropped queue rows. Go on to the next repo instead of
			// spending the budget here; the rest is still due next round.
			if r.Held || r.Drained || r.Rows == 0 {
				break
			}
			if !sleep(ctx, l.pause) {
				return true
			}
		}
	}
	l.next = ""
	return false
}

// reclaim is step 4.
func (l *retentionLoop) reclaim(ctx context.Context) {
	deadline := l.now().Add(l.budget)
	for {
		r, err := l.jobs.ReclaimBlobs(ctx, l.run(), l.reclaimLimit)
		if l.stop(ctx, "reclaim", err) {
			return
		}
		if r.Deleted > 0 || r.Kept > 0 || r.Failed > 0 {
			l.log.Info("retention: reclaimed", "deleted", r.Deleted, "kept", r.Kept, "failed", r.Failed, "bytes", r.Bytes)
		}
		// Fewer rows than the limit: nothing more is due. A batch that
		// only failed would take the same rows again: leave them for the
		// next round.
		if r.SkippedHeld || r.Deleted+r.Kept+r.Failed < l.reclaimLimit || r.Deleted+r.Kept == 0 {
			return
		}
		if !l.now().Before(deadline) {
			l.log.Info("retention: reclaim budget used, rest next round")
			return
		}
		if !sleep(ctx, l.pause) {
			return
		}
	}
}
