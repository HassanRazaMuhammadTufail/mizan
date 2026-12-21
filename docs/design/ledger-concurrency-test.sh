#!/usr/bin/env bash
# Concurrency test for ledger schema v2. Starts a throwaway PostgreSQL 17
# container, builds the ledger database from the bootstrap and the goose
# migrations (as run-schema-tests.sh does), runs parallel transfers, holds and captures
# while day closes, hold expiry and the hot-account worker run alongside,
# then two targeted races. Ends with verify_ledger() as the auditor role.
#
#   docs/design/ledger-concurrency-test.sh [clients] [transactions-per-client]
#
# Seeded (pgbench --random-seed), so each client's sequence of requests is
# the same every run; how they interleave depends on the machine, so counts
# vary slightly between runs. The invariants must hold every time.
# This is a schema test, not the proof harness (ADR-008).
set -euo pipefail

CLIENTS=${1:-8}
TXNS=${2:-2500}
SEED=42
C=mizan-ledger-concurrency
DIR=$(cd "$(dirname "$0")" && pwd)
ROOT=$(cd "$DIR/../.." && pwd)
TMPD=$(mktemp -d)
PG_IMAGE=${PG_IMAGE:-postgres:17.12@sha256:1b1eb5b6a5814539681da4115da7c68dba070af277f94e0a771b05d3b2ff4b3a}
GO_IMAGE=${GO_IMAGE:-golang:1.27.5@sha256:3e9fdd830830e9c6005d172aefd8a14aa1fd193c9975c6cb244b7810173f6d1a}
GOOSE_PKG=github.com/pressly/goose/v3/cmd/goose@v3.30.2
GOOSE_TAGS='no_clickhouse no_libsql no_mssql no_mysql no_sqlite3 no_vertica no_ydb'

psql_su()  { docker exec -i "$C" psql -U postgres -d ledger -v ON_ERROR_STOP=1 -qtA "$@"; }
psql_svc() { docker exec -i "$C" psql -U ledger_svc -d ledger -v ON_ERROR_STOP=1 -qtA "$@"; }
# goose inside the database container's network, as the migration login.
goose() {
  docker run --rm --network "container:$C" -v "$ROOT/migrations:/migrations:ro" \
    -v mizan-gomod:/go/pkg/mod -v mizan-gocache:/root/.cache/go-build "$GO_IMAGE" \
    go run -tags "$GOOSE_TAGS" "$GOOSE_PKG" -dir /migrations/ledger postgres \
    "host=localhost dbname=ledger user=mizan_ledger_migrate sslmode=disable" "$@" 2>&1 \
    | grep -v '^go: downloading' || return "${PIPESTATUS[0]}"
}

docker rm -f "$C" >/dev/null 2>&1 || true
docker run -d --name "$C" -e POSTGRES_PASSWORD=test "$PG_IMAGE" >/dev/null
until docker logs "$C" 2>&1 | grep -q 'init process complete'; do sleep 1; done
until docker exec "$C" pg_isready -U postgres -q 2>/dev/null; do sleep 1; done
trap 'docker rm -f "$C" >/dev/null 2>&1 || true; rm -rf "$TMPD"' EXIT

echo "== $(docker exec "$C" postgres --version)"
cat "$ROOT/deploy/postgres/init/01-databases.sql" "$ROOT/deploy/postgres/init/02-ledger-roles.sql" \
  | docker exec -i "$C" psql -U postgres -v ON_ERROR_STOP=1 -q
goose up >/dev/null

# ---------------------------------------------------------------------------
# Setup: test logins for the service and the auditor (members of the group
# roles from the bootstrap), 10 funded customer accounts, load functions
# ---------------------------------------------------------------------------
psql_su >/dev/null <<'SQL'
CREATE ROLE ledger_svc LOGIN IN ROLE mizan_ledger_app;
CREATE ROLE ledger_audit LOGIN IN ROLE mizan_ledger_auditor;
CREATE SCHEMA load;
GRANT USAGE ON SCHEMA load TO PUBLIC;
CREATE TABLE load.results (outcome text NOT NULL);
GRANT INSERT, SELECT ON load.results TO PUBLIC;

