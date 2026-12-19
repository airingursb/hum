package main

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/airingursb/hum/internal/client"
)

// Retention prune job admin (6.13, D42): hum retention status|hold|release
// call GET /admin/retention and POST /admin/retention:hold and :release.
// They need an admin key whose paths cover the repo.

// retention status: GET /admin/retention.
func (a *app) retentionStatus(ctx context.Context, cmd string, args []string) error {
	fs, g := a.flags(cmd)
	pos, err := parse(fs, cmd, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return usagef(cmd, "hum retention status takes one repo, like hum retention status kb")
	}
	repo, err := repoName(cmd, pos[0])
	if err != nil {
		return err
	}
	c, err := a.client(g)
	if err != nil {
		return err
	}
	st, err := c.RetentionStatus(ctx, repo)
	if err != nil {
		return err
	}
	if !g.human {
		return a.emit(st.Raw)
	}
	a.printRetentionStatus(st)
	return nil
}

// retention hold: POST /admin/retention:hold.
func (a *app) retentionHold(ctx context.Context, cmd string, args []string) error {
	fs, g := a.flags(cmd)
	until := fs.String("until", "", "end of the hold: an RFC 3339 time (2027-01-02T00:00:00Z) or a span from now (72h, 14d)")
	reason := fs.String("reason", "", "why, shown in hum retention status (at most 500 characters)")
	pos, err := parse(fs, cmd, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return usagef(cmd, "hum retention hold takes one repo, like hum retention hold kb --until 14d --reason \"...\"")
	}
	repo, err := repoName(cmd, pos[0])
	if err != nil {
		return err
	}
	if *until == "" {
		return usagef(cmd, "hum retention hold needs --until, a time or a span like 14d")
	}
	end, err := holdUntil(*until, a.now())
	if err != nil {
		return usagef(cmd, "--until: %v", err)
	}
	c, err := a.client(g)
	if err != nil {
		return err
	}
	st, err := c.HoldRetention(ctx, client.RetentionHoldRequest{Repo: repo, Until: end, Reason: *reason}, g.idemKey)
	if err != nil {
		return err
	}
	if !g.human {
		return a.emit(st.Raw)
	}
	fmt.Fprintf(a.stdout, "holding %s until %s: no version of it is pruned until then\n", st.Repo, deref(st.HoldUntil))
	fmt.Fprintln(a.stdout, "while any repo is on hold, no pruned content is deleted for any repo (it waits, nothing is lost)")
	fmt.Fprintf(a.stdout, "next: hum retention release %s\n", repo)
	return nil
}

// retention release: POST /admin/retention:release.
func (a *app) retentionRelease(ctx context.Context, cmd string, args []string) error {
	fs, g := a.flags(cmd)
	pos, err := parse(fs, cmd, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return usagef(cmd, "hum retention release takes one repo, like hum retention release kb")
	}
	repo, err := repoName(cmd, pos[0])
	if err != nil {
		return err
	}
	c, err := a.client(g)
	if err != nil {
		return err
	}
	st, err := c.ReleaseRetention(ctx, client.RetentionReleaseRequest{Repo: repo}, g.idemKey)
	if err != nil {
		return err
	}
	if !g.human {
		return a.emit(st.Raw)
	}
	fmt.Fprintf(a.stdout, "released %s: pruning resumes on the next round\n", st.Repo)
	if st.ReclaimHeld {
		fmt.Fprintln(a.stdout, "deleting pruned content stays paused: another repo is on hold")
	}
	return nil
}

// maxHoldDays bounds an Nd span (100 years). The server caps a hold far
// lower (HUM_RETENTION_MAX_HOLD); this only keeps days*24h from overflowing.
const maxHoldDays = 36500

// holdUntil turns --until into the RFC 3339 time the API takes: a time as
// is (normalised to UTC), or a span from now such as 72h or 14d. A span is
// resolved on every run, so retrying with the same --idempotency-key needs
// the time itself.
func holdUntil(v string, now time.Time) (string, error) {
	if t, err := time.Parse(time.RFC3339, v); err == nil {
		return t.UTC().Format(time.RFC3339), nil
	}
	var d time.Duration
	if n, ok := strings.CutSuffix(v, "d"); ok {
		days, err := strconv.Atoi(n)
		if err != nil {
			return "", fmt.Errorf("want a whole number of days like 14d, got %q; for part of a day use hours like 36h, or give an RFC 3339 time like 2027-01-02T00:00:00Z", v)
		}
		// Bound days before multiplying so the Duration cannot overflow
		// (it holds about 106751 days).
		if days > maxHoldDays {
			return "", fmt.Errorf("the span is at most %dd, got %q; give an RFC 3339 time like 2027-01-02T00:00:00Z instead", maxHoldDays, v)
		}
		d = time.Duration(days) * 24 * time.Hour
	} else {
		var err error
		if d, err = time.ParseDuration(v); err != nil {
			return "", fmt.Errorf("want a time like 2027-01-02T00:00:00Z or a span like 72h or 14d, got %q", v)
		}
	}
	if d <= 0 {
		return "", fmt.Errorf("the span must be positive, got %q", v)
	}
	return now.Add(d).UTC().Truncate(time.Second).Format(time.RFC3339), nil
}

func (a *app) printRetentionStatus(st *client.RetentionStatus) {
	job := "off (HUM_RETENTION is not on; the counts show what would be pruned)"
	if st.Enabled {
		job = "on"
	}
	fmt.Fprintf(a.stdout, "repo:      %s\n", st.Repo)
	fmt.Fprintf(a.stdout, "job:       %s\n", job)
	if st.HoldUntil != nil {
		hold := "until " + *st.HoldUntil
		if st.HoldReason != nil && *st.HoldReason != "" {
			hold += " (" + *st.HoldReason + ")"
		}
		fmt.Fprintf(a.stdout, "hold:      %s\n", hold)
	} else {
		fmt.Fprintln(a.stdout, "hold:      none")
	}
	fmt.Fprintf(a.stdout, "queued:    %d paths, %d due now (changes read up to main@%d)\n", st.QueueTotal, st.QueueDue, st.LastSeq)
	fmt.Fprintf(a.stdout, "pruned:    %d versions in %d ranges\n", st.PrunedChanges, st.PrunedRanges)
	fmt.Fprintf(a.stdout, "content (all repos): %d waiting for the grace period (%s), %d deleted\n",
		st.ReclaimPending, byteSize(st.ReclaimPendingBytes), st.Reclaimed)
	if st.ReclaimHeld {
		fmt.Fprintln(a.stdout, "deleting:  paused for every repo while some repo is on hold")
	}
}

// byteSize writes n bytes for people: 512 B, 4.0 KiB, 1.5 GiB.
func byteSize(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}
