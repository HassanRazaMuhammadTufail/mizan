#!/usr/bin/env bash
# Loads the ledger schema into a throwaway PostgreSQL 17 container and runs
# the rule tests. Exits non-zero if any check fails.
set -euo pipefail
C=mizan-schema-tests
DIR=$(cd "$(dirname "$0")" && pwd)
docker rm -f "$C" >/dev/null 2>&1 || true
docker run -d --name "$C" -e POSTGRES_PASSWORD=test postgres:17 >/dev/null
trap 'docker rm -f "$C" >/dev/null 2>&1 || true' EXIT
# The image runs a temporary server while initialising, then restarts.
until docker logs "$C" 2>&1 | grep -q 'init process complete'; do sleep 1; done
until docker exec "$C" pg_isready -U postgres -q; do sleep 1; done
sleep 1
docker exec "$C" postgres --version
docker exec -i "$C" psql -U postgres -v ON_ERROR_STOP=1 -q < "$DIR/ledger-schema.sql" >/dev/null
docker exec -i "$C" psql -U postgres -v ON_ERROR_STOP=1 < "$DIR/ledger-schema-tests.sql" | grep -E '^(PASS|FAIL)|checks,'
