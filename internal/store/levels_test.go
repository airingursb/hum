package store

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/airingursb/hum/internal/core"
)

const proposalLevels = `
default: internal        # level of a path no policy names
key_default: internal    # max_level of a new key that does not ask
levels:
  - { id: 0, name: public }
  - { id: 1, name: internal }
  - { id: 2, name: restricted, conceal: true, constant_time_archive: true,
      storage: { bucket: hum-restricted, sse: aws:kms, kms_key_id: "key-1" } }
`

func TestParseLevelsProposalExample(t *testing.T) {
	lv, err := ParseLevels([]byte(proposalLevels))
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(lv.Config, core.DefaultLevelConfig()) {
		t.Fatalf("Config = %+v, want the default three levels", lv.Config)
	}
	want := map[core.Level]LevelStorage{2: {Bucket: "hum-restricted", SSE: SSEKMS, KMSKeyID: "key-1"}}
	if !reflect.DeepEqual(lv.Storage, want) {
		t.Fatalf("Storage = %+v", lv.Storage)
	}
}

func TestParseLevelsInferAndOrder(t *testing.T) {
	// Listed out of order, default by id, key_default by name, flags left
	// out: levels above default conceal and archive in constant time.
	lv, err := ParseLevels([]byte(`
default: 1
key_default: open
levels:
  - id: 3
    name: secret
    storage: { dir: /srv/hum/secret/, prefix: s3cret/ }
  - { id: 0, name: open }
  - { id: 2, name: 受限, conceal: false }
  - { id: 1, name: team, storage: {} }
`))
	if err != nil {
		t.Fatal(err)
	}
	want := core.LevelConfig{
		Levels: []core.LevelDef{
			{ID: 0, Name: "open"},
			{ID: 1, Name: "team"},
			{ID: 2, Name: "受限", Conceal: false, ConstantTimeArchive: true},
			{ID: 3, Name: "secret", Conceal: true, ConstantTimeArchive: true},
		},
		Default: 1, KeyDefault: 0,
	}
	if !reflect.DeepEqual(lv.Config, want) {
		t.Fatalf("Config =\n%+v\nwant\n%+v", lv.Config, want)
	}
	// An empty storage block is no storage; dir and prefix are cleaned.
	wantSt := map[core.Level]LevelStorage{3: {Dir: "/srv/hum/secret", Prefix: "s3cret"}}
	if !reflect.DeepEqual(lv.Storage, wantSt) {
		t.Fatalf("Storage = %+v", lv.Storage)
	}
}

func TestParseLevelsSingleLevel(t *testing.T) {
	lv, err := ParseLevels([]byte("default: all\nkey_default: all\nlevels: [{id: 0, name: all}]\n"))
	if err != nil {
		t.Fatal(err)
	}
	if len(lv.Config.Levels) != 1 || lv.Config.Levels[0].Conceal || lv.Config.Default != 0 {
		t.Fatalf("Config = %+v", lv.Config)
	}
}

