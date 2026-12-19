// Command hum is the hum CLI (design section 10). It talks only to humd's
// HTTP API (section 9) through internal/client.
//
// Output follows 9.10: by default stdout gets one JSON object, the API
// response body with "ok": true, or the 9.7 error object with "ok": false;
// -H prints text for people instead. hum never prompts. The exit code is
// apierr's mapping of the error code.
package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"
)

func main() {
	// Ctrl-C or SIGTERM ends a long wait (hum events --follow, --wait)
	// cleanly instead of killing the process mid-line.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	a := &app{stdin: os.Stdin, stdout: os.Stdout, stderr: os.Stderr, getenv: os.Getenv}
	code := a.run(ctx, os.Args[1:])
	stop()
	os.Exit(code)
}
