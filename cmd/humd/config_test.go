package main

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/airingursb/hum/internal/merge"
)

func env(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func TestLoadConfigDefaults(t *testing.T) {
	c, err := LoadConfig(env(map[string]string{"HUM_PG_DSN": "postgres://x", "HUM_FS_DIR": "/tmp/o"}))
	if err != nil {
		t.Fatal(err)
	}
	if c.Listen != ":8080" || c.PublicURL != "http://127.0.0.1:8080" || !c.Migrate ||
		c.LogLevel != slog.LevelInfo || c.ShutdownTimeout != 20*time.Second || c.DrainDelay != 5*time.Second || c.MasterKey != nil || c.S3 != nil ||
		c.MergeMaxTextBytes != 0 {
		t.Fatalf("defaults: %+v", c)
	}
	c, err = LoadConfig(env(map[string]string{"HUM_PG_DSN": "postgres://x", "HUM_FS_DIR": "/tmp/o", "HUM_MERGE_MAX_TEXT_BYTES": "1048576"}))
	if err != nil || c.MergeMaxTextBytes != 1<<20 {
		t.Fatalf("HUM_MERGE_MAX_TEXT_BYTES: %d %v", c.MergeMaxTextBytes, err)
	}
	_, err = LoadConfig(env(map[string]string{"HUM_PG_DSN": "postgres://x", "HUM_FS_DIR": "/tmp/o", "HUM_MERGE_MAX_TEXT_BYTES": strconv.Itoa(merge.MaxTextBytes + 1)}))
	if err == nil || !strings.Contains(err.Error(), "HUM_MERGE_MAX_TEXT_BYTES") {
		t.Fatalf("a limit over merge.MaxTextBytes was accepted: %v", err)
	}
}

func TestLoadConfigReportsEveryProblem(t *testing.T) {
	_, err := LoadConfig(env(map[string]string{
		"HUM_PG_MAX_CONNS": "-1", "HUM_MIGRATE": "maybe", "HUM_MASTER_KEY": "short",
		"HUM_LOG_LEVEL": "loud", "HUM_SHUTDOWN_TIMEOUT": "soon", "HUM_DRAIN_DELAY": "-1s", "HUM_MERGE_MAX_TEXT_BYTES": "0",
	}))
	if err == nil {
		t.Fatal("want errors")
	}
	for _, name := range []string{"HUM_PG_DSN", "HUM_PG_MAX_CONNS", "HUM_MIGRATE", "HUM_S3_ENDPOINT", "HUM_MASTER_KEY", "HUM_LOG_LEVEL", "HUM_SHUTDOWN_TIMEOUT", "HUM_DRAIN_DELAY", "HUM_MERGE_MAX_TEXT_BYTES"} {
		if !strings.Contains(err.Error(), name) {
			t.Errorf("error does not mention %s:\n%v", name, err)
		}
	}
}

func TestLoadConfigObjectStorage(t *testing.T) {
	base := map[string]string{"HUM_PG_DSN": "x", "HUM_S3_ENDPOINT": "http://minio:9000"}
	if _, err := LoadConfig(env(base)); err == nil || !strings.Contains(err.Error(), "HUM_S3_BUCKET") {
		t.Fatalf("missing bucket not reported: %v", err)
	}
	base["HUM_S3_BUCKET"], base["HUM_S3_ACCESS_KEY"], base["HUM_S3_SECRET_KEY"] = "hum", "a", "s"
	c, err := LoadConfig(env(base))
	if err != nil || c.S3 == nil || c.S3.Region != "us-east-1" || c.S3.Bucket != "hum" {
		t.Fatalf("s3: %+v %v", c.S3, err)
	}
	base["HUM_FS_DIR"] = "/tmp/o"
	if _, err := LoadConfig(env(base)); err == nil {
		t.Fatal("both S3 and FS should be refused")
	}
}

func TestDecodeKey(t *testing.T) {
	raw := bytes.Repeat([]byte{7}, 32)
	for _, s := range []string{hex.EncodeToString(raw), base64.StdEncoding.EncodeToString(raw), base64.RawURLEncoding.EncodeToString(raw)} {
		k, err := decodeKey(s)
		if err != nil || !bytes.Equal(k, raw) {
			t.Fatalf("%q: %v", s, err)
		}
	}
	if _, err := decodeKey(base64.StdEncoding.EncodeToString(raw[:16])); err == nil {
		t.Fatal("16 bytes accepted")
	}
}

func TestSubKeysDiffer(t *testing.T) {
	m := bytes.Repeat([]byte{1}, 32)
	if bytes.Equal(subKey(m, "a"), subKey(m, "b")) || bytes.Equal(subKey(m, "a"), m) {
		t.Fatal("sub-keys must differ per purpose and from the master key")
	}
}

func TestSecretBox(t *testing.T) {
	box, err := NewSecretBox(bytes.Repeat([]byte{2}, 32))
	if err != nil {
		t.Fatal(err)
	}
	enc, err := box.Seal([]byte("whsec_abc"))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(enc, []byte("whsec_abc")) {
		t.Fatal("plaintext visible in sealed secret")
	}
	got, err := box.Open(enc)
	if err != nil || string(got) != "whsec_abc" {
		t.Fatalf("open: %q %v", got, err)
	}
	enc2, _ := box.Seal([]byte("whsec_abc"))
	if bytes.Equal(enc, enc2) {
		t.Fatal("nonce reused")
	}
	enc[len(enc)-1] ^= 1
	if _, err := box.Open(enc); err == nil {
		t.Fatal("tampered secret opened")
	}
	other, _ := NewSecretBox(bytes.Repeat([]byte{3}, 32))
	if _, err := other.Open(enc2); err == nil {
		t.Fatal("opened with the wrong master key")
	}
}

func TestRunUsage(t *testing.T) {
	var out, errb bytes.Buffer
	if code := run([]string{"version"}, env(nil), &out, &errb); code != 0 || !strings.HasPrefix(out.String(), "humd ") {
		t.Fatalf("version: %d %q", code, out.String())
	}
	if code := run([]string{"serve"}, env(nil), &out, &errb); code != 2 || !strings.Contains(errb.String(), "HUM_PG_DSN") {
		t.Fatalf("missing config should exit 2: %d %q", code, errb.String())
	}
	errb.Reset()
	cfg := map[string]string{"HUM_PG_DSN": "x", "HUM_FS_DIR": t.TempDir()}
	if code := run([]string{"nope"}, env(cfg), &out, &errb); code != 2 {
		t.Fatalf("unknown command: %d", code)
	}
	if code := run([]string{"bootstrap"}, env(cfg), &out, &errb); code != 2 || !strings.Contains(errb.String(), "--principal") {
		t.Fatalf("bootstrap without flags: %d %q", code, errb.String())
	}
}

func TestHealth(t *testing.T) {
	ok := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/readyz" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	}))
	defer ok.Close()
	down := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"status":"down","pg":"down"}`, http.StatusServiceUnavailable)
	}))
	defer down.Close()
	var out, errb bytes.Buffer
	// Default target is /readyz on HUM_LISTEN, with an empty host meaning localhost.
	port := strings.TrimPrefix(ok.URL, "http://127.0.0.1")
	if code := run([]string{"health"}, env(map[string]string{"HUM_LISTEN": port}), &out, &errb); code != 0 {
		t.Fatalf("healthy server: %d %s", code, errb.String())
	}
	if code := run([]string{"health", down.URL + "/readyz"}, env(nil), &out, &errb); code != 1 || !strings.Contains(errb.String(), "503") {
		t.Fatalf("unready server: %d %s", code, errb.String())
	}
	if code := run([]string{"health"}, env(map[string]string{"HUM_LISTEN": "nonsense"}), &out, &errb); code != 2 {
		t.Fatalf("bad HUM_LISTEN: %d", code)
	}
}

func TestCreateBucketFlag(t *testing.T) {
	m := map[string]string{"HUM_PG_DSN": "x", "HUM_S3_ENDPOINT": "http://s3:8333", "HUM_S3_BUCKET": "b", "HUM_S3_ACCESS_KEY": "a", "HUM_S3_SECRET_KEY": "s"}
	c, _ := LoadConfig(env(m))
	if c.S3.CreateBucket {
		t.Fatal("bucket creation must be opt-in")
	}
	m["HUM_S3_CREATE_BUCKET"] = "true"
	if c, _ = LoadConfig(env(m)); !c.S3.CreateBucket {
		t.Fatal("HUM_S3_CREATE_BUCKET=true ignored")
	}
}

func TestGitConfigAndCredentials(t *testing.T) {
	base := map[string]string{"HUM_PG_DSN": "postgres://x", "HUM_FS_DIR": "/tmp/x"}
	with := func(kv ...string) func(string) string {
		m := map[string]string{}
		for k, v := range base {
			m[k] = v
		}
		for i := 0; i+1 < len(kv); i += 2 {
			m[kv[i]] = kv[i+1]
		}
		return func(k string) string { return m[k] }
	}
	c, err := LoadConfig(with())
	if err != nil || c.Git.CommitterName != "hum" || c.Git.CommitterEmail != "hum@localhost" || gitCredentials(c.Git) != nil {
		t.Fatalf("defaults: %+v %v", c.Git, err)
	}
	for _, bad := range [][]string{
		{"HUM_GIT_USERNAME", "u", "HUM_GIT_PASSWORD", "p"},                                       // no host
		{"HUM_GIT_HOST", "github.com", "HUM_GIT_USERNAME", "u"},                                  // no password
		{"HUM_GIT_HOST", "github.com", "HUM_GIT_PASSWORD", "p"},                                  // no user
		{"HUM_GIT_HOST", "https://github.com", "HUM_GIT_USERNAME", "u", "HUM_GIT_PASSWORD", "p"}, // not a bare host
	} {
		if _, err := LoadConfig(with(bad...)); err == nil {
			t.Errorf("%v: want an error", bad)
		}
	}
	c, err = LoadConfig(with("HUM_GIT_HOST", "GitHub.com", "HUM_GIT_USERNAME", "u", "HUM_GIT_PASSWORD", "p",
		"HUM_GIT_SSH_COMMAND", "ssh -i /k"))
	if err != nil {
		t.Fatal(err)
	}
	creds := gitCredentials(c.Git)
	for remote, want := range map[string]string{
		"https://github.com/o/r.git":     "u:p",
		"https://GITHUB.com/o/r":         "u:p",
		"https://github.com:8443/o/r":    "",
		"https://github.com.evil.io/o/r": "",
		"https://evil.io/github.com/o/r": "",
		"git@github.com:o/r.git":         "ssh -i /k",
		"ssh://git@github.com/o/r.git":   "ssh -i /k",
		"/srv/git/r.git":                 "",
		"file:///srv/git/r.git":          "",
	} {
		cr, ok, err := creds(remote)
		got := ""
		if ok {
			got = cr.SSHCommand
			if cr.Username != "" {
				got = cr.Username + ":" + cr.Password
			}
		}
		if err != nil || got != want {
			t.Errorf("%s: got %q %v, want %q", remote, got, err, want)
		}
	}
	readFile = func(string) ([]byte, error) { return []byte("from-file\n"), nil }
	defer func() { readFile = os.ReadFile }()
	c, err = LoadConfig(with("HUM_GIT_HOST", "github.com", "HUM_GIT_USERNAME", "u", "HUM_GIT_PASSWORD_FILE", "/run/secrets/t"))
	if err != nil || c.Git.Password != "from-file" {
		t.Fatalf("password file: %q %v", c.Git.Password, err)
	}
}
