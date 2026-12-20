# hum

**hum = Hosted Unified Mainline**. A versioned file store for agents, for both code and docs.

> **The source of this repo is hum itself** (since 2026-12-19): changes are made as drafts in hum and merged there. `main` on GitHub is a copy exported from hum, so do not push to it directly or merge PRs here. See step 5 of [docs/selfhost.md](./docs/selfhost.md) for how to contribute.

- Content is stored once, on the server. No full-repo clone; read by path and version.
- People and many agents write at the same time: each opens a "draft", and a merge does a single compare-and-swap on mainline, with no repo-wide lock. Conflicts come back as structured results that agents can handle on their own.
- Every merge gets a contiguous seq. Who changed what, which agent, and why are all recorded, and the ops log is hash-chained.
- Imports from and exports to git, so you can go back to git at any time.

Server `humd`, CLI `hum` (with built-in `hum mcp`, for agents to use as an MCP tool), written in Go. Data lives in PostgreSQL and S3-compatible object storage.

**Status**: v0.1 in development. The repo currently has only the API definition, schema, error codes and core layer interfaces, with no implementation yet. See design section 19 for v0.1 scope and the 20 acceptance items, and [docs/acceptance.md](./docs/acceptance.md) for which APIs and tables each item maps to.

## Layout

Entries marked ✓ exist already; the rest are to be built for v0.1.

```
hum/
├── api/openapi.yaml        ✓ API definition (OpenAPI 3.1); change it before the code
├── migrations/             ✓ Schema (goose format, PostgreSQL 15+)
├── cmd/
│   ├── humd/               ✓ Server entry: read config, migrate, issue the first key, create repos, serve
│   └── hum/                  CLI, including hum mcp
├── internal/
│   ├── core/               ✓ Core layer interfaces and types: reads, drafts, merges, keys, audit, retention, events
│   ├── apierr/             ✓ Error code constants and mapping table
│   ├── merge/              ✓ Per-path merge modes: three-way, append-only, etc.
│   ├── api/                  HTTP API, idempotency
│   ├── auth/                 Access keys
│   ├── events/               Outbox events, webhooks
│   ├── store/                PostgreSQL, object storage; implements core.Service
│   ├── gitbridge/            git import and export
│   ├── audit/                Ops log hash chain
│   └── testserver/         ✓ In-process test server wiring the layers together (not humd)
├── deploy/                 ✓ docker compose: humd + PostgreSQL + SeaweedFS (S3-compatible)
├── testdata/golden/        ✓ Three-way merge golden cases (original license notice kept)
├── tests/e2e/              ✓ Acceptance items 1-17 in one command (see tests/e2e/README.md)
├── tools/genrepo/          ✓ Data generator and load test scripts: acceptance items 19, 20 (large flat directories, many concurrent writers)
├── scripts/                ✓ hum-write-changed.sh: write changed files from a git clone into a draft (#58)
└── docs/
    ├── design/               Design doc, one file per section
    ├── DECISIONS.md        ✓ Decided and open trade-offs
    ├── errors.md           ✓ Full error code table
    └── acceptance.md       ✓ Which APIs and tables each v0.1 acceptance item maps to
```

Files in `internal/core`:

| File | Content |
|---|---|
| `core.go` | `Service` top-level interface, hashes, op and identity types, `Caller`, idempotency, pagination, starting-value constants |
| `read.go` | Reads: resolve version names, read files, list directories, history, diffs, active-change hints, retention queries |
| `draft.go` | Drafts: open, write, change declared scope, sync base, resolve conflicts, abandon, restore |
| `merge.go` | Merge (new seq, unchanged content, or structured conflict), single-file three-way merge |
| `errors.go` | `core.Error` and the details types for each error code |
| `keys.go` | Access keys: authenticate, issue, look up, revoke; `humd bootstrap` issues the first one |
| `admin.go` | Create repos, ops log and hash chain verification, low-level writes for git import and export |
| `retention.go` | Retention ("keep only the last few versions") config and types |
| `events.go` | Event types and formats |
| `deps.go` | External parts the core layer depends on: object storage, ID generation, event notification |

## Build and check

