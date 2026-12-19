package remoteurl

import (
	"errors"
	"strings"
	"testing"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

func TestNormalize(t *testing.T) {
	for in, want := range map[string]string{
		"file:///srv/git/a.git":          "/srv/git/a.git",
		"FILE:///srv/git/a.git":          "/srv/git/a.git",
		"file://localhost/srv/git/a.git": "/srv/git/a.git",
		"file:///a/%2e%2e/b":             "/a/../b",
		"file://other/srv/a.git":         "file://other/srv/a.git",
		"file:///srv/a.git?x=1":          "file:///srv/a.git?x=1",
		"https://host/a.git":             "https://host/a.git",
		"/srv/git/a.git":                 "/srv/git/a.git",
	} {
		if got := Normalize(in); got != want {
			t.Errorf("Normalize(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestValidate(t *testing.T) {
	type tc struct {
		remote   string
		allowSSH bool
	}
	for _, c := range []tc{
		{"https://github.com/a/b.git", false},
		{"/srv/git/b.git", false},
		{"file:///srv/git/b.git", false},
		{"git@github.com:a/b.git", true},
		{"ssh://git@github.com/a/b.git", true},
	} {
		if err := Validate(c.remote, c.allowSSH); err != nil {
			t.Errorf("Validate(%q, %v) = %v, want nil", c.remote, c.allowSSH, err)
		}
	}
	for _, c := range []tc{
		{"", true},
		{"-uhttps://host/x", true},
		{"https://host/x.git\nsecret", true},
		{"/srv/git/../secret", true},
		{"file:///srv/%2e%2e/secret", true},
		{"https://secret@host/x.git", true},
		{"https://u:secret@host/x.git", true},
		{"https://host/x.git?token=secret", true},
		{"https://host/x.git#secret", true},
		{"https://host/x.git#", true},
		{"https://host/x.git?", true},
		{"ssh://git:secret@host/x.git", true},
		{"git@github.com:a/secret.git", false},
		{"ssh://git@host/secret.git", false},
		{"http://host/secret.git", true},
		{"relative/secret", true},
	} {
		err := Validate(c.remote, c.allowSSH)
		var ce *core.Error
		if !errors.As(err, &ce) || ce.Code != apierr.InvalidArgument {
			t.Errorf("Validate(%q, %v) = %v, want INVALID_ARGUMENT", c.remote, c.allowSSH, err)
			continue
		}
		if strings.Contains(err.Error(), "secret") {
			t.Errorf("Validate(%q) error echoes the address: %v", c.remote, err)
		}
	}
}
