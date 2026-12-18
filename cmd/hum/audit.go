package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"text/tabwriter"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/client"
)

// audit list: GET /audit (admin).
func (a *app) auditList(ctx context.Context, cmd string, args []string) error {
	fs, g := a.flags(cmd)
	after := fs.Int64("after", 0, "entries with an id greater than this")
	principal := fs.String("principal", "", "only this principal, e.g. user:alice")
	action := fs.String("action", "", "only this action, e.g. draft.merge")
	limit := fs.Int("limit", 0, "entries per page (server default 100, at most 1000)")
	jsonl := fs.Bool("jsonl", false, "one entry per line, following every page")
	pos, err := parse(fs, cmd, args)
	if err != nil {
		return err
	}
	if len(pos) != 0 {
		return usagef(cmd, "hum audit list takes no arguments")
	}
	if *after < 0 {
		return usagef(cmd, "--after must be 0 or more")
	}
	c, err := a.client(g)
	if err != nil {
		return err
	}
	q := client.AuditQuery{After: *after, Principal: *principal, Action: *action, Limit: *limit}

	if *jsonl {
		for {
			page, err := c.ListAudit(ctx, q)
			if err != nil {
				return err
			}
			var raw struct {
				Entries []json.RawMessage `json:"entries"`
			}
			if err := json.Unmarshal(page.Raw, &raw); err != nil {
				return localError(apierr.Internal, "cannot decode audit page: "+err.Error())
			}
			for _, e := range raw.Entries {
				var buf bytes.Buffer
				if err := json.Compact(&buf, e); err != nil {
					return localError(apierr.Internal, "cannot decode audit entry: "+err.Error())
				}
				fmt.Fprintf(a.stdout, "%s\n", buf.Bytes())
			}
			if page.NextAfter == nil || *page.NextAfter <= q.After {
				return nil
			}
			q.After = *page.NextAfter
		}
	}

	page, err := c.ListAudit(ctx, q)
	if err != nil {
		return err
	}
	if !g.human {
		return a.emit(page.Raw)
	}
	tw := tabwriter.NewWriter(a.stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tAT\tPRINCIPAL\tACTION\tTARGET\tRESULT")
	for _, e := range page.Entries {
		res := e.Result
		if e.ErrorCode != nil {
			res += " " + *e.ErrorCode
		}
		fmt.Fprintf(tw, "%d\t%s\t%s\t%s\t%s\t%s\n", e.ID, e.At, e.Principal, e.Action, e.Target, res)
	}
	_ = tw.Flush()
	if page.NextAfter != nil {
		fmt.Fprintf(a.stdout, "more: hum audit list --after %d\n", *page.NextAfter)
	}
	return nil
}

// chainBrokenError is returned by audit verify after it printed the report of
// a broken chain. The report is the output, so fail must not print an
// error object over it.
type chainBrokenError struct{}

func (chainBrokenError) Error() string { return "audit verify: chain broken" }

// audit verify: POST /audit:verify (admin), 13.7.
//
// The output is the report as the server sent it; its "ok" already says
// whether every chain is intact. When one is broken the report gets two
// more fields, "next" (the commands to look closer) and, for the audit
// chain, "record" (the failing entry as GET /audit returns it, when it can
// still be read), and hum exits 1.
func (a *app) auditVerify(ctx context.Context, cmd string, args []string) error {
	fs, g := a.flags(cmd)
	auditOnly := fs.Bool("audit-only", false, "check only the operation log, not the changeset chains")
	fromID := fs.Int64("from-id", 0, "start at this audit id (a verified anchor, 13.10); default the first")
	pos, err := parse(fs, cmd, args)
	if err != nil {
		return err
	}
	if len(pos) != 0 {
		return usagef(cmd, "hum audit verify takes no arguments")
	}
	if *fromID < 0 {
		return usagef(cmd, "--from-id must be 0 or more")
	}
	c, err := a.client(g)
	if err != nil {
		return err
	}
	rep, err := c.VerifyAudit(ctx, client.VerifyRequest{AuditOnly: *auditOnly, FromID: *fromID})
	if err != nil {
		return err
	}

	var next []string
	var record *client.AuditEntry
	var recordRaw json.RawMessage
	broken := !rep.OK
	if broken {
		if rep.FirstFailure == nil {
			return localError(apierr.Internal, "server reported a broken chain without first_failure", "hum audit verify -v")
		}
		next = verifyNext(rep.FirstFailure)
		if rep.FirstFailure.Chain == "audit" {
			record, recordRaw = a.auditRecord(ctx, c, rep.FirstFailure.ID)
		}
	}

	if g.human {
		a.printVerify(rep, record, next)
	} else if err := a.emitVerify(rep.Raw, next, recordRaw); err != nil {
		return err
	}
	if broken {
		return chainBrokenError{}
	}
	return nil
}

// auditRecord reads audit entry id, or returns nil when it cannot (a gap,
// or a server that cannot list): the report alone still names it.
func (a *app) auditRecord(ctx context.Context, c *client.Client, id int64) (*client.AuditEntry, json.RawMessage) {
	if id < 1 {
		return nil, nil
	}
	page, err := c.ListAudit(ctx, client.AuditQuery{After: id - 1, Limit: 1})
	if err != nil || len(page.Entries) == 0 || page.Entries[0].ID != id {
		return nil, nil
	}
	var raw struct {
		Entries []json.RawMessage `json:"entries"`
	}
	if json.Unmarshal(page.Raw, &raw) != nil || len(raw.Entries) == 0 {
		return nil, nil
	}
	return &page.Entries[0], raw.Entries[0]
}

// verifyNext says where to look after a mismatch.
func verifyNext(f *client.VerifyFailure) []string {
	const anchor = "# compare with the latest anchor kept outside the database (13.10) and tell an admin"
	if f.Chain != "audit" {
		return []string{fmt.Sprintf("hum show %s@%d", f.Chain, f.ID),
			fmt.Sprintf("hum audit verify --audit-only  %s", anchor)}
	}
	before := f.ID - 1
	if before < 0 {
		before = 0
	}
	cmds := []string{fmt.Sprintf("hum audit list --after %d --limit 2 -H", before)}
	if f.Problem == "head_mismatch" {
		cmds = []string{fmt.Sprintf("hum audit list --after %d -H", before)}
	}
	return append(cmds, anchor)
}

// emitVerify prints the report body as received, adding next and record
// when they are set.
func (a *app) emitVerify(raw json.RawMessage, next []string, record json.RawMessage) error {
	var buf bytes.Buffer
	if err := json.Compact(&buf, raw); err != nil || buf.Len() < 2 || buf.Bytes()[0] != '{' {
		return localError(apierr.Internal, "server sent an invalid verify report")
	}
	b := buf.Bytes()
	out := append([]byte(nil), b[:len(b)-1]...)
	add := func(name string, v []byte) {
		if len(out) > 1 {
			out = append(out, ',')
		}
		out = append(out, '"')
		out = append(out, name...)
		out = append(out, `":`...)
		out = append(out, v...)
	}
	if next != nil {
		nb, err := json.Marshal(next)
		if err != nil {
			return localError(apierr.Internal, err.Error())
		}
		add("next", nb)
	}
	if record != nil {
		var rb bytes.Buffer
		if json.Compact(&rb, record) == nil {
			add("record", rb.Bytes())
		}
	}
	out = append(out, '}', '\n')
	_, err := a.stdout.Write(out)
	return err
}

func (a *app) printVerify(rep *client.VerifyReport, record *client.AuditEntry, next []string) {
	if rep.OK {
		fmt.Fprintf(a.stdout, "audit chain ok: %d records checked\n", rep.AuditChecked)
		for _, l := range rep.Lines {
			fmt.Fprintf(a.stdout, "line %s ok: %d changesets checked\n", l.Ref, l.Checked)
		}
		return
	}
	f := rep.FirstFailure
	fmt.Fprintf(a.stdout, "BROKEN: %s chain, %s at %s %d\n", f.Chain, f.Problem, map[bool]string{true: "audit id", false: "changeset"}[f.Chain == "audit"], f.ID)
	fmt.Fprintf(a.stdout, "  %s\n", problemText(f.Problem))
	if f.At != "" || f.Action != "" {
		fmt.Fprintf(a.stdout, "  at %s  action %s\n", f.At, f.Action)
	}
	fmt.Fprintf(a.stdout, "audit records checked before it: %d\n", rep.AuditChecked)
	if record != nil {
		fmt.Fprintln(a.stdout, "record as stored now:")
		tw := tabwriter.NewWriter(a.stdout, 0, 4, 2, ' ', 0)
		row := func(k, v string) { fmt.Fprintf(tw, "  %s\t%s\n", k, v) }
		row("id", fmt.Sprint(record.ID))
		row("at", record.At)
		row("principal", record.Principal)
		row("key", deref(record.KeyID))
		row("action", record.Action)
		row("target", record.Target)
		row("result", record.Result+" "+deref(record.ErrorCode))
		row("idem key", deref(record.IdemKey))
		row("prev hash", record.PrevHash)
		row("hash", record.Hash)
		_ = tw.Flush()
	}
	fmt.Fprintln(a.stdout, "next:")
	for _, n := range next {
		fmt.Fprintln(a.stdout, "  "+n)
	}
}

func problemText(p string) string {
	switch p {
	case "content_changed":
		return "this record no longer matches its hash: it was changed after it was written"
	case "chain_broken":
		return "prev_hash does not match the record before: the chain was cut here"
	case "gap":
		return "records are missing before this one"
	case "head_mismatch":
		return "the chain head does not match the last record"
	}
	return p
}

func deref(s *string) string {
	if s == nil {
		return "-"
	}
	return strings.TrimSpace(*s)
}
