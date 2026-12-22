-- name: InsertPayment :one
-- State, outcome, the calling service and actor, timestamps and an outbound
-- payment's counterparty come from defaults and the insert trigger.
INSERT INTO payments.payments (
  id, kind, amount_minor, currency, customer_id, debtor_account_id, creditor_account_id,
  payee_id, counterparty_iban, counterparty_name, counterparty_agent_bic, remittance_info,
  uetr, end_to_end_id, original_payment_id, return_reason_code, creditor_iban
) VALUES (
  @id, @kind, @amount_minor, @currency, sqlc.narg(customer_id), sqlc.narg(debtor_account_id),
  sqlc.narg(creditor_account_id), sqlc.narg(payee_id), sqlc.narg(counterparty_iban),
  sqlc.narg(counterparty_name), sqlc.narg(counterparty_agent_bic), sqlc.narg(remittance_info),
  sqlc.narg(uetr), sqlc.narg(end_to_end_id), sqlc.narg(original_payment_id),
  sqlc.narg(return_reason_code), sqlc.narg(creditor_iban)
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
  reason           = coalesce(sqlc.narg(reason), reason),
  ledger_suspense_txn_id = coalesce(sqlc.narg(ledger_suspense_txn_id), ledger_suspense_txn_id),
  creditor_customer_id = coalesce(sqlc.narg(creditor_customer_id), creditor_customer_id)
WHERE id = @id AND state = @from_state
RETURNING *;

-- name: SetRailStatus :one
-- Records a pacs.002 status without a state change (ACCP, PDNG), or ahead
-- of one. No row if the payment is not in state, or was refused meanwhile.
UPDATE payments.payments
SET rail_status = @rail_status, rail_reason_code = sqlc.narg(rail_reason_code)
WHERE id = @id AND state = @state AND refused_reason IS NULL
RETURNING *;

-- name: RecordRefusal :one
-- Records, before the hold is released, that a held payment was refused and
-- why (00007). No row if it is not held, already refused, or the rail has
-- given a status for it: whoever came first decides.
UPDATE payments.payments
SET refused_reason = @refused_reason::text
WHERE id = @id AND state = 'held' AND refused_reason IS NULL AND rail_status IS NULL
RETURNING *;

-- name: ListOpenPayments :many
-- Saga recovery: payments not final or settled, untouched since before,
-- those that waited longest first: by the later of their last change and
-- recovery's last look at them (00009), so a payment looked at and left as
-- it was goes behind the others. An inbound payment held in suspense waits
-- for compliance, not recovery. The order and the filter use the index
-- payments_recovery_queue.
SELECT * FROM payments.payments
WHERE state IN ('created', 'held', 'sent', 'unknown') AND updated_at < @updated_before
  AND NOT (kind = 'inbound' AND state = 'held')
ORDER BY greatest(updated_at, recovery_attempted_at), id
LIMIT @max_rows;

-- name: MarkRecoveryAttempt :execrows
-- Records that recovery looked at an open payment and left it as it was
-- (00009): only if it has not changed since recovery read it. The database
-- sets the time and keeps updated_at.
UPDATE payments.payments SET recovery_attempted_at = now()
WHERE id = @id AND updated_at = @updated_at AND state IN ('created', 'held', 'sent', 'unknown');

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

-- name: ListPaymentsForReconciliation :many
-- Reconciliation's read (docs/design/reconciliation.md): the payments with
-- one of these UETRs or ids, the payments those return, and the returns of
-- those payments, in id order after @after_id (keyset pages). Only what
-- matching needs: no counterparty, customer, account or reference columns.
-- settled_at is when the payment first became settled (payment_events);
-- NULL if it never did or no event was recorded.
WITH base AS (
  SELECT b.id, b.original_payment_id FROM payments.payments b
  WHERE b.uetr = ANY(@uetrs::text[]) OR b.id = ANY(@ids::uuid[])
), linked AS (
  SELECT base.id FROM base
  UNION SELECT base.original_payment_id FROM base WHERE base.original_payment_id IS NOT NULL
  UNION SELECT r.id FROM payments.payments r WHERE r.original_payment_id IN (SELECT base.id FROM base)
)
SELECT p.id, p.kind, p.state, p.amount_minor, p.currency, p.uetr, p.end_to_end_id,
       p.original_payment_id, p.ledger_hold_id, p.ledger_txn_id, p.ledger_void_id,
       p.ledger_suspense_txn_id, p.created_at,
       (SELECT min(e.at) FROM payments.payment_events e
        WHERE e.payment_id = p.id AND e.to_state = 'settled')::timestamptz AS settled_at
FROM payments.payments p
WHERE p.id IN (SELECT linked.id FROM linked) AND p.id > @after_id::uuid
ORDER BY p.id
LIMIT @max_rows;

-- name: GetIdempotencyKeyForPayment :one
-- The key a payment was created with, whichever service claimed it: for
-- recovery, which finishes the key as that service.
SELECT * FROM payments.idempotency_keys WHERE payment_id = @payment_id;

-- name: RecordInboundDecision :one
-- Records the debtor's screening and the resolved customer and account of a
-- created inbound payment, before any ledger call. Set once (trigger); no
-- row if the payment is not a created, undecided inbound payment.
UPDATE payments.payments
SET customer_id = @customer_id, creditor_account_id = @creditor_account_id,
    screening_status = @screening_status, screening_list_version = @screening_list_version
WHERE id = @id AND kind = 'inbound' AND state = 'created' AND screening_status IS NULL
RETURNING *;

-- name: RejectInbound :one
-- created -> rejected for an inbound payment, recording the screening if
-- one was made. No row if it is not a created inbound payment.
UPDATE payments.payments
SET state = 'rejected', reason = @reason,
    screening_status = coalesce(sqlc.narg(screening_status), screening_status),
    screening_list_version = coalesce(sqlc.narg(screening_list_version), screening_list_version)
WHERE id = @id AND kind = 'inbound' AND state = 'created'
RETURNING *;

-- name: GetLiveReturn :one
-- The return of a payment that is not rejected (at most one, by index).
SELECT * FROM payments.payments
WHERE original_payment_id = @original_payment_id AND kind = 'return' AND state <> 'rejected';
