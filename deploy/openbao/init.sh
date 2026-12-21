#!/bin/sh
# Sets up OpenBao for the ledger, the customers service and the cards
# service. Run by entrypoint.sh with BAO_ADDR, BAO_TOKEN (the root token),
# LEDGER_TOKEN and optionally CUSTOMERS_TOKEN and CARDS_TOKEN in the
# environment. Safe to run again.
#
#   transit/                        the transit engine
#   transit/keys/ledger-seal        ed25519, not exportable, no plaintext backup
#   transit/keys/customers-pii      aes256-gcm96, not exportable, no plaintext
#                                   backup: the key that wraps the per-record
#                                   data keys of encrypted ID numbers
#   transit/keys/customers-index    hmac, not exportable, no plaintext backup:
#                                   the blind index key, separate from the
#                                   encryption key so neither can stand in for
#                                   the other
#   transit/keys/cards-pan          aes256-gcm96, not exportable, no plaintext
#                                   backup: wraps the per-card data keys of the
#                                   card token vault (internal/cards/tokens)
#   transit/keys/cards-index        hmac, not exportable, no plaintext backup:
#                                   the card number blind index key
#   policy ledger-seal              sign and verify with ledger-seal, nothing else
#   policy customers-pii            datakey, decrypt and rewrap with
#                                   customers-pii and hmac with customers-index,
#                                   nothing else
#   the ledger's token              policy ledger-seal only; its id comes from
#                                   the openbao_ledger_token secret, so the
#                                   ledger service can mount the same file
#   the customers service's token   policy customers-pii only, from the
#                                   openbao_customers_token secret (skipped
#                                   when CUSTOMERS_TOKEN is empty)
#   policy cards-tokenize           datakey with cards-pan and hmac with
#                                   cards-index, nothing else (no decrypt)
#   the cards service's token       policy cards-tokenize only, from the
#                                   openbao_cards_token secret (skipped when
#                                   CARDS_TOKEN is empty). The detokenising
#                                   side (cards-detokenize) has no service yet.
set -eu

DIR=/usr/local/share/openbao

if ! bao secrets list -format=json | grep -q '"transit/"'; then
  bao secrets enable transit >/dev/null
  echo "openbao: transit enabled"
fi

# Creating a key that exists is a no-op that keeps the old type, so check it.
# Keys are never exportable, never backed up in plaintext, and cannot be
# deleted (deletion_allowed stays false).
transit_key() { # name type [extra args]
  name=$1 type=$2
  shift 2
  bao write -f "transit/keys/$name" type="$type" exportable=false allow_plaintext_backup=false "$@" >/dev/null
  got=$(bao read -field=type "transit/keys/$name")
  [ "$got" = "$type" ] || { echo "openbao: transit/keys/$name is $got, want $type" >&2; exit 1; }
  got=$(bao read -field=exportable "transit/keys/$name")
  [ "$got" = false ] || { echo "openbao: transit/keys/$name is exportable" >&2; exit 1; }
  echo "openbao: key $name ($type) ready"
}

# A token with exactly one policy. Token values travel through stdin ("-"),
# never argv.
service_token() { # token policy display-name
  token=$1 policy=$2 display=$3
  if printf '%s' "$token" | bao write -format=json auth/token/lookup token=- >/dev/null 2>&1; then
    echo "openbao: $display token exists"
  else
    # Orphan, so it outlives nothing it depends on; no default policy, so it
    # cannot even look itself up. 768h is the dev server's maximum TTL; dev
    # mode loses the token on restart anyway and this script recreates it.
    printf '%s' "$token" | bao write auth/token/create id=- policies="$policy" \
      no_default_policy=true no_parent=true ttl=768h display_name="$display" >/dev/null
    echo "openbao: $display token created (policy $policy)"
  fi
}

transit_key ledger-seal ed25519
transit_key customers-pii aes256-gcm96
transit_key customers-index hmac key_size=32
transit_key cards-pan aes256-gcm96
transit_key cards-index hmac key_size=32

bao policy write ledger-seal "$DIR/ledger-seal-policy.hcl" >/dev/null
echo "openbao: policy ledger-seal written"

ledger_token=${LEDGER_TOKEN:-}
[ -n "$ledger_token" ] || { echo "openbao: openbao_ledger_token is empty" >&2; exit 1; }
service_token "$ledger_token" ledger-seal ledger-seal

customers_token=${CUSTOMERS_TOKEN:-}
if [ -n "$customers_token" ]; then
  bao policy write customers-pii "$DIR/customers-pii-policy.hcl" >/dev/null
  echo "openbao: policy customers-pii written"
  service_token "$customers_token" customers-pii customers-pii
else
  echo "openbao: no openbao_customers_token secret; customers token not created"
fi

cards_token=${CARDS_TOKEN:-}
if [ -n "$cards_token" ]; then
  bao policy write cards-tokenize "$DIR/cards-tokenize-policy.hcl" >/dev/null
  echo "openbao: policy cards-tokenize written"
  service_token "$cards_token" cards-tokenize cards-tokenize
else
  echo "openbao: no openbao_cards_token secret; cards token not created"
fi
