#!/usr/bin/env bash
# make edge-check: prove the edge (docs/runbooks/edge.md) against the running
# Kong and Keycloak (make edge-up). Every line is PASS or FAIL; exit 0 only if
# every check passes.
#
# The backends are stood in for by deploy/kong/echo, started on the compose
# network under the names "customers" and "payments", so Kong reaches it
# through its real configuration. The echo serves gRPC over mutual TLS like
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
customer_token() { # SUB [EXP_OFFSET] [KEYFILE] [ISS]
  jwt "${3:-.secrets/customer_idp_rsa.key}" \
    "$(printf '{"iss":"%s","sub":"%s","iat":%d,"exp":%d}' "${4:-$ISS_CUSTOMER}" "$1" "$now" $((now + ${2:-300})))"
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

start_echo() { # NAMES ANY_SNI
  docker rm -f "$ECHO" >/dev/null 2>&1
  docker run -d --name "$ECHO" --network "$NET" --network-alias customers --network-alias payments \
    --user 65532:65532 --read-only --cap-drop ALL --security-opt no-new-privileges \
    -e ECHO_NAMES="$1" -e ECHO_ANY_SNI="$2" \
    -v "$PWD/bin/edge-echo:/edge-echo:ro" -v "$PWD/.certs:/certs:ro" \
    --entrypoint /edge-echo "$GO_IMAGE" >/dev/null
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
    go build -trimpath -o /out/edge-echo ./deploy/kong/echo || { echo "edge-check: build failed"; exit 1; }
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
start_echo payments 1
i=0; until [ "$(docker logs "$ECHO" 2>&1 | grep -c 'client hello')" -gt 0 ] || [ $i -ge 40 ]; do
  st=$(api "$SVC_CUSTOMERS/GetKycStatus" -H "apikey: $KEY_MOBILE" -H "authorization: Bearer $CTOK"); i=$((i+1)); sleep 1
done
st=$(api "$SVC_CUSTOMERS/GetKycStatus" -H "apikey: $KEY_MOBILE" -H "authorization: Bearer $CTOK")
check "impostor backend (CA-signed cert for payments answering as customers): Kong connected, refused it (status $st), no request reached it" \
  bash -c '[[ $1 =~ ^(14|http:50[234])$ ]] && docker logs "$2" 2>&1 | grep -q "client hello" && ! docker logs "$2" 2>&1 | grep -q "\"msg\":\"echo\""' _ "$st" "$ECHO"

start_echo customers,payments ""
until_reachable || bad "echo backend never became reachable through Kong"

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
  -H 'x-mizan-service: ledger' -H 'x-consumer-username: evil' -H 'x-correlation-id: forged-id' -H 'x-mizan-anything: x')
check "spoofed request accepted only as the token's customer: OK (0), got $st" [ "$st" = 0 ]
actors=$(hdr echo-h-x-mizan-actor | tr '\n' ' ')
check "x-mizan-actor upstream is exactly one value, from the token: '$actors'" [ "$actors" = "customer:login-0001 " ]
check "x-mizan-client-id upstream is the consumer: '$(hdr echo-h-x-mizan-client-id)'" [ "$(hdr echo-h-x-mizan-client-id)" = mobile-app ]
check "x-mizan-service and x-mizan-anything removed" bash -c '! LC_ALL=C grep -a -i -E "^echo-h-x-mizan-(service|anything):" "$1"' _ "$work/out"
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
check "Keycloak's JWKS publishes the key Kong pins (RSA modulus equal)" bash -c '[ -n "$1" ] && [ "$1" = "$2" ]' _ "$n_kc" "$n_pin"
resp=$(staff_token ops1 no)
check "password without TOTP: Keycloak refuses ($(printf '%s' "$resp" | field error))" bash -c '[[ $1 != *access_token* ]]' _ "$resp"
resp=$(staff_token compliance1)
STOK=$(printf '%s' "$resp" | field access_token)
check "compliance1: password + TOTP gives a token" [ -n "$STOK" ]
c=$(printf '%s' "$STOK" | claims)
life=$(( $(printf '%s' "$c" | sed -n 's/.*"exp":\([0-9]*\).*/\1/p') - $(printf '%s' "$c" | sed -n 's/.*"iat":\([0-9]*\).*/\1/p') ))
check "staff access token lives ${life}s (realm: 300)" [ "$life" = 300 ]
staff() { call staff.localhost "$@"; }
st=$(staff "$SVC_CUSTOMERS/ResolveScreeningMatch" -H "authorization: Bearer $STOK" -H 'x-mizan-actor: user:someone-else' -H 'x-mizan-client-id: evil')
check "compliance1 on ResolveScreeningMatch: OK, got $st" [ "$st" = 0 ]
check "actor upstream from the token: '$(hdr echo-h-x-mizan-actor)'" [ "$(hdr echo-h-x-mizan-actor | tr '\n' ' ')" = "user:0198b000-0000-7000-8000-000000000002 " ]
check "client id upstream is the OIDC client: '$(hdr echo-h-x-mizan-client-id)'" [ "$(hdr echo-h-x-mizan-client-id)" = mizan-edge-check ]
check "Kong presented the console certificate to customers: '$(hdr echo-client-cn)'" [ "$(hdr echo-client-cn)" = console ]
ATOK=$(staff_token analyst1 | field access_token)
st=$(staff "$SVC_CUSTOMERS/ResolveScreeningMatch" -H "authorization: Bearer $ATOK")
check "analyst1 on ResolveScreeningMatch (needs compliance-officer): PERMISSION_DENIED (7), got $st" [ "$st" = 7 ]
st=$(staff "$SVC_CUSTOMERS/ListScreeningCases" -H "authorization: Bearer $ATOK")
check "analyst1 on ListScreeningCases: OK (0), got $st, actor '$(hdr echo-h-x-mizan-actor)'" [ "$st" = 0 ]
st=$(staff "$SVC_CUSTOMERS/ListScreeningCases");                                           check "no token: refused (16), got $st" [ "$st" = 16 ]
st=$(staff "$SVC_CUSTOMERS/ListScreeningCases" -H "authorization: Bearer $CTOK");          check "a customer token on a staff route: refused (acl, 7), got $st" [ "$st" = 7 ]
stc() { printf '{"iss":"%s","sub":"0198b000-0000-7000-8000-000000000002","typ":"Bearer","aud":"%s","azp":"mizan-console","realm_access":{"roles":["compliance-officer"]},"iat":%d,"exp":%d}' "$ISS_STAFF" "$1" "$2" "$3"; }
st=$(staff "$SVC_CUSTOMERS/ListScreeningCases" -H "authorization: Bearer $(jwt .secrets/keycloak_realm_rsa.key "$(stc mizan-staff-api $((now-400)) $((now-100)))")")
check "expired staff token (realm key): refused (16), got $st" [ "$st" = 16 ]
st=$(staff "$SVC_CUSTOMERS/ListScreeningCases" -H "authorization: Bearer $(jwt "$work/forger.key" "$(stc mizan-staff-api "$now" $((now+300)))")")
check "forged staff token (right iss, another key): refused (16), got $st" [ "$st" = 16 ]
st=$(staff "$SVC_CUSTOMERS/ListScreeningCases" -H "authorization: Bearer $(jwt .secrets/keycloak_realm_rsa.key "$(stc some-other-api "$now" $((now+300)))")")
check "staff token for another audience: refused (16), got $st" [ "$st" = 16 ]
st=$(staff "$SVC_CUSTOMERS/ListScreeningCases" -H "authorization: Bearer $(jwt .secrets/keycloak_realm_rsa.key "$(stc mizan-staff-api "$now" $((now+3600)))")")
check "staff token living 1 h (> 10 min maximum): refused (16), got $st" [ "$st" = 16 ]

echo
echo "edge-check: $pass passed, $fail failed"
[ "$fail" = 0 ]
