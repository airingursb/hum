// Package gitbridge moves history between hum and git (design section 12):
// importing a git repository's first-parent history into legacy/<repo>
// (12.2) and exporting main as deterministic git commits (12.4, 12.11).
//
// It talks to core only in-process, through the Core interface (a subset of
// core.Service: core.Bridge plus a few Reader and Repos calls). It never
// touches PostgreSQL or object storage itself, except that Bundle (bundle.go,
// the cold backup of 16.3) uploads its file through the BundleObjects the
// caller passes in.
//
// Git objects (blob, tree, commit) are encoded and hashed in pure Go
// (object.go, tree.go), so export does not depend on a local clone and the
// same history always yields the same commit ids. Talking to remotes (fetch
// for import, push for export) and reading the source repository during import
// go through the git binary (git.go): `git fetch`, `git rev-list`,
// `git cat-file --batch`, `git ls-remote`, `git push --force-with-lease`.
// Credentials come only from deployment config (Config.Credentials, DECISIONS
// D22), never from the API.
//
// Jobs (jobs.go) wrap Import and Export as background work behind
// POST /imports and POST /exports, with progress in bridge_jobs.
package gitbridge
