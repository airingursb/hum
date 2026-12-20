package api

import (
	"net/http"
	"slices"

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

// listReclassifications is GET /admin/reclassifications. I-6 实现前的占位:
// the reclassify jobs are not wired to the API yet, so it answers 503
// UNAVAILABLE like a feature the server was built without.
func (rc *reqCtx) listReclassifications() (int, any, error) {
	return 0, nil, featureOff("reclassify jobs")
}
