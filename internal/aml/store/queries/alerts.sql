-- The staff API's queries.

-- name: GetAlert :one
SELECT * FROM aml.alerts WHERE id = $1;

-- name: LockAlert :one
SELECT * FROM aml.alerts WHERE id = $1 FOR UPDATE;

-- name: ListAlerts :many
-- Newest first; keyset paging on (created_at, id).
SELECT * FROM aml.alerts
WHERE (cardinality(sqlc.arg(statuses)::text[]) = 0 OR status::text = ANY(sqlc.arg(statuses)::text[]))
  AND (sqlc.narg(rule)::text IS NULL OR rule = sqlc.narg(rule)::text)
  AND (sqlc.narg(customer_id)::text IS NULL OR customer_ids @> ARRAY[sqlc.narg(customer_id)::text])
  AND (sqlc.narg(assigned_to)::text IS NULL OR assigned_to = sqlc.narg(assigned_to)::text)
  AND (sqlc.narg(before_at)::timestamptz IS NULL
       OR (created_at, id) < (sqlc.narg(before_at)::timestamptz, sqlc.narg(before_id)::text))
ORDER BY created_at DESC, id DESC
LIMIT sqlc.arg(max_rows);

-- name: AlertHistory :many
SELECT * FROM aml.alert_history WHERE alert_id = $1 ORDER BY id;

-- name: AssignAlert :one
UPDATE aml.alerts SET status = 'under_review', assigned_to = $2 WHERE id = $1 RETURNING *;

-- name: CloseAlert :one
UPDATE aml.alerts SET status = 'closed_no_action', close_reason = $2 WHERE id = $1 RETURNING *;

-- name: EscalateAlert :one
UPDATE aml.alerts SET status = 'escalated' WHERE id = $1 RETURNING *;
