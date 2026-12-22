package api

import (
	"fmt"
	"net/http"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/airingursb/hum/internal/core"
)

// Confidentiality levels (13.4, v0.2, D43).

// listLevels is GET /levels: the deployment level config. Ids are what every
// other endpoint sends; names are for display. ConstantTimeArchive and the
// storage settings per level are not shown (openapi listLevels).
func (rc *reqCtx) listLevels() (int, any, error) {
	lc := rc.s.core.Levels()
	defs := slices.Clone(lc.Levels)
	slices.SortStableFunc(defs, func(a, b core.LevelDef) int { return int(a.ID) - int(b.ID) })
	out := wireLevelList{Levels: make([]wireLevelDef, 0, len(defs)), Default: int(lc.Default), KeyDefault: int(lc.KeyDefault)}
	for _, d := range defs {
		out.Levels = append(out.Levels, wireLevelDef{ID: int(d.ID), Name: d.Name, Conceal: d.Conceal})
	}
	return http.StatusOK, out, nil
}

type wireLevelList struct {
	Levels     []wireLevelDef `json:"levels"`
	Default    int            `json:"default"`
	KeyDefault int            `json:"key_default"`
}

type wireLevelDef struct {
	ID      int    `json:"id"`
	Name    string `json:"name"`
	Conceal bool   `json:"conceal"`
}

// listReclassifications is GET /admin/reclassifications: the backfill jobs
// after level changes, newest first. Which jobs a caller sees (not those on
// prefixes it cannot read, admin included, D43 Q4) and the cursor are
// core's; the cursor is passed through as is.
func (rc *reqCtx) listReclassifications() (int, any, error) {
	q := rc.r.URL.Query()
	prefix := q.Get("prefix")
	if err := dirPrefixParam("prefix", prefix); err != nil {
		return 0, nil, err
	}
	var state core.ReclassifyState
	if raw := q.Get("state"); raw != "" {
		st, err := parseReclassifyState(raw)
		if err != nil {
			return 0, nil, badArg(err.Error())
		}
		state = st
	}
	page, err := pageParams(q)
	if err != nil {
		return 0, nil, err
	}
	res, err := rc.s.core.ListReclassify(rc.r.Context(), rc.caller, core.ListReclassifyRequest{Prefix: prefix, State: state, Page: page})
	if err != nil {
		return 0, nil, err
	}
	out := wireReclassifyList{Jobs: make([]wireReclassifyJob, 0, len(res.Jobs)), NextCursor: cursor(res.NextCursor)}
	for _, j := range res.Jobs {
		out.Jobs = append(out.Jobs, toReclassifyJob(j))
	}
	return http.StatusOK, out, nil
}

// MaxLevelID is the maximum of openapi Level (smallint in access_keys).
const MaxLevelID = 32767

// maxDirPathLen is the maxLength of openapi DirPath.
const maxDirPathLen = 4096

// dirPrefixParam checks an optional DirPath query parameter: absolute and
// ending with "/".
func dirPrefixParam(name, v string) error {
	if v == "" {
		return nil
	}
	if !strings.HasPrefix(v, "/") || !strings.HasSuffix(v, "/") {
		return badArg("query parameter " + name + " must be a directory path starting and ending with /")
	}
	if utf8.RuneCountInString(v) > maxDirPathLen {
		return badArg("query parameter " + name + " is longer than 4096 characters")
	}
	return nil
}

var reclassifyStates = []struct {
	s core.ReclassifyState
	n string
}{
	{core.ReclassifyPending, "pending"},
	{core.ReclassifyRunning, "running"},
	{core.ReclassifyDone, "done"},
	{core.ReclassifySuperseded, "superseded"},
	{core.ReclassifyFailed, "failed"},
}

func reclassifyStateStr(s core.ReclassifyState) string {
	for _, e := range reclassifyStates {
		if e.s == s {
			return e.n
		}
	}
	return ""
}

func parseReclassifyState(v string) (core.ReclassifyState, error) {
	for _, e := range reclassifyStates {
		if e.n == v {
			return e.s, nil
		}
	}
	return 0, fmt.Errorf("state %q is not one of pending, running, done, superseded, failed", v)
}

type wireReclassifyJob struct {
	JobID      string  `json:"job_id"`
	Prefix     string  `json:"prefix"`
	From       int     `json:"from"`
	To         int     `json:"to"`
	SourceSeq  int64   `json:"source_seq"`
	State      string  `json:"state"`
	Copied     int64   `json:"copied"`
	Skipped    int64   `json:"skipped"`
	LastError  *string `json:"last_error"`
	CreatedAt  string  `json:"created_at"`
	FinishedAt *string `json:"finished_at"`
}

type wireReclassifyList struct {
	Jobs       []wireReclassifyJob `json:"jobs"`
	NextCursor *string             `json:"next_cursor"`
}

func toReclassifyJob(j core.ReclassifyJob) wireReclassifyJob {
	return wireReclassifyJob{
		JobID:      j.JobID,
		Prefix:     j.Prefix,
		From:       int(j.From),
		To:         int(j.To),
		SourceSeq:  j.SourceSeq,
		State:      reclassifyStateStr(j.State),
		Copied:     j.Copied,
		Skipped:    j.Skipped,
		LastError:  strPtr(j.LastError),
		CreatedAt:  timeStr(j.CreatedAt),
		FinishedAt: timePtr(j.FinishedAt),
	}
}

// levelPtr is an optional level for the wire; nil stays nil (omitted).
func levelPtr(l *core.Level) *int {
	if l == nil {
		return nil
	}
	n := int(*l)
	return &n
}
