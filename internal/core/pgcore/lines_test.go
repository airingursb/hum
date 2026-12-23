package pgcore

import (
	"bytes"
	"context"
	"io"
	"reflect"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/airingursb/hum/internal/core"
)

// wholeLineRanges is the line-range answer computed from the whole content,
// as ReadFiles did before it streamed: the reference lineRanges must match.
func wholeLineRanges(content []byte, specs []core.LineRange) (int, []core.LineSlice, bool) {
	lines := splitLines(content)
	var out []core.LineSlice
	trunc := false
	for _, r := range specs {
		from, to := r.From, r.To
		if to == 0 || to > len(lines) {
			if to > len(lines) {
				trunc = true
			}
			to = len(lines)
		}
		if from > len(lines) {
			trunc = true
			out = append(out, core.LineSlice{From: from, To: from - 1})
			continue
		}
		text := strings.Join(lines[from-1:to], "\n")
		if to < len(lines) || bytes.HasSuffix(content, []byte("\n")) {
			text += "\n"
		}
		out = append(out, core.LineSlice{From: from, To: to, Text: text})
	}
	return len(lines), out, trunc
}

func TestScanLinesMatchesSplitLines(t *testing.T) {
	long := strings.Repeat("x", 200<<10) // longer than the reader's buffer
	contents := []string{"", "a", "a\n", "\n", "\n\n", "a\nb", "a\nb\n", "x\r\ny\r\n", "a\n\nb\n",
		long, long + "\n", "a\n" + long + "\nb", "a\n" + long + "\n" + long + "\nc\n"}
	specs := [][]core.LineRange{
		{{From: 1}}, {{From: 1, To: 1}}, {{From: 2, To: 3}}, {{From: 3}}, {{From: 5, To: 9}},
		{{From: 2, To: 2}, {From: 1, To: 1}}, {{From: 1, To: 2}, {From: 2, To: 4}}, {{From: 4, To: 4}, {From: 1}},
	}
	for ci, c := range contents {
		for _, sp := range specs {
			keep := func(n int) bool {
				for _, r := range sp {
					if n >= r.From && (r.To == 0 || n <= r.To) {
						return true
					}
				}
				return false
			}
			sc, err := scanLines(strings.NewReader(c), keep, 0)
			must(t, err)
			lines := splitLines([]byte(c))
			if sc.total != len(lines) || !sc.whole || sc.endsNL != (len(c) > 0 && c[len(c)-1] == '\n') {
				t.Fatalf("content %d: total %d whole %v endsNL %v, want %d", ci, sc.total, sc.whole, sc.endsNL, len(lines))
			}
			for n, l := range sc.kept {
				if !keep(n) || l != lines[n-1] {
					t.Fatalf("content %d spec %v: line %d = %.20q", ci, sp, n, l)
				}
			}
			for n := range lines {
				if _, ok := sc.kept[n+1]; keep(n+1) && !ok {
					t.Fatalf("content %d spec %v: line %d not kept", ci, sp, n+1)
				}
			}
		}
	}
}

// countingObjects counts the bytes read from the objects it serves.
type countingObjects struct {
	*memStore
	read atomic.Int64
}

type countedBody struct {
	io.ReadCloser
	n *atomic.Int64
}

func (b countedBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	b.n.Add(int64(n))
	return n, err
}

func (s *countingObjects) Get(ctx context.Context, key string) (io.ReadCloser, error) {
	rc, err := s.memStore.Get(ctx, key)
	if err != nil {
		return nil, err
	}
	return countedBody{rc, &s.read}, nil
}

// #85 / 8.1: reads by line range stream the object. They answer as the
// whole-content computation did, stop at the last requested line once the
// line count is known, and do not hold a big file in memory.
func TestReadLinesStreams(t *testing.T) {
	e := newEnv(t)
	e.repo("kb")
	a := e.agent("/kb/")
	objs := &countingObjects{memStore: e.obj}
	svc, err := New(Config{Pool: e.pool, Objects: objs, Merger: &testMerger{}})
	must(t, err)

	var buf bytes.Buffer
	for i := 0; buf.Len() < 3<<20; i++ { // over InlineContentLimit
		buf.WriteString("line ")
		buf.WriteString(strings.Repeat("y", i%97))
		buf.WriteString("\n")
	}
	buf.WriteString("last line without newline")
	big := buf.Bytes()
	sum := core.Hash(h(string(big)))
	d := e.open(a, "big")
	_, err = svc.Upload(e.ctx, a, d.Draft.ID, sum, int64(len(big)), bytes.NewReader(big))
	must(t, err)
	w := e.write(a, d.Draft.ID, 0, core.Change{Path: "/kb/big.txt", Op: core.OpAdd, NewBlob: &sum})
	_, err = svc.Merge(e.ctx, a, core.MergeRequest{DraftID: d.Draft.ID, Rev: w.Rev})
	must(t, err)

	read := func(specs ...core.LineRange) core.FileResult {
		t.Helper()
		r, err := svc.ReadFiles(e.ctx, a, core.ReadFilesRequest{Version: "main", Files: []core.FileReadSpec{{Path: "/kb/big.txt", Lines: specs}}})
		must(t, err)
		return r.Files[0]
	}
	check := func(specs ...core.LineRange) {
		t.Helper()
		got := read(specs...)
		total, ranges, trunc := wholeLineRanges(big, specs)
		if got.TotalLines != total || got.Truncated != trunc || !reflect.DeepEqual(got.Ranges, ranges) {
			t.Fatalf("%v: total %d trunc %v ranges %d, want %d %v %d", specs, got.TotalLines, got.Truncated, len(got.Ranges), total, trunc, len(ranges))
		}
	}

	// line_count unknown: read to the end once, and fill it
	objs.read.Store(0)
	check(core.LineRange{From: 1, To: 3})
	if n := objs.read.Load(); n != int64(len(big)) {
		t.Fatalf("read %d bytes with no line count, want all %d", n, len(big))
	}
	var lc *int32
	must(t, e.pool.QueryRow(e.ctx, `SELECT line_count FROM blobs WHERE sha256 = $1`, sum[:]).Scan(&lc))
	total, _, _ := wholeLineRanges(big, nil)
	if lc == nil || int(*lc) != total {
		t.Fatalf("line_count %v, want %d", lc, total)
	}

	// known now: the head of the file is read, not the rest
	objs.read.Store(0)
	check(core.LineRange{From: 1, To: 3})
	if n := objs.read.Load(); n > 256<<10 {
		t.Fatalf("read %d bytes for lines 1-3", n)
	}
	for _, sp := range [][]core.LineRange{
		{{From: total - 2}}, {{From: total, To: total}}, {{From: total - 1, To: total + 5}}, {{From: total + 1, To: total + 3}},
		{{From: 10, To: 12}, {From: 2, To: 2}, {From: total}}, {{From: 1000, To: 1010}},
	} {
		check(sp...)
	}

	// memory follows the answer, not the file
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	read(core.LineRange{From: total - 1})
	runtime.ReadMemStats(&after)
	if got := after.TotalAlloc - before.TotalAlloc; got > 1<<20 {
		t.Fatalf("allocated %d bytes to read the last two lines of a %d byte file", got, len(big))
	}
}
