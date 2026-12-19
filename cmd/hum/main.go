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
)

func main() {
	a := &app{stdin: os.Stdin, stdout: os.Stdout, stderr: os.Stderr, getenv: os.Getenv}
	os.Exit(a.run(context.Background(), os.Args[1:]))
}
