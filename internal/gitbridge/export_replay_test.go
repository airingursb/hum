package gitbridge

import (
	"context"
	"testing"

	"github.com/airingursb/hum/internal/core"
)

// Test helpers for replay_pg_test.go. That test is in package
// gitbridge_test: it imports internal/store, which imports gitbridge
// (bridgejobs.go), so inside the package it would be an import cycle.

func NeedGit(t *testing.T) { needGit(t) }

func GitIn(t *testing.T, dir string, stdin []byte, date string, args ...string) string {
	return gitIn(t, dir, stdin, date, args...)
}

func CoreTree(ctx context.Context, cc Core, c core.Caller, version, prefix string, skip func(rel string) bool) (*Tree, map[string]core.Hash, error) {
	return coreTree(ctx, cc, c, version, prefix, skip)
}

// TestRepo wraps testRepo for the external test package.
type TestRepo struct{ r *testRepo }

func BuildSourceRepo(t *testing.T) *TestRepo { return &TestRepo{buildSourceRepo(t)} }
func NewTestRepo(t *testing.T) *TestRepo     { return &TestRepo{newTestRepo(t)} }

func (x *TestRepo) Git(args ...string) string  { return x.r.git(args...) }
func (x *TestRepo) Write(path, content string) { x.r.write(path, content) }
func (x *TestRepo) Commit(msg string) string   { return x.r.commit(msg) }
func (x *TestRepo) Date() string               { return x.r.date() }
func (x *TestRepo) Dir() string                { return x.r.dir }
