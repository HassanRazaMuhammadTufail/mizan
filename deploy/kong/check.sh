#!/usr/bin/env bash
# make edge-check: prove the edge (docs/runbooks/edge.md) against the running
# Kong and Keycloak (make edge-up). Every line is PASS or FAIL; exit 0 only if
# every check passes.
#
# The backends are stood in for by deploy/kong/echo, started on the compose
# network under the names "customers" and "payments", so Kong (customer
# plane) and the real staff API (staff plane) reach it through their real
# configuration. The core services must therefore not be running: stop them
# first (docker compose --profile core stop customers payments), or the echo
# and the real service would share a name. The echo serves gRPC over mutual TLS like
# the backends and answers with what arrived: the client certificate Kong
# presented, and every header Kong forwarded. That is the only way to prove
# what an upstream receives; the real backends do not echo headers.
#
# Requests are plain HTTP/2 gRPC from curl on the host to 127.0.0.1:8443 (an
# empty message: Kong never reads the body, the echo ignores it), so the
# check goes through the published port as a client would.
set -uo pipefail
cd "$(dirname "$0")/../.."

GO_IMAGE=golang:1.27.5@sha256:3e9fdd830830e9c6005d172aefd8a14aa1fd193c9975c6cb244b7810173f6d1a
KONG_PORT=${KONG_PORT:-8443}
KEYCLOAK_PORT=${KEYCLOAK_PORT:-8543}
KC="https://localhost:$KEYCLOAK_PORT/realms/mizan-staff"
ISS_STAFF="$KC"
ISS_CUSTOMER=mizan-customer-idp-demo
CUST=customers
SVC_CUSTOMERS=/mizan.customers.v1.CustomerService
SVC_PAYMENTS=/mizan.payments.v1.PaymentService

KONG=$(docker compose --profile edge ps -q kong)
[ -n "$KONG" ] || { echo "edge-check: Kong is not running (make edge-up)"; exit 1; }
STAFFAPI=$(docker compose --profile edge ps -q staffapi)
[ -n "$STAFFAPI" ] || { echo "edge-check: the staff API is not running (make edge-up)"; exit 1; }
if [ -n "$(docker compose --profile core ps -q customers payments 2>/dev/null)" ]; then
  echo "edge-check: customers or payments is running; the echo takes their names. Stop them, then"
  echo "recreate Kong, which caches the addresses it resolved:"
  echo "  docker compose --profile core stop customers payments && make edge-up"
  exit 1
fi
PROJECT=$(docker inspect -f '{{index .Config.Labels "com.docker.compose.project"}}' "$KONG")
NET=$(docker inspect -f '{{range $k, $v := .NetworkSettings.Networks}}{{$k}}{{end}}' "$KONG")
ECHO="$PROJECT-edge-echo"

work=$(mktemp -d)
cleanup() { docker rm -f "$ECHO" >/dev/null 2>&1; rm -rf "$work"; }
trap cleanup EXIT

pass=0 fail=0
ok()  { pass=$((pass+1)); echo "PASS  $*"; }
bad() { fail=$((fail+1)); echo "FAIL  $*"; }
check() { local d=$1; shift; if "$@"; then ok "$d"; else bad "$d"; fi; }

# ---- tokens -----------------------------------------------------------------
b64url() { openssl base64 -A | tr '+/' '-_' | tr -d '='; }
# jwt KEYFILE PAYLOAD_JSON: an RS256 token
jwt() {
  local h p s
  h=$(printf '{"alg":"RS256","typ":"JWT"}' | b64url)
  p=$(printf '%s' "$2" | b64url)
  s=$(printf '%s.%s' "$h" "$p" | openssl dgst -sha256 -sign "$1" | b64url)
  printf '%s.%s.%s' "$h" "$p" "$s"
}
now=$(date +%s)
# The services also require aud mizan-customer-api, which Kong cannot check.
customer_token() { # SUB [EXP_OFFSET] [KEYFILE] [ISS]
  jwt "${3:-.secrets/customer_idp_rsa.key}" \
    "$(printf '{"iss":"%s","aud":"mizan-customer-api","sub":"%s","iat":%d,"exp":%d}' "${4:-$ISS_CUSTOMER}" "$1" "$now" $((now + ${2:-300})))"
}
openssl genpkey -algorithm RSA -pkeyopt rsa_keygen_bits:2048 -out "$work/forger.key" 2>/dev/null

