package gitbridge

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

// Credentials for one remote, from deployment config only (D22). For https
// remotes Username/Password are handed to git through a credential helper
// that reads them from the child's environment, so they never appear on a
// command line, in a URL or in a file. For ssh remotes SSHCommand becomes
// GIT_SSH_COMMAND (e.g. "ssh -i /etc/hum/deploy_key -o IdentitiesOnly=yes").
type Credentials struct {
	Username   string
	Password   string
	SSHCommand string
}

// CredentialFunc returns credentials for a remote. ok = false means "none".
// POST /exports may override the remote, so implementations must decide by
// the remote's host (and path) and never return credentials for a remote
// they do not know.
type CredentialFunc func(remote string) (c Credentials, ok bool, err error)

// gitRunner runs the git binary with an environment isolated from the host's
// git configuration.
type gitRunner struct {
	bin   string
	home  string // HOME for git; a private directory
	creds CredentialFunc
}

const credentialHelper = `!f() { test "$1" = get || exit 0; echo "username=$HUM_GIT_USERNAME"; echo "password=$HUM_GIT_PASSWORD"; }; f`

func (g *gitRunner) env(remote string, protocols string) ([]string, []string, error) {
	env := []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + g.home,
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=" + os.DevNull,
		"GIT_TERMINAL_PROMPT=0",
		"GIT_ASKPASS=",
		"SSH_ASKPASS=",
		"LC_ALL=C",
	}
	if protocols != "" {
		env = append(env, "GIT_ALLOW_PROTOCOL="+protocols)
	}
	var pre []string
	if remote != "" && g.creds != nil {
		c, ok, err := g.creds(remote)
		if err != nil {
			return nil, nil, fmt.Errorf("gitbridge: credentials for remote: %w", err)
		}
		if ok {
			if c.Username != "" || c.Password != "" {
				env = append(env, "HUM_GIT_USERNAME="+c.Username, "HUM_GIT_PASSWORD="+c.Password)
				pre = append(pre, "-c", "credential.helper=", "-c", "credential.helper="+credentialHelper)
			}
			if c.SSHCommand != "" {
				env = append(env, "GIT_SSH_COMMAND="+c.SSHCommand)
			}
		}
	}
	return env, pre, nil
}

// run executes git in dir and returns stdout. remote, if set, selects
// credentials; protocols limits transports (GIT_ALLOW_PROTOCOL).
func (g *gitRunner) run(ctx context.Context, dir, remote, protocols string, stdin io.Reader, args ...string) ([]byte, error) {
	env, pre, err := g.env(remote, protocols)
	if err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, g.bin, append(pre, args...)...)
	cmd.Dir = dir
	cmd.Env = env
	cmd.Stdin = stdin
	var out, errb bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errb
	if err := cmd.Run(); err != nil {
		return out.Bytes(), &gitError{args: args, stderr: strings.TrimSpace(errb.String()), err: err}
	}
	return out.Bytes(), nil
}

type gitError struct {
	args   []string
	stderr string
	err    error
}

func (e *gitError) Error() string {
	return fmt.Sprintf("gitbridge: git %s: %v: %s", strings.Join(redactArgs(e.args), " "), e.err, e.stderr)
}

func (e *gitError) Unwrap() error { return e.err }

func redactArgs(args []string) []string {
	out := make([]string, len(args))
	for i, a := range args {
		if u, err := url.Parse(a); err == nil && u.User != nil {
			u.User = url.User("redacted")
			a = u.String()
		}
		out[i] = a
	}
	return out
}

// Protocol sets for GIT_ALLOW_PROTOCOL. Imports accept https or a server path
// (D22); exports also accept ssh, the usual way to push to GitHub.
const (
	importProtocols = "https:file"
	exportProtocols = "https:ssh:file"
)

var scpLike = regexp.MustCompile(`^[A-Za-z0-9._-]+@[A-Za-z0-9.-]+:[^/-][^\s]*$`)

