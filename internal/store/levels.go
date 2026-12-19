package store

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"sort"
	"strconv"
	"strings"
	"unicode"

	"gopkg.in/yaml.v3"

	"github.com/airingursb/hum/internal/core"
)

// LevelsFileEnv names the deployment level config file (13.4, D43). When it
// is not set humd uses DefaultLevels.
const LevelsFileEnv = "HUM_LEVELS_FILE"

// MaxLevelsFileSize is the largest level config file accepted.
const MaxLevelsFileSize = 64 << 10

// Levels is a parsed level config: what the core needs (Config) and where
// each level's objects go (Storage). Levels without an entry in Storage use
// the main backend under their usual keys (blobs/l{id}/, staging/l{id}/).
type Levels struct {
	Config  core.LevelConfig
	Storage map[core.Level]LevelStorage
}

// LevelStorage is the storage: block of one level. All fields are
// optional; an empty LevelStorage is the same as none.
//
//   - Bucket: another bucket on the main S3 endpoint, with the same
//     credentials (HUM_S3_*). Only with an S3 main backend.
//   - Dir: another local directory. Only with an FS main backend.
//   - Prefix: put every key of the level under this prefix, in the main
//     backend or in Bucket/Dir (e.g. "restricted" gives
//     restricted/blobs/l2/...). A clean relative path.
//   - SSE, KMSKeyID: server-side encryption for objects of this level
//     (S3Config.SSE, S3Config.SSEKMSKeyID). Only with an S3 main backend.
//     Empty SSE keeps the main backend's setting.
//
// Whether the bucket or directory exists is not checked when parsing.
type LevelStorage struct {
	Bucket   string `yaml:"bucket"`
	Dir      string `yaml:"dir"`
	Prefix   string `yaml:"prefix"`
	SSE      string `yaml:"sse"`
	KMSKeyID string `yaml:"kms_key_id"`
}

func (s LevelStorage) empty() bool { return s == LevelStorage{} }

// DefaultLevels is the config without HUM_LEVELS_FILE:
// core.DefaultLevelConfig (0 public, 1 internal, 2 restricted; paths and new
// keys default to 1) and every level on the main backend. Object keys and
// where they land are exactly what they were before levels: v0.1 writes
// blobs/l1/... to the main bucket or directory, and so does this.
func DefaultLevels() Levels {
	return Levels{Config: core.DefaultLevelConfig(), Storage: map[core.Level]LevelStorage{}}
}

// LoadLevels reads the level config file at path; path "" (HUM_LEVELS_FILE
// not set) gives DefaultLevels.
func LoadLevels(path string) (Levels, error) {
	if path == "" {
		return DefaultLevels(), nil
	}
	f, err := os.Open(path)
	if err != nil {
		return Levels{}, fmt.Errorf("%s: %w", LevelsFileEnv, err)
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, MaxLevelsFileSize+1))
	if err != nil {
		return Levels{}, fmt.Errorf("%s: %w", LevelsFileEnv, err)
	}
	if len(data) > MaxLevelsFileSize {
		return Levels{}, fmt.Errorf("%s: %s is larger than %d bytes", LevelsFileEnv, path, MaxLevelsFileSize)
	}
	lv, err := ParseLevels(data)
	if err != nil {
		return Levels{}, fmt.Errorf("%s: %s: %w", LevelsFileEnv, path, err)
	}
	return lv, nil
}

// levelsYAML is the file format (13.4):
//
//	default: internal        # level of a path no policy names (name or id)
//	key_default: internal    # max_level of a new key that does not ask
//	levels:
//	  - { id: 0, name: public }
//	  - { id: 1, name: internal }
//	  - id: 2
//	    name: restricted
//	    conceal: true                 # omitted: true when id > default
//	    constant_time_archive: true   # omitted: true when id > default
//	    storage: { bucket: hum-restricted, sse: aws:kms, kms_key_id: "<id>" }
type levelsYAML struct {
	Default    yaml.Node   `yaml:"default"`
	KeyDefault yaml.Node   `yaml:"key_default"`
	Levels     []levelYAML `yaml:"levels"`
}

type levelYAML struct {
	ID                  *int          `yaml:"id"`
	Name                string        `yaml:"name"`
	Conceal             *bool         `yaml:"conceal"`
	ConstantTimeArchive *bool         `yaml:"constant_time_archive"`
	Storage             *LevelStorage `yaml:"storage"`
	line                int
}

func (l *levelYAML) UnmarshalYAML(n *yaml.Node) error {
	type plain levelYAML
	var p plain
	if err := decodeStrict(n, &p); err != nil {
		return err
	}
	*l = levelYAML(p)
	l.line = n.Line
	return nil
}

// decodeStrict decodes n refusing unknown fields (yaml.Node.Decode does not
// honour Decoder.KnownFields).
func decodeStrict(n *yaml.Node, v any) error {
	b, err := yaml.Marshal(n)
	if err != nil {
		return err
	}
	d := yaml.NewDecoder(bytes.NewReader(b))
	d.KnownFields(true)
	if err := d.Decode(v); err != nil {
		// Line numbers inside the re-encoded node are relative; point at
		// the node instead.
		return fmt.Errorf("line %d: %v", n.Line, strings.TrimPrefix(err.Error(), "yaml: "))
	}
	return nil
}