# totp SECRET: the current RFC 6238 code (SHA-1, 6 digits, 30 s). Keycloak's
# key is the secret string's bytes.
totp() {
  local key counter mac off code
  key=$(printf '%s' "$1" | od -An -tx1 | tr -d ' \n')
  counter=$(printf '%016x' $(( $(date +%s) / 30 )))
  mac=$(printf '%s' "$counter" | xxd -r -p | openssl dgst -sha1 -mac HMAC -macopt "hexkey:$key" | awk '{print $NF}')
  off=$(( 0x${mac:39:1} ))
  code=$(( (0x${mac:$((off * 2)):8} & 0x7fffffff) % 1000000 ))
  printf '%06d' "$code"
}
# staff_token USER [WITH_TOTP]: an access token from Keycloak (password + TOTP
# grant through the mizan-edge-check client), or Keycloak's error.
staff_token() {
  local args=(-d grant_type=password -d client_id=mizan-edge-check
    --data-urlencode "client_secret=$(cat .secrets/keycloak_edge_check_secret)"
    -d "username=$1" --data-urlencode "password=$(cat ".secrets/keycloak_$1_password")")
  [ "${2:-yes}" = yes ] && args+=(-d "totp=$(totp "$(cat ".secrets/keycloak_$1_totp")")")
  curl -sS --cacert .certs/ca.crt "${args[@]}" "$KC/protocol/openid-connect/token"
}
field() { sed -n "s/.*\"$1\":\"\\([^\"]*\\)\".*/\\1/p"; }
claims() { cut -d. -f2 | tr '_-' '/+' | awk '{ while (length($0) % 4) $0 = $0 "="; print }' | openssl base64 -d -A; }

# ---- calls ------------------------------------------------------------------
printf '\0\0\0\0\0' > "$work/empty"
# call HOST PATH [curl args...]: response headers and trailers in $work/out;
# prints the gRPC status.
call() {
  local host=$1 path=$2; shift 2
  curl -sS -i --http2 --max-time "${MAXTIME:-10}" --cacert .certs/ca.crt --resolve "$host:$KONG_PORT:127.0.0.1" \
    -H 'content-type: application/grpc' -H 'te: trailers' "$@" \
    --data-binary @"${BODY:-$work/empty}" "https://$host:$KONG_PORT$path" > "$work/out" 2>&1
  local st
  st=$(LC_ALL=C grep -a -o 'grpc-status: [0-9]*' "$work/out" | tail -1 | cut -d' ' -f2)
  # An answer without a gRPC status is a plain HTTP error page (nginx or
  # Kong's error handler): report it as http:<code>.
  [ -n "$st" ] || st="http:$(LC_ALL=C sed -n 's/^HTTP\/2 \([0-9]*\).*/\1/p' "$work/out" | head -1)"
  printf '%s' "$st"
}
hdr() { LC_ALL=C grep -a -i "^$1:" "$work/out" | cut -d' ' -f2- | tr -d '\r'; }
KEY_MOBILE=$(cat .secrets/kong_key_mobile_app)
KEY_PARTNER=$(cat .secrets/kong_key_partner_demo)
CTOK=$(customer_token login-0001)
api() { call api.localhost "$@"; }

# The echo runs as 65532 and gets only the files it reads, as compose's
# services do: .certs itself is 0700 (scripts/certs.sh), which another uid
# cannot enter on Linux.
start_echo() { # NAMES ANY_SNI [REFUSE]
  docker rm -f "$ECHO" >/dev/null 2>&1
  docker run -d --name "$ECHO" --network "$NET" --network-alias customers --network-alias payments \
    --user 65532:65532 --read-only --cap-drop ALL --security-opt no-new-privileges \
    -e ECHO_NAMES="$1" -e ECHO_ANY_SNI="$2" -e ECHO_REFUSE="${3:-}" \
    -v "$PWD/bin/edge-echo:/edge-echo:ro" \
    -v "$PWD/.certs/ca.crt:/certs/ca.crt:ro" \
    -v "$PWD/.certs/customers.crt:/certs/customers.crt:ro" -v "$PWD/.certs/customers.key:/certs/customers.key:ro" \
    -v "$PWD/.certs/payments.crt:/certs/payments.crt:ro" -v "$PWD/.certs/payments.key:/certs/payments.key:ro" \
    --entrypoint /edge-echo "$GO_IMAGE" >/dev/null
}
# echo_diag: what to look at when Kong cannot reach the echo (CI keeps
# only compose's logs, and the echo is not a compose service).
echo_diag() {
  echo "---- echo container: state and log"
  docker inspect -f '{{.State.Status}} exit={{.State.ExitCode}} ip={{range .NetworkSettings.Networks}}{{.IPAddress}} {{end}}' "$ECHO" 2>&1
  docker logs --tail 20 "$ECHO" 2>&1
  echo "---- names on $NET"
  docker run --rm --network "$NET" --entrypoint getent "$GO_IMAGE" hosts customers payments 2>&1
  echo "---- kong error log (last 20)"
  docker compose --profile edge logs --no-color --tail 20 kong 2>&1
}
# until_reachable: retry a good call on each backend until Kong has resolved
# it (Kong re-queries a name that failed to resolve about every 30 s).
until_reachable() {
  local i=0 a b
  while :; do
    a=$(api "$SVC_CUSTOMERS/GetKycStatus" -H "apikey: $KEY_MOBILE" -H "authorization: Bearer $CTOK")
    b=$(api "$SVC_PAYMENTS/GetPayment" -H "apikey: $KEY_MOBILE" -H "authorization: Bearer $CTOK")
    [ "$a$b" = 00 ] && return 0
    # Slowly: each try spends mobile-app's quota (60/minute per route).
    i=$((i+1)); [ $i -lt 30 ] || return 1; sleep 2
  done
}

