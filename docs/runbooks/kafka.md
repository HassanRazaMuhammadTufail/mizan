# Runbook: Kafka in the local stack

How to run the local Kafka broker, check its security, add a topic or an ACL,
and tear it down. Everything here is for a developer laptop: one node, no
replication, throwaway certificates. It is not a deployment guide.

## What runs

| Container | What | Host port (127.0.0.1 only) |
|-----------|------|----------------------------|
| `kafka`   | `apache/kafka:4.1.1` (pinned by digest in `compose.yaml`), one node, KRaft (broker and controller in one process, no ZooKeeper) | 9093 (TLS) |

It is in the `events` compose profile, not `core`. The JVM needs about 0.7 GB
and nothing uses Kafka before the outbox publisher (phase 4, ADR-003), so
`make up` stays light. `make kafka-up` starts it. `make down` stops it too.

Memory: heap 256 MB to 384 MB (`KAFKA_HEAP_OPTS`), container limit 1 GB. A
768 MB limit was tried and the kernel killed the broker under the check
script's load (JVM non-heap, TLS buffers), so 1 GB is the working cap.

## Listeners and transport

| Listener   | Port | Reachable from | Use |
|------------|------|----------------|-----|
| CLIENT     | 9093 | the host, `127.0.0.1` only; advertised as `localhost:9093` | applications and tools on the host |
| INTERNAL   | 9092 | the compose network only (`kafka:9092`); also the inter-broker listener | other containers, the init step, the health check |
| CONTROLLER | 9094 | the compose network only | KRaft quorum |

There is no plaintext listener. All three listeners are TLS and require a
client certificate (mutual TLS) from the repo's CA (`make certs`). Protocol is
TLS 1.3 only (`ssl.enabled.protocols=TLSv1.3`; the JVM is OpenJDK 21, which
supports it). A TLS 1.2 handshake is refused, and `make kafka-check` proves it.

The controller and inter-broker listeners are internal-only and also use mutual
TLS, with the broker's own certificate (`.certs/kafka.crt`, CN `kafka`). The
broker's certificate names are `kafka`, `localhost`; the host listener is
advertised as `localhost`, so clients verify the host name.

The PEM key and certificate are mounted read-only and joined into a keystore
in a tmpfs (`/tmp/tls`) at start (`deploy/kafka/entrypoint.sh`). No JKS file
exists and no password is needed. Clients can use PEM too:

```properties
security.protocol=SSL
ssl.enabled.protocols=TLSv1.3
ssl.keystore.type=PEM
ssl.keystore.location=<key and certificate concatenated: cat .certs/payments.key .certs/payments.crt>
ssl.truststore.type=PEM
ssl.truststore.location=.certs/ca.crt
```

## Identity and authorisation

The principal is the certificate's CN: `ssl.principal.mapping.rules` maps
`O=Mizan Dev,CN=payments` to `User:payments`. There is no default rule, so a
certificate without a CN has no principal and is refused.