// ParseLevels parses and checks a level config file. Rules:
//
//   - levels is not empty; ids are 0..N-1, each once (any order in the
//     file; Config.Levels comes out sorted by id);
//   - names are unique (also ignoring case), non-empty, at most 64 bytes,
//     no spaces or control characters, not all digits (default: and
//     key_default: take a name or an id);
//   - default and key_default are required and name a level;
//   - storage: bucket and dir are not both set; prefix is a clean
//     relative path; sse is empty, AES256 or aws:kms; kms_key_id needs
//     sse aws:kms; dir is absolute after cleaning (relative is refused so
//     the meaning does not depend on humd's working directory);
//   - unknown fields anywhere are refused.
//
// Whether a bucket or dir fits the main backend (S3 or FS) is checked by
// OpenLevelRouter; reachability is not checked here.
func ParseLevels(data []byte) (Levels, error) {
	var y levelsYAML
	d := yaml.NewDecoder(bytes.NewReader(data))
	d.KnownFields(true)
	if err := d.Decode(&y); err != nil {
		if errors.Is(err, io.EOF) {
			return Levels{}, errors.New("empty level config")
		}
		return Levels{}, err
	}
	if len(y.Levels) == 0 {
		return Levels{}, errors.New("levels: at least one level is required")
	}
	var errs []error
	bad := func(line int, format string, a ...any) {
		errs = append(errs, fmt.Errorf("line %d: "+format, append([]any{line}, a...)...))
	}

	byID := map[int]levelYAML{}
	byName := map[string]int{}
	byFold := map[string]int{}
	for _, l := range y.Levels {
		if l.ID == nil {
			bad(l.line, "level %q: id is required", l.Name)
			continue
		}
		id := *l.ID
		if id < 0 || id >= len(y.Levels) {
			bad(l.line, "level id %d: ids must be 0..%d (one per level, no gaps)", id, len(y.Levels)-1)
		} else if prev, dup := byID[id]; dup {
			bad(l.line, "level id %d: already used on line %d", id, prev.line)
		} else {
			byID[id] = l
		}
		if why := badLevelName(l.Name); why != "" {
			bad(l.line, "level %d: name %q %s", id, l.Name, why)
		} else if prev, dup := byFold[strings.ToLower(l.Name)]; dup {
			bad(l.line, "level %d: name %q already used by level %d", id, l.Name, prev)
		} else {
			byName[l.Name] = id
			byFold[strings.ToLower(l.Name)] = id
		}
	}
	ref := func(field string, n *yaml.Node) (core.Level, bool) {
		if n.Kind == 0 {
			errs = append(errs, fmt.Errorf("%s: required", field))
			return 0, false
		}
		if n.Kind != yaml.ScalarNode {
			bad(n.Line, "%s: must be a level name or id", field)
			return 0, false
		}
		if id, ok := byName[n.Value]; ok {
			return core.Level(id), true
		}
		if id, err := strconv.Atoi(n.Value); err == nil {
			if _, ok := byID[id]; ok {
				return core.Level(id), true
			}
		}
		bad(n.Line, "%s: %q is not a configured level", field, n.Value)
		return 0, false
	}
	def, _ := ref("default", &y.Default)
	keyDef, _ := ref("key_default", &y.KeyDefault)

	lv := Levels{Storage: map[core.Level]LevelStorage{}}
	for _, l := range y.Levels {
		if l.ID == nil {
			continue
		}
		id := core.Level(*l.ID)
		if l.Storage != nil && !l.Storage.empty() {
			st, err := checkLevelStorage(*l.Storage)
			if err != nil {
				bad(l.line, "level %d: storage: %v", id, err)
			} else {
				lv.Storage[id] = st
			}
		}
	}
	if len(errs) > 0 {
		return Levels{}, errors.Join(errs...)
	}

	ids := make([]int, 0, len(byID))
	for id := range byID {
		ids = append(ids, id)
	}
	sort.Ints(ids)
	for _, id := range ids {
		l := byID[id]
		stricter := core.Level(id) > def
		ld := core.LevelDef{ID: core.Level(id), Name: l.Name, Conceal: stricter, ConstantTimeArchive: stricter}
		if l.Conceal != nil {
			ld.Conceal = *l.Conceal
		}
		if l.ConstantTimeArchive != nil {
			ld.ConstantTimeArchive = *l.ConstantTimeArchive
		}
		lv.Config.Levels = append(lv.Config.Levels, ld)
	}
	lv.Config.Default, lv.Config.KeyDefault = def, keyDef
	return lv, nil
}

func badLevelName(name string) string {
	switch {
	case name == "":
		return "is required"
	case len(name) > 64:
		return "is longer than 64 bytes"
	case strings.TrimFunc(name, func(r rune) bool { return r >= '0' && r <= '9' }) == "":
		return "is all digits (it would read as an id)"
	}
	for _, r := range name {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return "has spaces or control characters"
		}
	}
	return ""
}

func checkLevelStorage(s LevelStorage) (LevelStorage, error) {
	if s.Bucket != "" && s.Dir != "" {
		return s, errors.New("set bucket or dir, not both")
	}
	if s.Prefix != "" {
		s.Prefix = strings.TrimSuffix(s.Prefix, "/")
		if !ValidKey(s.Prefix) {
			return s, fmt.Errorf("prefix %q must be a clean relative path", s.Prefix)
		}
	}
	if s.Dir != "" {
		if !strings.HasPrefix(s.Dir, "/") {
			return s, fmt.Errorf("dir %q must be absolute", s.Dir)
		}
		s.Dir = path.Clean(s.Dir)
	}
	switch s.SSE {
	case "", SSES3, SSEKMS:
	default:
		return s, fmt.Errorf("sse %q must be %s or %s", s.SSE, SSES3, SSEKMS)
	}
	if s.KMSKeyID != "" && s.SSE != SSEKMS {
		return s, fmt.Errorf("kms_key_id needs sse %s", SSEKMS)
	}
	return s, nil
}
