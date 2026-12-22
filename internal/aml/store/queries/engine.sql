-- Movements, the watermark and the engine cursor: the consumer's and the
-- rules engine's queries.

-- name: InsertMovement :execrows
-- A movement id is unique per payment and side; a second settled event for
-- the same payment (a producer bug) inserts nothing.
INSERT INTO aml.movements (id, payment_id, customer_id, account_ref, direction, channel, amount_minor,
  currency, occurred_at, counterparty_ref, payee_id, payee_created_at, source_event_id, kafka_topic,
  kafka_partition)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15)
ON CONFLICT (id) DO NOTHING;

-- name: TouchProgress :exec
INSERT INTO aml.partition_progress (consumer_group, kafka_topic, kafka_partition, max_occurred_at)
VALUES ($1, $2, $3, $4)
ON CONFLICT (consumer_group, kafka_topic, kafka_partition) DO UPDATE
SET max_occurred_at = greatest(aml.partition_progress.max_occurred_at, EXCLUDED.max_occurred_at),
    updated_at = clock_timestamp();

-- name: Progress :many
SELECT consumer_group, kafka_topic, kafka_partition, max_occurred_at, updated_at,
       clock_timestamp()::timestamptz AS db_now
FROM aml.partition_progress
ORDER BY consumer_group, kafka_topic, kafka_partition;

-- name: LockCursor :one
-- The one cursor row, locked: holding it is what makes an engine the only
-- one evaluating until its transaction ends.
SELECT evaluated, last_occurred_at, last_movement_id FROM aml.engine_cursor FOR UPDATE;

-- name: AdvanceCursor :exec
UPDATE aml.engine_cursor SET evaluated = $1, last_occurred_at = $2, last_movement_id = $3;

-- name: PendingMovements :many
SELECT id, customer_id, account_ref, direction, channel, amount_minor, occurred_at, counterparty_ref,
       payee_id, payee_created_at
FROM aml.movements
WHERE state = 'pending' AND occurred_at <= sqlc.arg(watermark)
ORDER BY occurred_at, id
LIMIT sqlc.arg(max_rows);

-- name: EvaluatedMovements :many
-- Replay, one page at a time, in the order they were evaluated.
SELECT id, customer_id, account_ref, direction, channel, amount_minor, occurred_at, counterparty_ref,
       payee_id, payee_created_at
FROM aml.movements
WHERE state = 'evaluated' AND (occurred_at, id) > (sqlc.arg(after_at)::timestamptz, sqlc.arg(after_id)::text)
ORDER BY occurred_at, id
LIMIT sqlc.arg(max_rows);

-- name: SetMovementsState :execrows
UPDATE aml.movements SET state = sqlc.arg(state)
WHERE id = ANY(sqlc.arg(ids)::text[]) AND state = 'pending';

-- name: UpsertAlert :execrows
-- Raises the alert, or extends it. Applying an update twice, or an older one
-- late, changes nothing. An engine restarted with other thresholds may count
-- fewer versions of an alert than are stored, or hold less of its evidence;
-- so new evidence or a later end counts as an extension whatever its
-- version, the stored version always moves forward, and stored evidence is
-- added to, never dropped.
INSERT INTO aml.alerts (id, rule, customer_id, customer_ids, window_start, window_end, evidence_ids,
  evidence_truncated, reason, version)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
ON CONFLICT (id) DO UPDATE
SET customer_ids = ARRAY(SELECT DISTINCT c COLLATE "C" FROM unnest(aml.alerts.customer_ids || EXCLUDED.customer_ids) AS u(c) ORDER BY 1),
    window_start = least(aml.alerts.window_start, EXCLUDED.window_start),
    window_end = greatest(aml.alerts.window_end, EXCLUDED.window_end),
    evidence_ids = aml.alerts.evidence_ids || ARRAY(SELECT n.e FROM unnest(EXCLUDED.evidence_ids) WITH ORDINALITY AS n(e, i)
      WHERE n.e <> ALL (aml.alerts.evidence_ids) ORDER BY n.i),
    evidence_truncated = aml.alerts.evidence_truncated OR EXCLUDED.evidence_truncated,
    reason = EXCLUDED.reason,
    version = greatest(aml.alerts.version + 1, EXCLUDED.version)
WHERE aml.alerts.version < EXCLUDED.version
   OR aml.alerts.window_end < EXCLUDED.window_end
   OR NOT EXCLUDED.evidence_ids <@ aml.alerts.evidence_ids;
