package e2e

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math/rand/v2"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/airingursb/hum/internal/client"
)

// Row 30 (v0.2, #85, #181 section 7; roadmap 20.2 "humd's peak memory does
// not grow with the size of an uploaded file"): a humd process of its own
// takes uploads of three sizes, smallest first, each through the whole path
// (PUT the upload, write it into a draft, merge, read it back through its
// download link and check the hash), twice per size. A sampler reads the
// process's resident memory (VmRSS) every 10 ms. Each size runs on a freshly
// restarted humd (a Go process keeps memory it once used, so sizes sharing a
// process would hide growth); the row keeps the peak above that process's
// idle baseline. The largest size's peak may exceed the
// smallest's by at most uploadMemSlack: an upload held whole in memory
// adds at least its size (96 MiB here).
//
// This tier covers the single PUT (up to core's 100 MB limit). The 2 GB
// tier needs multipart uploads (#207 contract, then the implementation) and
// is recorded as a gap until they exist.
const uploadMemSlack = 32 << 20

var uploadMemSizes = []int{8 << 20, 32 << 20, 96 << 20}

func TestRow30UploadMemory(t *testing.T) {
	r := row(t, 30, "v0.2 large files: humd's peak memory does not grow with the upload size")
	if runtime.GOOS != "linux" {
		r.Skipf("reads the humd process's VmRSS from /proc; runs on Linux")
	}
	h := startHumd(r, 30, nil)
	he := h.api()
	repo := repoName(30)
	he.createRepo(r, repo)
	c := he.client(he.writerKey(r, repo))

	// A Go process keeps memory it once used, so one process would carry the
	// first size's peak into the next. Every size gets a freshly started
	// humd, its own idle baseline and two uploads.
	peaks := make([]int64, len(uploadMemSizes))
	var bases []string
	for i, size := range uploadMemSizes {
		h.restart(r, nil)
		pid := h.cmd.Process.Pid
		base := idleRSS(r, pid)
		bases = append(bases, fmt.Sprintf("%.1f", float64(base)/(1<<20)))
		for round := 0; round < 2; round++ {
			data := uploadMemData(size, uint64(round*10+i))
			path := fmt.Sprintf("/%s/big/r%d-%d.bin", repo, round, size>>20)
			s := startRSSSampler(pid)
			uploadMemRoundTrip(r, c, repo, path, data)
			if d := s.stop() - base; d > peaks[i] {
				peaks[i] = d
			}
		}
	}
	var parts []string
	for i, size := range uploadMemSizes {
		parts = append(parts, fmt.Sprintf("%d MiB: +%.1f MiB", size>>20, float64(peaks[i])/(1<<20)))
	}
	r.note("a fresh humd per size, idle RSS %s MiB; peak above idle (max of 2 uploads): %s",
		strings.Join(bases, "/"), strings.Join(parts, ", "))
	growth := peaks[len(peaks)-1] - peaks[0]
	if growth > uploadMemSlack {
		r.Fatalf("humd's peak RSS grows with the upload size: %d MiB uploads peak %.1f MiB above the %d MiB ones (slack %d MiB); %s",
			uploadMemSizes[len(uploadMemSizes)-1]>>20, float64(growth)/(1<<20), uploadMemSizes[0]>>20, uploadMemSlack>>20, strings.Join(parts, ", "))
	}
	r.ok("uploads of %s MiB each went through PUT, write, merge and download with the right hash, twice; humd's peak RSS above idle stayed within %d MiB across sizes (%s)",
		joinMiB(uploadMemSizes), uploadMemSlack>>20, strings.Join(parts, ", "))
	r.gap("the 2 GB tier through multipart uploads (#207 contract and its implementation, #85)")
	r.finish()
}

