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
-- Raises the alert, or applies a newer version of it. An older or equal
-- version changes nothing, so applying an update twice is harmless.
INSERT INTO aml.alerts (id, rule, customer_id, customer_ids, window_start, window_end, evidence_ids,
  evidence_truncated, reason, version)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
ON CONFLICT (id) DO UPDATE
SET customer_ids = EXCLUDED.customer_ids, window_start = EXCLUDED.window_start,
    window_end = EXCLUDED.window_end, evidence_ids = EXCLUDED.evidence_ids,
    evidence_truncated = EXCLUDED.evidence_truncated, reason = EXCLUDED.reason, version = EXCLUDED.version
WHERE aml.alerts.version < EXCLUDED.version;
