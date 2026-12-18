// Command hum is the hum CLI (design section 10). For now it only has the
// "hum mcp" spike: "hum mcp --fake" serves the MCP tools over stdio on an
// in-memory backend, so it can be mounted in Claude Code before humd exists.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"

	"github.com/airingursb/hum/internal/mcpserver"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func main() {
	if len(os.Args) < 2 || os.Args[1] != "mcp" {
		fmt.Fprintln(os.Stderr, "usage: hum mcp --fake")
		os.Exit(2)
	}
	fs := flag.NewFlagSet("mcp", flag.ExitOnError)
	fake := fs.Bool("fake", false, "serve an in-memory backend instead of humd")
	_ = fs.Parse(os.Args[2:])
	if !*fake {
		fmt.Fprintln(os.Stderr, "hum mcp: the humd backend is not wired yet; run with --fake")
		os.Exit(2)
	}

	backend := mcpserver.NewFake(map[string]string{
		"/hum/README.md": "# hum\n\nfake backend for the hum mcp spike\n",
	})
	if err := mcpserver.New(backend, nil).Run(context.Background(), &mcp.StdioTransport{}); err != nil {
		fmt.Fprintln(os.Stderr, "hum mcp:", err)
		os.Exit(1)
	}
}
