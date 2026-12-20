package gitbridge

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

// An https remote with a query string or fragment is refused (issue #120):
// those parts often carry a token, and the address is logged, echoed in
// errors and stored as repos.remote_url. The refusal uses the same code as
// the user-info one and never repeats the query or fragment.
func TestValidateRemoteRejectsQueryAndFragment(t *testing.T) {
	for _, remote := range []string{
		"https://host/x.git?token=secret",
		"https://host/x.git?",
		"https://host/x.git#zfragz",
		"https://host/x.git#",
		"https://host/x.git?a=secret#secret",
		"https://host?token=secret",
	} {
		for _, ssh := range []bool{false, true} {
			err := ValidateRemote(remote, ssh)
			if err == nil {
				t.Errorf("%q (ssh %v) accepted", remote, ssh)
				continue
			}
			var ce *core.Error
			if !errors.As(err, &ce) || ce.Code != apierr.InvalidArgument {
				t.Errorf("%q: got %v, want INVALID_ARGUMENT", remote, err)
				continue
			}
			if ce.Message != "remote URL must not have a query string or fragment" {
				t.Errorf("%q: message %q", remote, ce.Message)
			}
			if ce.Details != nil {
				t.Errorf("%q: details %v, want none (like the user-info refusal)", remote, ce.Details)
			}
			for _, leak := range []string{"secret", "zfragz", "token", "host"} {
				if strings.Contains(err.Error(), leak) {
					t.Errorf("%q: error %q echoes %q", remote, err.Error(), leak)
				}
			}
		}
	}
}

func TestValidateRemoteQueryCheckKeepsOtherRules(t *testing.T) {
	for _, ok := range []string{"https://host/x.git", "https://host/x%3Fy.git", "/srv/x.git", "file:///srv/x.git"} {
		for _, ssh := range []bool{false, true} {
			if err := ValidateRemote(ok, ssh); err != nil {
				t.Errorf("%q (ssh %v) rejected: %v", ok, ssh, err)
			}
		}
	}
	// The user-info refusal is unchanged, also when a query comes along.
	for _, remote := range []string{"https://user:pw@host/x.git", "https://user@host/x.git", "https://user:pw@host/x.git?token=secret"} {
		err := ValidateRemote(remote, false)
		var ce *core.Error
		if !errors.As(err, &ce) || ce.Code != apierr.InvalidArgument {
			t.Fatalf("%q: got %v, want INVALID_ARGUMENT", remote, err)
		}
		if ce.Message != "remote must not carry credentials; configure them on the server" {
			t.Errorf("%q: message %q", remote, ce.Message)
		}
	}
}

// Every entry point that takes a remote refuses a query before any git runs:
// direct import, queued import, queued export with a remote, and a direct
// export falling back to the repo's export_remote.
func TestRemoteQueryRefusedAtEveryCallSite(t *testing.T) {
	const remote = "https://host/x.git?token=secret"
	check := func(where string, err error) {
		t.Helper()
		var ce *core.Error
		if !errors.As(err, &ce) || ce.Code != apierr.InvalidArgument || strings.Contains(err.Error(), "secret") {
			t.Errorf("%s: got %v, want INVALID_ARGUMENT without the query", where, err)
		}
	}
	fc := newFakeCore()
	fc.addRepo("hum")
	b := newBridge(t, fc)
	ctx := context.Background()

	_, err := b.Import(ctx, admin, ImportRequest{Repo: "hum", RemoteURL: remote})
	check("Import", err)
	_, err = b.Export(ctx, admin, ExportRequest{Repo: "hum", Push: true, Remote: remote})
	check("Export", err)
	fc.repos["hum"].ExportRemote = remote
	_, err = b.Export(ctx, admin, ExportRequest{Repo: "hum", Push: true})
	check("Export (export_remote)", err)

	r := &Runner{}
	_, err = r.StartImport(ctx, admin, "hum", ImportParams{RemoteURL: remote})
	check("StartImport", err)
	_, err = r.StartExport(ctx, admin, "hum", ExportParams{Remote: remote})
	check("StartExport", err)
}
