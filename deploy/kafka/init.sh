#!/bin/sh
# Topics and ACLs for the local broker. Idempotent: run as often as you like
# (`make kafka-init`). It runs inside the broker container as the broker's
# own principal (User:kafka, the only super user), over the internal listener.
#
# Rules (docs/runbooks/kafka.md has the matrix):
#   - a service WRITEs only its own topic <service>.events.v1
#   - a consumer READs only the topics it needs, with a group named
#     <service>.<anything> (ACL on the group prefix "<service>.")
#   - nobody gets CREATE, DELETE, ALTER or cluster rights; topics are made here.
set -eu

BOOTSTRAP=localhost:9092
CFG=/tmp/tls/admin.properties
BIN=/opt/kafka/bin
RETENTION_MS=604800000 # 7 days

topics="ledger.events.v1 customers.events.v1 payments.events.v1 cards.events.v1"

for t in $topics; do
  "$BIN/kafka-topics.sh" --bootstrap-server "$BOOTSTRAP" --command-config "$CFG" \
    --create --if-not-exists --topic "$t" --partitions 3 --replication-factor 1 \
    --config retention.ms="$RETENTION_MS" --config cleanup.policy=delete \
    --config min.insync.replicas=1
  # --create --if-not-exists does not change an existing topic, so re-assert.
  "$BIN/kafka-configs.sh" --bootstrap-server "$BOOTSTRAP" --command-config "$CFG" \
    --alter --entity-type topics --entity-name "$t" \
    --add-config retention.ms="$RETENTION_MS",cleanup.policy=delete >/dev/null
done

acl() { "$BIN/kafka-acls.sh" --bootstrap-server "$BOOTSTRAP" --command-config "$CFG" --force --add "$@" >/dev/null; }

# producers: each service writes its own topic
for s in ledger customers payments cards; do
  acl --allow-principal "User:$s" --operation Write --operation Describe --topic "$s.events.v1"
  # Kafka 4 producers are idempotent by default (no duplicates on retry, which
  # the outbox publisher relies on); that needs this one cluster operation.
  acl --allow-principal "User:$s" --operation IdempotentWrite --cluster
done

# consumers: topic READ and a group prefix
consume() { # service topic...
  svc="$1"; shift
  for t in "$@"; do
    acl --allow-principal "User:$svc" --operation Read --operation Describe --topic "$t"
  done
  acl --allow-principal "User:$svc" --operation Read --group "$svc." --resource-pattern-type prefixed
}
consume aml ledger.events.v1 customers.events.v1 payments.events.v1
consume payments ledger.events.v1 customers.events.v1
consume customers payments.events.v1

# Kafka UI (make kafka-ui, local only): read every topic and see every
# consumer group's offsets, never write. Its own consumers use groups under
# "kafbat-ui" / "kafka-ui".
acl --allow-principal "User:kafkaui" --operation Read --operation Describe --operation DescribeConfigs --topic '*'
acl --allow-principal "User:kafkaui" --operation Describe --group '*'
acl --allow-principal "User:kafkaui" --operation Read --group kafbat-ui --resource-pattern-type prefixed
acl --allow-principal "User:kafkaui" --operation Read --group kafka-ui --resource-pattern-type prefixed
acl --allow-principal "User:kafkaui" --operation Describe --operation DescribeConfigs --cluster

echo "kafka-init: topics and ACLs in place"
"$BIN/kafka-acls.sh" --bootstrap-server "$BOOTSTRAP" --command-config "$CFG" --list
