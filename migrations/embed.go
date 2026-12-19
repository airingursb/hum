// Package migrations embeds hum's goose migration files so humd and tests can
// run them without the source tree (internal/store.Migrate).
package migrations

import "embed"

// FS holds every *.sql migration in this directory, in goose format.
//
//go:embed *.sql
var FS embed.FS
