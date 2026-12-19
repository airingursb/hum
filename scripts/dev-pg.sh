#!/usr/bin/env bash
# dev-pg.sh starts or stops a throwaway local PostgreSQL for the store tests.
#
#   scripts/dev-pg.sh start   # initdb (first time) and start; prints the DSN
#   scripts/dev-pg.sh dsn     # print the DSN
#   scripts/dev-pg.sh stop    # stop the server
#   scripts/dev-pg.sh clean   # stop and delete the data directory
#
# Then: HUM_TEST_PG_DSN="$(scripts/dev-pg.sh dsn)" go test ./internal/store/...
#
# Settings (environment):
#   HUM_DEV_PG_DIR   data directory      (default /tmp/hum-dev-pg)
#   HUM_DEV_PG_PORT  TCP port            (default 55432)
#   PG_BIN           PostgreSQL bin dir  (default: first of
#                    /usr/lib/postgresql/16/bin or the directory of pg_ctl on PATH)
#
# The server trusts local connections, listens on 127.0.0.1 only and keeps no
# data you care about. initdb refuses to run as root, so as root the server
# runs as the "postgres" OS user.
set -euo pipefail

dir="${HUM_DEV_PG_DIR:-/tmp/hum-dev-pg}"
port="${HUM_DEV_PG_PORT:-55432}"
db="hum_test"

if [[ -z "${PG_BIN:-}" ]]; then
  if [[ -x /usr/lib/postgresql/16/bin/pg_ctl ]]; then
    PG_BIN=/usr/lib/postgresql/16/bin
  elif command -v pg_ctl >/dev/null 2>&1; then
    PG_BIN="$(dirname "$(command -v pg_ctl)")"
  else
    echo "dev-pg: pg_ctl not found; set PG_BIN" >&2
    exit 1
  fi
fi

as_owner() {
  if [[ "$(id -u)" == 0 ]]; then
    runuser -u postgres -- "$@"
  else
    "$@"
  fi
}

dsn() { echo "postgres://postgres@127.0.0.1:${port}/${db}?sslmode=disable"; }

start() {
  if [[ ! -s "$dir/PG_VERSION" ]]; then
    mkdir -p "$dir"
    if [[ "$(id -u)" == 0 ]]; then chown postgres "$dir"; fi
    as_owner "$PG_BIN/initdb" -D "$dir" -U postgres -A trust -E UTF8 --locale=C >/dev/null
  fi
  if ! as_owner "$PG_BIN/pg_ctl" -D "$dir" status >/dev/null 2>&1; then
    as_owner "$PG_BIN/pg_ctl" -D "$dir" -l "$dir/server.log" -w \
      -o "-p $port -k $dir -c listen_addresses=127.0.0.1 -c fsync=off" start >/dev/null
  fi
  if ! psql -h 127.0.0.1 -p "$port" -U postgres -Atc "SELECT 1 FROM pg_database WHERE datname = '$db'" postgres | grep -q 1; then
    psql -h 127.0.0.1 -p "$port" -U postgres -qc "CREATE DATABASE $db" postgres
  fi
  dsn
}

case "${1:-start}" in
  start) start ;;
  dsn) dsn ;;
  stop) as_owner "$PG_BIN/pg_ctl" -D "$dir" -m fast stop ;;
  clean)
    as_owner "$PG_BIN/pg_ctl" -D "$dir" -m fast stop >/dev/null 2>&1 || true
    rm -rf "$dir"
    ;;
  *) echo "usage: $0 start|dsn|stop|clean" >&2; exit 2 ;;
esac
