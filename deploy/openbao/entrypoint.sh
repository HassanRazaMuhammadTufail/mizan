#!/bin/sh
# Local OpenBao (ADR-007): dev mode, in memory, DEV ONLY.
#
# Runs as root only long enough to read the compose secrets, then starts the
# server as the openbao user. The root token goes to the server through the
# environment (BAO_DEV_ROOT_TOKEN_ID), never through compose or argv. Once the
# server answers, init.sh sets up transit; the health check passes only
# after that.
#
# Dev mode keeps everything in memory: a restart creates a new ledger-seal
# key, so signatures made before it no longer verify, and new customers keys,
# so ID numbers encrypted before it can no longer be decrypted.
set -eu

READY=/tmp/openbao-ready
rm -f "$READY"

read_secret() {
  [ -s "$1" ] || { echo "openbao: missing secret $1 (run make secrets)" >&2; exit 1; }
  tr -d '\r\n' < "$1"
}
BAO_DEV_ROOT_TOKEN_ID=$(read_secret /run/secrets/openbao_root_token)
ledger_token=$(read_secret /run/secrets/openbao_ledger_token)
# The customers service's token is optional so that a ledger-only setup (the
# seal integration test) still starts; compose always provides it.
customers_token=
if [ -e /run/secrets/openbao_customers_token ]; then
  customers_token=$(read_secret /run/secrets/openbao_customers_token)
fi
# The cards service's token, optional the same way.
cards_token=
if [ -e /run/secrets/openbao_cards_token ]; then
  cards_token=$(read_secret /run/secrets/openbao_cards_token)
fi
export BAO_DEV_ROOT_TOKEN_ID

# Dev mode prints the root token and unseal key at start. Mask them before
# they reach docker logs.
LOG=/tmp/openbao-log
rm -f "$LOG" && mkfifo -m 600 "$LOG"
while IFS= read -r line; do
  case "$line" in
    *"Root Token:"*) line="Root Token: [masked]" ;;
    *"Unseal Key:"*) line="Unseal Key: [masked]" ;;
  esac
  printf '%s\n' "$line"
done < "$LOG" &

# No token helper file; listen on all container interfaces (compose publishes
# the port on 127.0.0.1 only).
su-exec openbao bao server -dev -dev-no-store-token -dev-listen-address=0.0.0.0:8200 > "$LOG" 2>&1 &
server=$!
# Stop the server cleanly on docker stop, then exit with it.
trap 'kill -TERM "$server" 2>/dev/null; wait "$server"; exit 0' TERM INT

export BAO_ADDR=http://127.0.0.1:8200
i=0
until wget -q -O /dev/null "$BAO_ADDR/v1/sys/health"; do
  i=$((i + 1))
  [ "$i" -lt 60 ] || { echo "openbao: server did not start" >&2; kill "$server"; exit 1; }
  kill -0 "$server" 2>/dev/null || { echo "openbao: server exited" >&2; exit 1; }
  sleep 1
done

# The secrets are readable by root only, so pass them to init.sh here.
BAO_TOKEN=$BAO_DEV_ROOT_TOKEN_ID LEDGER_TOKEN=$ledger_token CUSTOMERS_TOKEN=$customers_token CARDS_TOKEN=$cards_token su-exec openbao /bin/sh /usr/local/share/openbao/init.sh \
  || { echo "openbao: init failed" >&2; kill "$server"; exit 1; }
touch "$READY"
echo "openbao: ready (dev mode, in memory: do not use outside local development)"

wait "$server"
