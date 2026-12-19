package gitbridge

import (
	"bytes"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/airingursb/hum/internal/core"
)

// Git file modes as written in tree objects (12.4). Directories are 40000.
const (
	ModeFile    uint32 = 0o100644
	ModeExec    uint32 = 0o100755
	ModeSymlink uint32 = 0o120000
	ModeGitlink uint32 = 0o160000
	ModeTree    uint32 = 0o040000
)

// ZeroSHA is the all-zero object id, used for "no object".
var ZeroSHA core.SHA1

// EmptyTreeSHA is the id of the empty tree (4b825dc6...).
var EmptyTreeSHA = HashObject("tree", nil)

// HashObject returns the git object id of data: sha1("<kind> <len>\0" + data).
func HashObject(kind string, data []byte) core.SHA1 {
	h := sha1.New()
	fmt.Fprintf(h, "%s %d\x00", kind, len(data))
	h.Write(data)
	var id core.SHA1
	copy(id[:], h.Sum(nil))
	return id
}

// Hex renders an object id as 40 lower-case hex digits.
func Hex(id core.SHA1) string { return hex.EncodeToString(id[:]) }

// ParseSHA parses 40 hex digits.
func ParseSHA(s string) (core.SHA1, error) {
	var id core.SHA1
	if len(s) != 40 {
		return id, fmt.Errorf("gitbridge: bad object id %q", s)
	}
	if _, err := hex.Decode(id[:], []byte(s)); err != nil {
		return id, fmt.Errorf("gitbridge: bad object id %q", s)
	}
	return id, nil
}

// GitMode maps a core mode to the git tree mode (12.4).
func GitMode(m core.Mode) (uint32, error) {
	switch m {
	case core.ModeFile:
		return ModeFile, nil
	case core.ModeExec:
		return ModeExec, nil
	case core.ModeSymlink:
		return ModeSymlink, nil
	case core.ModeGitlink:
		return ModeGitlink, nil
	}
	return 0, fmt.Errorf("gitbridge: unknown core mode %d", m)
}

// CoreMode maps a git tree mode to a core mode. Modes git itself never writes
// today (100664, 100600 from very old repos) have no core equivalent: they
// are rejected, because importing them as 100644 would change the tree hash.
func CoreMode(m uint32) (core.Mode, error) {
	switch m {
	case ModeFile:
		return core.ModeFile, nil
	case ModeExec:
		return core.ModeExec, nil
	case ModeSymlink:
		return core.ModeSymlink, nil
	case ModeGitlink:
		return core.ModeGitlink, nil
	}
	return 0, fmt.Errorf("gitbridge: git mode %o has no hum equivalent", m)
}

// TreeEntry is one entry of a git tree object.
type TreeEntry struct {
	Name string
	Mode uint32
	ID   core.SHA1
}

// treeLess orders entries the way git does: by name bytes, where a directory
// compares as if its name ended with "/".
func treeLess(a, b TreeEntry) bool {
	an, bn := a.Name, b.Name
	if a.Mode == ModeTree {
		an += "/"
	}
	if b.Mode == ModeTree {
		bn += "/"
	}
	return an < bn
}

// EncodeTree sorts entries in git order and returns the tree object body.
// Mode strings have no leading zero ("40000", "100644"), as git writes them.
func EncodeTree(entries []TreeEntry) []byte {
	es := append([]TreeEntry(nil), entries...)
	sort.Slice(es, func(i, j int) bool { return treeLess(es[i], es[j]) })
	var b bytes.Buffer
	for _, e := range es {
		b.WriteString(strconv.FormatUint(uint64(e.Mode), 8))
		b.WriteByte(' ')
		b.WriteString(e.Name)
		b.WriteByte(0)
		b.Write(e.ID[:])
	}
	return b.Bytes()
}

// ParseTree decodes a tree object body. Modes are returned as written; the
// caller decides which are acceptable.
func ParseTree(data []byte) ([]TreeEntry, error) {
	var out []TreeEntry
	for len(data) > 0 {
		sp := bytes.IndexByte(data, ' ')
		if sp <= 0 {
			return nil, errors.New("gitbridge: malformed tree: mode")
		}
		mode, err := strconv.ParseUint(string(data[:sp]), 8, 32)
		if err != nil {
			return nil, fmt.Errorf("gitbridge: malformed tree mode %q", data[:sp])
		}
		data = data[sp+1:]
		nul := bytes.IndexByte(data, 0)
		if nul <= 0 || len(data) < nul+1+20 {
			return nil, errors.New("gitbridge: malformed tree: name")
		}
		e := TreeEntry{Name: string(data[:nul]), Mode: uint32(mode)}
		copy(e.ID[:], data[nul+1:nul+21])
		out = append(out, e)
		data = data[nul+21:]
	}
	return out, nil
}

// Signature is an author or committer line.
type Signature struct {
	Name  string
	Email string
	When  int64 // unix seconds
	TZ    int16 // offset east of UTC in minutes
}

func formatTZ(min int16) string {
	sign := byte('+')
	m := int(min)
	if m < 0 {
		sign = '-'
		m = -m
	}
	return fmt.Sprintf("%c%02d%02d", sign, m/60, m%60)
}

