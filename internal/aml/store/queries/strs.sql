-- STR cases: the staff API's queries (docs/design/aml.md, "STR cases").

-- name: InsertStr :one
-- Who drafted it and when are set by the trigger from the transaction.
INSERT INTO aml.strs (alert_id, typology, narrative, alert_reason, evidence_ids)
VALUES ($1, $2, $3, $4, $5)
RETURNING *;

-- name: GetStr :one
SELECT * FROM aml.strs WHERE id = $1;

-- name: LockStr :one
SELECT * FROM aml.strs WHERE id = $1 FOR UPDATE;

-- name: ListStrs :many
-- Newest first.
SELECT * FROM aml.strs
WHERE (sqlc.narg(alert_id)::text IS NULL OR alert_id = sqlc.narg(alert_id)::text)
  AND (cardinality(sqlc.arg(states)::text[]) = 0 OR state::text = ANY(sqlc.arg(states)::text[]))
ORDER BY drafted_at DESC, id
LIMIT sqlc.arg(max_rows);

-- name: SetStrState :one
-- Who and when are set by the trigger, which also refuses what the state
-- machine does not allow.
UPDATE aml.strs SET state = $2, end_reason = $3 WHERE id = $1 RETURNING *;

-- name: StrMovements :many
-- The evidence of a case, in time order (the order of the report).
SELECT id, payment_id, customer_id, account_ref, direction, amount_minor, currency, occurred_at,
       counterparty_ref
FROM aml.movements
WHERE id = ANY(sqlc.arg(ids)::text[])
ORDER BY occurred_at, id;

-- name: InsertStrExport :one
INSERT INTO aml.str_exports (str_id, xml_sha256, xml_bytes) VALUES ($1, $2, $3)
RETURNING id, exported_by, exported_at;

-- name: StrExports :many
SELECT * FROM aml.str_exports WHERE str_id = $1 ORDER BY id;
