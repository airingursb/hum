#!/usr/bin/env bash
# Acceptance row 1 on a machine with Docker: bring the stack up from nothing,
# wait for every health check, then bootstrap, create a repo, write, merge,
# restart humd and read the file back. Tears everything down at the end
# (KEEP=1 leaves it running).
set -euo pipefail
cd "$(dirname "$0")/.."
dc() { docker compose -f deploy/docker-compose.yml "$@"; }
if [[ "${KEEP:-}" != 1 ]]; then
  trap 'dc logs --no-color --tail=50 humd || true; dc down -v' EXIT
fi

step() { printf '\n== %s\n' "$*"; }

step "up"
dc up -d --build --wait --wait-timeout 180

step "health"
curl -fsS http://localhost:${HUM_PORT:-8080}/healthz; echo
curl -fsS http://localhost:${HUM_PORT:-8080}/readyz; echo

step "bootstrap"
out=$(dc exec -T humd humd bootstrap --principal user:smoke --author-name Smoke --author-email smoke@example.com)
key=$(printf '%s\n' "$out" | sed -n 3p | tr -d ' ')
[[ -n "$key" ]] || { echo "no key in bootstrap output"; exit 1; }

hum() { dc exec -T -e HUM_KEY="$key" -e HUM_SERVER=http://127.0.0.1:8080 ${HUM_DRAFT:+-e HUM_DRAFT="$HUM_DRAFT"} humd hum "$@"; }

step "repo, draft, write, merge"
dc exec -T -e HUM_KEY="$key" humd humd repo create demo
HUM_DRAFT=$(hum draft new "smoke" --paths /demo/ | sed -n 's/.*"draft_id":"\([^"]*\)".*/\1/p')
[[ -n "$HUM_DRAFT" ]] || { echo "no draft id"; exit 1; }
printf 'hello from compose\n' | hum write /demo/hello.txt --from - >/dev/null
hum submit | grep -q '"seq":1' || { echo "merge did not make main@1"; exit 1; }

step "restart humd, read back"
dc restart humd
dc up -d --wait --wait-timeout 60 humd
hum cat /demo/hello.txt | grep -q 'hello from compose' || { echo "file not read back after restart"; exit 1; }

step "ok"