```sh
go build ./...
go vet ./...
gofmt -l .                                   # should print nothing

npx @redocly/cli lint api/openapi.yaml       # validate the API definition
npx @redocly/cli preview-docs api/openapi.yaml

# Storage layer tests need a real PostgreSQL: start a temporary database and pass its DSN to the tests; without HUM_TEST_PG_DSN these tests are skipped
HUM_TEST_PG_DSN="$(scripts/dev-pg.sh start)" go test ./...
scripts/dev-pg.sh clean                      # stop it and delete the data directory when done

tests/e2e/run.sh                             # acceptance items 1-17: starts its own temporary database, prints ✓, ✗ or the skip reason for each

goose -dir migrations postgres "$HUM_PG_DSN" up     # create tables (humd can also run internal/store.Migrate itself at startup)
goose -dir migrations postgres "$HUM_PG_DSN" down   # drop everything, development only
```

After migration there are three rows of initial data: mainline `main` (seq 0), the root directory `/`, and the ops log chain head. Issue the first key with `humd bootstrap`.

## Run locally

All config is through environment variables; the full list is at the top of `cmd/humd/config.go`. Pick one object storage: `HUM_S3_*` (S3-compatible), or `HUM_FS_DIR` (a local directory, development only).

```sh
export HUM_PG_DSN="postgres://hum@localhost:5432/hum?sslmode=disable"
export HUM_FS_DIR=./data/objects
export HUM_MASTER_KEY="$(openssl rand -hex 32)"   # encrypts webhook secrets; without it no webhooks are sent

go build -o bin/ ./cmd/humd ./cmd/hum
bin/humd migrate                                  # serve also migrates first by default; HUM_MIGRATE=off turns that off
bin/humd bootstrap --principal user:me --author-name Me --author-email me@example.com
export HUM_KEY=<key printed by the previous step>
bin/humd repo create demo                         # the API has no POST /repos yet, use this for now
bin/humd serve                                    # listens on :8080 by default; /healthz checks the process, /readyz checks the database and object storage

export HUM_SERVER=http://127.0.0.1:8080
export HUM_DRAFT=$(bin/hum draft new "first" --paths /demo/ | jq -r .draft_id)
echo hello | bin/hum write /demo/hello.txt --from -
bin/hum submit
```

## Data generation and load tests: tools/genrepo

For acceptance items 19 and 20. Connects to a running `humd` and goes through the HTTP API the whole way. Create the repo first with `humd repo create`, and use an admin key. Scale numbers are all passed on the command line; the repo keeps only small defaults.

```sh
export HUM_SERVER=http://127.0.0.1:8080 HUM_KEY_FILE=./admin.key

# Item 19: put 300 subdirectories in one directory, measure "write one file and merge" and "list the first page of this directory" 300 times each,
# then grow to 3000 subdirectories and measure again, and compare the two p99s (passes by default if within 1.5x)
go run ./tools/genrepo flat --repo demo --small 300 --large 3000 --samples 300

# Item 20 (acceptance uses this one, do not shorten it): several kinds of writers write for 30 minutes, then everything is checked.
# --pg-dsn must point at the same humd's database; without it 20.a.server and 20.f.server cannot run, and the report is FAIL
go run ./tools/genrepo soak --repo demo --duration 30m --pg-dsn "$HUM_PG_DSN"

# Just trying out the mechanics: run for 30 seconds; 20.duration will be SKIPPED, so --allow-skip is needed to exit 0, and the result does not count as passing item 20
go run ./tools/genrepo soak --repo demo --duration 30s --pg-dsn "$HUM_PG_DSN" --allow-skip
```

- Both commands print a short Markdown summary and write full results as JSON (`--out`, temporary directory by default); `soak` also logs the result of each write, one per line, to `.outcomes.jsonl`. They exit 0 only if all checks pass.
- `soak`'s writers: frequent rewrites of small JSON files configured to "keep only the last few versions", appending lines to the end of "append-only" files, occasional whole-document edits, a few deliberate conflicts, and writing back content identical to the current content. See `genrepo soak -h` for counts and rates. It rewrites `.hum/merge.yaml` in the repo, so use a dedicated test repo.
- Some checks need APIs that do not exist yet (`POST /audit:verify`, `GET /drafts?state=`, `GET /changesets/{seq}`): the API is tried first, and if it is missing, `--pg-dsn` is used to query the database directly (read-only). Checks with neither are marked SKIPPED with a reason.
- If any check is SKIPPED, the whole report is FAIL and exits 1, and the first line of the summary lists what was skipped. For your own trial runs where you only want to see the mechanics, add `--allow-skip` to let it pass; the first line then says "not a full acceptance run". Do not use this flag for acceptance.

## Contributing

Read [AGENTS.md](./AGENTS.md) first: change rules, commit message format (Conventional Commits), and what must never go into the repo.

## License

Not decided yet; leaning toward Apache-2.0.
