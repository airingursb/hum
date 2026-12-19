package mcpserver

import (
	"github.com/airingursb/hum/internal/client"
	"github.com/airingursb/hum/internal/client/clienttest"
)

// Fake is the Backend of "hum mcp --fake" and of quick tests: the HTTP
// backend talking to clienttest's in-memory humd on a loopback port. It is
// not the merge engine (see clienttest), but every tool works against it.
type Fake struct {
	*HTTP
	Server *clienttest.Server
}

// NewFake starts an in-memory humd whose main holds files (path -> content).
// Paths must be under /hum/, the only repo the fake key may write. Close it
// when done.
func NewFake(files map[string]string) *Fake {
	srv := clienttest.New(files)
	return &Fake{HTTP: NewHTTP(client.New(srv.URL, clienttest.Key)), Server: srv}
}

// Main returns the content of path on main.
func (f *Fake) Main(path string) (string, bool) { return f.Server.MainFile(path) }

// Close stops the in-memory humd.
func (f *Fake) Close() { f.Server.Close() }
