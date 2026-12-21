package api

import (
	"bytes"
	"testing"

	"github.com/airingursb/hum/internal/core"
)

// A changeset the key can read none of is the HiddenChangeset placeholder:
// only hidden, ref, seq and created_at, whatever else core left set.
func TestHiddenChangeset(t *testing.T) {
	spec := loadSpec(t)
	h := newHarness(t)
	hidden := true
	h.core.changeset = func(c core.Caller, ref string, seq int64) (core.Changeset, error) {
		nb := hashOf(2)
		return core.Changeset{Hidden: hidden, Ref: ref, Seq: seq, Hash: hashOf(3), ParentHash: hashOf(4), Kind: core.ChangesetNormal,
			Message: "secret plans", By: core.Provenance{Author: "user:alice"}, DraftID: draftID, DraftRev: 2, FileCount: 1,
			Files: []core.ChangesetFile{{Path: "/kb/secret/s.md", Op: core.OpAdd, NewBlob: &nb, NewMode: core.ModeFile}}, CreatedAt: t0}, nil
	}
	r := h.do("GET", "/api/v1/changesets/42", secretReadOnly, "", nil)
	const want = `{"hidden":true,"ref":"main","seq":42,"created_at":"2026-12-19T10:00:00Z"}`
	if b := string(bytes.TrimSpace(r.body)); r.status != 200 || b != want {
		t.Fatalf("hidden: %d %s", r.status, b)
	}
	checkShape(t, spec, specSchema(t, spec, "HiddenChangeset"), any(r.json(t)), "HiddenChangeset")
	r = h.do("GET", "/api/v1/changesets/42?ref=legacy/kb", secretReadOnly, "", nil)
	if m := r.json(t); m["ref"] != "legacy/kb" || m["hidden"] != true || len(m) != 4 {
		t.Fatalf("hidden legacy: %s", r.body)
	}

	// Not hidden: the full Changeset, with no hidden key.
	hidden = false
	r = h.do("GET", "/api/v1/changesets/42", secretReadOnly, "", nil)
	m := r.json(t)
	checkShape(t, spec, specSchema(t, spec, "Changeset"), any(m), "Changeset")
	if _, ok := m["hidden"]; ok || m["message"] != "secret plans" || r.status != 200 {
		t.Fatalf("visible: %s", r.body)
	}
}
