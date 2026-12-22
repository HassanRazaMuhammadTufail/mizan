#!/usr/bin/env bash
# Proves the broker's TLS and ACLs from the outside (`make kafka-check`).
# Needs the broker running and `make kafka-init` done. Clients are the broker
# image's own CLI tools in throwaway containers that share the broker's network
# namespace (so they reach the published listener as localhost:9093, like a host
# client would), each with a client certificate from .certs/. Client key and
# certificate are joined into PEM keystores under .certs/kafka-check/, which is
# git-ignored and removed on exit. Exit 0 only if every expectation holds.
#
# It may run against a stack in use. It leaves one plain-text record on
# payments.events.v1 each time, which is not an event envelope: a running AML
# consumer records it as undecodable in its dead-letter table and goes on.
set -uo pipefail

CERTS="${CERTS_DIR:-.certs}"
CERTS="$(cd "$CERTS" && pwd)"
ctr="$(docker compose --profile events ps -q kafka)"
[ -n "$ctr" ] || { echo "kafka-check: broker is not running (make kafka-up)"; exit 1; }
image="$(docker inspect -f '{{.Config.Image}}' "$ctr")"
work="$CERTS/kafka-check"
rm -rf "$work"; mkdir -p "$work"; chmod 700 "$work"
trap 'rm -rf "$work"' EXIT
umask 077

BOOT=localhost:9093
TOPIC_P=payments.events.v1
TOPIC_L=ledger.events.v1
TOPIC_C=customers.events.v1
msg="check-$(date +%s)-$$"
fails=0

# props NAME KEYFILE CRTFILE -> $work/NAME.properties (PEM keystore: key + chain)
props() {
  local name="$1" key="${2:-}" crt="${3:-}"
  {
    echo "security.protocol=SSL"
    echo "ssl.enabled.protocols=TLSv1.3"
    echo "default.api.timeout.ms=15000"
    echo "request.timeout.ms=10000"
    echo "ssl.truststore.type=PEM"
    echo "ssl.truststore.location=/certs/ca.crt"
    if [ -n "$key" ]; then
      cat "$key" "$crt" > "$work/$name.pem"
      echo "ssl.keystore.type=PEM"
      echo "ssl.keystore.location=/certs/kafka-check/$name.pem"
    fi
  } > "$work/$name.properties"
}

# tool NAME ARGS... : run /opt/kafka/bin/NAME.sh in a throwaway client container
tool() {
  local t="$1"; shift
  docker run --rm -i --user "$(id -u):$(id -g)" --network "container:$ctr" \
    -v "$CERTS:/certs:ro" -e KAFKA_HEAP_OPTS="-Xmx128m" \
    --entrypoint "/opt/kafka/bin/$t.sh" "$image" "$@"
}

# expect_ok LABEL OUTPUT_FILE RC [PATTERN] ; expect_denied LABEL OUTPUT RC PATTERN
verdict() { # label want(ok|fail) rc outfile pattern
  local label="$1" want="$2" rc="$3" out="$4" pat="${5:-}" good=0
  if [ "$want" = ok ]; then
    [ "$rc" -eq 0 ] && { [ -z "$pat" ] || grep -qE -- "$pat" "$out"; } && good=1
  else
    grep -qE -- "$pat" "$out" && good=1
  fi
  if [ "$good" -eq 1 ]; then
    echo "PASS  $label"
    [ "$want" = fail ] && grep -E -m1 -- "$pat" "$out" | sed 's/^/        /' | cut -c1-200
  else
    echo "FAIL  $label (exit $rc, wanted $want${pat:+, pattern \"$pat\"})"; sed 's/^/        /' "$out" | tail -8
    fails=$((fails + 1))
  fi
}

produce() { # principal topic -> rc, output in $out
  printf '%s\n' "$3" | docker run --rm -i --user "$(id -u):$(id -g)" --network "container:$ctr" \
    -v "$CERTS:/certs:ro" -e KAFKA_HEAP_OPTS="-Xmx128m" --entrypoint /opt/kafka/bin/kafka-console-producer.sh "$image" \
    --bootstrap-server "$BOOT" --topic "$2" \
    --producer.config "/certs/kafka-check/$1.properties" \
    --producer-property delivery.timeout.ms=15000 --producer-property request.timeout.ms=10000 \
    --producer-property max.block.ms=15000 ${4:+--producer-property enable.idempotence=false} > "$out" 2>&1
}
# Reads until it has MAX records (default 1) or 20 s pass with none. The topic
# of a stack that has been used already holds events, so the one read that must
# see this run's message reads them all: timing out after them is not an error
# (the tool still exits 0).
consume() { # principal topic group [max]
  docker run --rm -i --user "$(id -u):$(id -g)" --network "container:$ctr" \
    -v "$CERTS:/certs:ro" -e KAFKA_HEAP_OPTS="-Xmx128m" --entrypoint /opt/kafka/bin/kafka-console-consumer.sh "$image" \
    --bootstrap-server "$BOOT" --topic "$2" --group "$3" --from-beginning \
    --max-messages "${4:-1}" --timeout-ms 20000 \
    --consumer.config "/certs/kafka-check/$1.properties" > "$out" 2>&1
}

