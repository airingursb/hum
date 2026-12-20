package client

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
)

// Config is where the CLI and "hum mcp" find humd and the key (10.5, 10.9).
type Config struct {
	Server  string // humd base address, without /api/v1
	Key     string // the key itself; never stored in the config file
	KeyFile string // file the key was read from, if any
	Output  string // default output: "json" (default) or "human"
	// ConfigFile is the config file that was read, "" when there was none.
	ConfigFile string
	// Warnings are problems that do not stop the command, such as a key
	// file other users can read. The CLI prints them on standard error.
	Warnings []string
}

// Overrides are values given on the command line; they win over the
// environment and the config file.
type Overrides struct {
	Server  string
	KeyFile string
}

// ErrNoServer and ErrNoKey are returned by LoadConfig when nothing names a
// server or a key.
var (
	ErrNoServer = errors.New("no server: set HUM_SERVER, pass --server, or put server: in ~/.hum/config.yaml")
	ErrNoKey    = errors.New("no key: set HUM_KEY or HUM_KEY_FILE, pass --key-file, or put key_file: in ~/.hum/config.yaml")
)

// LoadConfig resolves the configuration, first match wins:
//
//	server: --server, HUM_SERVER, config "server"
//	key:    --key-file, HUM_KEY, HUM_KEY_FILE, config "key_file"
//
// The config file is $HUM_CONFIG, else ~/.hum/config.yaml; a missing file is
// fine. getenv is os.Getenv in production. Missing server or key is
// reported as ErrNoServer / ErrNoKey, with the rest of Config filled in.
func LoadConfig(getenv func(string) string, o Overrides) (Config, error) {
	var cfg Config
	file, err := configPath(getenv)
	if err != nil {
		return cfg, err
	}
	values, err := readConfigFile(file)
	if err != nil {
		return cfg, err
	}
	if values != nil {
		cfg.ConfigFile = file
	}

	cfg.Server = first(o.Server, getenv("HUM_SERVER"), values["server"])
	cfg.Server = strings.TrimRight(cfg.Server, "/")
	cfg.Output = values["output"]

	switch {
	case o.KeyFile != "":
		cfg.KeyFile = o.KeyFile
	case getenv("HUM_KEY") != "":
		cfg.Key = strings.TrimSpace(getenv("HUM_KEY"))
	case getenv("HUM_KEY_FILE") != "":
		cfg.KeyFile = getenv("HUM_KEY_FILE")
	default:
		cfg.KeyFile = values["key_file"]
	}
	if cfg.Key == "" && cfg.KeyFile != "" {
		cfg.KeyFile = expandHome(cfg.KeyFile, getenv)
		data, err := os.ReadFile(cfg.KeyFile)
		if err != nil {
			return cfg, fmt.Errorf("read key file: %w", err)
		}
		cfg.Key = strings.TrimSpace(string(data))
		if cfg.Key == "" {
			return cfg, fmt.Errorf("key file %s is empty", cfg.KeyFile)
		}
		if w := keyFileModeWarning(cfg.KeyFile); w != "" {
			cfg.Warnings = append(cfg.Warnings, w)
		}
	}

	if cfg.Server == "" {
		return cfg, ErrNoServer
	}
	if cfg.Key == "" {
		return cfg, ErrNoKey
	}
	return cfg, nil
}

func configPath(getenv func(string) string) (string, error) {
	if p := getenv("HUM_CONFIG"); p != "" {
		return expandHome(p, getenv), nil
	}
	home := getenv("HOME")
	if home == "" {
		h, err := os.UserHomeDir()
		if err != nil {
			return "", nil // no home: no config file
		}
		home = h
	}
	return filepath.Join(home, ".hum", "config.yaml"), nil
}

// keyFileModeWarning returns a warning when the group or other users have
// any permission on the key file (mode & 077, such as the 644 a downloaded
// or copied file often has, or 620). The design asks for mode 600 on key
// files (10.5); this asks for it the way ssh does for a private key, but
// only warns: the command still runs. Windows has no such mode bits, so it
// is not checked there.
func keyFileModeWarning(path string) string {
	if runtime.GOOS == "windows" {
		return ""
	}
	fi, err := os.Stat(path)
	if err != nil || fi.Mode().Perm()&0o077 == 0 {
		return ""
	}
	return fmt.Sprintf("key file %s can be accessed by other users (mode %04o); run: chmod 600 %s",
		path, fi.Mode().Perm(), path)
}

// readConfigFile returns nil, nil when the file does not exist.
func readConfigFile(path string) (map[string]string, error) {
	if path == "" {
		return nil, nil
	}
	f, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read config: %w", err)
	}
	defer f.Close()
	values, err := parseFlatYAML(f, path)
	if err != nil {
		return nil, err
	}
	return values, nil
}

