package main

import (
	"bufio"
	"context"
	"fmt"
	"strings"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/client"
)

// hum admin purge (13.9): hard-delete one content everywhere. It always
// previews first (POST /admin/purge:preview); --dry-run stops there.
// Otherwise it asks for confirmation on a terminal (type the start of the
// hash), or needs --yes, then sends POST /admin/purge and prints the
// record number. Needs an admin key whose paths cover /.
func (a *app) adminPurge(ctx context.Context, cmd string, args []string) error {
	fs, g := a.flags(cmd)
	blob := fs.String("blob", "", "the content to purge, sha256:<64 hex> (instead of a path)")
	ref := fs.String("ref", "", "version the path is read at (default main), like main@12")
	reason := fs.String("reason", "", "why the content must go (required, at most 500 characters)")
	dry := fs.Bool("dry-run", false, "only list what would be removed")
	yes := fs.Bool("yes", false, "do not ask for confirmation")
	pos, err := parse(fs, cmd, args)
	if err != nil {
		return err
	}
	var t client.PurgeTarget
	switch {
	case len(pos) > 1:
		return usagef(cmd, "hum admin purge takes one path, like hum admin purge /kb/conf.txt --ref main@12 --reason \"...\"")
	case len(pos) == 1 && *blob != "":
		return usagef(cmd, "give a path or --blob, not both")
	case len(pos) == 1:
		t = client.PurgeTarget{Path: pos[0], Ref: *ref}
	case *blob != "":
		if *ref != "" {
			return usagef(cmd, "--ref goes with a path, not with --blob")
		}
		t = client.PurgeTarget{Blob: *blob}
	default:
		return usagef(cmd, "hum admin purge needs a path or --blob sha256:...")
	}
	if !*dry && strings.TrimSpace(*reason) == "" {
		return usagef(cmd, "hum admin purge needs --reason: say why this content must go")
	}
	c, err := a.client(g)
	if err != nil {
		return err
	}
	plan, err := c.PreviewPurge(ctx, t)
	if err != nil {
		return err
	}
	if *dry {
		if !g.human {
			return a.emit(plan.Raw)
		}
		a.printPurgePlan(plan)
		return nil
	}
	if len(plan.Blocked) > 0 {
		if g.human {
			a.printPurgePlan(plan)
		}
		return localError(apierr.ContentInUse, fmt.Sprintf("%s is still at the head of main in %s: change or delete it there first", plan.Blob, strings.Join(plan.Blocked, ", ")),
			"hum rm "+plan.Blocked[0])
	}
	if !*yes {
		if !isTerminal(a.stdin) {
			return usagef(cmd, "hum admin purge cannot ask for confirmation here: run hum admin purge ... --dry-run to see what it removes, then add --yes")
		}
		a.printPurgePlan(plan)
		want := shortHash(plan.Blob)
		fmt.Fprintf(a.stderr, "this cannot be undone. type %s to purge it: ", want)
		line, _ := bufio.NewReader(a.stdin).ReadString('\n')
		if strings.TrimSpace(line) != want {
			return usagef(cmd, "not confirmed; nothing was purged")
		}
	}
	res, err := c.Purge(ctx, client.PurgeRequest{PurgeTarget: t, Reason: *reason}, g.idemKey)
	if err != nil {
		return err
	}
	if !g.human {
		return a.emit(res.Raw)
	}
	if res.Already {
		fmt.Fprintf(a.stdout, "%s was already purged at %s (record %d)\n", res.Blob, res.PurgedAt, res.Record)
	} else {
		fmt.Fprintf(a.stdout, "purged %s at %s: record %d\n", res.Blob, res.PurgedAt, res.Record)
	}
	fmt.Fprintf(a.stdout, "deleted %d object(s), %d old version(s), %d bundle(s)\n", res.Deleted.Objects, res.Deleted.Versions, len(res.Deleted.Bundles))
	if !res.Done {
		fmt.Fprintln(a.stdout, "some objects are not deleted yet: run the same command again")
	}
	if n := len(res.Plan.GitCommits); n > 0 {
		fmt.Fprintf(a.stdout, "%d git commit(s) hold it; rewrite them in every git remote they were pushed to:\n", n)
		for _, gc := range res.Plan.GitCommits {
			fmt.Fprintf(a.stdout, "  %s %s (%s@%d, %s)\n", gc.Repo, gc.GitSHA, gc.Ref, gc.Seq, gc.Relation)
		}
	}
	return nil
}

// shortHash is the first 12 hex characters of "sha256:<hex>".
func shortHash(blob string) string {
	h := strings.TrimPrefix(blob, "sha256:")
	if len(h) > 12 {
		h = h[:12]
	}
	return h
}

func (a *app) printPurgePlan(p *client.PurgePlan) {
	w := a.stderr
	fmt.Fprintf(w, "content %s (%d bytes, levels %v)\n", p.Blob, p.Size, p.Levels)
	if p.Purged != nil {
		state := "done"
		if !p.Purged.Done {
			state = "objects not all deleted yet"
		}
		fmt.Fprintf(w, "  already purged at %s by %s, record %d (%s)\n", p.Purged.PurgedAt, p.Purged.Principal, p.Purged.Record, state)
	}
	for _, b := range p.Blocked {
		fmt.Fprintf(w, "  BLOCKED: at the head of main in %s\n", b)
	}
	for _, v := range p.Versions {
		to := "head"
		if v.ToSeq != nil {
			to = fmt.Sprintf("%s@%d", v.Ref, *v.ToSeq)
		}
		fmt.Fprintf(w, "  %s from %s@%d to %s\n", v.Path, v.Ref, v.FromSeq, to)
	}
	for _, d := range p.Drafts {
		fmt.Fprintf(w, "  draft %s (%s) %s r%d: %s\n", d.DraftID, d.State, deref(d.Path), d.Rev, d.Where)
	}
	if p.Uploads > 0 {
		fmt.Fprintf(w, "  %d upload(s)\n", p.Uploads)
	}
	for _, gc := range p.GitCommits {
		fmt.Fprintf(w, "  git commit %s %s (%s@%d, %s): rewrite it where it was pushed\n", gc.Repo, gc.GitSHA, gc.Ref, gc.Seq, gc.Relation)
	}
	for _, b := range p.Bundles {
		fmt.Fprintf(w, "  backup bundle %s: deleted by the purge\n", b)
	}
	if p.Truncated {
		fmt.Fprintln(w, "  (lists cut at 1000 entries)")
	}
}
