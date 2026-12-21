#!/usr/bin/env bash
# Mint a customer token for the demo: deploy/kong/customer-token.sh SUBJECT [TTL_SECONDS]
# RS256, iss mizan-customer-idp-demo, aud mizan-customer-api, signed with .secrets/customer_idp_rsa.key
# (make secrets); Kong holds the public key. Stands in for the bank's customer
# identity service, which Mizan does not build. DEMO ONLY. Kong refuses a
# token that lives longer than 15 minutes; customers and payments refuse
# one without aud mizan-customer-api (Kong cannot check aud).
#
# SUBJECT is the person's login subject at the identity service, NOT a
# customer id: it exists before the customer does. Kong forwards it as
# x-mizan-actor customer:<SUBJECT>; customers binds it to the customer the
# person creates (CreateCustomer) and every other service asks customers
# which customer it is (ResolveCustomerActor, issue #123). Use the same
# subject to onboard and then to pay.
set -euo pipefail
cd "$(dirname "$0")/../.."
sub=${1:?usage: $0 SUBJECT [TTL_SECONDS]} ttl=${2:-300}
[[ $sub =~ ^[A-Za-z0-9_.-]{1,64}$ ]] || { echo "customer-token: subject must match [A-Za-z0-9_.-]{1,64}" >&2; exit 1; }
b64url() { openssl base64 -A | tr '+/' '-_' | tr -d '='; }
now=$(date +%s)
h=$(printf '{"alg":"RS256","typ":"JWT"}' | b64url)
p=$(printf '{"iss":"mizan-customer-idp-demo","aud":"mizan-customer-api","sub":"%s","iat":%d,"exp":%d}' "$sub" "$now" $((now + ttl)) | b64url)
s=$(printf '%s.%s' "$h" "$p" | openssl dgst -sha256 -sign .secrets/customer_idp_rsa.key | b64url)
printf '%s.%s.%s\n' "$h" "$p" "$s"
