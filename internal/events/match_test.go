package events

import (
	"testing"

	"github.com/airingursb/hum/internal/core"
)

func TestMatches(t *testing.T) {
	merged := core.EventChangesetMerged
	conflict := core.EventDraftConflict
	cases := []struct {
		name  string
		types []core.EventType
		pres  []string
		ev    OutboxEvent
		want  bool
	}{
		{"no filters", nil, nil, OutboxEvent{Type: conflict, Paths: []string{"/x/a"}}, true},
		{"type in", []core.EventType{merged}, nil, OutboxEvent{Type: merged}, true},
		{"type out", []core.EventType{merged}, nil, OutboxEvent{Type: conflict}, false},
		{"path under dir prefix", nil, []string{"/app/"}, OutboxEvent{Paths: []string{"/docs/a.md", "/app/x/y.go"}}, true},
		{"path outside", nil, []string{"/app/"}, OutboxEvent{Paths: []string{"/docs/a.md"}}, false},
		{"dir prefix is not a name prefix", nil, []string{"/app/"}, OutboxEvent{Paths: []string{"/apple/a"}}, false},
		{"file prefix exact", nil, []string{"/app/README.md"}, OutboxEvent{Paths: []string{"/app/README.md"}}, true},
		{"prefix without slash is one file", nil, []string{"/hum/docs"}, OutboxEvent{Paths: []string{"/hum/docs/a.md"}}, false},
		{"prefix without slash matches that file", nil, []string{"/hum/docs"}, OutboxEvent{Paths: []string{"/hum/docs"}}, true},
		{"prefix without slash is not a name prefix", nil, []string{"/app"}, OutboxEvent{Paths: []string{"/apple"}}, false},
		{"prefixes: file hook inside event dir", nil, []string{"/app/README.md"}, OutboxEvent{Prefixes: []string{"/app/"}}, true},
		{"prefixes: file hook is not a dir", nil, []string{"/app"}, OutboxEvent{Prefixes: []string{"/app/svc/"}}, false},
		{"paths win over prefixes", nil, []string{"/app/b/"}, OutboxEvent{Prefixes: []string{"/app/"}, Paths: []string{"/app/a/x"}}, false},
		{"prefixes: event dir under hook", nil, []string{"/app/"}, OutboxEvent{Prefixes: []string{"/app/svc/"}}, true},
		{"prefixes: hook under event dir", nil, []string{"/app/svc/api/"}, OutboxEvent{Prefixes: []string{"/app/", "/app/svc/"}}, true},
		{"prefixes: disjoint", nil, []string{"/app/other/"}, OutboxEvent{Prefixes: []string{"/app/svc/"}}, false},
		{"touches no paths", nil, []string{"/app/"}, OutboxEvent{Type: core.EventDraftStateChanged}, true},
		{"type and prefix both needed", []core.EventType{merged}, []string{"/app/"}, OutboxEvent{Type: conflict, Paths: []string{"/app/a"}}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := Webhook{Types: c.types, Prefixes: c.pres}
			if got := Matches(h, c.ev); got != c.want {
				t.Fatalf("Matches = %v, want %v", got, c.want)
			}
		})
	}
}
