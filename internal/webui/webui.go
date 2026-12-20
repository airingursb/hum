// Package webui serves the browser UI (web/, built by Vite into dist/) from
// humd's root path. The UI calls the same /api/v1 as every other client; it
// has no private endpoints (design 9).
//
// dist/ is not committed: build it with `npm --prefix web ci && npm --prefix
// web run build`. Without a build, humd serves a short page that says so,
// so `go build ./...` never needs Node.
package webui

import (
	"embed"
	"io/fs"
	"net/http"
	"path"
	"strings"
)

//go:embed all:dist
var dist embed.FS

// csp keeps the UI to its own origin: scripts, styles, API calls and images
// come from humd only, and no other site may frame it.
const csp = "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; " +
	"img-src 'self' data:; connect-src 'self'; font-src 'self'; object-src 'none'; " +
	"base-uri 'none'; form-action 'self'; frame-ancestors 'none'"

// Handler serves the built UI. Files that exist in the build are served as
// they are, and anything under /assets/ is 404 when missing; every other path
// is a client-side route (which may end in a file name like a.md) and gets
// index.html.
func Handler() http.Handler {
	sub, err := fs.Sub(dist, "dist")
	if err != nil {
		panic(err) // dist is embedded at build time; Sub cannot fail on it
	}
	return newHandler(sub)
}

func newHandler(sub fs.FS) http.Handler {
	built := true
	if _, err := fs.Stat(sub, "index.html"); err != nil {
		built = false
	}
	files := http.FileServerFS(sub)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", csp)
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			h.Set("Allow", "GET, HEAD")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if !built {
			h.Set("Content-Type", "text/html; charset=utf-8")
			h.Set("Cache-Control", "no-store")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(notBuilt))
			return
		}
		p := path.Clean("/" + r.URL.Path)
		if strings.HasPrefix(p, "/assets/") {
			// Vite puts a content hash in every asset name.
			h.Set("Cache-Control", "public, max-age=31536000, immutable")
		}
		if strings.HasPrefix(p, "/assets/") || isFile(sub, p) {
			files.ServeHTTP(w, r)
			return
		}
		h.Set("Cache-Control", "no-cache")
		http.ServeFileFS(w, r, sub, "index.html")
	})
}

const notBuilt = `<!doctype html><meta charset="utf-8"><title>hum</title>
<p>This humd was built without the web UI. Build it with
<code>npm --prefix web ci &amp;&amp; npm --prefix web run build</code>, then rebuild humd.
The API is at <code>/api/v1</code>.</p>
`

func isFile(fsys fs.FS, p string) bool {
	name := strings.TrimPrefix(p, "/")
	if name == "" || name == "index.html" {
		return false
	}
	st, err := fs.Stat(fsys, name)
	return err == nil && !st.IsDir()
}