# ---- the echo binary ----------------------------------------------------------
if [ ! -x bin/edge-echo ] || [ deploy/kong/echo/main.go -nt bin/edge-echo ]; then
  echo "edge-check: building deploy/kong/echo"
  mkdir -p bin
  docker run --rm -v "$PWD:/src:ro" -v "$PWD/bin:/out" -w /src -e CGO_ENABLED=0 \
    -v mizan-gomod:/go/pkg/mod -v mizan-gocache:/root/.cache/go-build "$GO_IMAGE" \
    go build -trimpath -buildvcs=false -o /out/edge-echo ./deploy/kong/echo || { echo "edge-check: build failed"; exit 1; }
fi

echo "== upstream: Kong's errors leak nothing; Kong verifies the backend's certificate"
docker rm -f "$ECHO" >/dev/null 2>&1
# The first lookup of a missing name can take Kong's DNS client several
# seconds of retries.
st=$(MAXTIME=40 api "$SVC_CUSTOMERS/GetKycStatus" -H "apikey: $KEY_MOBILE" -H "authorization: Bearer $CTOK")
msg=$(LC_ALL=C grep -a -o '"message":"[^"]*"' "$work/out"; hdr grpc-message)
check "backend down: refused ($st, $msg), no host, address or software named" \
  bash -c '[[ $1 =~ ^(14|http:50[234])$ ]] && ! LC_ALL=C grep -a -i -E "customers|[0-9]+\.[0-9]+\.[0-9]+\.[0-9]+|kong/|openresty|nginx|^server:" "$2"' _ "$st" "$work/out"
# An impostor: a certificate from the same CA, but for "payments", served as "customers".
# Kong retries a name that failed to resolve about every 30 s, so on a Kong
# that has run the check before this can take a minute or more.
start_echo payments 1
i=0; until [ "$(docker logs "$ECHO" 2>&1 | grep -c 'client hello')" -gt 0 ] || [ $i -ge 90 ]; do
  st=$(api "$SVC_CUSTOMERS/GetKycStatus" -H "apikey: $KEY_MOBILE" -H "authorization: Bearer $CTOK"); i=$((i+1)); sleep 1
done
st=$(api "$SVC_CUSTOMERS/GetKycStatus" -H "apikey: $KEY_MOBILE" -H "authorization: Bearer $CTOK")
check "impostor backend (CA-signed cert for payments answering as customers): Kong connected, refused it (status $st), no request reached it" \
  bash -c '[[ $1 =~ ^(14|http:50[234])$ ]] && docker logs "$2" 2>&1 | grep -q "client hello" && ! docker logs "$2" 2>&1 | grep -q "\"msg\":\"echo\""' _ "$st" "$ECHO"

# As customers, it refuses ApproveCustomerChange the way the customers
# service refuses a maker approving their own change: PERMISSION_DENIED with
# an ErrorInfo reason, which the staff and gRPC-Web checks follow to the client.
start_echo customers,payments "" "$SVC_CUSTOMERS/ApproveCustomerChange=SAME_MAKER_AND_CHECKER"
until_reachable || { bad "echo backend never became reachable through Kong"; echo_diag; }

