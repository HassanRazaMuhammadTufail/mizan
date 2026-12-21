#!/usr/bin/env bash
# Builds the ledger database in a throwaway PostgreSQL 17 container the way
# every environment does (bootstrap as superuser, then the goose migrations
# as mizan_ledger_owner, up, down and up again) and runs the rule tests. Exits non-zero if any
# check fails. Goose runs with `go run` in a pinned golang container.
set -euo pipefail
C=mizan-schema-tests
DIR=$(cd "$(dirname "$0")" && pwd)
ROOT=$(cd "$DIR/../.." && pwd)
PG_IMAGE=${PG_IMAGE:-postgres:17.12@sha256:1b1eb5b6a5814539681da4115da7c68dba070af277f94e0a771b05d3b2ff4b3a}
GO_IMAGE=${GO_IMAGE:-golang:1.27.5@sha256:3e9fdd830830e9c6005d172aefd8a14aa1fd193c9975c6cb244b7810173f6d1a}
GOOSE_PKG=github.com/pressly/goose/v3/cmd/goose@v3.30.2
GOOSE_TAGS='no_clickhouse no_libsql no_mssql no_mysql no_sqlite3 no_vertica no_ydb'

# goose inside the database container's network, as the migration login.
goose() {
  docker run --rm --network "container:$C" -v "$ROOT/migrations:/migrations:ro" \
    -v mizan-gomod:/go/pkg/mod -v mizan-gocache:/root/.cache/go-build "$GO_IMAGE" \
    go run -tags "$GOOSE_TAGS" "$GOOSE_PKG" -dir /migrations/ledger postgres \
    "host=localhost dbname=ledger user=mizan_ledger_migrate sslmode=disable" "$@" 2>&1 \
    | grep -v '^go: downloading' || return "${PIPESTATUS[0]}"
}

docker rm -f "$C" >/dev/null 2>&1 || true
docker run -d --name "$C" -e POSTGRES_PASSWORD=test "$PG_IMAGE" >/dev/null
trap 'docker rm -f "$C" >/dev/null 2>&1 || true' EXIT
# The image runs a temporary server while initialising, then restarts.
until docker logs "$C" 2>&1 | grep -q 'init process complete'; do sleep 1; done
until docker exec "$C" pg_isready -U postgres -q; do sleep 1; done
sleep 1
docker exec "$C" postgres --version
cat "$ROOT/deploy/postgres/init/01-databases.sql" "$ROOT/deploy/postgres/init/02-ledger-roles.sql" \
  | docker exec -i "$C" psql -U postgres -v ON_ERROR_STOP=1 -q
# Up, down to zero, up: every Down must leave nothing behind that stops the Up.
goose up >/dev/null
goose reset >/dev/null
LEFT=$(docker exec "$C" psql -U postgres -d ledger -tAc \
  "SELECT count(*) FROM pg_namespace WHERE nspname = 'ledger'")
[ "$LEFT" = 0 ] || { echo "goose down left schema ledger behind" >&2; exit 1; }
goose up >/dev/null
goose status
# The tests run as the superuser: they SET ROLE to each ledger role, and the
# tampering checks bypass triggers the way an insider with owner rights could.
docker exec -i "$C" psql -U postgres -d ledger -v ON_ERROR_STOP=1 < "$DIR/ledger-schema-tests.sql" \
  | grep -E '^(PASS|FAIL)|checks,'
