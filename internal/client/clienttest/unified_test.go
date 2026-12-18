package clienttest

import "testing"

func TestAddUnified(t *testing.T) {
	from := map[string]string{"/hum/a.md": "a\nb\n", "/hum/gone.md": "x", "/hum/bin": "\x00"}
	to := map[string]string{"/hum/a.md": "a\nc\n", "/hum/new.md": "n\n", "/hum/bin": "\x00\x01"}
	entries := diffViews(from, to, "/hum/")
	addUnified(entries, from, to)
	want := map[string]string{
		"/hum/a.md":    "--- a/hum/a.md\n+++ b/hum/a.md\n@@ -1,2 +1,2 @@\n-a\n-b\n+a\n+c\n",
		"/hum/gone.md": "--- a/hum/gone.md\n+++ /dev/null\n@@ -1,1 +0,0 @@\n-x\n\\ No newline at end of file\n",
		"/hum/new.md":  "--- /dev/null\n+++ b/hum/new.md\n@@ -0,0 +1,1 @@\n+n\n",
	}
	if len(entries) != 4 {
		t.Fatalf("entries: %v", entries)
	}
	for _, e := range entries {
		p := e["path"].(string)
		got, has := e["unified"]
		if w, ok := want[p]; ok {
			if got != w {
				t.Errorf("%s: unified %q, want %q", p, got, w)
			}
		} else if has {
			t.Errorf("%s: binary entry has unified %q", p, got)
		}
	}
}
