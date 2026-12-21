#!/usr/bin/env bash
# Acceptance row 1 on a machine with Docker: bring the stack up from nothing,
# wait for every health check, then bootstrap, create a repo, write, merge,
# restart humd and read the file back. Tears everything down at the end
# (KEEP=1 leaves it running).
#
# The teardown is `down -v`, so the script runs under its own compose project
# (HUM_SMOKE_PROJECT, default hum-smoke) and refuses to run as `hum`, the
# project a real deployment uses: it only ever deletes its own volumes. Its
# host ports default to 18080 and 18333 (HUM_SMOKE_PORT, HUM_SMOKE_S3_PORT)
# so it does not clash with a deployment on 8080 and 8333, whatever
# deploy/.env says. Still, do not run it on a production machine.
set -euo pipefail
cd "$(dirname "$0")/.."
project=${HUM_SMOKE_PROJECT:-hum-smoke}
if [[ "$project" == hum ]]; then
  echo "smoke: refusing to run as compose project 'hum': its teardown would delete that project's volumes" >&2
  exit 2
fi
# Exported variables win over deploy/.env.
export HUM_PORT=${HUM_SMOKE_PORT:-18080} HUM_S3_PORT=${HUM_SMOKE_S3_PORT:-18333}
export HUM_S3_PUBLIC_ENDPOINT=http://localhost:$HUM_S3_PORT
# -p wins over `name:` in the compose file and COMPOSE_PROJECT_NAME in .env.
dc() { docker compose -p "$project" -f deploy/docker-compose.yml "$@"; }
if [[ "${KEEP:-}" != 1 ]]; then
  trap 'dc logs --no-color --tail=50 humd || true; dc down -v' EXIT
fi

step() { printf '\n== %s\n' "$*"; }

step "up"
dc up -d --build --wait --wait-timeout 180

step "health"
curl -fsS http://localhost:$HUM_PORT/healthz; echo
curl -fsS http://localhost:$HUM_PORT/readyz; echo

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

step "git bridge: import a repo, export it back as a fast-forward"
# Inside the container: the image must have git, and the bridge must run.
dc exec -T humd sh -euc '
  w=/var/lib/hum/git/smoke; rm -rf "$w"; mkdir -p "$w"; cd "$w"
  export GIT_CONFIG_GLOBAL=/dev/null GIT_AUTHOR_NAME=s GIT_AUTHOR_EMAIL=s@example.com GIT_COMMITTER_NAME=s GIT_COMMITTER_EMAIL=s@example.com
  git init -q -b main src && echo one > src/a.txt && git -C src add -A && git -C src commit -qm one
  git clone -q --bare src out.git'
dc exec -T -e HUM_KEY="$key" humd humd repo create mirror
api() { # method path [json]
  dc exec -T humd wget -q -O - --header "Authorization: Bearer $key" --header "Content-Type: application/json" \
    --header "Idempotency-Key: smoke-$1-$2" ${3:+--post-data "$3"} "http://127.0.0.1:8080/api/v1$2"
}
wait_job() { # kind job_id
  for _ in $(seq 60); do
    st=$(api GET "/$1/$2" | sed -n 's/.*"state":"\([a-z]*\)".*/\1/p')
    [[ "$st" == succeeded ]] && return 0
    [[ "$st" == failed ]] && { api GET "/$1/$2"; echo; return 1; }
    sleep 1
  done
  echo "$1 $2 did not finish"; return 1
}
job=$(api POST /imports '{"repo":"mirror","remote_url":"/var/lib/hum/git/smoke/src"}' | sed -n 's/.*"job_id":"\([^"]*\)".*/\1/p')
wait_job imports "$job"
HUM_DRAFT=$(hum draft new "smoke edit" --paths /mirror/ | sed -n 's/.*"draft_id":"\([^"]*\)".*/\1/p')
printf 'two\n' | hum write /mirror/b.txt --from - >/dev/null
hum submit >/dev/null
job=$(api POST /exports '{"repo":"mirror","push":true,"remote":"/var/lib/hum/git/smoke/out.git"}' | sed -n 's/.*"job_id":"\([^"]*\)".*/\1/p')
wait_job exports "$job"
dc exec -T humd sh -euc '
  cd /var/lib/hum/git/smoke
  [ "$(git -C out.git rev-list --count main)" = 2 ] || { echo "export did not add one commit"; exit 1; }
  [ "$(git -C out.git rev-parse main~1)" = "$(git -C src rev-parse main)" ] || { echo "export is not a fast-forward of the imported head"; exit 1; }
  [ "$(git -C out.git show main:b.txt)" = two ] || { echo "exported b.txt is wrong"; exit 1; }'

step "ok"
