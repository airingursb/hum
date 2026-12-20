# tests/e2e: v0.1 acceptance items 1-17

Items 1-17 from design section 19.7, one Go test per item (`TestRow01Deploy` … `TestRow17AuditTamper`), run with one command. Each item prints a check mark, the failure reason, or the skip reason. See [docs/acceptance.md](../../docs/acceptance.md) for the APIs and tables each item uses. Item 18 (self-hosting) is checked by people; items 19 and 20 (load tests) have their own commands (issue #32).

## How to run

```sh
tests/e2e/run.sh                    # start a temporary PG on port 55441, start humd in-process, stop PG when done
tests/e2e/run.sh -run 'Row0[5-7]'   # extra arguments are passed to go test as is
tests/e2e/run.sh -race              # enable the race detector for the in-process server
```

Output looks like this (one line per item; the line below is the reason or what was verified; `note:` is a finding that does not affect the verdict):

```
 5  ✓     write and merge: draft, write, submit, main +1
          hum draft new, write, submit: main 2 -> 3, file readable, draft merged
13  skip  deterministic export; retention paths skipped
          partial: two exports ... give the same 3 commit ids; missing: ... RecordExport is a stub ...
```

The final `worked around in setup` section lists gaps that were bypassed in-process so the items could run (e.g. there is no `POST /repos` yet). The location of the full log is printed on the last line. The exit code is non-zero if any item fails.

## Which server it runs against

| What is set | Server |
|---|---|
| `HUM_E2E_URL` + `HUM_E2E_ADMIN_KEY` | An already running humd (a real deployment). Item 17 modifies the database, so also set `HUM_E2E_PG_DSN` (the database that humd uses) |
| `HUM_TEST_PG_DSN` | Creates a new database `hum_e2e_<random>` on this PG, starts humd in-process (`internal/testserver`), drops the database when done |
| Neither | `run.sh` starts a temporary PG with `scripts/dev-pg.sh`: port `HUM_DEV_PG_PORT` (default 55441), directory `HUM_DEV_PG_DIR` (default `/tmp/hum-e2e-pg`), stopped when done; set `HUM_E2E_KEEP_PG=1` to keep it running |

Other variables: `HUM_BIN` uses an existing `hum` binary (by default `./cmd/hum` is built fresh); `HUM_E2E_IMPORT_REPO` gives item 3 a different local git repo as the import source (needs full history, e.g. a clone of hum itself; by default a small repo is created in a temp directory); `HUM_E2E_IMPORT_BRANCH` picks which branch of the item 3 import source to import (if unset, the source repo's default branch; a source repo with a detached HEAD, such as a CI checkout, has no default branch and needs this set); `HUM_E2E_SERVER_LOG=1` prints the in-process server's logs to stderr; `HUM_E2E_REPORT` is the file the results table is written to (`run.sh` sets it itself).

Running `go test ./tests/e2e/` directly also works: with none of the variables above set, every item is skipped, with no database connection and no `hum` build.

## How to read the three results

- **✓**: verified per the "how to verify" column of 19.7, using the entry points users use (`hum` commands, `hum mcp`, HTTP API).
- **✗**: something is wrong; the reason is on the next line.
- **skip**: something is missing, so the item cannot be fully verified. Lines starting with `partial:` mean the behavior was verified (listed before `missing:`), but the user entry point does not exist yet (listed after `missing:`, naming the PR or issue). In that case the test calls the core or storage layer in-process to verify the behavior, so a broken core layer still reports ✗. Once the entry point exists, the test notices the route is there and prompts you to switch the item to go through the route.

## The in-process server

`internal/testserver` wires the existing packages together the way humd does: `store.Open` + `store.Migrate` (new database) → `store.FSStore` (temp directory, serves signed downloads under `/_objects/`) → `store.ULIDs` → `merge.Merger` → `events.Dispatcher` (woken by the core layer after commit, and by `store.Listener` listening on `hum_events`; filters by the subscribing key's paths before pushing, `store.KeyAccess`) → `store.EventsAPI` (`GET /events`, `/webhooks`) → `gitbridge.Runner` plus `store.JobStore` (`/imports`, `/exports`, jobs stored in `bridge_jobs`) → `pgcore.Service` → `api.Server` mounted on an `httptest.Server`, with the first admin key issued by `Bootstrap`. It is not `cmd/humd` (issue #23). Three things are only fit for tests: webhook signing secrets are stored in plain text (`store.PlainSecrets`; humd uses a secret box keyed by `HUM_MASTER_KEY`); webhook URLs may be http; each run uses a new database, dropped on close.

Import and export for items 3 and 13 run on the server (`POST /imports`, `POST /exports`), and the source repo and the bare repo used for export are both in local temp directories. So when running against an external humd, that humd must be able to read and write those directories on this machine. When items 3, 13 and 16 have no matching `hum` command, they record a `note:` and call the API directly.

## Caveats

- Item 17 edits one ops log entry by hand and does not change it back (the original value is gone). After running against an external humd, `hum audit verify` on that database will keep reporting this entry, so only run it against a test database.
- Item 14 is a pure function test, running the 90 golden answers in `internal/merge` from this code, independent of the server.
- Item 15 has no Claude Code; it uses the official MCP Go SDK client to talk to `hum mcp` over stdio, the same path Claude Code takes when it mounts `hum mcp`.
- Item 13 pushes to a local bare repo, not GitHub (pushing to GitHub needs credentials configured at deployment, D22).
