package main

import (
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Check statuses. SKIPPED means the check could not run (missing route, no
// --pg-dsn, a writer kind turned off, ...); the reason is always reported.
// A skipped check fails the report unless --allow-skip is given, so a run
// that left out part of an acceptance row never reads as that row passing.
const (
	Pass    = "PASS"
	Fail    = "FAIL"
	Skipped = "SKIPPED"
)

// Check is one acceptance check.
type Check struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Status string `json:"status"`
	Via    string `json:"via,omitempty"` // "client", "http", "pg"
	Detail string `json:"detail"`
	// Evidence lists up to a few offending items when Status is FAIL.
	Evidence []string `json:"evidence,omitempty"`
}

// Report is what both subcommands write to --out as JSON.
type Report struct {
	Tool     string         `json:"tool"`
	Command  string         `json:"command"`
	Row      int            `json:"acceptance_row"`
	Server   string         `json:"server"`
	Repo     string         `json:"repo"`
	Dir      string         `json:"dir"`
	RunID    string         `json:"run_id"`
	Started  time.Time      `json:"started"`
	Finished time.Time      `json:"finished"`
	Params   map[string]any `json:"params"`
	Checks   []Check        `json:"checks"`
	Pass     bool           `json:"pass"`
	// Skipped lists the ids of skipped checks; AllowSkip records whether
	// --allow-skip let the report pass anyway.
	Skipped    []string `json:"skipped"`
	AllowSkip  bool     `json:"allow_skip"`
	Data       any      `json:"data"`
	Notes      []string `json:"notes,omitempty"`
	OutcomeLog string   `json:"outcome_log,omitempty"`
	// Out is where the report is written; not part of the JSON.
	Out string `json:"-"`
}

// Finish sets Pass: true when no check failed, at least one ran, and none
// was skipped unless AllowSkip is set.
func (r *Report) Finish() {
	r.Finished = time.Now().UTC()
	ran := 0
	r.Pass = true
	r.Skipped = []string{}
	for _, c := range r.Checks {
		switch c.Status {
		case Fail:
			r.Pass = false
		case Pass:
			ran++
		case Skipped:
			r.Skipped = append(r.Skipped, c.ID)
		}
	}
	if ran == 0 || (len(r.Skipped) > 0 && !r.AllowSkip) {
		r.Pass = false
	}
}

// headline is the verdict for the summary's first line, naming the skipped
// checks so a partial run cannot be mistaken for a full one.
func (r *Report) headline() string {
	v := verdict(r.Pass)
	if len(r.Skipped) == 0 {
		return v
	}
	ids := strings.Join(r.Skipped, ", ")
	if r.AllowSkip {
		return fmt.Sprintf("%s with %d skipped (--allow-skip, not a full acceptance run): %s", v, len(r.Skipped), ids)
	}
	return fmt.Sprintf("%s, %d skipped: %s", v, len(r.Skipped), ids)
}

// Write stores the report as indented JSON at path, creating parent dirs.
func (r *Report) Write(path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	b, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(b, '\n'), 0o644)
}

// writeChecks prints the checks as a Markdown table.
func writeChecks(w io.Writer, checks []Check) {
	fmt.Fprintln(w, "| id | check | result | via | detail |")
	fmt.Fprintln(w, "|---|---|---|---|---|")
	for _, c := range checks {
		fmt.Fprintf(w, "| %s | %s | **%s** | %s | %s |\n", c.ID, c.Name, c.Status, c.Via, mdCell(c.Detail))
	}
	for _, c := range checks {
		if c.Status != Fail || len(c.Evidence) == 0 {
			continue
		}
		fmt.Fprintf(w, "\nEvidence for %s (%s):\n\n", c.ID, c.Name)
		for _, e := range c.Evidence {
			fmt.Fprintf(w, "- `%s`\n", strings.ReplaceAll(e, "`", "'"))
		}
	}
}

func mdCell(s string) string {
	s = strings.ReplaceAll(s, "|", "\\|")
	return strings.ReplaceAll(s, "\n", " ")
}

func verdict(pass bool) string {
	if pass {
		return "PASS"
	}
	return "FAIL"
}

func fmtMS(v float64) string { return fmt.Sprintf("%.2f", v) }

func fmtRatio(v float64) string {
	if math.IsInf(v, 1) {
		return "inf"
	}
	return fmt.Sprintf("%.2f", v)
}

// evidence keeps at most limit items, noting how many were dropped.
func evidence(items []string, limit int) []string {
	if len(items) <= limit {
		return items
	}
	out := append([]string{}, items[:limit]...)
	return append(out, fmt.Sprintf("... and %d more", len(items)-limit))
}
