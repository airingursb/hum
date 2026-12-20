package client

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func envOf(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestLoadConfigEnv(t *testing.T) {
	home := t.TempDir()
	cfg, err := LoadConfig(envOf(map[string]string{"HOME": home, "HUM_SERVER": "https://h.example/", "HUM_KEY": " hum_k \n"}), Overrides{})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Server != "https://h.example" || cfg.Key != "hum_k" || cfg.ConfigFile != "" {
		t.Fatalf("unexpected config: %+v", cfg)
	}
}

func TestLoadConfigFileAndPrecedence(t *testing.T) {
	home := t.TempDir()
	writeFile(t, filepath.Join(home, ".hum", "keys", "main"), "hum_fromfile\n")
	writeFile(t, filepath.Join(home, ".hum", "keys", "other"), "hum_other\n")
	writeFile(t, filepath.Join(home, ".hum", "config.yaml"), strings.Join([]string{
		"# hum config",
		"server: https://cfg.example  # comment",
		`key_file: "~/.hum/keys/main"`,
		"output: human",
		"unknown_setting: ignored",
	}, "\n"))

	cfg, err := LoadConfig(envOf(map[string]string{"HOME": home}), Overrides{})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Server != "https://cfg.example" || cfg.Key != "hum_fromfile" || cfg.Output != "human" {
		t.Fatalf("unexpected config: %+v", cfg)
	}

	// HUM_KEY beats the config file's key_file; --key-file beats HUM_KEY.
	cfg, err = LoadConfig(envOf(map[string]string{"HOME": home, "HUM_KEY": "hum_env"}), Overrides{})
	if err != nil || cfg.Key != "hum_env" {
		t.Fatalf("HUM_KEY: %+v %v", cfg, err)
	}
	cfg, err = LoadConfig(envOf(map[string]string{"HOME": home, "HUM_KEY": "hum_env", "HUM_SERVER": "https://env.example"}),
		Overrides{KeyFile: "~/.hum/keys/other", Server: "https://flag.example"})
	if err != nil || cfg.Key != "hum_other" || cfg.Server != "https://flag.example" {
		t.Fatalf("overrides: %+v %v", cfg, err)
	}
}

func TestLoadConfigHumConfigAndKeyFileEnv(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "c.yaml"), "server: 'https://x.example'\n")
	writeFile(t, filepath.Join(dir, "key"), "hum_k2")
	cfg, err := LoadConfig(envOf(map[string]string{"HUM_CONFIG": filepath.Join(dir, "c.yaml"),
		"HUM_KEY_FILE": filepath.Join(dir, "key")}), Overrides{})
	if err != nil || cfg.Server != "https://x.example" || cfg.Key != "hum_k2" {
		t.Fatalf("unexpected: %+v %v", cfg, err)
	}
}

func TestLoadConfigMissing(t *testing.T) {
	home := t.TempDir()
	_, err := LoadConfig(envOf(map[string]string{"HOME": home, "HUM_KEY": "k"}), Overrides{})
	if !errors.Is(err, ErrNoServer) {
		t.Fatalf("want ErrNoServer, got %v", err)
	}
	_, err = LoadConfig(envOf(map[string]string{"HOME": home, "HUM_SERVER": "https://s"}), Overrides{})
	if !errors.Is(err, ErrNoKey) {
		t.Fatalf("want ErrNoKey, got %v", err)
	}
}

func TestParseFlatYAMLRejectsNesting(t *testing.T) {
	for _, in := range []string{"server:\n  url: x\n", "paths: [a, b]\n", "no colon\n", "server: \"open\n"} {
		if _, err := parseFlatYAML(strings.NewReader(in), "c.yaml"); err == nil {
			t.Errorf("want error for %q", in)
		}
	}
}

func TestSetConfigValues(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "hum", "config.yaml")
	if err := SetConfigValues(path, map[string]string{"server": "https://hum.example.com", "key_file": "/k/main"}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("# mine\noutput: human\nserver: http://old\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := SetConfigValues(path, map[string]string{"server": "https://new.example.com", "key_file": "/k/a #b"}); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(path)
	want := "# mine\noutput: human\nserver: https://new.example.com\nkey_file: \"/k/a #b\"\n"
	if string(data) != want {
		t.Fatalf("config =\n%s\nwant\n%s", data, want)
	}
	if st, _ := os.Stat(path); st.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %v", st.Mode())
	}
	cfg, err := LoadConfig(func(k string) string {
		if k == "HUM_CONFIG" {
			return path
		}
		return ""
	}, Overrides{})
	if cfg.Server != "https://new.example.com" || cfg.KeyFile != "/k/a #b" || err == nil {
		t.Fatalf("load: %+v %v (want a key file read error)", cfg, err)
	}
}

func TestLoadConfigWarnsOnOpenKeyFile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no mode bits on Windows")
	}
	home := t.TempDir()
	key := filepath.Join(home, "siyao.key")
	writeFile(t, key, "hum_k\n")
	env := envOf(map[string]string{"HOME": home, "HUM_SERVER": "https://h.example", "HUM_KEY_FILE": key})

	cfg, err := LoadConfig(env, Overrides{})
	if err != nil || len(cfg.Warnings) != 0 {
		t.Fatalf("mode 600: warnings %v, err %v", cfg.Warnings, err)
	}

	if err := os.Chmod(key, 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err = LoadConfig(env, Overrides{})
	if err != nil || cfg.Key != "hum_k" {
		t.Fatalf("mode 644 must still load: %+v %v", cfg, err)
	}
	if len(cfg.Warnings) != 1 || !strings.Contains(cfg.Warnings[0], "can be accessed by other users (mode 0644)") ||
		!strings.Contains(cfg.Warnings[0], "chmod 600 "+key) {
		t.Fatalf("mode 644: warnings %v", cfg.Warnings)
	}

	// 0620: others cannot read it, but the group can write it; the text
	// must not claim it is readable.
	if err := os.Chmod(key, 0o620); err != nil {
		t.Fatal(err)
	}
	cfg, err = LoadConfig(env, Overrides{})
	if err != nil || len(cfg.Warnings) != 1 || !strings.Contains(cfg.Warnings[0], "can be accessed by other users (mode 0620)") {
		t.Fatalf("mode 620: warnings %v, err %v", cfg.Warnings, err)
	}

	// HUM_KEY is not a file: nothing to check.
	cfg, err = LoadConfig(envOf(map[string]string{"HOME": home, "HUM_SERVER": "https://h.example", "HUM_KEY": "hum_k"}), Overrides{})
	if err != nil || len(cfg.Warnings) != 0 {
		t.Fatalf("HUM_KEY: warnings %v, err %v", cfg.Warnings, err)
	}
}
