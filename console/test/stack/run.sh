#!/usr/bin/env bash
# make console-e2e: the console in a real browser against the real stack
# (Kong, Keycloak, the staff API, customers, payments, ledger, the rail
# simulator, Kafka, the AML service and its triage worker), not the mock
# server. Two specs: main-path.spec.ts (customer maker-checker) and
# str.spec.ts (an alert to an approved, exported STR). Steps:
#
#   1. make up as project "mizane2e" with console/test/stack/compose.yaml
#      layered on (own images, network and volumes; host ports moved so a
#      `make up` stack can keep running).
#   2. make smoke on that network. The first customer it creates is the one
#      main-path.spec.ts looks up; the structuring alert it causes (payments
#      over Kafka to the AML service) is the one str.spec.ts works.
#      Then the operator's step no service may do: compliance1 goes into the
#      AML database's compliance officer register, as its owner role
#      (docs/design/aml.md, "Who may approve").
#   3. The Playwright specs (console/test/stack) in the pinned Playwright
#      image, on the compose network. It forwards 127.0.0.1:8443 to Kong and
#      127.0.0.1:8543 to Keycloak inside its container, so the browser uses
#      the same URLs as on a laptop (https://staff.localhost:8443,
#      https://localhost:8543), and trusts only the local CA's and the two
#      leaf certificates' keys (Chromium's SPKI allow-list).
#   4. Tear everything down with its volumes, pass or fail (KEEP=1 keeps it).
#
# Staff sign in with the realm's demo users (deploy/keycloak/mizan-staff-realm.json)
# and the passwords and TOTP seeds `make secrets` put in .secrets/; only those
# eight files are mounted into the browser's container.
set -euo pipefail
cd "$(dirname "$0")/../../.."

PW_IMAGE="mcr.microsoft.com/playwright:v1.66.1-noble@sha256:6e51ecafc37cbc4a35e851b5610767561f89e7f0de7d2e91032b74a24f854199"
export COMPOSE_PROJECT_NAME=mizane2e
export COMPOSE_FILE=compose.yaml:console/test/stack/compose.yaml
# Host ports for the health checks (and gRPC for the ledger, and Kafka), off
# the defaults.
export LEDGER_GRPC_PORT=19090 LEDGER_HTTP_PORT=18080 CUSTOMERS_HTTP_PORT=18181 \
  PAYMENTS_HTTP_PORT=18182 RAIL_HTTP_PORT=18183 STAFFAPI_HTTP_PORT=18185 \
  CARDNET_HTTP_PORT=18184 AML_HTTP_PORT=18186 CARDS_HTTP_PORT=18187 AML_TRIAGE_HTTP_PORT=18189 KAFKA_PORT=19093
BROWSER=mizane2e-browser
USERS=(analyst1 compliance1 ops1 supervisor1)

teardown() {
  local rc=$?
  docker rm -f "$BROWSER" >/dev/null 2>&1 || true
  if [ "$rc" != 0 ]; then
    echo "console-e2e: failed ($rc); the services' last log lines:"
    docker compose --profile core --profile events --profile ai --profile edge logs --no-color --tail 40 staffapi customers payments ledger aml aml-triage 2>/dev/null || true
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
# "alert <id> rule=structuring status=... customer=<id> window ..."
read -r alert alert_customer < <(sed -n 's/^alert \([^ ]*\) rule=structuring .* customer=\([0-9a-f-]\{36\}\) .*/\1 \2/p' "$smoke_log" | head -n 1) || true
rm -f "$smoke_log"
[ -n "$customer" ] || { echo "console-e2e: no customer id in make smoke's output"; exit 1; }
[ -n "${alert:-}" ] && [ -n "${alert_customer:-}" ] || { echo "console-e2e: no structuring alert in make smoke's output"; exit 1; }

# compliance1's fixed id in deploy/keycloak/mizan-staff-realm.json.
docker compose --profile core exec -T postgres psql -U postgres -d aml -qX -v ON_ERROR_STOP=1 \
  -c "SET ROLE mizan_aml_owner" \
  -c "INSERT INTO aml.compliance_officers (actor) VALUES ('user:0198b000-0000-7000-8000-000000000002')"
echo "console-e2e: compliance1 is in the compliance officer register"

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
  -e E2E_CUSTOMER_ID="$customer" -e E2E_ALERT_ID="$alert" -e E2E_ALERT_CUSTOMER_ID="$alert_customer" \
  -e E2E_SPKI="$pins" -e E2E_SECRETS=/secrets \
  "$PW_IMAGE" bash -c 'npm ci --no-audit && npx tsc --noEmit -p . && npx playwright test -c playwright.stack.config.ts'