func TestParseLevelsRejects(t *testing.T) {
	const two = "default: a\nkey_default: a\nlevels:\n  - { id: 0, name: a }\n"
	cases := []struct{ name, yaml, want string }{
		{"empty", "", "empty"},
		{"no levels", "default: a\nkey_default: a\n", "at least one level"},
		{"not yaml", "levels: [", "yaml"},
		{"missing id", "default: a\nkey_default: a\nlevels: [{name: a}]", "id is required"},
		{"duplicate id", two + "  - { id: 0, name: b }\n", "already used"},
		{"gap in ids", two + "  - { id: 2, name: b }\n", "ids must be 0..1"},
		{"negative id", "default: a\nkey_default: a\nlevels: [{id: -1, name: a}]", "ids must be 0..0"},
		{"missing name", "default: 0\nkey_default: 0\nlevels: [{id: 0}]", "is required"},
		{"duplicate name", two + "  - { id: 1, name: a }\n", "already used by level 0"},
		{"name differs only in case", two + "  - { id: 1, name: A }\n", "already used by level 0"},
		{"numeric name", "default: 0\nkey_default: 0\nlevels: [{id: 0, name: \"7\"}]", "reads as a number"},
		{"name +1", "default: 0\nkey_default: 0\nlevels: [{id: 0, name: \"+1\"}]", "reads as a number"},
		{"name -1", "default: 0\nkey_default: 0\nlevels: [{id: 0, name: \"-1\"}]", "reads as a number"},
		{"name 007", "default: 0\nkey_default: 0\nlevels: [{id: 0, name: \"007\"}]", "reads as a number"},
		{"name -0", "default: 0\nkey_default: 0\nlevels: [{id: 0, name: \"-0\"}]", "reads as a number"},
		{"bucket too short", "default: a\nkey_default: a\nlevels: [{id: 0, name: a, storage: {bucket: ab}}]", "3 to 63"},
		{"bucket too long", "default: a\nkey_default: a\nlevels: [{id: 0, name: a, storage: {bucket: " + strings.Repeat("b", 64) + "}}]", "3 to 63"},
		{"bucket upper case", "default: a\nkey_default: a\nlevels: [{id: 0, name: a, storage: {bucket: Hum-Restricted}}]", "lower-case"},
		{"bucket underscore", "default: a\nkey_default: a\nlevels: [{id: 0, name: a, storage: {bucket: hum_restricted}}]", "lower-case"},
		{"bucket slash", "default: a\nkey_default: a\nlevels: [{id: 0, name: a, storage: {bucket: hum/restricted}}]", "lower-case"},
		{"bucket host injection", "default: a\nkey_default: a\nlevels: [{id: 0, name: a, storage: {bucket: \"evil.com:80#\"}}]", "lower-case"},
		{"bucket leading dash", "default: a\nkey_default: a\nlevels: [{id: 0, name: a, storage: {bucket: -hum}}]", "start and end"},
		{"bucket trailing dot", "default: a\nkey_default: a\nlevels: [{id: 0, name: a, storage: {bucket: hum.}}]", "start and end"},
		{"bucket leading dot", "default: a\nkey_default: a\nlevels: [{id: 0, name: a, storage: {bucket: .hum}}]", "start and end"},
		{"bucket double dot", "default: a\nkey_default: a\nlevels: [{id: 0, name: a, storage: {bucket: hum..r}}]", `".."`},
		{"bucket ip", "default: a\nkey_default: a\nlevels: [{id: 0, name: a, storage: {bucket: 192.168.5.4}}]", "IP address"},
		{"bucket ip out of range", "default: a\nkey_default: a\nlevels: [{id: 0, name: a, storage: {bucket: 999.0.0.1}}]", "IP address"},
		{"name with space", "default: 0\nkey_default: 0\nlevels: [{id: 0, name: \"a b\"}]", "spaces"},
		{"missing default", "key_default: a\nlevels: [{id: 0, name: a}]", "default: required"},
		{"missing key_default", "default: a\nlevels: [{id: 0, name: a}]", "key_default: required"},
		{"unknown default", "default: b\nkey_default: a\nlevels: [{id: 0, name: a}]", `"b" is not a configured level`},
		{"default id out of range", "default: 1\nkey_default: a\nlevels: [{id: 0, name: a}]", `"1" is not a configured level`},
		{"default not scalar", "default: [a]\nkey_default: a\nlevels: [{id: 0, name: a}]", "level name or id"},
		{"unknown top field", two + "levles: []\n", "levles"},
		{"unknown level field", "default: a\nkey_default: a\nlevels: [{id: 0, name: a, hidden: true}]", "hidden"},
		{"unknown storage field", "default: a\nkey_default: a\nlevels: [{id: 0, name: a, storage: {buckt: x}}]", "buckt"},
		{"bucket and dir", "default: a\nkey_default: a\nlevels: [{id: 0, name: a, storage: {bucket: x, dir: /y}}]", "not both"},
		{"relative dir", "default: a\nkey_default: a\nlevels: [{id: 0, name: a, storage: {dir: data/l0}}]", "absolute"},
		{"bad prefix", "default: a\nkey_default: a\nlevels: [{id: 0, name: a, storage: {prefix: ../x}}]", "clean relative path"},
		{"bad sse", "default: a\nkey_default: a\nlevels: [{id: 0, name: a, storage: {sse: aes}}]", "sse"},
		{"kms without kms sse", "default: a\nkey_default: a\nlevels: [{id: 0, name: a, storage: {sse: AES256, kms_key_id: k}}]", "kms_key_id needs"},
		// A prefix inside the main backend's own layout: level 1 with
		// blobs/l0 would write blobs/l0/blobs/l1/..., in level 0's keys.
		{"prefix blobs/l0", two + "  - { id: 1, name: b, storage: {prefix: blobs/l0} }\n", "must not start with blobs/"},
		{"prefix blobs", "default: a\nkey_default: a\nlevels: [{id: 0, name: a, storage: {prefix: blobs}}]", "must not start with blobs/"},
		{"prefix blobs/", "default: a\nkey_default: a\nlevels: [{id: 0, name: a, storage: {prefix: blobs/}}]", "must not start with blobs/"},
		{"prefix Blobs case", "default: a\nkey_default: a\nlevels: [{id: 0, name: a, storage: {prefix: Blobs/x}}]", "must not start with blobs/"},
		{"prefix staging", "default: a\nkey_default: a\nlevels: [{id: 0, name: a, storage: {prefix: staging/l2}}]", "must not start with staging/"},
		{"prefix readyz", "default: a\nkey_default: a\nlevels: [{id: 0, name: a, storage: {prefix: readyz}}]", "must not start with readyz/"},
		// Only the first document was read before; the rest must not be
		// silently dropped.
		{"second document", "default: a\nkey_default: a\nlevels: [{id: 0, name: a}]\n---\nlevels: [{id: 0, name: a, storage: {dir: /x}}]\n", "more than one YAML document"},
		{"empty second document", "default: a\nkey_default: a\nlevels: [{id: 0, name: a}]\n---\n", "more than one YAML document"},
		{"broken second document", "default: a\nkey_default: a\nlevels: [{id: 0, name: a}]\n---\nlevels: [\n", "after the first YAML document"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := ParseLevels([]byte(c.yaml))
			if err == nil {
				t.Fatal("accepted")
			}
			if !strings.Contains(err.Error(), c.want) {
				t.Fatalf("error %q does not mention %q", err, c.want)
			}
		})
	}
}

