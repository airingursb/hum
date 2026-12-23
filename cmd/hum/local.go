package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/client"
)

// auth set records the server address and the key file's location in the
// config file (10.1, 10.5). The key itself is never written there. It asks
// nothing and calls no server.
func (a *app) authSet(ctx context.Context, cmd string, args []string) error {
	fs, g := a.flags(cmd)
	output := fs.String("output", "", "default output: json or human")
	pos, err := parse(fs, cmd, args)
	if err != nil {
		return err
	}
	if len(pos) != 0 {
		return usagef(cmd, "hum auth set takes only --server, --key-file and --output")
	}
	if g.server == "" && g.keyFile == "" && *output == "" {
		return usagef(cmd, "hum auth set needs --server, --key-file or --output")
	}
	if *output != "" && *output != "json" && *output != "human" {
		return usagef(cmd, "--output is json or human")
	}
	values := map[string]string{}
	if g.server != "" {
		values["server"] = g.server
	}
	if g.keyFile != "" {
		kf, err := filepath.Abs(expandTilde(g.keyFile, a.getenv))
		if err != nil {
			return usagef(cmd, "--key-file: %v", err)
		}
		if _, err := os.Stat(kf); err != nil {
			return localError(apierr.InvalidArgument, "--key-file: "+err.Error(),
				"hum key create --paths <prefix> --out "+kf+"  # run by the issuer")
		}
		values["key_file"] = kf
	}
	if *output != "" {
		values["output"] = *output
	}
	path, err := client.ConfigFilePath(a.getenv)
	if err != nil {
		return localError(apierr.InvalidArgument, err.Error(), "export HUM_CONFIG=<file>")
	}
	if err := client.SetConfigValues(path, values); err != nil {
		return localError(apierr.InvalidArgument, err.Error(), "hum auth set --help")
	}
	if g.human {
		fmt.Fprintf(a.stdout, "wrote %s\n", path)
		fmt.Fprintln(a.stdout, "next: hum auth status")
		return nil
	}
	out := map[string]string{"config_file": path}
	for k, v := range values {
		out[k] = v
	}
	b, err := json.Marshal(out)
	if err != nil {
		return err
	}
	return a.emit(b)
}

func expandTilde(p string, getenv func(string) string) string {
	if p == "~" || len(p) > 1 && p[:2] == "~/" {
		home := getenv("HOME")
		if home == "" {
			home, _ = os.UserHomeDir()
		}
		return filepath.Join(home, p[1:])
	}
	return p
}

// pathRules is the table of 10.4, printed by hum help paths (the next step
// of INVALID_PATH).
const pathRules = `hum path rules (design 10.4). The client checks them early; humd decides.

  - Paths are absolute and start with a repo: /<repo>/dir/file (hum repo list).
    A trailing / means a directory or prefix (/hum/docs/).
  - Unicode NFC. No two names in one directory that differ only in case
    (Unicode case folding): CASE_COLLISION.
  - One name cannot be both a file and a directory: FILE_DIR_CONFLICT.
  - No "..", "." or empty segments, no control characters, no "\".
  - At most 4096 bytes in all and 255 bytes per segment.
  - Reserved at any depth: .git/ and .hum/local/ (local state, never stored).
  - Symlinks store their target; a checkout does not place links that point
    outside the workspace unless --allow-outside-symlinks.
  - Modes are file or exec (as in git), plus symlink and submodule.
  - Line endings are stored byte for byte (git tree hashes stay equal).
  - Up to 1 MB is sent inline; hum write uploads larger content first,
    up to 100 MB in one PUT, larger files up to 2 GiB in parts.
`

// help prints the usage, or a topic: hum help paths.
func (a *app) help(args []string) int {
	switch {
	case len(args) == 0:
		fmt.Fprint(a.stdout, usage)
	case len(args) == 1 && args[0] == "paths":
		fmt.Fprint(a.stdout, pathRules)
	default:
		return a.fail(false, usagef("help", "unknown help topic %q; try hum help paths", args[0]))
	}
	return apierr.ExitOK
}
