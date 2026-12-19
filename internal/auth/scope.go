package auth

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/airingursb/hum/internal/apierr"
)

// Op names enforced in v0.1 (13.1, D6). They equal the core.Op values.
const (
	OpRead  = "read"
	OpWrite = "write"
	OpMerge = "merge"
	OpAdmin = "admin"
	OpIssue = "issue"
)

// Scope is what a key allows: its id (for error details), path prefixes and
// ops. A prefix ending with "/" covers a directory (and everything below it);
// any other prefix covers exactly that one file; "/" covers everything.
type Scope struct {
	KeyID string
	Paths []string
	Ops   []string
}

// Denied is a failed step ③ check (13.3). Code is PATH_FORBIDDEN,
// OP_FORBIDDEN, MERGE_NOT_ALLOWED or INVALID_ARGUMENT. Path, Need, KeyID,
// KeyPaths and KeyOps are the fields of core.PathForbiddenDetails.
type Denied struct {
	Code     apierr.Code
	Message  string
	Path     string
	Need     string
	KeyID    string
	KeyPaths []string
	KeyOps   []string
}

func (d *Denied) Error() string { return string(d.Code) + ": " + d.Message }

// Covers reports whether path is inside one of prefixes. path may itself be
// a directory prefix (ending with "/"), as in a draft's declared scope; it is
// covered only by a directory prefix that contains it. Paths are compared as
// given: callers NFC-normalise first.
func Covers(prefixes []string, path string) bool {
	for _, p := range prefixes {
		if coversOne(p, path) {
			return true
		}
	}
	return false
}

func coversOne(prefix, path string) bool {
	if prefix == "" || path == "" {
		return false
	}
	if strings.HasSuffix(prefix, "/") {
		return strings.HasPrefix(path, prefix)
	}
	return prefix == path
}

// HasOp reports whether ops contains op.
func HasOp(ops []string, op string) bool { return slices.Contains(ops, op) }

// CheckOp checks that the key holds op. A key that holds write but not merge
// and asks to merge gets MERGE_NOT_ALLOWED (13.3, D11); every other missing op
// is OP_FORBIDDEN.
func CheckOp(s Scope, op string) *Denied {
	if HasOp(s.Ops, op) {
		return nil
	}
	code := apierr.OpForbidden
	if op == OpMerge && HasOp(s.Ops, OpWrite) {
		code = apierr.MergeNotAllowed
	}
	return s.deny(code, "", op, fmt.Sprintf("key %s does not have the %s operation", s.KeyID, op))
}

// CheckPaths checks that every path is covered by the key's prefixes and that
// the key holds op; the op is checked first. The first uncovered path is
// reported as PATH_FORBIDDEN.
func CheckPaths(s Scope, op string, paths ...string) *Denied {
	if d := CheckOp(s, op); d != nil {
		return d
	}
	for _, p := range paths {
		if !Covers(s.Paths, p) {
			return s.deny(apierr.PathForbidden, p, op, fmt.Sprintf("key %s cannot %s %s", s.KeyID, op, p))
		}
	}
	return nil
}

// CheckNarrower checks that a key to be issued is no wider than the issuing
// key (13.1, POST /keys): every child path covered by the parent's paths,
// child ops a subset of the parent's ops, and child expiry no later than the
// parent's (a nil expiry means "never" and is later than any time). Paths
// failing give PATH_FORBIDDEN, ops OP_FORBIDDEN, expiry INVALID_ARGUMENT.
// The parent must also hold issue; that is checked first.
func CheckNarrower(parent Scope, parentExpiry *time.Time, childPaths, childOps []string, childExpiry *time.Time) *Denied {
	if d := CheckOp(parent, OpIssue); d != nil {
		return d
	}
	for _, p := range childPaths {
		if !Covers(parent.Paths, p) {
			return parent.deny(apierr.PathForbidden, p, OpIssue,
				fmt.Sprintf("key %s cannot issue a key for %s: not covered by its paths", parent.KeyID, p))
		}
	}
	for _, op := range childOps {
		if !HasOp(parent.Ops, op) {
			return parent.deny(apierr.OpForbidden, "", op,
				fmt.Sprintf("key %s cannot issue a key with %s: it does not hold it", parent.KeyID, op))
		}
	}
	if parentExpiry != nil && (childExpiry == nil || childExpiry.After(*parentExpiry)) {
		return &Denied{
			Code:    apierr.InvalidArgument,
			Message: fmt.Sprintf("the new key must expire no later than key %s (%s)", parent.KeyID, parentExpiry.UTC().Format(time.RFC3339)),
			KeyID:   parent.KeyID,
		}
	}
	return nil
}

func (s Scope) deny(code apierr.Code, path, need, msg string) *Denied {
	return &Denied{
		Code:     code,
		Message:  msg,
		Path:     path,
		Need:     need,
		KeyID:    s.KeyID,
		KeyPaths: slices.Clone(s.Paths),
		KeyOps:   slices.Clone(s.Ops),
	}
}
