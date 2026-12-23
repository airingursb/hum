package main

import (
	"context"
	"fmt"
	"strings"
	"text/tabwriter"

	"github.com/airingursb/hum/internal/client"
)

// events: GET /events. Without --follow it prints one page; with --follow
// it prints every event as one JSON line (or a text line with -H), long
// polling with after = next_after, until it is interrupted.
func (a *app) events(ctx context.Context, cmd string, args []string) error {
	fs, g := a.flags(cmd)
	after := fs.Int64("after", 0, "start after this event id")
	var types stringList
	fs.Var(&types, "types", "event types, comma separated (changeset.merged, draft.conflict, draft.created, draft.revised, draft.state_changed, policy.changed, reclassify.done, retention.pruned, thread.created, comment.added, thread.state_changed, note.created, import.completed, export.completed)")
	prefix := fs.String("prefix", "", "only events about this path or prefix")
	limit := fs.Int("limit", 0, "events per page (server default 100)")
	follow := fs.Bool("follow", false, "keep waiting for new events, one per line")
	wait := fs.Int("wait", 0, "seconds the server holds each call when there is nothing new (0-60; --follow defaults to 30)")
	jsonl := fs.Bool("jsonl", false, "one event per line")
	pos, err := parse(fs, cmd, args)
	if err != nil {
		return err
	}
	if len(pos) != 0 {
		return usagef(cmd, "hum events takes no arguments; filter with --types and --prefix")
	}
	if *prefix != "" {
		if _, err := absPath(cmd, *prefix); err != nil {
			return err
		}
	}
	if *wait < 0 || *wait > 60 {
		return usagef(cmd, "--wait is 0 to 60 seconds")
	}
	if *follow && *wait == 0 {
		*wait = 30
	}
	c, err := a.client(g)
	if err != nil {
		return err
	}
	q := client.EventQuery{After: *after, Types: types, Prefix: *prefix, Wait: *wait, Limit: *limit}

	if !*follow {
		page, err := c.ListEvents(ctx, q)
		if err != nil {
			return err
		}
		switch {
		case *jsonl:
			return a.printItems(page.Raw, "events")
		case g.human:
			a.printEvents(page.Events)
			fmt.Fprintf(a.stdout, "next: hum events --after %d\n", page.NextAfter)
			return nil
		}
		return a.emit(page.Raw)
	}

	for {
		page, err := c.ListEvents(ctx, q)
		if err != nil {
			if ctx.Err() != nil {
				return nil // interrupted: the normal end of --follow
			}
			return err
		}
		if g.human {
			a.printEvents(page.Events)
		} else if err := a.printItems(page.Raw, "events"); err != nil {
			return err
		}
		if page.NextAfter > q.After {
			q.After = page.NextAfter
		}
		if ctx.Err() != nil {
			return nil
		}
	}
}

func (a *app) printEvents(es []client.Event) {
	tw := tabwriter.NewWriter(a.stdout, 0, 4, 2, ' ', 0)
	for _, e := range es {
		fmt.Fprintf(tw, "%d\t%s\t%s\t%s\n", e.ID, e.Type, e.At, strings.TrimSpace(string(e.Data)))
	}
	_ = tw.Flush()
}

// webhook add: POST /webhooks (admin). The signing secret is in the output
// only this once.
func (a *app) webhookAdd(ctx context.Context, cmd string, args []string) error {
	fs, g := a.flags(cmd)
	var types, prefixes stringList
	fs.Var(&types, "types", "event types to send, comma separated; default all")
	fs.Var(&prefixes, "prefix", "only events about these paths or prefixes, comma separated or repeated; default everything the key reads")
	pos, err := parse(fs, cmd, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return usagef(cmd, "hum webhook add takes one URL, like hum webhook add https://ci.example/hook --types changeset.merged")
	}
	if !strings.HasPrefix(pos[0], "https://") && !strings.HasPrefix(pos[0], "http://") {
		return usagef(cmd, "the webhook URL must start with https:// (or http:// where the server allows it)")
	}
	for _, p := range prefixes {
		if _, err := absPath(cmd, p); err != nil {
			return err
		}
	}
	c, err := a.client(g)
	if err != nil {
		return err
	}
	h, err := c.CreateWebhook(ctx, client.CreateWebhookRequest{URL: pos[0], Types: types, Prefixes: prefixes}, g.idemKey)
	if err != nil {
		return err
	}
	if !g.human {
		return a.emit(h.Raw)
	}
	fmt.Fprintf(a.stdout, "registered %s for %s\n", h.Webhook.HookID, h.Webhook.URL)
	fmt.Fprintf(a.stdout, "signing secret (shown only now): %s\n", h.Secret)
	fmt.Fprintln(a.stdout, "deliveries start after the newest event; check them with hum webhook list")
	return nil
}

// webhook list: GET /webhooks (admin).
func (a *app) webhookList(ctx context.Context, cmd string, args []string) error {
	fs, g := a.flags(cmd)
	pos, err := parse(fs, cmd, args)
	if err != nil {
		return err
	}
	if len(pos) != 0 {
		return usagef(cmd, "hum webhook list takes no arguments")
	}
	c, err := a.client(g)
	if err != nil {
		return err
	}
	hl, err := c.ListWebhooks(ctx)
	if err != nil {
		return err
	}
	if !g.human {
		return a.emit(hl.Raw)
	}
	tw := tabwriter.NewWriter(a.stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "HOOK\tSTATE\tCURSOR\tURL\tTYPES\tLAST ERROR")
	for _, h := range hl.Webhooks {
		types := strings.Join(h.Types, ",")
		if types == "" {
			types = "all"
		}
		fmt.Fprintf(tw, "%s\t%s\t%d\t%s\t%s\t%s\n", h.HookID, h.State, h.Cursor, h.URL, types, deref(h.LastError))
	}
	_ = tw.Flush()
	return nil
}

// webhook rm: DELETE /webhooks/{id} (admin, 204). JSON output is
// {"ok":true,"hook_id":...,"deleted":true}, since the server sends no body.
func (a *app) webhookRm(ctx context.Context, cmd string, args []string) error {
	fs, g := a.flags(cmd)
	pos, err := parse(fs, cmd, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 || !strings.HasPrefix(pos[0], "wh_") {
		return usagef(cmd, "hum webhook rm takes one hook id, like wh_01JF...")
	}
	c, err := a.client(g)
	if err != nil {
		return err
	}
	if err := c.DeleteWebhook(ctx, pos[0], g.idemKey); err != nil {
		return err
	}
	if g.human {
		fmt.Fprintf(a.stdout, "deleted %s\n", pos[0])
		return nil
	}
	return a.emit([]byte(fmt.Sprintf(`{"hook_id":%q,"deleted":true}`, pos[0])))
}
