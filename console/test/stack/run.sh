#!/usr/bin/env bash
# make console-e2e: the console's main staff path in a real browser against
# the real stack (Kong, Keycloak, the staff API, customers, payments, ledger,
# the rail simulator), not the mock server. Steps:
#
#   1. Bring up the core and edge profiles as project "mizane2e" with
#      console/test/stack/compose.yaml layered on (own images, network and
#      volumes; health ports moved so a `make up` stack can keep running).
#   2. make smoke on that network: two customers through KYC, funding, an
#      internal transfer and an outbound payment over the rail. The first
#      customer is the one the browser looks up.
#   3. The Playwright spec (console/test/stack) in the pinned Playwright
#      image, on the compose network. It forwards 127.0.0.1:8443 to Kong and
#      127.0.0.1:8543 to Keycloak inside its container, so the browser uses
#      the same URLs as on a laptop (https://staff.localhost:8443,
#      https://localhost:8543), and trusts only the local CA's and the two
#      leaf certificates' keys (Chromium's SPKI allow-list).
#   4. Tear everything down with its volumes, pass or fail (KEEP=1 keeps it).
#
# Staff sign in with the realm's demo users (deploy/keycloak/mizan-staff-realm.json)
# and the passwords and TOTP seeds `make secrets` put in .secrets/; only those
# six files are mounted into the browser's container.
set -euo pipefail
cd "$(dirname "$0")/../../.."

PW_IMAGE="mcr.microsoft.com/playwright:v1.66.1-noble@sha256:6e51ecafc37cbc4a35e851b5610767561f89e7f0de7d2e91032b74a24f854199"
export COMPOSE_PROJECT_NAME=mizane2e
export COMPOSE_FILE=compose.yaml:console/test/stack/compose.yaml
# Host ports for the health checks (and gRPC for the ledger), off the defaults.
export LEDGER_GRPC_PORT=19090 LEDGER_HTTP_PORT=18080 CUSTOMERS_HTTP_PORT=18181 \
  PAYMENTS_HTTP_PORT=18182 RAIL_HTTP_PORT=18183 STAFFAPI_HTTP_PORT=18185
BROWSER=mizane2e-browser
USERS=(analyst1 ops1 supervisor1)

teardown() {
  local rc=$?
  docker rm -f "$BROWSER" >/dev/null 2>&1 || true
  if [ "$rc" != 0 ]; then
    echo "console-e2e: failed ($rc); the services' last log lines:"
    docker compose --profile core --profile edge logs --no-color --tail 40 staffapi customers payments ledger 2>/dev/null || true
  fi
  docker compose --profile core --profile sims --profile cards --profile jobs --profile events --profile ai --profile kafka-ui --profile edge down -v --remove-orphans
}
if [ "${KEEP:-}" = 1 ]; then
  trap 'echo "console-e2e: KEEP=1, stack left running (COMPOSE_PROJECT_NAME=$COMPOSE_PROJECT_NAME COMPOSE_FILE=$COMPOSE_FILE)"' EXIT
else
  trap teardown EXIT
fi
docker rm -f "$BROWSER" >/dev/null 2>&1 || true # anything left from an interrupted run
docker compose --profile core --profile sims --profile cards --profile jobs --profile events --profile ai --profile kafka-ui --profile edge down -v --remove-orphans 2>/dev/null

make --no-print-directory up
make --no-print-directory edge-up

smoke_log=$(mktemp)
make --no-print-directory smoke | tee "$smoke_log"
customer=$(sed -n 's/^customer \([0-9a-f-]\{36\}\) .*/\1/p' "$smoke_log" | head -n 1)
rm -f "$smoke_log"
[ -n "$customer" ] || { echo "console-e2e: no customer id in make smoke's output"; exit 1; }

# SHA-256 of each certificate's SubjectPublicKeyInfo, base64, comma separated.
spki() { openssl x509 -in "$1" -pubkey -noout | openssl pkey -pubin -outform der | openssl dgst -sha256 -binary | openssl base64 -A; }
pins="$(spki .certs/ca.crt),$(spki .certs/kong.crt),$(spki .certs/keycloak.crt)"

mounts=()
for u in "${USERS[@]}"; do
  for f in password totp; do mounts+=(-v "$PWD/.secrets/keycloak_${u}_$f:/secrets/keycloak_${u}_$f:ro"); done
done

docker run --rm --init --ipc=host --name "$BROWSER" --network "${COMPOSE_PROJECT_NAME}_default" \
  -v "$PWD/console:/repo/console" -v mizan-console-node-modules:/repo/console/node_modules \
  "${mounts[@]}" -w /repo/console \
  -e CI=1 -e npm_config_update_notifier=false \
  -e E2E_CUSTOMER_ID="$customer" -e E2E_SPKI="$pins" -e E2E_SECRETS=/secrets \
  "$PW_IMAGE" bash -c 'npm ci --no-audit && npx tsc --noEmit -p . && npx playwright test -c playwright.stack.config.ts'
