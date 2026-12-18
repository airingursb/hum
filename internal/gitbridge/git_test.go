package gitbridge

import (
	"strings"
	"testing"
)

func TestCredentialsStayOutOfArgs(t *testing.T) {
	g := &gitRunner{bin: "git", home: t.TempDir(), creds: func(remote string) (Credentials, bool, error) {
		return Credentials{Username: "bot", Password: "s3cret-token", SSHCommand: "ssh -i /etc/hum/key"}, true, nil
	}}
	env, pre, err := g.env("https://example.com/r.git", exportProtocols)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(strings.Join(pre, " "), "s3cret") {
		t.Fatalf("secret in command line: %v", pre)
	}
	joined := strings.Join(env, "\n")
	for _, want := range []string{"HUM_GIT_PASSWORD=s3cret-token", "GIT_SSH_COMMAND=ssh -i /etc/hum/key", "GIT_ALLOW_PROTOCOL=https:ssh:file", "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0"} {
		if !strings.Contains(joined, want) {
			t.Errorf("env lacks %q", want)
		}
	}
	if e := (&gitError{args: []string{"push", "https://u:pw@example.com/x"}}).Error(); strings.Contains(e, "pw") {
		t.Fatalf("password not redacted: %s", e)
	}
}