-- Posts like the service: lock in id order (with the hold's accounts), insert.
CREATE FUNCTION load.post(p_code text, p_kind ledger.txn_kind, p_legs jsonb, p_opts jsonb DEFAULT '{}')
RETURNS uuid LANGUAGE plpgsql AS $$
DECLARE v_id uuid := gen_random_uuid(); v_ids uuid[]; l jsonb;
BEGIN
  SELECT coalesce(array_agg(a.id), '{}') INTO v_ids
  FROM jsonb_array_elements(p_legs) x JOIN ledger.accounts a ON a.code = x ->> 'acc';
  PERFORM ledger.lock_accounts(v_ids, (p_opts ->> 'pending_id')::uuid);
  INSERT INTO ledger.transactions (id, kind, code, idempotency_key, request_hash, pending_id, expires_at)
  VALUES (v_id, p_kind, p_code, v_id::text, sha256(convert_to(p_legs::text, 'UTF8')),
          (p_opts ->> 'pending_id')::uuid, (p_opts ->> 'expires_at')::timestamptz);
  FOR l IN SELECT * FROM jsonb_array_elements(p_legs) LOOP
    INSERT INTO ledger.entries (transaction_id, account_id, currency, side, amount)
    SELECT v_id, a.id, a.currency, (l ->> 'side')::ledger.entry_side, (l ->> 'amt')::bigint
    FROM ledger.accounts a WHERE a.code = l ->> 'acc';
  END LOOP;
  RETURN v_id;
END $$;

-- One request. mode 1-7: transfer with a 1% fee to the hot fee account;
-- 8-9: card hold that expires in 300 ms; 10: capture half of a random open
-- hold (races the expiry worker).
CREATE FUNCTION load.step(a int, b int, amt bigint, mode int) RETURNS text
LANGUAGE plpgsql AS $$
DECLARE
  v_out  text;
  v_hold uuid;
  v_acc  text;
  v_amt  bigint;
  v_fee  bigint := greatest(amt / 100, 1);
BEGIN
  PERFORM set_config('mizan.service', 'payments', true), set_config('mizan.actor', 'system:load', true);
  BEGIN
    IF mode <= 7 THEN
      IF a = b THEN
        v_out := 'skipped';
      ELSE
        PERFORM load.post('transfer', 'posted', jsonb_build_array(
          jsonb_build_object('acc', 'cust:L' || a || ':AED', 'side', 'debit',  'amt', amt + v_fee),
          jsonb_build_object('acc', 'cust:L' || b || ':AED', 'side', 'credit', 'amt', amt),
          jsonb_build_object('acc', 'income:fees:AED',       'side', 'credit', 'amt', v_fee)));
        v_out := 'transfer';
      END IF;
    ELSIF mode <= 9 THEN
      PERFORM load.post('card_auth', 'pending', jsonb_build_array(
        jsonb_build_object('acc', 'cust:L' || a || ':AED', 'side', 'debit',  'amt', amt),
        jsonb_build_object('acc', 'settlement:cards:AED',  'side', 'credit', 'amt', amt)),
        jsonb_build_object('expires_at', clock_timestamp() + interval '300 milliseconds'));
      v_out := 'hold';
    ELSE
      SELECT t.id INTO v_hold FROM ledger.transactions t
      WHERE t.kind = 'pending'
        AND NOT EXISTS (SELECT 1 FROM ledger.transactions r WHERE r.pending_id = t.id)
      ORDER BY random() LIMIT 1;
      IF v_hold IS NULL THEN
        v_out := 'no_open_hold';
      ELSE
        SELECT ac.code, e.amount INTO v_acc, v_amt
        FROM ledger.entries e JOIN ledger.accounts ac ON ac.id = e.account_id
        WHERE e.transaction_id = v_hold AND e.side = 'debit';
        PERFORM load.post('card_auth', 'post_pending', jsonb_build_array(
          jsonb_build_object('acc', v_acc,                  'side', 'debit',  'amt', v_amt / 2),
          jsonb_build_object('acc', 'settlement:cards:AED', 'side', 'credit', 'amt', v_amt / 2)),
          jsonb_build_object('pending_id', v_hold));
        v_out := 'capture';
      END IF;
    END IF;
  EXCEPTION
    WHEN check_violation  THEN v_out := 'rejected_no_funds';
    WHEN unique_violation THEN v_out := 'capture_lost_race';
    WHEN SQLSTATE 'ML005' THEN v_out := 'capture_after_expiry';
  END;
  INSERT INTO load.results VALUES (v_out);
  RETURN v_out;
END $$;
GRANT EXECUTE ON ALL FUNCTIONS IN SCHEMA load TO PUBLIC;

SELECT set_config('mizan.service', 'payments', false), set_config('mizan.actor', 'system:setup', false);
SET ROLE mizan_ledger_app;
INSERT INTO ledger.accounts (id, code, type, account_class, currency, customer_id, balance_limit)
SELECT gen_random_uuid(), 'cust:L' || i || ':AED', 'liability', 'customer', 'AED', gen_random_uuid(), 'debits_within_credits'
FROM generate_series(1, 10) i;
SELECT load.post('payment_in', 'posted', jsonb_build_array(
  jsonb_build_object('acc', 'settlement:aani:AED', 'side', 'debit', 'amt', 1000000),
  jsonb_build_object('acc', 'cust:L' || i || ':AED', 'side', 'credit', 'amt', 1000000)))
FROM generate_series(1, 10) i;
SQL

cat > "$TMPD/load.sql" <<'EOF'
\set a random(1, 10)
\set b random(1, 10)
\set amt random(100, 30000)
\set mode random(1, 10)
SELECT load.step(:a, :b, :amt, :mode);
EOF
docker cp "$TMPD/load.sql" "$C":/tmp/load.sql >/dev/null

# ---------------------------------------------------------------------------
# Load, with the ledger's own workers running alongside
# ---------------------------------------------------------------------------
echo "== load: $CLIENTS clients x $TXNS requests, seed $SEED"
(
  i=0
  while [ ! -f "$TMPD/done" ]; do
    psql_svc -c "SET mizan.service='ledger'; SET mizan.actor='system:workers';
                 SELECT ledger.expire_holds(500); SELECT ledger.apply_balance_deltas(5000);" \
      >/dev/null 2>>"$TMPD/worker-errors" || true
    i=$((i + 1))
    if [ $((i % 2)) -eq 0 ]; then
      psql_svc -c "SET mizan.service='ledger'; SET mizan.actor='system:eod'; SELECT ledger.close_business_day();" \
        >/dev/null 2>>"$TMPD/worker-errors" || true
    fi
    sleep 0.1
  done
) &
WORKERS=$!
rm -f "$TMPD/done"
docker exec "$C" pgbench -U ledger_svc -d ledger -n -c "$CLIENTS" -j "$CLIENTS" -t "$TXNS" \
  --random-seed="$SEED" --max-tries=20 -f /tmp/load.sql 2>&1 \
  | grep -E 'number of (transactions actually|failed|transactions retried)|total number of retries|latency average|tps =' || true
touch "$TMPD/done"
wait "$WORKERS"

WERR=$(cat "$TMPD/worker-errors" 2>/dev/null | grep -c ERROR || true)
echo "worker errors (expiry, deltas, day close): ${WERR:-0}"
grep ERROR "$TMPD/worker-errors" 2>/dev/null | sort | uniq -c | head -5 || true
echo "== outcomes"
psql_su -c "SELECT outcome || ': ' || count(*) FROM load.results GROUP BY outcome ORDER BY outcome"
psql_su -c "SELECT 'business days closed during the run: ' || count(*) FROM ledger.day_seals"

# Drain: expire what is left, apply all deltas.
sleep 0.5   # now() is fixed per transaction, so wait outside it
psql_svc -c "SET mizan.service='ledger'; SET mizan.actor='system:workers';
             SELECT ledger.expire_holds(100000); SELECT ledger.apply_balance_deltas(100000);" >/dev/null

# ---------------------------------------------------------------------------
# Race 1: settle and void the same hold at the same moment
# ---------------------------------------------------------------------------
echo "== race: settle and void the same hold"
HOLD=$(psql_svc -c "SET mizan.service='payments'; SET mizan.actor='system:race';
  SELECT load.post('card_auth','pending','[{\"acc\":\"cust:L1:AED\",\"side\":\"debit\",\"amt\":100},
                                            {\"acc\":\"settlement:cards:AED\",\"side\":\"credit\",\"amt\":100}]')" | tail -1)
( psql_svc -c "BEGIN; SET LOCAL mizan.service='payments'; SET LOCAL mizan.actor='system:race-a';
    SELECT load.post('card_auth','post_pending','[{\"acc\":\"cust:L1:AED\",\"side\":\"debit\",\"amt\":100},
      {\"acc\":\"settlement:cards:AED\",\"side\":\"credit\",\"amt\":100}]','{\"pending_id\":\"$HOLD\"}');
    SELECT pg_sleep(1.5); COMMIT;" >/dev/null 2>&1 && echo "settle: committed" || echo "settle: rejected" ) &
sleep 0.5
if OUT=$(psql_svc -c "BEGIN; SET LOCAL mizan.service='payments'; SET LOCAL mizan.actor='system:race-b';
  SELECT ledger.lock_accounts('{}', '$HOLD');
  INSERT INTO ledger.transactions (id, kind, code, idempotency_key, request_hash, pending_id)
  VALUES (gen_random_uuid(), 'void_pending', 'card_auth', 'race-void', '\\x00', '$HOLD'); COMMIT;" 2>&1); then
  echo "void: committed"
else
  echo "void: rejected ($(echo "$OUT" | grep -oE 'one_resolution_per_pending|ERROR:.*' | head -1))"
fi
wait
psql_su -c "SELECT 'resolutions of the hold: ' || count(*) FROM ledger.transactions WHERE pending_id = '$HOLD'"

# ---------------------------------------------------------------------------
# Race 2: the hot-account worker killed in the middle of a batch
# ---------------------------------------------------------------------------
echo "== crash: delta worker killed mid-batch"
psql_svc -c "SET mizan.service='payments'; SET mizan.actor='system:race';
  SELECT load.step(1, 2, 500, 1); SELECT load.step(2, 3, 500, 1);" >/dev/null
BEFORE=$(psql_su -c "SELECT count(*) FROM ledger.balance_deltas")
( psql_svc -c "BEGIN; SELECT ledger.apply_balance_deltas(100000); SELECT pg_sleep(30); COMMIT;" >/dev/null 2>&1 || true ) &
sleep 1
psql_su -c "SELECT count(*) FROM (SELECT pg_terminate_backend(pid) FROM pg_stat_activity
            WHERE usename = 'ledger_svc' AND query LIKE '%pg_sleep(30)%') k" >/dev/null
wait
AFTER=$(psql_su -c "SELECT count(*) FROM ledger.balance_deltas")
echo "deltas waiting before: $BEFORE, after the kill: $AFTER (nothing applied, nothing lost)"
psql_svc -c "SELECT ledger.apply_balance_deltas(100000)" >/dev/null

# ---------------------------------------------------------------------------
# Checks
# ---------------------------------------------------------------------------
echo "== checks"
psql_su -c "SELECT 'net of all entries (must be 0): ' || sum(CASE side WHEN 'debit' THEN amount ELSE -amount END) FROM ledger.entries"
psql_su -c "SELECT 'customer accounts below their limit (must be 0): ' || count(*) FROM ledger.accounts
            WHERE balance_limit = 'debits_within_credits'
              AND debits_posted + debits_pending > credits_posted + overdraft_limit"
psql_su -c "SELECT 'holds resolved more than once (must be 0): ' || count(*) FROM
            (SELECT pending_id FROM ledger.transactions WHERE pending_id IS NOT NULL
             GROUP BY pending_id HAVING count(*) > 1) x"
psql_su -c "SELECT 'expired holds still open (must be 0): ' || count(*) FROM ledger.transactions t
            WHERE kind = 'pending' AND expires_at < now()
              AND NOT EXISTS (SELECT 1 FROM ledger.transactions r WHERE r.pending_id = t.id)"
docker exec -i "$C" psql -U ledger_audit -d ledger -qtA -c \
  "SELECT 'verify_ledger() as auditor, problems: ' || count(*) FROM ledger.verify_ledger()"
docker exec -i "$C" psql -U ledger_audit -d ledger -qtA -c \
  "SELECT problem || ' ' || subject FROM ledger.verify_ledger() LIMIT 10"
