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
// --pg-dsn, ...); it never counts as a pass or a failure, and the reason is
// always reported.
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
	Tool       string         `json:"tool"`
	Command    string         `json:"command"`
	Row        int            `json:"acceptance_row"`
	Server     string         `json:"server"`
	Repo       string         `json:"repo"`
	Dir        string         `json:"dir"`
	RunID      string         `json:"run_id"`
	Started    time.Time      `json:"started"`
	Finished   time.Time      `json:"finished"`
	Params     map[string]any `json:"params"`
	Checks     []Check        `json:"checks"`
	Pass       bool           `json:"pass"`
	Data       any            `json:"data"`
	Notes      []string       `json:"notes,omitempty"`
	OutcomeLog string         `json:"outcome_log,omitempty"`
	// Out is where the report is written; not part of the JSON.
	Out string `json:"-"`
}

// Finish sets Pass: true when no check failed and at least one ran.
func (r *Report) Finish() {
	r.Finished = time.Now().UTC()
	ran := 0
	r.Pass = true
	for _, c := range r.Checks {
		switch c.Status {
		case Fail:
			r.Pass = false
		case Pass:
			ran++
		}
	}
	if ran == 0 {
		r.Pass = false
	}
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