// uploadMemRoundTrip uploads data, writes it at path in a new draft, merges
// it and reads it back through its download link, checking the hash.
func uploadMemRoundTrip(r *R, c *client.Client, repo, path string, data []byte) {
	r.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	d, err := c.OpenDraft(ctx, client.OpenDraftRequest{Title: "upload " + path, Paths: []string{"/" + repo + "/"}}, "")
	if err != nil {
		r.Fatalf("open draft: %v", err)
	}
	up, err := c.UploadContent(ctx, d.DraftID, data)
	if err != nil {
		r.Fatalf("upload %d bytes: %v", len(data), err)
	}
	sum := sha256.Sum256(data)
	blob := "sha256:" + hex.EncodeToString(sum[:])
	if up.SHA256 != blob {
		r.Fatalf("upload answered %s, want %s", up.SHA256, blob)
	}
	w, err := c.WriteChanges(ctx, d.DraftID, client.ChangesRequest{ExpectedRev: d.Rev, Changes: []client.Change{{Path: path, Op: "add", NewBlob: blob}}}, "")
	if err != nil {
		r.Fatalf("write %s: %v", path, err)
	}
	if _, err := c.Merge(ctx, d.DraftID, w.Rev, ""); err != nil {
		r.Fatalf("merge %s: %v", path, err)
	}
	no := false
	f, err := c.ReadFile(ctx, client.ReadFileRequest{Path: path, Hints: &no})
	if err != nil {
		r.Fatalf("read %s: %v", path, err)
	}
	if f.DownloadURL == "" {
		r.Fatalf("read %s: no download_url for %d bytes: %s", path, len(data), f.Raw)
	}
	got, err := c.Download(ctx, f.DownloadURL, blob)
	if err != nil {
		r.Fatalf("download %s: %v", path, err)
	}
	if len(got) != len(data) {
		r.Fatalf("download %s: %d bytes, want %d", path, len(got), len(data))
	}
}

// uploadMemData is size bytes of binary content (not text, so no line
// handling), different per seed.
func uploadMemData(size int, seed uint64) []byte {
	b := make([]byte, size)
	rng := rand.New(rand.NewPCG(seed, 0x5eed))
	for i := 0; i+8 <= size; i += 8 {
		v := rng.Uint64()
		for j := 0; j < 8; j++ {
			b[i+j] = byte(v >> (8 * j))
		}
	}
	b[0] = 0 // a NUL in the first bytes: binary
	return b
}

// rssBytes reads VmRSS of pid from /proc.
func rssBytes(pid int) (int64, error) {
	f, err := os.Open(fmt.Sprintf("/proc/%d/status", pid))
	if err != nil {
		return 0, err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if rest, ok := strings.CutPrefix(sc.Text(), "VmRSS:"); ok {
			kb, err := strconv.ParseInt(strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(rest), "kB")), 10, 64)
			return kb << 10, err
		}
	}
	return 0, fmt.Errorf("no VmRSS in /proc/%d/status", pid)
}

// idleRSS is humd's resident memory at rest: the lowest of 10 samples over
// a second.
func idleRSS(r *R, pid int) int64 {
	r.Helper()
	low := int64(-1)
	for i := 0; i < 10; i++ {
		v, err := rssBytes(pid)
		if err != nil {
			r.Fatalf("read humd RSS: %v", err)
		}
		if low < 0 || v < low {
			low = v
		}
		time.Sleep(100 * time.Millisecond)
	}
	return low
}

type rssSampler struct {
	stopCh chan struct{}
	wg     sync.WaitGroup
	peak   int64
}

// startRSSSampler reads pid's VmRSS every 10 ms until stop; stop returns the
// highest value seen.
func startRSSSampler(pid int) *rssSampler {
	s := &rssSampler{stopCh: make(chan struct{})}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		tick := time.NewTicker(10 * time.Millisecond)
		defer tick.Stop()
		for {
			if v, err := rssBytes(pid); err == nil && v > s.peak {
				s.peak = v
			}
			select {
			case <-s.stopCh:
				return
			case <-tick.C:
			}
		}
	}()
	return s
}

func (s *rssSampler) stop() int64 {
	close(s.stopCh)
	s.wg.Wait()
	return s.peak
}

func joinMiB(sizes []int) string {
	var p []string
	for _, s := range sizes {
		p = append(p, strconv.Itoa(s>>20))
	}
	return strings.Join(p, ", ")
}