for s in payments aml; do props "$s" "$CERTS/$s.key" "$CERTS/$s.crt"; done
props nocert

# A certificate for CN=payments from a CA the broker does not trust.
"${OPENSSL:-openssl}" genpkey -algorithm EC -pkeyopt ec_paramgen_curve:P-256 -out "$work/rogue-ca.key" 2>/dev/null
"${OPENSSL:-openssl}" req -x509 -new -key "$work/rogue-ca.key" -subj "/O=Rogue/CN=Rogue CA" -days 2 -out "$work/rogue-ca.crt" 2>/dev/null
"${OPENSSL:-openssl}" genpkey -algorithm EC -pkeyopt ec_paramgen_curve:P-256 -out "$work/rogue.key" 2>/dev/null
"${OPENSSL:-openssl}" req -new -key "$work/rogue.key" -subj "/O=Mizan Dev/CN=payments" -out "$work/rogue.csr" 2>/dev/null
"${OPENSSL:-openssl}" x509 -req -in "$work/rogue.csr" -CA "$work/rogue-ca.crt" -CAkey "$work/rogue-ca.key" \
  -CAcreateserial -days 2 -out "$work/rogue.crt" 2>/dev/null
props rogue "$work/rogue.key" "$work/rogue.crt"

out="$work/out.txt"

echo "== principals and topics (broker $BOOT, image $image)"

echo "== producers"
produce payments "$TOPIC_P" "$msg"; verdict "payments produces to $TOPIC_P" ok $? "$out"
produce payments "$TOPIC_L" x;      verdict "payments produces to $TOPIC_L is denied" fail $? "$out" "TopicAuthorizationException|Not authorized"
produce payments "$TOPIC_C" x;      verdict "payments produces to $TOPIC_C is denied" fail $? "$out" "TopicAuthorizationException|Not authorized"
for t in "$TOPIC_L" "$TOPIC_P" "$TOPIC_C"; do
  produce aml "$t" x noidem;               verdict "aml produces to $t is denied" fail $? "$out" "TopicAuthorizationException|Not authorized"
done

echo "== consumers"
consume aml "$TOPIC_P" aml.check 1000000; verdict "aml consumes $TOPIC_P (group aml.check)" ok $? "$out" "$msg"
consume aml "$TOPIC_P" other.check; verdict "aml with group other.check is denied" fail $? "$out" "GroupAuthorizationException|Not authorized"
consume payments "$TOPIC_P" payments.check
                                    verdict "payments consumes its own topic $TOPIC_P is denied" fail $? "$out" "TopicAuthorizationException|Not authorized"

echo "== transport"
tool kafka-broker-api-versions --bootstrap-server "$BOOT" --command-config /certs/kafka-check/nocert.properties > "$out" 2>&1
verdict "client with no certificate is refused" fail $? "$out" "SSL handshake failed|disconnected|TimeoutException|Timed out"
tool kafka-broker-api-versions --bootstrap-server "$BOOT" --command-config /certs/kafka-check/rogue.properties > "$out" 2>&1
verdict "certificate from another CA is refused" fail $? "$out" "SSL handshake failed|disconnected|TimeoutException|Timed out"

# TLS 1.2 must be refused by the broker (host openssl, published port).
"${OPENSSL:-openssl}" s_client -connect "127.0.0.1:${KAFKA_PORT:-9093}" -tls1_2 -CAfile "$CERTS/ca.crt" </dev/null > "$out" 2>&1
if grep -qiE "alert protocol version|no protocols available|wrong version|handshake failure|alert internal error" "$out"; then
  echo "PASS  TLS 1.2 handshake is refused"; grep -iEm1 "alert|protocols available|wrong version" "$out" | sed 's/^/        /'
else
  echo "FAIL  TLS 1.2 handshake was not refused"; tail -5 "$out" | sed 's/^/        /'; fails=$((fails + 1))
fi

echo
if [ "$fails" -eq 0 ]; then echo "kafka-check: all expectations hold"; else echo "kafka-check: $fails failed"; exit 1; fi
