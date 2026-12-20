#!/bin/sh
# Kafka reads a PEM keystore as one file holding the private key and the
# certificate chain. The key and certificate are separate read-only mounts, so
# this joins them into a private, in-memory copy (/tmp is a tmpfs) and writes
# the client properties the broker's own tools use for the health check and
# the init step. The broker's certificate CN is "kafka", the one super user.
# Then it hands over to the stock entrypoint.
set -eu
umask 077
install -d -m 0700 /tmp/tls
cat /certs/kafka.key /certs/kafka.crt > /tmp/tls/kafka.pem
cat > /tmp/tls/admin.properties <<'PROPS'
security.protocol=SSL
ssl.enabled.protocols=TLSv1.3
ssl.protocol=TLSv1.3
ssl.keystore.type=PEM
ssl.keystore.location=/tmp/tls/kafka.pem
ssl.truststore.type=PEM
ssl.truststore.location=/certs/ca.crt
ssl.endpoint.identification.algorithm=https
PROPS
exec /__cacert_entrypoint.sh /etc/kafka/docker/run "$@"