// Names that only look like numbers, and buckets at the edges of the S3
// naming rules, are accepted.
func TestParseLevelsAccepts(t *testing.T) {
	for _, name := range []string{"l1", "1a", "0x1", "1e3", "1.0", "٣"} {
		y := "default: \"" + name + "\"\nkey_default: \"" + name + "\"\nlevels: [{id: 0, name: \"" + name + "\"}]"
		if _, err := ParseLevels([]byte(y)); err != nil {
			t.Errorf("name %q: %v", name, err)
		}
	}
	// Prefixes that only contain a reserved name, or start with a longer
	// segment, are fine.
	for _, p := range []string{"restricted", "restricted/blobs", "blobsx", "stagingarea/l2", "r/readyz"} {
		y := "default: a\nkey_default: a\nlevels: [{id: 0, name: a, storage: {prefix: \"" + p + "\"}}]"
		if lv, err := ParseLevels([]byte(y)); err != nil || lv.Storage[0].Prefix != p {
			t.Errorf("prefix %q: %v", p, err)
		}
	}
	// A leading "---" before the one document is not a second document.
	if _, err := ParseLevels([]byte("---\ndefault: a\nkey_default: a\nlevels: [{id: 0, name: a}]\n")); err != nil {
		t.Errorf("leading ---: %v", err)
	}
	for _, b := range []string{"abc", strings.Repeat("b", 63), "hum-restricted", "hum.restricted.2", "123", "1.2.3", "1.2.3.4.5", "1.2.3.a", "a-.b"} {
		y := "default: a\nkey_default: a\nlevels: [{id: 0, name: a, storage: {bucket: \"" + b + "\"}}]"
		if lv, err := ParseLevels([]byte(y)); err != nil || lv.Storage[0].Bucket != b {
			t.Errorf("bucket %q: %v", b, err)
		}
	}
}

func TestParseLevelsReportsAllProblems(t *testing.T) {
	_, err := ParseLevels([]byte("default: x\nkey_default: a\nlevels:\n  - { id: 0, name: a }\n  - { id: 0, name: a }\n"))
	if err == nil {
		t.Fatal("accepted")
	}
	for _, want := range []string{"id 0: already used on line 4", "already used by level 0", `"x" is not a configured level`} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not mention %q", err, want)
		}
	}
}

func TestLoadLevels(t *testing.T) {
	lv, err := LoadLevels("")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(lv, DefaultLevels()) || !reflect.DeepEqual(lv.Config, core.DefaultLevelConfig()) || len(lv.Storage) != 0 {
		t.Fatalf("LoadLevels(\"\") = %+v", lv)
	}

	dir := t.TempDir()
	p := filepath.Join(dir, "levels.yaml")
	if err := os.WriteFile(p, []byte(proposalLevels), 0o600); err != nil {
		t.Fatal(err)
	}
	if lv, err = LoadLevels(p); err != nil || lv.Storage[2].Bucket != "hum-restricted" {
		t.Fatalf("LoadLevels = %+v, %v", lv, err)
	}

	if _, err := LoadLevels(filepath.Join(dir, "missing.yaml")); err == nil || !strings.Contains(err.Error(), LevelsFileEnv) {
		t.Fatalf("missing file: %v", err)
	}
	bad := filepath.Join(dir, "bad.yaml")
	_ = os.WriteFile(bad, []byte("levels: []\n"), 0o600)
	if _, err := LoadLevels(bad); err == nil || !strings.Contains(err.Error(), bad) {
		t.Fatalf("bad file: %v", err)
	}
	big := filepath.Join(dir, "big.yaml")
	_ = os.WriteFile(big, []byte("# "+strings.Repeat("x", MaxLevelsFileSize)+"\n"), 0o600)
	if _, err := LoadLevels(big); err == nil || !strings.Contains(err.Error(), "larger") {
		t.Fatalf("big file: %v", err)
	}
	if _, err := LoadLevels(dir); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("directory: %v", err)
	}
	// A symlink to a regular file is fine (Stat follows it).
	link := filepath.Join(dir, "link.yaml")
	if err := os.Symlink(p, link); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadLevels(link); err != nil {
		t.Fatalf("symlink: %v", err)
	}
}