`StandardAuthorizer` with `allow.everyone.if.no.acl.found=false`: no ACL, no
access. The only super user is `User:kafka` (the broker's own certificate).
`make certs` makes one certificate per service (`ledger`, `customers`,
`payments`, `aml`, ...); no admin certificate other than the broker's exists.
Topics are not auto-created, and no service has CREATE, DELETE, ALTER or
cluster rights. Topics and ACLs are made by `deploy/kafka/init.sh`, which
runs inside the broker container as `User:kafka`.

### Topics

| Topic | Partitions | Replication | Retention | Producer |
|-------|-----------|-------------|-----------|----------|
| `ledger.events.v1`    | 3 | 1 | 7 days (`cleanup.policy=delete`) | `ledger` |
| `customers.events.v1` | 3 | 1 | 7 days | `customers` |
| `payments.events.v1`  | 3 | 1 | 7 days | `payments` |
| `cards.events.v1`     | 3 | 1 | 7 days | `cards` |

Replication 1 and `min.insync.replicas=1` because there is one node. Three
partitions keep per-aggregate ordering (the outbox keys by aggregate id) while
leaving room for a consumer group of more than one.

### ACL matrix

W = WRITE, R = READ, D = DESCRIBE (all ALLOW; everything else is denied).

| Principal | `ledger.events.v1` | `customers.events.v1` | `payments.events.v1` | Groups | Cluster |
|-----------|--------------------|-----------------------|----------------------|--------|---------|
| `ledger`    | W, D | - | - | - | IdempotentWrite |
| `customers` | -    | W, D | R, D | prefix `customers.` R | IdempotentWrite |
| `payments`  | R, D | R, D | W, D | prefix `payments.` R | IdempotentWrite |
| `aml`       | R, D | R, D | R, D | prefix `aml.` R | - |
| `kafka` (broker) | super user | | | | |

A service writes only its own topic. A consumer uses a group id that starts
with its own name and a dot (`aml.alerts`, `payments.inbox`); a group like
`other.x` is denied. IdempotentWrite is needed because Kafka 4 producers are
idempotent by default, which the outbox publisher relies on to avoid duplicates
on retry. `aml` never produces, so it has none. When a service or topic is
added, extend `deploy/kafka/init.sh` and this table together.

## Start, check, stop

```bash
make secrets certs        # once; kafka.crt and kafka.key are created with the others
make kafka-up             # starts the broker, waits until healthy, runs kafka-init
make kafka-check          # proves the security claims below
make kafka-init           # re-run any time: topics and ACLs are idempotent
make down V=1             # stop everything and delete the volumes (kafkadata too)
```

With another Compose project on the machine, set `COMPOSE_PROJECT_NAME` as in
the ledger runbook.

`make kafka-check` (`deploy/kafka/check.sh`) uses the broker image's own CLI in
throwaway containers that join the broker's network namespace and connect to
the published `localhost:9093`, each with a client certificate from `.certs/`.
Client keystores are written to `.certs/kafka-check/` (git-ignored) and
removed on exit. It expects, and exits non-zero unless it sees:

- `payments` produces to `payments.events.v1`: accepted.
- `payments` produces to `ledger.events.v1` or `customers.events.v1`: `TopicAuthorizationException`.
- `aml` produces to any topic: `TopicAuthorizationException`.
- `aml` consumes `payments.events.v1` with group `aml.check`: gets the message.
- `aml` with group `other.check`: `GroupAuthorizationException`.
- `payments` consumes its own topic: denied (it only writes it).
- A client with no certificate: handshake refused.
- A client with a `CN=payments` certificate from another CA: handshake refused.
- A TLS 1.2 handshake: refused (`protocol version` alert).

It takes a few minutes: every check starts a JVM.

It can run against a stack in use: it changes no topic, ACL or group a service
uses. It does leave one plain-text record on `payments.events.v1` per run,
which is not an event envelope. A running AML consumer writes it to its
dead-letter table as `undecodable` and goes on. In CI it is the last step of
the nightly stack workflow's smoke job (`.github/workflows/stack.yml`), after
`make smoke` has put real events on the topic.

## Looking at topics: Kafka UI

`make kafka-ui` (after `make up`) starts Kafka UI (kafbat v1.5.0, profile
`kafka-ui`) on http://127.0.0.1:8090: topics, their messages, consumer
groups and their lag, ACLs. It is read-only twice over: the cluster is
configured read-only in the UI, and its principal `User:kafkaui` (its own
certificate) may only read and describe topics, describe groups and the
cluster, and read its own browsing groups (`kafbat-ui*`, `kafka-ui*`);
`deploy/kafka/init.sh` grants exactly that. No login: it listens on
127.0.0.1 only. Stop it with `docker compose --profile kafka-ui stop kafka-ui`.

Values show through the raw protobuf decoder: each field by number with
its value, the envelope's payload as its type URL and its fields, nested.
`proto/mizan/events/v1/envelope.proto` and the `*_events.proto` files give
the names (1 event_id, 5 event_type, 9 payload, ...). The headers carry
`event-type`, `event-id` and `aggregate-type` in plain text. Kafka UI's
schema-aware protobuf decoder is not used: it cannot open the envelope's
`google.protobuf.Any` payload ("Cannot find type for url").

## Troubleshooting

- `kafka-up` times out waiting for health: `docker compose --profile events logs kafka`. A changed `CLUSTER_ID` with an old `kafkadata` volume fails at start; `make down V=1` clears it.
- Container exits with code 137 and `OOMKilled` true: the memory limit is too low for the machine's load; raise `mem_limit` in `compose.yaml`.
- A client gets `SSL handshake failed`: the certificate is not from `.certs/ca.crt`, has expired (`make certs FORCE=1` after deleting `.certs`), or the client asks for TLS 1.2 or no certificate.
- A client connects but gets `TopicAuthorizationException` or `GroupAuthorizationException`: check the matrix; list ACLs with `docker compose --profile events exec kafka /opt/kafka/bin/kafka-acls.sh --bootstrap-server localhost:9092 --command-config /tmp/tls/admin.properties --list`.
- If you run from another project directory or on Linux, `.certs/kafka.key` is 0600 and the broker runs as uid 1000 (`appuser`); `chmod 644 .certs/kafka.key` for the local run, as for the ledger.