echo "== customers (api.localhost): client key AND customer token"
st=$(api "$SVC_CUSTOMERS/GetKycStatus");                                                     check "no credentials: UNAUTHENTICATED (16), got $st" [ "$st" = 16 ]
st=$(api "$SVC_CUSTOMERS/GetKycStatus" -H "authorization: Bearer $CTOK");                    check "token, no client key: refused (16), got $st" [ "$st" = 16 ]
st=$(api "$SVC_CUSTOMERS/GetKycStatus" -H "apikey: $KEY_MOBILE");                            check "client key, no token: refused (16), got $st" [ "$st" = 16 ]
st=$(api "$SVC_CUSTOMERS/GetKycStatus" -H "apikey: wrong-$KEY_MOBILE" -H "authorization: Bearer $CTOK"); check "wrong client key: refused (16), got $st" [ "$st" = 16 ]
st=$(api "$SVC_CUSTOMERS/GetKycStatus" -H "apikey: $KEY_MOBILE" -H "authorization: Bearer $(customer_token login-0001 300 "$work/forger.key")")
check "token signed by another key: refused (16), got $st" [ "$st" = 16 ]
st=$(api "$SVC_CUSTOMERS/GetKycStatus" -H "apikey: $KEY_MOBILE" -H "authorization: Bearer $(customer_token login-0001 -60)")
check "expired token (right key): refused (16), got $st" [ "$st" = 16 ]
st=$(api "$SVC_CUSTOMERS/GetKycStatus" -H "apikey: $KEY_MOBILE" -H "authorization: Bearer $(customer_token login-0001 3600)")
check "token living 1 h (> 15 min maximum): refused (16), got $st" [ "$st" = 16 ]
none="$(printf '{"alg":"none","typ":"JWT"}' | b64url).$(printf '{"iss":"%s","sub":"login-0001","exp":%d}' "$ISS_CUSTOMER" $((now+300)) | b64url)."
st=$(api "$SVC_CUSTOMERS/GetKycStatus" -H "apikey: $KEY_MOBILE" -H "authorization: Bearer $none")
check "alg none token: refused (16), got $st" [ "$st" = 16 ]
st=$(api "$SVC_CUSTOMERS/GetKycStatus" -H "apikey: $KEY_MOBILE" -H "authorization: Bearer $(jwt .secrets/keycloak_realm_rsa.key "$(printf '{"iss":"%s","sub":"0198b000-0000-7000-8000-000000000002","typ":"Bearer","aud":"mizan-staff-api","exp":%d}' "$ISS_STAFF" $((now+300)))")")
check "a valid staff token used as a customer token: refused (16), got $st" [ "$st" = 16 ]
st=$(api "$SVC_CUSTOMERS/RevealCustomerPii" -H "apikey: $KEY_MOBILE" -H "authorization: Bearer $CTOK")
check "staff-only RPC (RevealCustomerPii) on the customer host: no route, NOT_FOUND (5), got $st" [ "$st" = 5 ]
st=$(api "$SVC_CUSTOMERS/ListScreeningCases" -H "apikey: $KEY_MOBILE" -H "authorization: Bearer $CTOK")
check "staff RPC (ListScreeningCases) on the customer host: no route (5), got $st" [ "$st" = 5 ]

echo "== header hygiene: what the backend received"
st=$(api "$SVC_CUSTOMERS/GetKycStatus" -H "apikey: $KEY_MOBILE" -H "authorization: Bearer $CTOK" \
  -H 'x-mizan-actor: customer:someone-else' -H 'x-mizan-actor: user:admin' -H 'x-mizan-client-id: evil-client' \
  -H 'x-mizan-service: ledger' -H 'x-consumer-username: evil' -H 'x-correlation-id: forged-id' -H 'x-mizan-anything: x' \
  -H 'traceparent: 00-11111111111111111111111111111111-2222222222222222-01' -H 'tracestate: evil=1' -H 'baggage: evil=1')
check "spoofed request accepted only as the token's customer: OK (0), got $st" [ "$st" = 0 ]
actors=$(hdr echo-h-x-mizan-actor | tr '\n' ' ')
check "x-mizan-actor upstream is exactly one value, from the token: '$actors'" [ "$actors" = "customer:login-0001 " ]
check "x-mizan-client-id upstream is the consumer: '$(hdr echo-h-x-mizan-client-id)'" [ "$(hdr echo-h-x-mizan-client-id)" = mobile-app ]
check "x-mizan-service and x-mizan-anything removed" bash -c '! LC_ALL=C grep -a -i -E "^echo-h-x-mizan-(service|anything):" "$1"' _ "$work/out"
check "the client's trace context (traceparent, tracestate, baggage) removed" \
  bash -c '! LC_ALL=C grep -a -i -E "^echo-h-(traceparent|tracestate|baggage):" "$1"' _ "$work/out"
check "x-consumer-username upstream is Kong's, not the client's: '$(hdr echo-h-x-consumer-username)'" [ "$(hdr echo-h-x-consumer-username)" = mobile-app ]
cid=$(hdr echo-h-x-correlation-id)
check "correlation id generated by Kong ($cid), client's 'forged-id' dropped, echoed to the client" \
  bash -c '[[ $1 =~ ^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$ ]] && [ "$1" = "$2" ]' _ "$cid" "$(hdr x-correlation-id)"
check "API key not forwarded (hide_credentials); token forwarded for re-verification" \
  bash -c '! LC_ALL=C grep -a -i "^echo-h-apikey:" "$1" && LC_ALL=C grep -a -q -i "^echo-h-authorization: present" "$1"' _ "$work/out"
check "Kong presented the onboarding certificate to customers: '$(hdr echo-client-cn)'" [ "$(hdr echo-client-cn)" = onboarding ]
check "no Server, Via or X-Kong-* header to the client" bash -c '! LC_ALL=C grep -a -i -E "^(server|via|x-kong-[a-z-]*):" "$1"' _ "$work/out"
st=$(api "$SVC_PAYMENTS/GetPayment" -H "apikey: $KEY_MOBILE" -H "authorization: Bearer $CTOK" -H 'x-mizan-actor: customer:someone-else')
check "payments route: OK ($st), Kong presented the api certificate: '$(hdr echo-client-cn)', actor '$(hdr echo-h-x-mizan-actor)'" \
  bash -c '[ "$1" = 0 ] && [ "$2" = api ] && [ "$3" = customer:login-0001 ]' _ "$st" "$(hdr echo-client-cn)" "$(hdr echo-h-x-mizan-actor)"

