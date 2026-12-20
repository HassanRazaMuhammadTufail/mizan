-- name: InsertPayment :one
-- State, outcome, the calling service and actor, timestamps and an outbound
-- payment's counterparty come from defaults and the insert trigger.
INSERT INTO payments.payments (
  id, kind, amount_minor, currency, customer_id, debtor_account_id, creditor_account_id,
  payee_id, counterparty_iban, counterparty_name, counterparty_agent_bic, remittance_info,
  uetr, end_to_end_id, original_payment_id, return_reason_code
) VALUES (
  @id, @kind, @amount_minor, @currency, sqlc.narg(customer_id), sqlc.narg(debtor_account_id),
  sqlc.narg(creditor_account_id), sqlc.narg(payee_id), sqlc.narg(counterparty_iban),
  sqlc.narg(counterparty_name), sqlc.narg(counterparty_agent_bic), sqlc.narg(remittance_info),
  sqlc.narg(uetr), sqlc.narg(end_to_end_id), sqlc.narg(original_payment_id),
  sqlc.narg(return_reason_code)
)
RETURNING *;

-- name: GetPayment :one
SELECT * FROM payments.payments WHERE id = @id;

-- name: GetPaymentByUETR :one
SELECT * FROM payments.payments WHERE uetr = @uetr;

-- name: TransitionPayment :one
-- Compare and set on the state: no row if the payment is no longer in
-- from_state (another worker moved it). References are set only when given.
UPDATE payments.payments SET
  state            = @to_state,
  ledger_hold_id   = coalesce(sqlc.narg(ledger_hold_id), ledger_hold_id),
  ledger_txn_id    = coalesce(sqlc.narg(ledger_txn_id), ledger_txn_id),
  ledger_void_id   = coalesce(sqlc.narg(ledger_void_id), ledger_void_id),
  rail_status      = coalesce(sqlc.narg(rail_status), rail_status),
  rail_reason_code = coalesce(sqlc.narg(rail_reason_code), rail_reason_code),
  reason           = coalesce(sqlc.narg(reason), reason)
WHERE id = @id AND state = @from_state
RETURNING *;

-- name: SetRailStatus :one
-- Records a pacs.002 status without a state change (ACCP, PDNG), or ahead
-- of one. No row if the payment is not in state.
UPDATE payments.payments
SET rail_status = @rail_status, rail_reason_code = sqlc.narg(rail_reason_code)
WHERE id = @id AND state = @state
RETURNING *;

-- name: ListOpenPayments :many
-- Saga recovery: payments not final or settled, untouched since before.
SELECT * FROM payments.payments
WHERE state IN ('created', 'held', 'sent', 'unknown') AND updated_at < @updated_before
ORDER BY updated_at
LIMIT @max_rows;

-- name: ListPaymentEvents :many
SELECT * FROM payments.payment_events WHERE payment_id = @payment_id ORDER BY id;

-- name: ListCustomerPayments :many
-- A customer's payments, made (customer_id) or received into one of their
-- accounts, newest first, after the (created_at, id) of the previous page.
SELECT * FROM payments.payments
WHERE (customer_id = @customer_id OR creditor_account_id = ANY(@account_ids::uuid[]))
  AND (NOT @after::boolean OR (created_at, id) < (@before_created_at::timestamptz, @before_id::uuid))
ORDER BY created_at DESC, id DESC
LIMIT @max_rows;

-- name: GetIdempotencyKeyForPayment :one
-- The key a payment was created with, whichever service claimed it: for
-- recovery, which finishes the key as that service.
SELECT * FROM payments.idempotency_keys WHERE payment_id = @payment_id;
