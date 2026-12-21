#!/bin/sh
# Postgres refuses a server key that is group or world readable, and bind
# mounts keep the host owner. Copy the certs into a postgres-owned directory
# with the right modes, then hand over to the stock entrypoint.
set -eu
install -d -m 0700 -o postgres -g postgres /var/lib/postgresql/tls
install -m 0600 -o postgres -g postgres /certs-src/postgres.key /var/lib/postgresql/tls/server.key
install -m 0644 -o postgres -g postgres /certs-src/postgres.crt /var/lib/postgresql/tls/server.crt
install -m 0644 -o postgres -g postgres /certs-src/ca.crt /var/lib/postgresql/tls/ca.crt
exec docker-entrypoint.sh "$@"
