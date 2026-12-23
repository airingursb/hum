package main

import (
	"context"
	"errors"
	"strconv"
	"time"

	"github.com/airingursb/hum/internal/client"
)

// Confidentiality levels in -H output and error hints (13.4, v0.2, #118
// I-7). Levels are numbers on the wire; GET /levels names them. Every
// lookup here is best effort: when it fails (an older humd, a key without
// read) levels print as bare numbers and nothing else changes.

// levelLookupTimeout bounds the extra reads an error hint makes, so a humd
// that is going away does not hold up the error itself.
const levelLookupTimeout = 5 * time.Second

// levelNames reads GET /levels for display; nil when it cannot be read.
func (a *app) levelNames(ctx context.Context, c *client.Client) *client.LevelList {
	l, err := c.Levels(ctx)
	if err != nil {
		return nil
	}
	return l
}

// levelArg is a level as hum key create --max-level takes it: its name
// when known, else its id.
func levelArg(l *client.LevelList, id int) string {
	if l != nil {
		return l.Name(id)
	}
	return strconv.Itoa(id)
}

// levelErrorHint names the levels of a PATH_FORBIDDEN (or OP_FORBIDDEN,
// MERGE_NOT_ALLOWED) whose details carry need_level, reading GET /levels
// and GET /whoami (for the key's own max_level) with the client the
// command used. "" for other errors, or when the command made no client.
func (a *app) levelErrorHint(ctx context.Context, err error) string {
	var ce *client.Error
	if a.last == nil || !errors.As(err, &ce) {
		return ""
	}
	d, ok := ce.Forbidden()
	if !ok || d.NeedLevel == nil {
		return ""
	}
	ctx, cancel := context.WithTimeout(ctx, levelLookupTimeout)
	defer cancel()
	levels := a.levelNames(ctx, a.last)
	var have *int
	if k, err := a.last.Whoami(ctx); err == nil {
		have = k.MaxLevel
	}
	return levelHint(d, levels, have)
}

// levelHint is the text of levelErrorHint. have is the calling key's
// max_level, nil when unknown. Without path_level the error came from
// issuing a key (POST /keys, need: issue), where need_level is the
// max_level asked for.
func levelHint(d client.PathForbiddenDetails, l *client.LevelList, have *int) string {
	need := levelText(l, d.NeedLevel)
	if d.PathLevel == nil {
		mine := "this key's max_level"
		if have != nil {
			mine = "this key's max_level " + levelText(l, have)
		}
		return "max_level " + need + " is above " + mine + "; a key issues keys only up to its own max_level, unless it has admin"
	}
	what := "this path"
	if d.Path != "" {
		what = d.Path
	}
	s := what + " needs level " + need
	if have != nil {
		s += "; this key has " + levelText(l, have)
	}
	return s + "; use a key whose max_level is " + levelArg(l, *d.NeedLevel) +
		" or higher (hum key create --max-level " + levelArg(l, *d.NeedLevel) + ", from a key that has that level)"
}
