package verify

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/airingursb/hum/internal/core"
	"github.com/airingursb/hum/internal/core/pgcore"
)

// verifier is the caller the audit check presents to core: an in-process
// admin that only reads. It is never stored or written anywhere.
var verifier = core.Caller{Principal: "app:humverify", KeyID: "k_humverify", Ops: []core.Op{core.OpAdmin}}

// checkAudit recomputes the audit chain and every line's changeset chain
// with core's own VerifyAudit (13.7, 16.4 row 3), the same code `hum audit
// verify` runs. VerifyAudit stops at the first mismatch, so this check
// reports at most one problem; fix it and run again to see further ones.
func checkAudit(ctx context.Context, pool *pgxpool.Pool, opts Options, c *checker) error {
	from := opts.AuditFromID
	if from < 1 {
		from = 1
	}
	var auditRows, changesets int64
	if err := pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM audit_log WHERE id >= $1), (SELECT count(*) FROM changesets)`, from).
		Scan(&auditRows, &changesets); err != nil {
		return fmt.Errorf("count audit: %w", err)
	}
	c.res.Total = auditRows + changesets
	svc, err := pgcore.New(pgcore.Config{Pool: pool})
	if err != nil {
		return err
	}
	rep, err := svc.VerifyAudit(ctx, verifier, core.VerifyOptions{FromID: opts.AuditFromID})
	if err != nil {
		return fmt.Errorf("verify audit: %w", err)
	}
	c.res.Checked = rep.AuditChecked
	for _, l := range rep.Lines {
		c.res.Checked += l.Checked
	}
	if f := rep.FirstFailure; f != nil {
		p := Problem{Kind: string(f.Problem), Chain: f.Chain}
		if f.Chain == "audit" {
			p.AuditID = f.ID
		} else {
			p.Seq = f.ID
		}
		if f.Action != "" {
			p.Detail = "action " + f.Action
		}
		c.add(p)
	} else if !rep.OK {
		c.add(Problem{Kind: "verify_failed", Chain: "audit", Detail: "VerifyAudit reported not OK without a failure"})
	}
	c.res.Note = "chains are always checked in full (no sampling); VerifyAudit stops at the first mismatch"
	return nil
}