func (s Signature) encode() string {
	return s.Name + " <" + s.Email + "> " + strconv.FormatInt(s.When, 10) + " " + formatTZ(s.TZ)
}

func parseSignature(v string) (Signature, error) {
	lt := strings.LastIndexByte(v, '<')
	gt := strings.LastIndexByte(v, '>')
	if lt < 0 || gt < lt {
		return Signature{}, fmt.Errorf("gitbridge: malformed signature %q", v)
	}
	s := Signature{Name: strings.TrimSuffix(v[:lt], " "), Email: v[lt+1 : gt]}
	f := strings.Fields(v[gt+1:])
	if len(f) != 2 {
		return Signature{}, fmt.Errorf("gitbridge: malformed signature time %q", v)
	}
	when, err := strconv.ParseInt(f[0], 10, 64)
	if err != nil {
		return Signature{}, fmt.Errorf("gitbridge: malformed signature time %q", v)
	}
	s.When = when
	tz := f[1]
	if len(tz) != 5 || (tz[0] != '+' && tz[0] != '-') {
		return Signature{}, fmt.Errorf("gitbridge: malformed time zone %q", v)
	}
	hh, err1 := strconv.Atoi(tz[1:3])
	mm, err2 := strconv.Atoi(tz[3:5])
	if err1 != nil || err2 != nil {
		return Signature{}, fmt.Errorf("gitbridge: malformed time zone %q", v)
	}
	off := int16(hh*60 + mm)
	if tz[0] == '-' {
		off = -off
	}
	s.TZ = off
	return s, nil
}

// Commit is a parsed or to-be-encoded commit object.
type Commit struct {
	Tree      core.SHA1
	Parents   []core.SHA1
	Author    Signature
	Committer Signature
	// ExtraHeaders holds every header after committer (encoding, mergetag,
	// gpgsig, ...) as raw bytes including their trailing "\n" and continuation
	// lines. Export never writes any (12.4).
	ExtraHeaders []byte
	// Message is everything after the blank line that ends the headers.
	Message []byte
}

// Encode returns the commit object body.
func (c *Commit) Encode() []byte {
	var b bytes.Buffer
	b.WriteString("tree " + Hex(c.Tree) + "\n")
	for _, p := range c.Parents {
		b.WriteString("parent " + Hex(p) + "\n")
	}
	b.WriteString("author " + c.Author.encode() + "\n")
	b.WriteString("committer " + c.Committer.encode() + "\n")
	b.Write(c.ExtraHeaders)
	b.WriteByte('\n')
	b.Write(c.Message)
	return b.Bytes()
}

// ID hashes the encoded commit.
func (c *Commit) ID() core.SHA1 { return HashObject("commit", c.Encode()) }

// ParseCommit decodes a commit object body. Headers git writes before
// committer (tree, parent, author) must come in git's order; anything after
// committer is kept raw in ExtraHeaders. Use Rebuildable to check that
// Encode reproduces the input byte for byte.
func ParseCommit(data []byte) (*Commit, error) {
	c := &Commit{}
	rest := data
	readLine := func() (string, bool) {
		i := bytes.IndexByte(rest, '\n')
		if i < 0 {
			return "", false
		}
		l := string(rest[:i])
		rest = rest[i+1:]
		return l, true
	}
	line, ok := readLine()
	if !ok || !strings.HasPrefix(line, "tree ") {
		return nil, errors.New("gitbridge: commit without tree")
	}
	t, err := ParseSHA(line[5:])
	if err != nil {
		return nil, err
	}
	c.Tree = t
	for {
		line, ok = readLine()
		if !ok {
			return nil, errors.New("gitbridge: truncated commit")
		}
		if !strings.HasPrefix(line, "parent ") {
			break
		}
		p, err := ParseSHA(line[7:])
		if err != nil {
			return nil, err
		}
		c.Parents = append(c.Parents, p)
	}
	if !strings.HasPrefix(line, "author ") {
		return nil, errors.New("gitbridge: commit without author")
	}
	if c.Author, err = parseSignature(line[7:]); err != nil {
		return nil, err
	}
	line, ok = readLine()
	if !ok || !strings.HasPrefix(line, "committer ") {
		return nil, errors.New("gitbridge: commit without committer")
	}
	if c.Committer, err = parseSignature(line[10:]); err != nil {
		return nil, err
	}
	// Extra headers run until the first empty line.
	start := rest
	n := 0
	for {
		i := bytes.IndexByte(rest[n:], '\n')
		if i < 0 {
			// No message separator: treat the rest as headers, empty message.
			c.ExtraHeaders = append([]byte(nil), start...)
			c.Message = nil
			return c, nil
		}
		if i == 0 {
			c.ExtraHeaders = append([]byte(nil), start[:n]...)
			c.Message = append([]byte(nil), rest[n+1:]...)
			return c, nil
		}
		n += i + 1
	}
}

// Rebuildable reports whether Encode(ParseCommit(raw)) == raw, i.e. the
// metadata kept in git_commits is enough to recreate the commit id (12.2).
func Rebuildable(raw []byte) bool {
	c, err := ParseCommit(raw)
	if err != nil {
		return false
	}
	return bytes.Equal(c.Encode(), raw)
}
