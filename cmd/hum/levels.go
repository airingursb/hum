package main

import (
	"context"

	"github.com/airingursb/hum/internal/client"
)

// Confidentiality levels in -H output and error hints (13.4, v0.2, #118
// I-7). Levels are numbers on the wire; GET /levels names them. Every
// lookup here is best effort: when it fails (an older humd, a key without
// read) levels print as bare numbers and nothing else changes.

// levelNames reads GET /levels for display; nil when it cannot be read.
func (a *app) levelNames(ctx context.Context, c *client.Client) *client.LevelList {
	l, err := c.Levels(ctx)
	if err != nil {
		return nil
	}
	return l
}