// NormalizeRemote turns a local file URL, file:///abs/path or
// file://localhost/abs/path, into the plain server path /abs/path, so it is
// checked and handed to git exactly like that path. Percent escapes are
// decoded first, so file:///a/%2e%2e/b becomes /a/../b and is then refused by
// ValidateRemote. Anything else, a file URL with another host, user info, a
// query or a fragment included, comes back unchanged (and is refused).
func NormalizeRemote(remote string) string {
	if !strings.HasPrefix(strings.ToLower(remote), "file://") {
		return remote
	}
	u, err := url.Parse(remote)
	if err != nil || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" ||
		(u.Host != "" && !strings.EqualFold(u.Host, "localhost")) || !strings.HasPrefix(u.Path, "/") {
		return remote
	}
	return u.Path
}

// ValidateRemote checks a remote address. Allowed: https URLs without user
// info (credentials come from config, never from the request), absolute
// server paths, written plain or as file:///abs/path (NormalizeRemote), and,
// when allowSSH, ssh://host/... or user@host:path. Callers pass the
// normalized form on to git.
func ValidateRemote(remote string, allowSSH bool) error {
	bad := func(why string) error {
		return &core.Error{Code: apierr.InvalidArgument, Message: "remote " + why}
	}
	remote = NormalizeRemote(remote)
	if remote == "" {
		return bad("is empty")
	}
	if strings.HasPrefix(remote, "-") || strings.ContainsAny(remote, "\x00\n\r\t ") {
		return bad("contains forbidden characters")
	}
	if strings.HasPrefix(remote, "/") {
		for _, seg := range strings.Split(remote, "/") {
			if seg == ".." {
				return bad("path must not contain ..")
			}
		}
		return nil
	}
	if scpLike.MatchString(remote) {
		if !allowSSH {
			return bad("must be an https URL or a server path")
		}
		return nil
	}
	u, err := url.Parse(remote)
	if err != nil || u.Host == "" {
		return bad("is not a URL or an absolute path")
	}
	switch u.Scheme {
	case "https":
		if u.User != nil {
			return bad("must not carry credentials; configure them on the server")
		}
		// A query or fragment often carries a token, and the address ends up
		// in import logs, errors and repos.remote_url (issue #120). The
		// message never repeats the address. ContainsAny also catches a bare
		// trailing "#", which url.Parse leaves no trace of.
		if u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.RawFragment != "" ||
			strings.ContainsAny(remote, "?#") {
			return &core.Error{Code: apierr.InvalidArgument,
				Message: "remote URL must not have a query string or fragment"}
		}
	case "ssh":
		if !allowSSH {
			return bad("must be an https URL or a server path")
		}
		if _, hasPw := u.User.Password(); hasPw {
			return bad("must not carry credentials; configure them on the server")
		}
	default:
		return bad("scheme " + strconv.Quote(u.Scheme) + " is not allowed")
	}
	return nil
}

var branchRe = regexp.MustCompile(`^[A-Za-z0-9._/-]+$`)

// ValidateBranch accepts simple branch names (no leading '-', no "..").
func ValidateBranch(b string) error {
	if b == "" || !branchRe.MatchString(b) || strings.HasPrefix(b, "-") || strings.HasPrefix(b, "/") ||
		strings.HasSuffix(b, "/") || strings.Contains(b, "..") || strings.Contains(b, "//") ||
		strings.HasSuffix(b, ".lock") || strings.HasSuffix(b, ".") {
		return &core.Error{Code: apierr.InvalidArgument, Message: "invalid branch name"}
	}
	return nil
}

// lsRemoteHead returns the id of refs/heads/<branch> on remote, or nil.
func (g *gitRunner) lsRemoteHead(ctx context.Context, dir, remote, protocols, branch string) (*core.SHA1, error) {
	out, err := g.run(ctx, dir, remote, protocols, nil, "ls-remote", "--", remote, "refs/heads/"+branch)
	if err != nil {
		return nil, err
	}
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		f := strings.Fields(line)
		if len(f) == 2 && f[1] == "refs/heads/"+branch {
			id, err := ParseSHA(f[0])
			if err != nil {
				return nil, err
			}
			return &id, nil
		}
	}
	return nil, nil
}

