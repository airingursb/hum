# hum web UI

The browser UI for humd. It is a single-page app (Vite, React 18, TypeScript)
that talks only to humd's public `/api/v1`, the same API the CLI uses. The
build is embedded into humd by `internal/webui` and served from `/`.

## Pages

- **Sign in** (`/signin`): paste a person key. It is checked with
  `GET /api/v1/whoami` and kept only in `sessionStorage` for this tab.
- **Activity** (`/`): recent merges into `main` that touch the selected repo,
  your open drafts, active-change hints and the lines.
- **Tree** (`/tree/<repo>/<path>?v=main@123`): browse a directory or read a
  file at any version, with the path's history.
- **Drafts** (`/drafts`): drafts by state, owner and repo.
- **Draft** (`/drafts/<id>`): the diff, conflicts with base / target / draft
  side by side, resolve, merge, abandon and restore.

## Develop

You need Node 20 or newer and a running humd (see `docs/selfhost.md`).

```sh
npm --prefix web ci
npm --prefix web run dev       # http://localhost:5173
```

The dev server proxies `/api`, `/healthz` and `/readyz` to
`http://127.0.0.1:8080`. Point it at another humd with
`HUM_DEV_SERVER=http://host:port npm --prefix web run dev`.

Sign in with a person key, for example one made with
`hum key create --kind person --paths /demo/ --out me.key`. Do not use an
admin key in a shared browser.

## Build

```sh
npm --prefix web ci
npm --prefix web run build     # writes internal/webui/dist
go build ./cmd/humd            # embeds it
```

`build` deletes the previous `index.html` and `assets/` from
`internal/webui/dist` (keeping the tracked `.keep`), type-checks and runs
`vite build`. The output is not committed. A humd built without it serves a
short page that says how to build the UI.

## Check

```sh
npm --prefix web run typecheck
npm --prefix web run lint
npm --prefix web test          # vitest: version names, diff parsing, sha256
```

## Rules the code keeps

- humd serves the UI with a strict Content-Security-Policy: no inline
  scripts, no `eval`, no third-party scripts, fonts or styles. Everything is
  bundled; fonts come from the system.
- The key is sent only as `Authorization: Bearer …`. It is never logged,
  never put in a URL and never stored outside `sessionStorage`. A 401
  clears it and returns to sign-in.
- Every write sends an `Idempotency-Key`. One user action keeps the same key
  across retries of the same request, so a retry replays instead of applying
  twice.
- Field names follow `api/openapi.yaml`; unknown fields and enum values are
  tolerated.
- Buttons for operations the key does not hold (from `whoami.ops`) are
  disabled; humd still makes the final decision.
