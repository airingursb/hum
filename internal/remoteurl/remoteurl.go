// Package remoteurl checks git remote addresses given by clients. It is a leaf
// package (standard library, internal/core and internal/apierr only) so both
// the git bridge and the core service can apply the same rule without the
// core depending on the bridge or the HTTP layer.
package remoteurl

import (
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

var scpLike = regexp.MustCompile(`^[A-Za-z0-9._-]+@[A-Za-z0-9.-]+:[^/-][^\s]*$`)

// Normalize turns a local file URL, file:///abs/path or
// file://localhost/abs/path, into the plain server path /abs/path, so it is
// checked and handed to git exactly like that path. Percent escapes are
// decoded first, so file:///a/%2e%2e/b becomes /a/../b and is then refused by
// Validate. Anything else, a file URL with another host, user info, a query
// or a fragment included, comes back unchanged (and is refused).
func Normalize(remote string) string {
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

// Validate checks a remote address. Allowed: https URLs without user info
// (credentials come from config, never from the request), absolute server
// paths, written plain or as file:///abs/path (Normalize), and, when
// allowSSH, ssh://host/... or user@host:path. Callers pass the normalized
// form on to git. Errors are INVALID_ARGUMENT and never repeat the address.
func Validate(remote string, allowSSH bool) error {
	bad := func(why string) error {
		return &core.Error{Code: apierr.InvalidArgument, Message: "remote " + why}
	}
	remote = Normalize(remote)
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
