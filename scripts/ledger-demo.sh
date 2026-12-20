#!/usr/bin/env bash
# Ledger demo against the running local stack (make up, then make demo).
#
# grpcurl comes from a pinned image and runs in the ledger container's network
# namespace, so "localhost:9090" is the ledger and matches its certificate's
# names. Every call authenticates with a client certificate from .certs/: the
# certificate's CN is the calling service. The contract is read from
# bin/ledger.protoset (make ledger-protoset); gRPC reflection stays off.
#
# Fixed account codes and idempotency keys make a second run safe: it replays
# the first run's results instead of moving money twice.
set -uo pipefail
cd "$(dirname "$0")/.."

GRPCURL=fullstorydev/grpcurl:v1.9.3@sha256:085e183ca334eb4e81ca81ee12cbb2b2737505d1d77f5e33dabc5d066593d998
SVC=mizan.ledger.v1.LedgerService
LEDGER=$(docker compose --profile core ps -q ledger)
[ -n "$LEDGER" ] || { echo "demo: the ledger is not running (make up)"; exit 1; }
[ -f bin/ledger.protoset ] || { echo "demo: bin/ledger.protoset missing (make ledger-protoset)"; exit 1; }

# call SERVICE METHOD JSON: SERVICE is the certificate to present ("none" for no
# client certificate). Prints the response or the error; returns grpcurl's status.
call() {
  local who=$1 method=$2 body=$3 cert=()
  [ "$who" = none ] || cert=(-cert "/certs/$who.crt" -key "/certs/$who.key")
  printf '%s' "$body" | docker run --rm -i --network "container:$LEDGER" \
    -v "$PWD/bin/ledger.protoset:/ledger.protoset:ro" -v "$PWD/.certs:/certs:ro" \
    "$GRPCURL" -connect-timeout 5 -protoset /ledger.protoset -cacert /certs/ca.crt ${cert[@]+"${cert[@]}"} \
    -H 'x-mizan-actor: system:demo' -d @ localhost:9090 "$method" 2>&1
}
step() { printf '\n== %s\n' "$*"; }
# id OUTPUT: the first "id" in a JSON response (the account or transaction id).
id() { printf '%s' "$1" | sed -n 's/^ *"id": "\([^"]*\)".*/\1/p' | head -1; }
need() { [ -n "$2" ] || { echo "demo: no id in the $1 response, stopping"; exit 1; }; }

CUST_A=0198a000-0000-7000-8000-00000000000a
CUST_B=0198a000-0000-7000-8000-00000000000b

step "customers opens customer account A (liability, debits within credits)"
out=$(call customers $SVC/OpenAccount '{"code":"cust:'$CUST_A':AED","type":"ACCOUNT_TYPE_LIABILITY","account_class":"ACCOUNT_CLASS_CUSTOMER","currency":"AED","customer_id":"'$CUST_A'","product_code":"current","balance_limit":"BALANCE_LIMIT_DEBITS_WITHIN_CREDITS"}')
echo "$out"; A=$(id "$out"); need A "$A"

step "customers opens customer account B"
out=$(call customers $SVC/OpenAccount '{"code":"cust:'$CUST_B':AED","type":"ACCOUNT_TYPE_LIABILITY","account_class":"ACCOUNT_CLASS_CUSTOMER","currency":"AED","customer_id":"'$CUST_B'","product_code":"current","balance_limit":"BALANCE_LIMIT_DEBITS_WITHIN_CREDITS"}')
echo "$out"; B=$(id "$out"); need B "$B"

step "product opens the settlement account at the rail (asset): only product (bank set-up) may"
out=$(call product $SVC/OpenAccount '{"code":"settlement:demo:AED","type":"ACCOUNT_TYPE_ASSET","account_class":"ACCOUNT_CLASS_SETTLEMENT","currency":"AED","balance_limit":"BALANCE_LIMIT_NONE"}')
echo "$out"; S=$(id "$out"); need S "$S"

step "payments posts payment_in: 1,000.00 AED arrives from another bank into A (debit settlement, credit A)"
call payments $SVC/Post '{"idempotency_key":"demo-fund-a","code":"payment_in","description":"Demo funding","external_ref":"demo-e2e-1","counterparty_ref":"AE07****1234","entries":[{"account_id":"'$S'","side":"ENTRY_SIDE_DEBIT","amount_minor":100000,"currency":"AED"},{"account_id":"'$A'","side":"ENTRY_SIDE_CREDIT","amount_minor":100000,"currency":"AED"}]}'

step "payments posts a transfer: A pays B 250.00 AED"
call payments $SVC/Post '{"idempotency_key":"demo-transfer-1","code":"transfer","description":"Demo transfer","external_ref":"demo-e2e-2","entries":[{"account_id":"'$A'","side":"ENTRY_SIDE_DEBIT","amount_minor":25000,"currency":"AED"},{"account_id":"'$B'","side":"ENTRY_SIDE_CREDIT","amount_minor":25000,"currency":"AED"}]}'

step "payments creates a hold on A: card_auth 100.00 AED (money reserved, not moved)"
out=$(call payments $SVC/CreateHold '{"idempotency_key":"demo-hold-1","code":"card_auth","description":"Demo card auth","external_ref":"demo-auth-1","entries":[{"account_id":"'$A'","side":"ENTRY_SIDE_DEBIT","amount_minor":10000,"currency":"AED"},{"account_id":"'$S'","side":"ENTRY_SIDE_CREDIT","amount_minor":10000,"currency":"AED"}]}')
echo "$out"; H=$(id "$out"); need hold "$H"

step "balances of A while the hold is open: posted 750.00, pending 100.00, available 650.00"
call payments $SVC/GetAccount '{"account_id":"'$A'"}'

step "payments settles the hold for 60.00 AED (the other 40.00 is released)"
call payments $SVC/SettleHold '{"idempotency_key":"demo-settle-1","code":"card_auth","pending_id":"'$H'","amount_minor":6000,"description":"Demo capture"}'

step "balances of A after settling: posted 690.00, nothing pending"
call payments $SVC/GetAccount '{"account_id":"'$A'"}'
step "balances of B: posted 250.00"
call payments $SVC/GetAccount '{"account_id":"'$B'"}'

step "entries of A, newest first (payments may list entries)"
call payments $SVC/ListEntries '{"account_id":"'$A'"}'

step "REFUSAL 1: simulators has a valid certificate but may not call Post -> PERMISSION_DENIED"
call simulators $SVC/Post '{"idempotency_key":"demo-intruder","code":"transfer","entries":[{"account_id":"'$A'","side":"ENTRY_SIDE_DEBIT","amount_minor":1,"currency":"AED"},{"account_id":"'$B'","side":"ENTRY_SIDE_CREDIT","amount_minor":1,"currency":"AED"}]}'

step "REFUSAL 2: no client certificate -> the TLS handshake is refused, no RPC reaches the ledger"
call none $SVC/GetAccount '{"account_id":"'$A'"}'
echo "(grpcurl exit status $?)"

printf '\nDone. Account ids: A=%s B=%s settlement=%s\n' "$A" "$B" "$S"
