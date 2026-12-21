-- The triage worker's and the staff API's queries over triage drafts
-- (P5.4, docs/design/aml-triage.md).

-- name: PendingTriage :many
-- Alerts still in review whose current version has no draft yet, oldest
-- change first.
SELECT a.* FROM aml.alerts a
WHERE a.status IN ('open', 'under_review')
  AND NOT EXISTS (SELECT 1 FROM aml.triage_drafts d WHERE d.alert_id = a.id AND d.alert_version = a.version)
ORDER BY a.updated_at, a.id
LIMIT sqlc.arg(max_rows);

-- name: TriageEvidence :many
-- The movements an alert cites, in time order.
SELECT id, customer_id, direction, channel, amount_minor, currency, occurred_at, counterparty_ref,
       payee_id, payee_created_at
FROM aml.movements
WHERE id = ANY(sqlc.arg(ids)::text[])
ORDER BY occurred_at, id;

-- name: InsertTriageDraft :execrows
-- A second draft for the same alert version inserts nothing.
INSERT INTO aml.triage_drafts (alert_id, alert_version, outcome, risk_level, recommended_action, confidence,
  rationale, refs, refusal_code, model, prompt_version, prompt_sha256, response_sha256, latency_ms, attempts,
  prompt_tokens, completion_tokens)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17)
ON CONFLICT (alert_id, alert_version) DO NOTHING;

-- name: LatestTriageDraft :one
SELECT * FROM aml.triage_drafts WHERE alert_id = $1 ORDER BY alert_version DESC LIMIT 1;

-- name: ReserveTriageCall :one
-- Counts one model call against the day, unless the day's calls or tokens
-- are already at the cap: then no row comes back.
INSERT INTO aml.triage_budget AS b (day, calls) VALUES (sqlc.arg(day), 1)
ON CONFLICT (day) DO UPDATE SET calls = b.calls + 1
  WHERE b.calls < sqlc.arg(max_calls)::integer AND b.tokens < sqlc.arg(max_tokens)::bigint
RETURNING calls;

-- name: AddTriageTokens :exec
UPDATE aml.triage_budget SET tokens = tokens + sqlc.arg(tokens)::bigint WHERE day = sqlc.arg(day);

-- name: TriageUsage :one
SELECT day, calls, tokens FROM aml.triage_budget WHERE day = $1;