// parseFlatYAML reads the subset of YAML the config file needs: top-level
// "key: value" lines, blank lines and # comments, values optionally in
// single or double quotes. Nested or list values are rejected so a typo
// does not silently drop a setting. It avoids a YAML dependency for v0.1.
func parseFlatYAML(f io.Reader, name string) (map[string]string, error) {
	values := map[string]string{}
	sc := bufio.NewScanner(f)
	for n := 1; sc.Scan(); n++ {
		line := strings.TrimRight(sc.Text(), " \t\r")
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") || trimmed == "---" {
			continue
		}
		if line[0] == ' ' || line[0] == '\t' {
			return nil, fmt.Errorf("%s:%d: nested values are not supported", name, n)
		}
		k, v, ok := strings.Cut(trimmed, ":")
		if !ok || strings.TrimSpace(k) == "" {
			return nil, fmt.Errorf("%s:%d: want \"key: value\"", name, n)
		}
		v, err := yamlScalar(strings.TrimSpace(v))
		if err != nil {
			return nil, fmt.Errorf("%s:%d: %v", name, n, err)
		}
		values[strings.TrimSpace(k)] = v
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("read config: %w", err)
	}
	return values, nil
}

func yamlScalar(v string) (string, error) {
	if v == "" {
		return "", nil
	}
	switch v[0] {
	case '"', '\'':
		end := strings.IndexByte(v[1:], v[0])
		if end < 0 {
			return "", errors.New("unterminated quote")
		}
		rest := strings.TrimSpace(v[end+2:])
		if rest != "" && !strings.HasPrefix(rest, "#") {
			return "", errors.New("text after quoted value")
		}
		return v[1 : end+1], nil
	case '[', '{', '|', '>', '&', '*':
		return "", errors.New("only plain scalar values are supported")
	}
	if i := strings.Index(v, " #"); i >= 0 {
		v = strings.TrimSpace(v[:i])
	}
	return v, nil
}

func expandHome(p string, getenv func(string) string) string {
	if p == "~" || strings.HasPrefix(p, "~/") {
		home := getenv("HOME")
		if home == "" {
			home, _ = os.UserHomeDir()
		}
		return filepath.Join(home, strings.TrimPrefix(p, "~"))
	}
	return p
}

func first(vs ...string) string {
	for _, v := range vs {
		if v != "" {
			return v
		}
	}
	return ""
}

// ConfigFilePath is the config file LoadConfig reads: $HUM_CONFIG, else
// ~/.hum/config.yaml.
func ConfigFilePath(getenv func(string) string) (string, error) {
	p, err := configPath(getenv)
	if err == nil && p == "" {
		err = errors.New("no home directory for ~/.hum/config.yaml; set HUM_CONFIG")
	}
	return p, err
}

// SetConfigValues writes values (key -> value; "" removes the key) into
// the config file at path, keeping its other lines and comments. The file
// and a missing ~/.hum get mode 600 and 700; the file is replaced
// atomically. Never pass the key itself: the file only names key_file.
func SetConfigValues(path string, values map[string]string) error {
	var lines []string
	if data, err := os.ReadFile(path); err == nil {
		if _, err := parseFlatYAML(strings.NewReader(string(data)), path); err != nil {
			return err
		}
		lines = strings.Split(strings.TrimRight(string(data), "\n"), "\n")
	} else if !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("read config: %w", err)
	}
	done := map[string]bool{}
	var out []string
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		k, _, ok := strings.Cut(trimmed, ":")
		k = strings.TrimSpace(k)
		v, set := values[k]
		if !ok || strings.HasPrefix(trimmed, "#") || !set {
			out = append(out, line)
			continue
		}
		if !done[k] && v != "" {
			s, err := configLine(k, v)
			if err != nil {
				return err
			}
			out = append(out, s)
		}
		done[k] = true
	}
	keys := make([]string, 0, len(values))
	for k := range values {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if done[k] || values[k] == "" {
			continue
		}
		s, err := configLine(k, values[k])
		if err != nil {
			return err
		}
		out = append(out, s)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("write config: %w", err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".config-*.yaml")
	if err != nil {
		return fmt.Errorf("write config: %w", err)
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.WriteString(strings.Join(out, "\n") + "\n"); err != nil {
		tmp.Close()
		return fmt.Errorf("write config: %w", err)
	}
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return fmt.Errorf("write config: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("write config: %w", err)
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return fmt.Errorf("write config: %w", err)
	}
	return nil
}

// configLine renders "key: value", double-quoting values the flat parser
// would otherwise misread.
func configLine(k, v string) (string, error) {
	if strings.ContainsAny(v, "\"\n\r") {
		return "", fmt.Errorf("config value for %s cannot contain quotes or newlines", k)
	}
	if strings.Contains(v, " #") || strings.ContainsAny(v[:1], "'[{|>&*#") || strings.TrimSpace(v) != v {
		return fmt.Sprintf("%s: %q", k, v), nil
	}
	return k + ": " + v, nil
}
