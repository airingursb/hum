package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/client/clienttest"
)

// resumeFiles are five small files read in a batch and one big file that
// goes through a download URL (InlineLimit 512), written last.
func resumeFiles() map[string]string {
	files := map[string]string{kb + "zz-big.bin": strings.Repeat("big file\n", 100)}
	for _, n := range []string{"fa", "fb", "fc", "fd", "fe"} {
		files[kb+"many/"+n+".md"] = n + "\n"
	}
	return files
}

// TestFollowInterruptedTwice: two runs in a row that stop before the end
// (the download of the big file fails) must not forget the files the
// first one wrote. The second run finds them already right and plans only
// the big file; they are still hum's, so when main later changes one of
// them the next run replaces it instead of stopping at a path hum follow
// did not write.
func TestFollowInterruptedTwice(t *testing.T) {
	files := resumeFiles()
	fx := newFollowFixture(t, files)
	fx.srv.InlineLimit = 512

	for i := 1; i <= 2; i++ {
		fx.srv.FailDownloads(3) // the URL, then two fresh ones, all refused
		if r := fx.once(t); r.code == 0 {
			t.Fatalf("run %d: want a failure: %s", i, r.stdout)
		}
		st := fx.readState(t)
		pending := []string(nil)
		if st.Pending != nil {
			pending = st.Pending.Paths
		}
		t.Logf("after interrupted run %d: files=%d pending=%v", i, len(st.Files), pending)
	}

	files[kb+"many/fa.md"] = "fa changed on main\n"
	fx.srv.Commit(map[string]*string{kb + "many/fa.md": clienttest.Str(files[kb+"many/fa.md"])}, nil)
	r := fx.once(t)
	if r.code != 0 {
		t.Fatalf("after main changed a file hum wrote: exit %d\nstdout: %s\nstderr: %s", r.code, r.stdout, r.stderr)
	}
	if got := followReadLocal(t, fx.dir, "many/fa.md"); got != files[kb+"many/fa.md"] {
		t.Errorf("many/fa.md = %q", got)
	}
	if out := r.out(t); out["tree_hash"] != expectedHash(files, nil) || out["files"] != float64(6) {
		t.Errorf("summary %v", out)
	}
	if st := fx.readState(t); len(st.Files) != 6 || st.Pending != nil {
		t.Errorf("state: files %d pending %+v", len(st.Files), st.Pending)
	}
}

// TestFollowSkippedAfterInterrupt: a file written by an interrupted run and
// skipped by the next (main changed it and its content cannot be read now)
// stays hum's after that run ends, so the full check after it replaces
// the file instead of stopping at it.
func TestFollowSkippedAfterInterrupt(t *testing.T) {
	files := resumeFiles()
	fx := newFollowFixture(t, files)
	fx.srv.InlineLimit = 512

	fx.srv.FailDownloads(3)
	if r := fx.once(t); r.code == 0 {
		t.Fatalf("want a failure: %s", r.stdout)
	}

	files[kb+"many/fa.md"] = "fa changed on main\n"
	fx.srv.Commit(map[string]*string{kb + "many/fa.md": clienttest.Str(files[kb+"many/fa.md"])}, nil)
	fx.srv.FailFile(kb+"many/fa.md", apierr.BlobMissing)
	r := fx.once(t)
	if r.code != 0 || !strings.Contains(r.stderr, "many/fa.md skipped") {
		t.Fatalf("run with a skipped file: exit %d\nstdout: %s\nstderr: %s", r.code, r.stdout, r.stderr)
	}
	if got := followReadLocal(t, fx.dir, "many/fa.md"); got != "fa\n" {
		t.Fatalf("skipped file holds %q", got)
	}

	fx.srv.FailFile(kb+"many/fa.md", "")
	r = fx.once(t)
	if r.code != 0 {
		t.Fatalf("full check after the skip: exit %d\nstdout: %s\nstderr: %s", r.code, r.stdout, r.stderr)
	}
	if got := followReadLocal(t, fx.dir, "many/fa.md"); got != files[kb+"many/fa.md"] {
		t.Errorf("many/fa.md = %q", got)
	}
	if st := fx.readState(t); len(st.Files) != 6 || st.Pending != nil {
		t.Errorf("state: files %d pending %+v", len(st.Files), st.Pending)
	}
}

// TestFollowInterruptedKeepsUserFile: a path that an interrupted run had
// planned but never wrote, and that is gone from main afterwards, does not
// stay hum's: a file the user then puts there is theirs and stops the run.
func TestFollowInterruptedKeepsUserFile(t *testing.T) {
	files := resumeFiles()
	fx := newFollowFixture(t, files)
	fx.srv.InlineLimit = 512

	fx.srv.FailDownloads(3)
	if r := fx.once(t); r.code == 0 {
		t.Fatalf("want a failure: %s", r.stdout)
	}
	if _, err := os.Lstat(filepath.Join(fx.dir, "zz-big.bin")); err == nil {
		t.Fatal("big file written")
	}
	// main drops the big file; the next run (interrupted again on a new
	// big file) has no reason to keep zz-big.bin as hum's
	delete(files, kb+"zz-big.bin")
	files[kb+"zz-big2.bin"] = strings.Repeat("second big file\n", 100)
	fx.srv.Commit(map[string]*string{kb + "zz-big.bin": nil, kb + "zz-big2.bin": clienttest.Str(files[kb+"zz-big2.bin"])}, nil)
	fx.srv.FailDownloads(3)
	if r := fx.once(t); r.code == 0 {
		t.Fatalf("second run: want a failure: %s", r.stdout)
	}
	if st := fx.readState(t); st.Pending == nil || contains(st.Pending.Paths, "zz-big.bin") {
		t.Errorf("pending %+v", st.Pending)
	}

	mine := filepath.Join(fx.dir, "zz-big.bin")
	if err := os.WriteFile(mine, []byte("mine"), 0o644); err != nil {
		t.Fatal(err)
	}
	files[kb+"zz-big.bin"] = "main again\n"
	fx.srv.Commit(map[string]*string{kb + "zz-big.bin": clienttest.Str(files[kb+"zz-big.bin"])}, nil)
	r := fx.once(t)
	if r.code == 0 || !strings.Contains(r.stdout, "zz-big.bin") {
		t.Fatalf("user file in the way: exit %d %s", r.code, r.stdout)
	}
	if followReadLocal(t, fx.dir, "zz-big.bin") != "mine" {
		t.Error("user file replaced")
	}
}

func contains(s []string, v string) bool {
	for _, x := range s {
		if x == v {
			return true
		}
	}
	return false
}
