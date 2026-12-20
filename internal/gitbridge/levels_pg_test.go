package gitbridge_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/airingursb/hum/internal/core"
	"github.com/airingursb/hum/internal/core/pgcore"
	"github.com/airingursb/hum/internal/gitbridge"
	"github.com/airingursb/hum/internal/store"
	"github.com/airingursb/hum/internal/store/pgtest"
)

// levelCore is pgcore with a fixed prefix -> level policy for LevelOf:
// pgcore does not read policy_rules yet (levels_stub.go), so this stands in
// for the compiled policy. Everything else, PutBlob included, is the real
// core writing blobs rows.
type levelCore struct {
	*pgcore.Service
	levels map[string]core.Level
}

// LevelOf is the longest matching prefix, else 1. /<repo>/.hum/policy.yaml
// is raised to the highest level of the repo's prefixes, as
// core.PolicySnapshot does (D43 Q2), so the bridge's caller check sees the
// repo's levels.
func (c levelCore) LevelOf(_ context.Context, path string) (core.Level, error) {
	best, lv := -1, core.Level(1)
	for p, l := range c.levels {
		if strings.HasPrefix(path, p) && len(p) > best {
			best, lv = len(p), l
		}
	}
	if rest, ok := strings.CutSuffix(path, "/"+core.HumPolicyFile); ok && strings.Count(rest, "/") == 1 {
		for p, l := range c.levels {
			if strings.HasPrefix(p, rest+"/") && l > lv {
				lv = l
			}
		}
	}
	return lv, nil
}

func runGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"), "HOME=" + os.TempDir(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + os.DevNull,
		"GIT_AUTHOR_NAME=Ada Example", "GIT_AUTHOR_EMAIL=ada@example.com", "GIT_AUTHOR_DATE=1700000000 +0000",
		"GIT_COMMITTER_NAME=Ada Example", "GIT_COMMITTER_EMAIL=ada@example.com", "GIT_COMMITTER_DATE=1700000000 +0000",
		"LC_ALL=C",
	}
	var errb bytes.Buffer
	cmd.Stderr = &errb
	if err := cmd.Run(); err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, errb.String())
	}
}

// TestImportStoresBlobsAtPathLevelPG imports into the real core and reads
// blobs.level: content under a restricted prefix is stored only at that
// level, and the same bytes under an unrestricted path get their own row
// at the default level (#130 S-4, 13.4).
func TestImportStoresBlobsAtPathLevelPG(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git binary not installed")
	}
	ctx := context.Background()
	db := pgtest.New(t)
	objects, err := store.NewFSStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	svc, err := pgcore.New(pgcore.Config{Pool: db.Pool, Objects: objects})
	if err != nil {
		t.Fatal(err)
	}
	issued, err := svc.Bootstrap(ctx, core.BootstrapRequest{Principal: "user:root", AuthorName: "Root", AuthorEmail: "root@example.com", Name: "root"})
	if err != nil {
		t.Fatal(err)
	}
	admin, err := svc.Authenticate(ctx, issued.Secret)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.CreateRepo(ctx, admin, core.CreateRepoRequest{Name: "app"}); err != nil {
		t.Fatal(err)
	}

	src := t.TempDir()
	runGit(t, src, "init", "-q", "-b", "main")
	files := map[string]string{
		"README.md":      "readme\n",
		"secret/key.txt": "top secret\n",
		"secret/dup.txt": "same bytes\n",
		"dup.txt":        "same bytes\n",
	}
	for p, c := range files {
		full := filepath.Join(src, p)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(c), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	runGit(t, src, "add", "-A")
	runGit(t, src, "commit", "-q", "-m", "init")

	cc := levelCore{Service: svc, levels: map[string]core.Level{"/app/secret/": 2}}
	b := gitbridge.New(cc, gitbridge.Config{WorkDir: t.TempDir(), Committer: gitbridge.Identity{Name: "hum", Email: "hum@noreply.example.com"}})
	// The bridge refuses a caller below the repo's highest level (2 here);
	// the bootstrap key is at the default 1.
	if _, err := b.Import(ctx, admin, gitbridge.ImportRequest{Repo: "app", RemoteURL: src}); err == nil ||
		!strings.Contains(err.Error(), "caller max_level 1 is below 2") {
		t.Fatalf("import by a level 1 key: %v", err)
	}
	admin.MaxLevel = 2
	res, err := b.Import(ctx, admin, gitbridge.ImportRequest{Repo: "app", RemoteURL: src})
	if err != nil {
		t.Fatal(err)
	}
	if res.CommitsImported != 1 || res.TreeMismatches != 0 {
		t.Fatalf("result %+v", res)
	}

	for _, c := range []struct {
		content string
		want    string
	}{
		{"readme\n", "1"},
		{"top secret\n", "2"},
		{"same bytes\n", "1,2"},
	} {
		sum := sha256.Sum256([]byte(c.content))
		rows, err := db.Pool.Query(ctx, `SELECT level FROM blobs WHERE sha256 = $1`, sum[:])
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for rows.Next() {
			var l int16
			if err := rows.Scan(&l); err != nil {
				t.Fatal(err)
			}
			got = append(got, string(rune('0'+l)))
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		sort.Strings(got)
		if strings.Join(got, ",") != c.want {
			t.Errorf("%q: blobs.level %v, want %s", c.content, got, c.want)
		}
	}
}
