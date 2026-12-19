package clienttest

import (
	"fmt"
	"net/http"
	"strings"

	"github.com/airingursb/hum/internal/apierr"
)

// format=unified on GET /diff and GET /drafts/{id}/diff. The fake renders
// each changed text file as one hunk that removes every old line and adds
// every new one, with the headers internal/api writes; it does not look for
// common lines. A side holding a NUL byte counts as binary and gets no
// unified text, as the real server leaves binary files out.

// diffFormat reads the format query: true for unified. Anything other than
// files or unified is an INVALID_ARGUMENT, as on the real server.
func (s *Server) diffFormat(w http.ResponseWriter, r *http.Request) (unified, ok bool) {
	switch f := r.URL.Query().Get("format"); f {
	case "", "files":
		return false, true
	case "unified":
		return true, true
	default:
		s.writeError(w, 400, apierr.InvalidArgument, fmt.Sprintf("format must be files or unified, got %q", f), nil)
		return false, false
	}
}

// addUnified sets "unified" on the entries of diffViews(from, to, ...).
func addUnified(entries []map[string]any, from, to map[string]string) {
	for _, e := range entries {
		p := e["path"].(string)
		a, inA := from[p]
		b, inB := to[p]
		if strings.ContainsRune(a, 0) || strings.ContainsRune(b, 0) {
			continue
		}
		oldName, newName := "/dev/null", "/dev/null"
		if inA {
			oldName = "a" + p
		}
		if inB {
			newName = "b" + p
		}
		la, lb := splitLines(a), splitLines(b)
		var sb strings.Builder
		fmt.Fprintf(&sb, "--- %s\n+++ %s\n@@ -%s +%s @@\n", oldName, newName, hunkRange(len(la)), hunkRange(len(lb)))
		writeLines(&sb, "-", la)
		writeLines(&sb, "+", lb)
		e["unified"] = sb.String()
	}
}

func splitLines(s string) []string {
	if s == "" {
		return nil
	}
	lines := strings.SplitAfter(s, "\n")
	if lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	return lines
}

// hunkRange is start,count of a hunk that covers n lines from the top.
func hunkRange(n int) string {
	if n == 0 {
		return "0,0"
	}
	return fmt.Sprintf("1,%d", n)
}

func writeLines(sb *strings.Builder, sign string, lines []string) {
	for _, l := range lines {
		sb.WriteString(sign + l)
		if !strings.HasSuffix(l, "\n") {
			sb.WriteString("\n\\ No newline at end of file\n")
		}
	}
}
