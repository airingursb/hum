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

func TestCanReadSubtree(t *testing.T) {
	s := mustCompile(t, teamNotes())
	lc := testLevels()
	for _, c := range []struct {
		name string
		key  core.Caller
		dir  string
		want bool
	}{
		{"internal key, all-internal subtree", person1, "/tn/open/", true},
		{"internal key, a file", person1, "/tn/open/a.md", true},
		{"internal key, repo with restricted and secret below", person1, "/tn/", false},
		{"internal key, the policy files take the repo's highest level", person1, "/tn/.hum/", false},
		{"secret key, everything", person3, "/", true},
		{"secret key, the policy files", person3, "/tn/.hum/", true},
		{"paths below dir only", docsOnly, "/tn/", false},
		{"session key, no agent rule below", agent3, "/tn/open/", true},
		{"session key, secret subtree without agent rule", agent3, "/tn/vault/", true},
		{"session key, deny and labels rules below", agent3, "/tn/", false},
		{"session key with the labels, labels subtree", agent2lab, "/tn/meetings/", true},
		{"session key with other labels", agent2bad, "/tn/meetings/", false},
		{"session key, deny rule", agent3, "/tn/drafts/", false},
		{"key on /tn/ only, the root", person1, "/", false},
		{"session key, the root", agent3, "/", false},
		{"repo without rules, public default", person1, "/pub/", false}, // person1's paths are /tn/ only
		{"repo without rules, any key on /", person3, "/pub/", true},
		{"repo without a policy at all", person3, "/other/", true},
		{"not canonical", person3, "/tn/../tn/open/", false},
		{"a name without /: the file and the directory of that name", person1, "/tn/vault", false},
	} {
		if got := CanReadSubtree(c.key, s, lc, c.dir); got != c.want {
			t.Errorf("%s: CanReadSubtree(%s, %s) = %v, want %v", c.name, c.key.KeyID, c.dir, got, c.want)
		}
	}
	if CanReadSubtree(person3, mapSnap{}, lc, "/tn/") {
		t.Fatal("a foreign snapshot cannot list its rules: false")
	}
}
