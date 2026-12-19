#!/usr/bin/env bash
# run.sh runs acceptance rows 1-17 of design 19.7 end to end and prints one
# line per row: ✓, ✗ with the reason, or skip with what is missing.
#
#   tests/e2e/run.sh                 # throwaway PG on 55441, in-process humd
#   tests/e2e/run.sh -run 'Row0[5-7]' # extra args go to go test
#
# Server, first match wins:
#   HUM_E2E_URL + HUM_E2E_ADMIN_KEY  an external humd (HUM_E2E_PG_DSN for row 17)
#   HUM_TEST_PG_DSN                  in-process humd on a fresh database there
#   neither                          start scripts/dev-pg.sh on HUM_DEV_PG_PORT
#                                    (default 55441) in HUM_DEV_PG_DIR (default
#                                    /tmp/hum-e2e-pg), stopped again at the end
#                                    unless HUM_E2E_KEEP_PG=1
#
# Exit status is go test's: non-zero when a row fails.
set -uo pipefail

here="$(cd "$(dirname "$0")" && pwd)"
root="$(cd "$here/../.." && pwd)"

if [[ -z "${HUM_E2E_URL:-}" && -z "${HUM_TEST_PG_DSN:-}" ]]; then
  export HUM_DEV_PG_PORT="${HUM_DEV_PG_PORT:-55441}"
  export HUM_DEV_PG_DIR="${HUM_DEV_PG_DIR:-/tmp/hum-e2e-pg}"
  if ! HUM_TEST_PG_DSN="$("$root/scripts/dev-pg.sh" start)"; then
    echo "run.sh: could not start PostgreSQL with scripts/dev-pg.sh" >&2
    exit 1
  fi
  export HUM_TEST_PG_DSN
  if [[ -z "${HUM_E2E_KEEP_PG:-}" ]]; then
    trap '"$root/scripts/dev-pg.sh" stop >/dev/null 2>&1 || true' EXIT
  fi
fi

out="$(mktemp -d "${TMPDIR:-/tmp}/hum-e2e-run.XXXXXX")"
export HUM_E2E_REPORT="$out/report.txt"
(cd "$root" && go test -count=1 -v -timeout 15m ./tests/e2e/ "$@") >"$out/test.log" 2>&1
code=$?

if [[ -s "$HUM_E2E_REPORT" ]]; then
  cat "$HUM_E2E_REPORT"
else
  echo "run.sh: no report was written; last lines of the log:"
  tail -n 40 "$out/test.log"
fi
echo
echo "full log: $out/test.log"
exit "$code"
