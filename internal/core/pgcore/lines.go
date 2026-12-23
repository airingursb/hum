package pgcore

import (
	"bufio"
	"context"
	"errors"
	"io"
	"strings"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

// lineScan is what scanLines found.
type lineScan struct {
	kept   map[int]string // line number -> line without its "\n"
	total  int            // lines read; the file's count only when whole
	whole  bool           // read to the end
	endsNL bool           // the last line read ended with "\n"
}

// scanLines reads text line by line, as splitLines cuts it, and keeps only
// the lines keep asks for, so memory follows what is returned, not the file
// (8.1). It stops once line stopAfter is read (0 = read to the end). A line
// that is not kept is skipped without being held, however long it is.
func scanLines(r io.Reader, keep func(n int) bool, stopAfter int) (lineScan, error) {
	out := lineScan{kept: map[int]string{}}
	br := bufio.NewReaderSize(r, 64<<10)
	var cur []byte
	partial := false
	keeping := keep(1)
	for {
		chunk, err := br.ReadSlice('\n')
		if len(chunk) > 0 {
			partial = true
			if keeping {
				cur = append(cur, chunk...)
			}
		}
		switch {
		case err == nil: // a line ended with "\n"
			out.total++
			if keeping {
				out.kept[out.total] = string(cur[:len(cur)-1])
				cur = cur[:0]
			}
			partial = false
			if stopAfter > 0 && out.total >= stopAfter {
				out.endsNL = true
				return out, nil
			}
			keeping = keep(out.total + 1)
		case errors.Is(err, bufio.ErrBufferFull):
		case errors.Is(err, io.EOF):
			out.whole = true
			if partial { // last line without "\n"
				out.total++
				if keeping {
					out.kept[out.total] = string(cur)
				}
			} else {
				out.endsNL = out.total > 0
			}
			return out, nil
		default:
			return out, err
		}
	}
}

// lineRanges answers a read by line ranges of a text blob (8.1) by streaming
// the object: it reads only as far as the last requested line when the line
// count is known and every range has an end, and to the end otherwise,
// filling blobs.line_count the first time.
func (s *Service) lineRanges(ctx context.Context, h core.Hash, m blobMeta, specs []core.LineRange) (total int, ranges []core.LineSlice, truncated bool, err error) {
	last, open := 0, false
	for _, r := range specs {
		if r.From < 1 {
			return 0, nil, false, cerrf(apierr.InvalidArgument, "line ranges start at 1")
		}
		if r.To != 0 && r.To < r.From {
			return 0, nil, false, cerrf(apierr.InvalidArgument, "line range %d-%d is reversed", r.From, r.To)
		}
		if r.To == 0 {
			open = true
		}
		last = max(last, r.To)
	}
	stop := 0
	if m.lineCount != nil && !open && last <= int(*m.lineCount) {
		stop = last
	}
	keep := func(n int) bool {
		for _, r := range specs {
			if n >= r.From && (r.To == 0 || n <= r.To) {
				return true
			}
		}
		return false
	}
	rc, err := s.openBlob(ctx, h, m)
	if err != nil {
		return 0, nil, false, err
	}
	sc, err := scanLines(rc, keep, stop)
	rc.Close()
	if err != nil {
		return 0, nil, false, s.objectReadFailed(ctx, h, m, err)
	}
	total = sc.total
	if !sc.whole {
		total = int(*m.lineCount)
	} else if m.lineCount == nil {
		_, _ = s.pool.Exec(ctx, `UPDATE blobs SET line_count = $2 WHERE sha256 = $1 AND line_count IS NULL`, h[:], total)
	}
	for _, r := range specs {
		from, to := r.From, r.To
		if to == 0 || to > total {
			if to > total {
				truncated = true
			}
			to = total
		}
		if from > total {
			truncated = true
			ranges = append(ranges, core.LineSlice{From: from, To: from - 1})
			continue
		}
		var b strings.Builder
		for n := from; n <= to; n++ {
			if n > from {
				b.WriteByte('\n')
			}
			b.WriteString(sc.kept[n])
		}
		if to < total || sc.endsNL {
			b.WriteByte('\n')
		}
		ranges = append(ranges, core.LineSlice{From: from, To: to, Text: b.String()})
	}
	return total, ranges, truncated, nil
}