// defaultBranch asks the remote which branch HEAD points to.
func (g *gitRunner) defaultBranch(ctx context.Context, dir, remote, protocols string) (string, error) {
	out, err := g.run(ctx, dir, remote, protocols, nil, "ls-remote", "--symref", "--", remote, "HEAD")
	if err != nil {
		return "", err
	}
	for _, line := range strings.Split(string(out), "\n") {
		if strings.HasPrefix(line, "ref: refs/heads/") {
			rest := strings.TrimPrefix(line, "ref: refs/heads/")
			if i := strings.IndexByte(rest, '\t'); i > 0 {
				return rest[:i], nil
			}
		}
	}
	return "", errors.New("gitbridge: remote has no default branch")
}

// catFile is a long-running `git cat-file --batch`.
type catFile struct {
	cmd *exec.Cmd
	in  io.WriteCloser
	out *bufio.Reader
	// pending is set while a streamed object body has not been fully read.
	pending int64
}

func (g *gitRunner) startCatFile(ctx context.Context, dir string) (*catFile, error) {
	env, _, err := g.env("", "")
	if err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, g.bin, "cat-file", "--batch")
	cmd.Dir = dir
	cmd.Env = env
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return &catFile{cmd: cmd, in: in, out: bufio.NewReaderSize(out, 1<<16)}, nil
}

func (c *catFile) Close() error {
	c.in.Close()
	return c.cmd.Wait()
}

// open requests an object and returns its type, size and a reader over its
// body. The body must be read to the end (or skipped via finish) before the
// next request.
func (c *catFile) open(id core.SHA1) (string, int64, io.Reader, error) {
	if err := c.finish(); err != nil {
		return "", 0, nil, err
	}
	if _, err := io.WriteString(c.in, Hex(id)+"\n"); err != nil {
		return "", 0, nil, err
	}
	hdr, err := c.out.ReadString('\n')
	if err != nil {
		return "", 0, nil, err
	}
	f := strings.Fields(hdr)
	if len(f) == 2 && f[1] == "missing" {
		return "", 0, nil, fmt.Errorf("gitbridge: object %s missing", Hex(id))
	}
	if len(f) != 3 {
		return "", 0, nil, fmt.Errorf("gitbridge: bad cat-file header %q", hdr)
	}
	size, err := strconv.ParseInt(f[2], 10, 64)
	if err != nil {
		return "", 0, nil, err
	}
	c.pending = size + 1 // body + trailing LF
	return f[1], size, &catBody{c: c, left: size}, nil
}

type catBody struct {
	c    *catFile
	left int64
}

func (b *catBody) Read(p []byte) (int, error) {
	if b.left <= 0 {
		return 0, io.EOF
	}
	if int64(len(p)) > b.left {
		p = p[:b.left]
	}
	n, err := b.c.out.Read(p)
	b.left -= int64(n)
	b.c.pending -= int64(n)
	if err == io.EOF && b.left > 0 {
		err = io.ErrUnexpectedEOF
	}
	return n, err
}

// finish skips whatever is left of the current object.
func (c *catFile) finish() error {
	if c.pending > 0 {
		if _, err := c.out.Discard(int(c.pending)); err != nil {
			return err
		}
		c.pending = 0
	}
	return nil
}

// read returns a whole object (for commits and trees).
func (c *catFile) read(id core.SHA1, want string) ([]byte, error) {
	typ, size, r, err := c.open(id)
	if err != nil {
		return nil, err
	}
	data := make([]byte, size)
	if _, err := io.ReadFull(r, data); err != nil {
		return nil, err
	}
	if err := c.finish(); err != nil {
		return nil, err
	}
	if want != "" && typ != want {
		return nil, fmt.Errorf("gitbridge: object %s is a %s, want %s", Hex(id), typ, want)
	}
	return data, nil
}
