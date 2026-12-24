package api

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/airingursb/hum/internal/core"
	"github.com/airingursb/hum/internal/merge"
)

// Unified diffs for format=unified (GET /diff, GET /drafts/{id}/diff; 8.1,
// 9.2). Core returns hashes only (Reader.Diff); the API layer reads both sides
// at the resolved versions and renders the line diff with internal/merge.

// UnifiedContext is the number of unchanged lines around each hunk.
const UnifiedContext = 3

// MaxUnifiedBytes bounds the unified text of one response. A 1 MB file
// whose edit distance is over merge.MaxEditDistance renders as one replaced
// hunk of about 2 MB, so without a bound a diff of many such files could
// grow without limit. Entries past the bound keep Unified empty, as a file
// over 1 MB does; files are taken in the order core returned them.
const MaxUnifiedBytes = 8 << 20

// unifiedReadBatch bounds how many files one ReadFiles call asks for.
const unifiedReadBatch = MaxBatchGetFiles

// addUnified fills a unified text diff into the entries whose sides are both
// text and readable inline. Entries without one (binary or not valid UTF-8,
// over core.InlineContentLimit, pruned, mode-only, past MaxUnifiedBytes)
// keep Unified empty.
func addUnified(ctx context.Context, rd core.Reader, c core.Caller, d core.DiffResult) (map[string]string, error) {
	from, to := versionPinned(d.From), versionPinned(d.To)
	var oldPaths, newPaths []string
	for _, e := range d.Entries {
		if e.Pruned || e.Purged || !contentChanged(e) {
			continue
		}
		if e.OldBlob != nil {
			oldPaths = append(oldPaths, e.Path)
		}
		if e.NewBlob != nil {
			newPaths = append(newPaths, e.Path)
		}
	}
	oldSide, err := readSide(ctx, rd, c, from, oldPaths)
	if err != nil {
		return nil, err
	}
	newSide, err := readSide(ctx, rd, c, to, newPaths)
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	total := 0
	for _, e := range d.Entries {
		if e.Pruned || e.Purged || !contentChanged(e) {
			continue
		}
		oldName, newName := "/dev/null", "/dev/null"
		var a, b []byte
		if e.OldBlob != nil {
			s, ok := oldSide[e.Path]
			if !ok {
				continue
			}
			a, oldName = s, "a"+e.Path
		}
		if e.NewBlob != nil {
			s, ok := newSide[e.Path]
			if !ok {
				continue
			}
			b, newName = s, "b"+e.Path
		}
		u := unifiedDiff(oldName, newName, a, b)
		if u == "" || total+len(u) > MaxUnifiedBytes {
			continue
		}
		total += len(u)
		out[e.Path] = u
	}
	return out, nil
}

func contentChanged(e core.DiffEntry) bool {
	if e.OldBlob == nil && e.NewBlob == nil {
		return false
	}
	return e.OldBlob == nil || e.NewBlob == nil || *e.OldBlob != *e.NewBlob
}

// readSide reads paths at version and keeps the text files that came back
// inline. Text detection in core looks only at the start of a file, so a
// file that is not valid UTF-8 is left out here: JSON would turn its bad
// bytes into U+FFFD and the diff would show changes that aren't there.
func readSide(ctx context.Context, rd core.Reader, c core.Caller, version string, paths []string) (map[string][]byte, error) {
	out := map[string][]byte{}
	for len(paths) > 0 {
		n := min(len(paths), unifiedReadBatch)
		specs := make([]core.FileReadSpec, n)
		for i, p := range paths[:n] {
			specs[i] = core.FileReadSpec{Path: p}
		}
		paths = paths[n:]
		res, err := rd.ReadFiles(ctx, c, core.ReadFilesRequest{Version: version, Files: specs})
		if err != nil {
			return nil, err
		}
		for _, f := range res.Files {
			if !f.Exists || !f.IsText || f.Pruned != nil || f.DownloadURL != "" || int64(len(f.Content)) != f.Size || !utf8.Valid(f.Content) {
				continue
			}
			out[f.Path] = f.Content
		}
	}
	return out, nil
}

// unifiedDiff renders a as oldName against b as newName in the unified
// format of diff -u / git diff, with UnifiedContext lines of context. A line
// without a final '\n' is followed by "\ No newline at end of file". Equal
// inputs give "". When the edit distance is over merge.MaxEditDistance the
// whole file is one replaced hunk.
func unifiedDiff(oldName, newName string, a, b []byte) string {
	if bytes.Equal(a, b) {
		return ""
	}
	la, lb := merge.SplitLines(a), merge.SplitLines(b)
	hunks, ok := merge.DiffLines(la, lb)
	if !ok {
		hunks = []merge.DiffHunk{{Base: merge.Range{End: len(la)}, New: merge.Range{End: len(lb)}}}
	}
	if len(hunks) == 0 {
		return ""
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "--- %s\n+++ %s\n", oldName, newName)
	for i := 0; i < len(hunks); {
		// Group hunks whose gap of unchanged lines fits in both contexts.
		j := i + 1
		for j < len(hunks) && hunks[j].Base.Start-hunks[j-1].Base.End <= 2*UnifiedContext {
			j++
		}
		first, last := hunks[i], hunks[j-1]
		pre := min(UnifiedContext, first.Base.Start)
		post := min(UnifiedContext, len(la)-last.Base.End)
		aStart, aEnd := first.Base.Start-pre, last.Base.End+post
		bStart, bEnd := first.New.Start-pre, last.New.End+post
		fmt.Fprintf(&sb, "@@ -%s +%s @@\n", hunkRange(aStart, aEnd-aStart), hunkRange(bStart, bEnd-bStart))
		ai := aStart
		for _, h := range hunks[i:j] {
			for ; ai < h.Base.Start; ai++ {
				writeLine(&sb, ' ', la[ai])
			}
			for k := h.Base.Start; k < h.Base.End; k++ {
				writeLine(&sb, '-', la[k])
			}
			for k := h.New.Start; k < h.New.End; k++ {
				writeLine(&sb, '+', lb[k])
			}
			ai = h.Base.End
		}
		for ; ai < aEnd; ai++ {
			writeLine(&sb, ' ', la[ai])
		}
		i = j
	}
	return sb.String()
}

// hunkRange is "start,count" with 1-based start; a count of 1 is left out
// and an empty range names the line before it, as diff -u does.
func hunkRange(start, count int) string {
	switch count {
	case 0:
		return fmt.Sprintf("%d,0", start)
	case 1:
		return fmt.Sprintf("%d", start+1)
	}
	return fmt.Sprintf("%d,%d", start+1, count)
}

func writeLine(sb *strings.Builder, mark byte, line []byte) {
	sb.WriteByte(mark)
	sb.Write(line)
	if len(line) == 0 || line[len(line)-1] != '\n' {
		sb.WriteString("\n\\ No newline at end of file\n")
	}
}
