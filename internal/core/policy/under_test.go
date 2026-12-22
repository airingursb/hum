package policy

import (
	"slices"
	"testing"

	"github.com/airingursb/hum/internal/core"
)

func TestLevelsUnder(t *testing.T) {
	s := mustCompile(t, teamNotes())
	for _, c := range []struct {
		dir  string
		want []core.Level
	}{
		{"/", []core.Level{public, internal, restricted, secret}},
		{"/tn/", []core.Level{internal, restricted, secret}},
		{"/tn/open/", []core.Level{internal}},
		{"/tn/open/a.md", []core.Level{internal}},
		{"/tn/meetings/", []core.Level{restricted}},
		{"/tn/vault", []core.Level{internal, secret}}, // the file /tn/vault and the directory /tn/vault/
		{"/tn/vault/inner/", []core.Level{secret}},
		{"/tn/.hum/", []core.Level{internal, secret}},            // the policy files take the repo's highest level
		{"/tn/.hum/policy.yaml", []core.Level{internal, secret}}, // the file (secret) and a directory of that name (internal)
		{"/pub/", []core.Level{public}},
		{"/other/", []core.Level{internal}},       // a repo without a policy is at the default
		{"/tn/../tn/open/", []core.Level{secret}}, // not canonical: fails closed to the top level
	} {
		got, ok := LevelsUnder(s, c.dir)
		if !ok || !slices.Equal(got, c.want) {
			t.Errorf("LevelsUnder(%s) = %v %v, want %v", c.dir, got, ok, c.want)
		}
	}
	if _, ok := LevelsUnder(mapSnap{}, "/tn/"); ok {
		t.Fatal("a foreign snapshot cannot list its levels")
	}
}