echo "== limits"
{ printf '\0\0\1\206\240'; head -c 100000 /dev/zero; } > "$work/big"
st=$(BODY="$work/big" api "$SVC_CUSTOMERS/GetKycStatus" -H "apikey: $KEY_MOBILE" -H "authorization: Bearer $CTOK")
check "100 KB request (limit 64 KB): refused before the backend, got $st" [ "$st" = http:413 ]
codes=""
for _ in 1 2 3 4 5 6 7 8; do
  codes="$codes $(api "$SVC_CUSTOMERS/GetKycStatus" -H "apikey: $KEY_PARTNER" -H "authorization: Bearer $CTOK")"
done
check "partner-demo (5/minute): 8 calls gave [$codes ], at least one RESOURCE_EXHAUSTED (8)" bash -c '[[ " $1 " == *" 8 "* ]]' _ "$codes"
st=$(api "$SVC_CUSTOMERS/GetKycStatus" -H "apikey: $KEY_MOBILE" -H "authorization: Bearer $CTOK")
check "mobile-app (60/minute) unaffected by partner-demo's limit: OK (0), got $st" [ "$st" = 0 ]

echo "== staff (staff.localhost): Keycloak realm mizan-staff"
jwks=$(curl -sS --cacert .certs/ca.crt "$KC/protocol/openid-connect/certs")
n_kc=$(printf '%s' "$jwks" | sed -n 's/.*"n":"\([^"]*\)".*/\1/p')
n_pin=$(openssl rsa -pubin -in .secrets/keycloak_realm_rsa.pub -noout -modulus 2>/dev/null | cut -d= -f2 | xxd -r -p | b64url)
check "Keycloak's JWKS publishes the key Kong and the staff API pin (RSA modulus equal)" bash -c '[ -n "$1" ] && [ "$1" = "$2" ]' _ "$n_kc" "$n_pin"
resp=$(staff_token ops1 no)
check "password without TOTP: Keycloak refuses ($(printf '%s' "$resp" | field error))" bash -c '[[ $1 != *access_token* ]]' _ "$resp"
resp=$(staff_token compliance1)
STOK=$(printf '%s' "$resp" | field access_token)
check "compliance1: password + TOTP gives a token" [ -n "$STOK" ]
c=$(printf '%s' "$STOK" | claims)
life=$(( $(printf '%s' "$c" | sed -n 's/.*"exp":\([0-9]*\).*/\1/p') - $(printf '%s' "$c" | sed -n 's/.*"iat":\([0-9]*\).*/\1/p') ))
check "staff access token lives ${life}s (realm: 300)" [ "$life" = 300 ]
ATOK=$(staff_token analyst1 | field access_token)
UTOK=$(staff_token supervisor1 | field access_token)
check "analyst1 and supervisor1: tokens" bash -c '[ -n "$1" ] && [ -n "$2" ]' _ "$ATOK" "$UTOK"
staff() { call staff.localhost "$@"; }
SVC_STAFF=/mizan.staff.v1.StaffService
# msg1 VALUE: a gRPC frame holding a message whose field 1 is the string VALUE
# (customer_id, change_id: what the staff API requires); VALUE < 120 bytes.
msg1() {
  local n=${#1}
  { printf '\0\0\0\0'; printf "\\$(printf '%03o' $((n + 2)))"; printf '\n'; printf "\\$(printf '%03o' "$n")"; printf '%s' "$1"; } > "$work/msg1"
}
msg1 cust-0001
# audit CORRELATION_ID: the staff API's audit line for that call.
audit() { docker logs "$STAFFAPI" 2>&1 | grep '"msg":"staff call"' | grep -F "\"correlation_id\":\"$1\"" | tail -1; }
# echoed CORRELATION_ID: the echo's line for the backend call the staff API made.
echoed() { docker logs "$ECHO" 2>&1 | grep '"msg":"echo"' | grep -F "\"correlation_id\":[\"$1\"]" | tail -1; }

echo "-- Kong no longer routes staff to the services"
for m in "$SVC_CUSTOMERS/ListScreeningCases" "$SVC_CUSTOMERS/ResolveScreeningMatch" "$SVC_CUSTOMERS/ApproveScreeningDismissal" \
         "$SVC_CUSTOMERS/GetCustomer" "$SVC_PAYMENTS/GetPayment"; do
  st=$(staff "$m" -H "authorization: Bearer $STOK")
  check "staff host, ${m#/mizan.} straight to the service: no route, NOT_FOUND (5), got $st" [ "$st" = 5 ]
done

echo "-- a staff token reaches the staff API, which calls the service as itself"
# The staff API dials its backends once and reconnects with gRPC's backoff
# (up to 2 minutes between tries), so after the echo replaces a stopped
# service it may take a while to come back. Wait for it, and say how long.
i=0
until [ "$(BODY="$work/msg1" staff "$SVC_STAFF/GetCustomer" -H "authorization: Bearer $STOK")" = 0 ] || [ $i -ge 75 ]; do i=$((i+1)); sleep 2; done
echo "      (the staff API reached the echo as customers after about $((i * 2)) s)"
st=$(BODY="$work/msg1" staff "$SVC_STAFF/GetCustomer" -H "authorization: Bearer $STOK" \
  -H 'x-mizan-actor: user:someone-else' -H 'x-mizan-client-id: evil' -H 'x-correlation-id: forged-id')
cid=$(hdr x-correlation-id)
check "compliance1 on StaffService/GetCustomer (spoofed actor, client id, correlation id): OK (0), got $st" [ "$st" = 0 ]
sleep 1
line=$(audit "$cid")
check "staff API audit line: actor from the token, compliance-officer granted it, code OK, Kong's correlation id ($cid): $line" \
  bash -c '[[ $1 == *"\"actor\":\"user:0198b000-0000-7000-8000-000000000002\""* && $1 == *"\"granted_by\":[\"compliance-officer\"]"* \
    && $1 == *"\"code\":\"OK\""* && $1 == *"\"rpc\":\"/mizan.staff.v1.StaffService/GetCustomer\""* && $1 == *"\"client_id\":\"mizan-edge-check\""* ]]' _ "$line"
check "the staff API's audit line has no token" bash -c '[ -n "$1" ] && ! printf "%s" "$1" | grep -q -F "$2"' _ "$line" "${STOK##*.}"
line=$(echoed "$cid")
check "customers (echo) got GetCustomer from the staff API's own certificate, actor user:<token sub>, same correlation id: $line" \
  bash -c '[[ $1 == *"\"method\":\"/mizan.customers.v1.CustomerService/GetCustomer\""* && $1 == *"\"client_cn\":\"staffapi\""* \
    && $1 == *"\"actor\":[\"user:0198b000-0000-7000-8000-000000000002\"]"* ]]' _ "$line"
check "the staff API forwards no x-mizan-client-id of the client's ('evil')" bash -c '[[ $1 != *evil* ]]' _ "$line"

echo "-- the staff API decides per RPC (role table); Kong only checks for a staff role"
st=$(BODY="$work/msg1" staff "$SVC_STAFF/ApproveCustomerChange" -H "authorization: Bearer $ATOK")
cid=$(hdr x-correlation-id); sleep 1
check "analyst1 on ApproveCustomerChange (supervisor only): PERMISSION_DENIED (7) from the staff API, got $st" [ "$st" = 7 ]
line=$(audit "$cid")
check "  refused by the staff API's role table, before any backend call: $line" \
  bash -c '[[ $1 == *"no role allows this rpc"* ]] && [ -z "$2" ]' _ "$line" "$(echoed "$cid")"
st=$(staff "$SVC_STAFF/ListScreeningCases" -H "authorization: Bearer $(staff_token ops1 | field access_token)")
check "ops1 on ListScreeningCases (operations has no sanctions queue): PERMISSION_DENIED (7), got $st" [ "$st" = 7 ]
st=$(BODY="$work/msg1" staff "$SVC_STAFF/ApproveCustomerChange" -H "authorization: Bearer $UTOK")
cid=$(hdr x-correlation-id); sleep 1
msg=$(hdr grpc-message | LC_ALL=C tr -c '[:print:]' ' ')
check "supervisor1 on ApproveCustomerChange: the backend's refusal (7), its reason leading grpc-message, comes back through Kong: $st, '$msg'" \
  bash -c '[ "$1" = 7 ] && [[ $2 == SAME_MAKER_AND_CHECKER:* ]]' _ "$st" "$msg"

echo "-- refusals at Kong"
st=$(staff "$SVC_STAFF/GetCustomer");                                           check "no token: refused (16), got $st" [ "$st" = 16 ]
st=$(staff "$SVC_STAFF/GetCustomer" -H "authorization: Bearer $CTOK");          check "a customer token on a staff route: refused (acl, 7), got $st" [ "$st" = 7 ]
st=$(staff "$SVC_STAFF/GetCustomer" -H "apikey: $KEY_MOBILE" -H "authorization: Bearer $CTOK")
check "a customer token with an API key on a staff route: refused (7), got $st" [ "$st" = 7 ]
st=$(api "$SVC_STAFF/GetCustomer" -H "apikey: $KEY_MOBILE" -H "authorization: Bearer $CTOK")
check "the staff API on the customer host: no route (5), got $st" [ "$st" = 5 ]
stc() { printf '{"iss":"%s","sub":"0198b000-0000-7000-8000-000000000002","typ":"Bearer","aud":"%s","azp":"mizan-console","realm_access":{"roles":["%s"]},"iat":%d,"exp":%d}' "$ISS_STAFF" "$1" "${4:-compliance-officer}" "$2" "$3"; }
st=$(staff "$SVC_STAFF/GetCustomer" -H "authorization: Bearer $(jwt .secrets/keycloak_realm_rsa.key "$(stc mizan-staff-api $((now-400)) $((now-100)))")")
check "expired staff token (realm key): refused (16), got $st" [ "$st" = 16 ]
st=$(staff "$SVC_STAFF/GetCustomer" -H "authorization: Bearer $(jwt "$work/forger.key" "$(stc mizan-staff-api "$now" $((now+300)))")")
check "forged staff token (right iss, another key): refused (16), got $st" [ "$st" = 16 ]
st=$(staff "$SVC_STAFF/GetCustomer" -H "authorization: Bearer $(jwt .secrets/keycloak_realm_rsa.key "$(stc some-other-api "$now" $((now+300)))")")
check "staff token for another audience: refused (16), got $st" [ "$st" = 16 ]
st=$(staff "$SVC_STAFF/GetCustomer" -H "authorization: Bearer $(jwt .secrets/keycloak_realm_rsa.key "$(stc mizan-staff-api "$now" $((now+3600)))")")
check "staff token living 1 h (> 10 min maximum): refused (16), got $st" [ "$st" = 16 ]
st=$(staff "$SVC_STAFF/GetCustomer" -H "authorization: Bearer $(jwt .secrets/keycloak_realm_rsa.key "$(stc mizan-staff-api "$now" $((now+300)) default-roles-mizan-staff)")")
check "realm token with no staff role: refused at Kong (403 -> 7), got $st" [ "$st" = 7 ]
# Kong lets a token live up to 10 minutes; the staff API, 5 (the realm's).
st=$(BODY="$work/msg1" staff "$SVC_STAFF/GetCustomer" -H "authorization: Bearer $(jwt .secrets/keycloak_realm_rsa.key "$(stc mizan-staff-api "$now" $((now+480)))")")
check "realm-signed token living 8 min (Kong allows 10): the staff API refuses it (16), got $st" [ "$st" = 16 ]

echo "-- the staff API itself (from the compose network, not through Kong)"
# direct CERT: a gRPC call straight to staffapi:9090 presenting CERT's certificate.
direct() {
  docker run --rm --network "$NET" -v "$PWD/.certs:/certs:ro" -v "$work:/w:ro" --entrypoint curl "$GO_IMAGE" \
    -sS -i --http2 --max-time 10 --cacert /certs/ca.crt ${1:+--cert /certs/$1.crt --key /certs/$1.key} \
    -H 'content-type: application/grpc' -H 'te: trailers' -H "authorization: Bearer $STOK" \
    --data-binary @/w/msg1 "https://staffapi:9090$SVC_STAFF/GetCustomer" > "$work/out" 2>&1
  st=$(LC_ALL=C grep -a -o 'grpc-status: [0-9]*' "$work/out" | tail -1 | cut -d' ' -f2); printf '%s' "${st:-none}"
}
st=$(direct api)
check "another service's certificate (api) with a valid staff token: PERMISSION_DENIED (7), got $st" [ "$st" = 7 ]
st=$(direct "")
check "no client certificate: the TLS handshake fails, no gRPC status (got $st)" [ "$st" = none ]

echo "-- gRPC-Web (the console's route, /api prefix)"
# gweb PATH [curl args]: a gRPC-Web call; headers in $work/gwh, body (frames) in $work/gw.
gweb() {
  local path=$1; shift
  curl -sS -D "$work/gwh" -o "$work/gw" --max-time 10 --cacert .certs/ca.crt \
    --resolve "staff.localhost:$KONG_PORT:127.0.0.1" -H 'content-type: application/grpc-web+proto' -H 'x-grpc-web: 1' \
    "$@" --data-binary @"${BODY:-$work/msg1}" "https://staff.localhost:$KONG_PORT/api$path"
}
# gw_status: grpc-status from the trailer frame in the body or, for a
# trailers-only answer (every refusal from the staff API: grpc-go sends no
# headers before an error), from the response headers, where Kong puts it;
# gw_message: grpc-message, from the same place (the staff API leads it with
# the ErrorInfo reason, "<REASON>: <message>", docs/design/staff-api.md);
# gw_where: which.
gw_where() { if LC_ALL=C grep -a -q 'grpc-status:' "$work/gw"; then echo frame; else echo headers; fi; }
gw_field() {
  if [ "$(gw_where)" = frame ]; then LC_ALL=C grep -a -o "$1:[A-Za-z0-9+/=]*" "$work/gw" | tail -1 | cut -d: -f2
  else LC_ALL=C grep -a -i "^$1:" "$work/gwh" | tail -1 | cut -d' ' -f2 | tr -d '\r'; fi
}
gw_status() { gw_field grpc-status; }
gw_message() {
  if [ "$(gw_where)" = frame ]; then LC_ALL=C grep -a -o 'grpc-message:[^[:cntrl:]]*' "$work/gw" | tail -1 | cut -d: -f2-
  else LC_ALL=C grep -a -i '^grpc-message:' "$work/gwh" | tail -1 | cut -d' ' -f2- | tr -d '\r'; fi
}
for v in --http1.1 --http2; do
  gweb "$SVC_STAFF/GetCustomer" "$v" -H "authorization: Bearer $STOK"
  check "$v compliance1 GetCustomer over gRPC-Web: HTTP 200, grpc-web content type, trailer frame status 0 (got $(gw_status))" \
    bash -c 'LC_ALL=C grep -a -q -i "^HTTP/[0-9.]* 200" "$1" && LC_ALL=C grep -a -q -i "^content-type: application/grpc-web" "$1" && [ "$2" = 0 ]' _ "$work/gwh" "$(gw_status)"
  gweb "$SVC_STAFF/ApproveCustomerChange" "$v" -H "authorization: Bearer $UTOK"
  check "$v supervisor1 ApproveCustomerChange over gRPC-Web: status 7 and the backend's reason leading grpc-message, in the $(gw_where) (readable by the browser): $(gw_status), '$(gw_message)'" \
    bash -c '[ "$1" = 7 ] && [[ $2 == SAME_MAKER_AND_CHECKER:* ]]' _ "$(gw_status)" "$(gw_message)"
done
gweb "$SVC_STAFF/ApproveCustomerChange" -H "authorization: Bearer $ATOK"
check "analyst1 ApproveCustomerChange over gRPC-Web: the staff API refuses (7), got $(gw_status)" [ "$(gw_status)" = 7 ]
gweb "$SVC_STAFF/GetCustomer" -H "authorization: Bearer $CTOK"
check "a customer token over gRPC-Web: refused at Kong ($(sed -n 's/^HTTP\/[0-9.]* \([0-9]*\).*/\1/p' "$work/gwh" | head -1))" \
  bash -c 'LC_ALL=C grep -a -q -E "^HTTP/[0-9.]+ (401|403)" "$1"' _ "$work/gwh"
gweb "$SVC_CUSTOMERS/GetCustomer" -H "authorization: Bearer $STOK"
check "gRPC-Web to a service other than the staff API: no route ($(sed -n 's/^HTTP\/[0-9.]* \([0-9]*\).*/\1/p' "$work/gwh" | head -1))" \
  bash -c 'LC_ALL=C grep -a -q -E "^HTTP/[0-9.]+ 404" "$1"' _ "$work/gwh"

echo "-- the console's static files (same origin as /api)"
page() { curl -sS -D "$work/ph" -o "$work/pb" --max-time 10 --cacert .certs/ca.crt --resolve "staff.localhost:$KONG_PORT:127.0.0.1" "$@"; sed -n 's/^HTTP\/[0-9.]* \([0-9]*\).*/\1/p' "$work/ph" | head -1; }
code=$(page "https://staff.localhost:$KONG_PORT/")
check "GET /: 200 ($code), the console's CSP (Trusted Types, no inline script) on the response" \
  bash -c '[ "$1" = 200 ] && LC_ALL=C grep -a -i "^content-security-policy:" "$2" | grep -q "trusted-types '"'"'none'"'"'"' _ "$code" "$work/ph"
check "  no Server, Via or X-Kong-* header" bash -c '! LC_ALL=C grep -a -i -E "^(server|via|x-kong-[a-z-]*):" "$1"' _ "$work/ph"
code=$(page "https://staff.localhost:$KONG_PORT/app.js");      check "GET /app.js: 200, got $code" [ "$code" = 200 ]
code=$(page "https://staff.localhost:$KONG_PORT/config.json")
check "GET /config.json: 200 ($code), client mizan-console, API under /api" \
  bash -c '[ "$1" = 200 ] && grep -q "\"clientId\": \"mizan-console\"" "$2" && grep -q "staff.localhost:8443/api" "$2"' _ "$code" "$work/pb"
code=$(page "https://staff.localhost:$KONG_PORT/.env");        check "GET /.env: no route (404), got $code" [ "$code" = 404 ]
code=$(page -X POST --data x "https://staff.localhost:$KONG_PORT/"); check "POST /: no route (404), got $code" [ "$code" = 404 ]
code=$(page "https://api.localhost:$KONG_PORT/" --resolve "api.localhost:$KONG_PORT:127.0.0.1"); check "GET / on the customer host: no route (404), got $code" [ "$code" = 404 ]
secret="code-$(openssl rand -hex 8)"
code=$(page "https://staff.localhost:$KONG_PORT/?code=$secret&state=s")
sleep 1
check "the OIDC callback GET /?code=... ($code): the code is in neither Kong's nor the console's log" \
  bash -c '[ "$1" = 200 ] && ! docker logs "$2" 2>&1 | grep -q "$4" && ! docker logs "$3" 2>&1 | grep -q "$4"' \
  _ "$code" "$KONG" "$(docker compose --profile edge ps -q console)" "$secret"

echo
echo "edge-check: $pass passed, $fail failed"
[ "$fail" = 0 ]
