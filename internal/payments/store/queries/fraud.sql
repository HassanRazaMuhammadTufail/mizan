-- name: InsertFraudDecision :one
-- The first decision recorded for a payment is its decision: no row if one
-- exists (read it with GetFraudDecision). The trigger copies the customer
-- and stamps the service, actor and time; it refuses a step-up that does not
-- answer a step-up refusal of the same customer (MP014). A step-up already
-- spent trips fraud_decisions_step_up_payment_id_key.
INSERT INTO payments.fraud_decisions (payment_id, outcome, reason_codes, reasons, escalated, config_version, step_up_payment_id)
VALUES (@payment_id, @outcome, @reason_codes::text[], @reasons, @escalated, @config_version, sqlc.narg(step_up_payment_id))
ON CONFLICT (payment_id) DO NOTHING
RETURNING *;

-- name: GetFraudDecision :one
SELECT * FROM payments.fraud_decisions WHERE payment_id = @payment_id;

-- name: ListFraudActivity :many
-- The fraud rules' history (fraud.History.Since): the customer's payments
-- created in [since, before), not rejected or voided, oldest first. Money out
-- is what the customer paid (internal, outbound), money in what they were
-- paid by another bank (inbound, return); internal transfers they received
-- name no customer here and are not listed. Capped at max_rows: the caller
-- asks for one more than it accepts, so an overflow is seen, not hidden.
SELECT p.created_at, p.amount_minor, p.kind, p.payee_id, py.created_at AS payee_created_at
FROM payments.payments p
LEFT JOIN payments.payees py ON py.id = p.payee_id
WHERE p.customer_id = @customer_id
  AND p.created_at >= @since::timestamptz AND p.created_at < @before::timestamptz
  AND p.state NOT IN ('rejected', 'voided')
ORDER BY p.created_at
LIMIT @max_rows;

-- name: LastFraudActivity :one
-- fraud.History.LastBefore: the latest such payment of the customer created
-- before t. NULL if none.
SELECT max(created_at)::timestamptz AS last_at FROM payments.payments
WHERE customer_id = @customer_id AND created_at < @before::timestamptz
  AND state NOT IN ('rejected', 'voided');

-- name: PayeePaidBefore :one
-- Whether the payee has a payment other than this one that is not rejected
-- or voided (fraud.Payee.FirstUse is its negation).
SELECT EXISTS (
  SELECT 1 FROM payments.payments
  WHERE payee_id = @payee_id AND id <> @payment_id AND state NOT IN ('rejected', 'voided')
) AS paid;
