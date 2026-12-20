# Run hum on one machine with docker compose

Three containers:

| Container | What it is | Where data lives |
|---|---|---|
| `humd` | The hum server (the image also includes the `hum` CLI) | Stores no data |
| `postgres` | PostgreSQL 16, holds metadata: versions, drafts, keys, ops log | Volume `pgdata` |
| `s3` | SeaweedFS, S3-compatible object storage, holds file content | Volume `s3data` |

Why not MinIO: the MinIO community edition has been archived and no longer ships images (see D39 in `docs/DECISIONS.md`). humd only uses the standard S3 API; to switch to another object store, change `humd`'s `HUM_S3_*` variables and drop the `s3` container.

## Start it

From the repo root:

```sh
cp deploy/.env.example deploy/.env      # change the passwords inside; for a local trial you can skip this and use all defaults
docker compose -f deploy/docker-compose.yml up -d --build --wait
curl http://localhost:8080/readyz       # {"status":"ok",...,"pg":"ok","object_store":"ok"}
```

`--wait` returns only after all three containers pass their health checks. humd creates its tables and its object storage bucket by itself at startup.

## First key and first repo

```sh
dc() { docker compose -f deploy/docker-compose.yml "$@"; }
dc exec humd humd bootstrap --principal user:me --author-name "Me" --author-email me@example.com
# the printed key is shown only this once, save it
export HUM_KEY=<the key above>
dc exec -e HUM_KEY humd humd repo create demo
```

Then use the `hum` CLI locally (`go build -o bin/ ./cmd/hum`) against `http://localhost:8080`:

```sh
export HUM_SERVER=http://localhost:8080
export HUM_DRAFT=$(hum draft new "first" --paths /demo/ | jq -r .draft_id)
echo hello | hum write /demo/hello.txt --from -
hum submit
hum cat /demo/hello.txt
```

## Settings

All in `deploy/.env` (compose reads it automatically); anything not set uses the development default:

| Variable | Default | Description |
|---|---|---|
| `HUM_PG_PASSWORD` | `hum-dev-password` | PostgreSQL password |
| `HUM_S3_ACCESS_KEY` / `HUM_S3_SECRET_KEY` | `hum` / `hum-dev-secret` | Object storage access keys, shared by both containers |
| `HUM_MASTER_KEY` | empty | 32 bytes (`openssl rand -hex 32`). Encrypts webhook secrets; if empty, no webhooks are sent |
| `HUM_WEBHOOK_ALLOW_HTTP` | empty | When `true`, webhook URLs may be `http://` (local trials); by default only `https://` is accepted |
| `HUM_WEBHOOK_ALLOW_INTERNAL` | empty | When `true`, webhooks may go to internal addresses such as localhost, private networks and cloud metadata; rejected by default. Configured separately from the previous one: trying http locally does not mean opening up the internal network |
| `HUM_PUBLIC_URL` | `http://localhost:8080` | How humd is reached from outside |
| `HUM_S3_PUBLIC_ENDPOINT` | `http://localhost:8333` | Download links for large files point here; clients must be able to reach it |
| `HUM_PORT` / `HUM_S3_PORT` | `8080` / `8333` | Ports mapped on the host |
| `HUM_GIT_COMMITTER_NAME` / `HUM_GIT_COMMITTER_EMAIL` | `hum` / `hum@localhost` | Committer used for commits exported to git |
| `HUM_GIT_HOST` / `HUM_GIT_USERNAME` / `HUM_GIT_PASSWORD_FILE_HOST` | empty | https credentials for pushing exports to GitHub, sent only to the single host `HUM_GIT_HOST`. Put the token in its own file (readable by uid 65532) and set `HUM_GIT_PASSWORD_FILE_HOST` to its path; compose mounts it as a secret file, not a container environment variable. A fine-grained token with only the mirror repo selected and Contents read/write is recommended. Not needed for importing from a public repo or a directory on the server |

For all humd settings, see the top of `cmd/humd/config.go`.

## Self-check

`deploy/smoke.sh` starts the whole stack from scratch, issues a key, creates a repo, writes, merges, restarts humd and reads back; then it creates a small git repo in the container, imports it into hum, changes one thing, exports back, and verifies the export is a fast-forward on top of the original history; finally it deletes everything (`KEEP=1` keeps it).

**Do not run it on a production machine.** It ends with `docker compose down -v`, which deletes volumes. For that reason the script uses a separate compose project `hum-smoke` (changeable with `HUM_SMOKE_PROJECT`; setting it to `hum`, the production project name, is refused outright) and deletes only the volumes it created. Ports default to `18080` and `18333` (`HUM_SMOKE_PORT`, `HUM_SMOKE_S3_PORT`) and ignore `HUM_PORT` and `HUM_S3_PORT` in `deploy/.env`, so it does not fight a production deployment for ports. But it still reads the other settings in `deploy/.env` and starts containers in the same Docker, so run it only on dev machines and in CI.

The GitHub Actions `compose smoke` job runs it whenever related code changes.

## Backup

Only two volumes need backing up: `pgdata` and `s3data`. humd itself stores nothing; delete and recreate it freely.
