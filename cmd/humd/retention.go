package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"log/slog"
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
//  3. for each repo from RetentionRepos: PruneBatch until Drained or Held,
//     all repos together within retentionStepBudget
//  4. ReclaimBlobs until nothing more is due, SkippedHeld, or
//     retentionStepBudget
//
// with retentionPause between batches. Every job call renews the lease in
// its own transaction (pgcore); ErrRetentionLeaseLost ends the round at
// once. Other errors are logged and end the step, never humd. On exit the
// lease is released so another instance can take over without waiting for
// it to expire.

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

	now    func() time.Time
	tick   time.Duration
	ttl    time.Duration
	budget time.Duration
	pause  time.Duration

	enqueueSeqs, pruneLimit, reclaimLimit int

	held bool // the lease was taken at least once: release it on exit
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

func (l *retentionLoop) release(ctx context.Context) {
	if !l.held {
		return
	}
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := l.leases.Release(rctx, pgcore.RetentionLeaseName, l.holder); err != nil {
		l.log.Warn("retention: release lease failed", "holder", l.holder, "err", err)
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
		l.log.Warn("retention: step failed", "step", what, "err", err)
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
			l.log.Warn("retention: acquire lease failed", "err", err)
		}
		return
	}
	if !ok {
		l.log.Debug("retention: lease held by another instance")
		return
	}
	l.held = true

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

// prune is step 3; true when the round must stop (lease lost).
func (l *retentionLoop) prune(ctx context.Context) bool {
	repos, err := l.jobs.RetentionRepos(ctx, l.run())
	if l.stop(ctx, "repos", err) {
		return true
	}
	deadline := l.now().Add(l.budget)
	for _, repo := range repos {
		for {
			if !l.now().Before(deadline) {
				l.log.Info("retention: prune budget used, rest next round", "repo", repo)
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
			if r.Held || r.Drained {
				break
			}
			if !sleep(ctx, l.pause) {
				return true
			}
		}
	}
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
