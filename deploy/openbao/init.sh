#!/bin/sh
# Sets up OpenBao for the ledger. Run by entrypoint.sh with BAO_ADDR,
# BAO_TOKEN (the root token) and LEDGER_TOKEN in the environment. Safe to
# run again.
#
#   transit/                    the transit engine
#   transit/keys/ledger-seal    ed25519, not exportable, no plaintext backup
#   policy ledger-seal          sign and verify with that key, nothing else
#   the ledger's token          policy ledger-seal only; its id comes from
#                               the openbao_ledger_token secret, so the
#                               ledger service can mount the same file
set -eu

if ! bao secrets list -format=json | grep -q '"transit/"'; then
  bao secrets enable transit >/dev/null
  echo "openbao: transit enabled"
fi

# Creating a key that exists is a no-op that keeps the old type, so check it.
bao write -f transit/keys/ledger-seal type=ed25519 exportable=false allow_plaintext_backup=false >/dev/null
type=$(bao read -field=type transit/keys/ledger-seal)
[ "$type" = ed25519 ] || { echo "openbao: transit/keys/ledger-seal is $type, want ed25519" >&2; exit 1; }
echo "openbao: key ledger-seal (ed25519) ready"

bao policy write ledger-seal /usr/local/share/openbao/ledger-seal-policy.hcl >/dev/null
echo "openbao: policy ledger-seal written"

# Token values travel through stdin ("-"), never argv.
ledger_token=${LEDGER_TOKEN:-}
[ -n "$ledger_token" ] || { echo "openbao: openbao_ledger_token is empty" >&2; exit 1; }
if printf '%s' "$ledger_token" | bao write -format=json auth/token/lookup token=- >/dev/null 2>&1; then
  echo "openbao: ledger token exists"
else
  # Orphan, so it outlives nothing it depends on; no default policy, so it
  # cannot even look itself up. 768h is the dev server's maximum TTL; dev
  # mode loses the token on restart anyway and this script recreates it.
  printf '%s' "$ledger_token" | bao write auth/token/create id=- policies=ledger-seal \
    no_default_policy=true no_parent=true ttl=768h display_name=ledger-seal >/dev/null
  echo "openbao: ledger token created (policy ledger-seal)"
fi
