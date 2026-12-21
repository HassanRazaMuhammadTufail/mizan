-- name: InsertChangeRequest :exec
-- The maker, the calling service and the request time come from the insert
-- trigger (mizan.actor, mizan.service, now()).
INSERT INTO customers.change_requests (
  id, customer_id, kind, limit_kind, limit_currency, limit_amount_minor, new_tier, case_id,
  new_mobile, new_email, reason_code, expires_at, request_idempotency_key, request_hash
) VALUES (
  @id, @customer_id, @kind, sqlc.narg(limit_kind), sqlc.narg(limit_currency), sqlc.narg(limit_amount_minor),
  sqlc.narg(new_tier), sqlc.narg(case_id), sqlc.narg(new_mobile), sqlc.narg(new_email), @reason_code,
  now() + make_interval(0, 0, 0, 0, 0, 0, @ttl_seconds::double precision), @request_idempotency_key, @request_hash
);

-- name: GetChangeRequest :one
SELECT id, customer_id, kind, state, limit_kind, limit_currency, limit_amount_minor, new_tier, case_id,
       ledger_change_id, new_mobile, new_email, reason_code, requested_service, requested_by, requested_at,
       expires_at, decided_at, decided_by, decision_reason, request_hash,
       (expires_at <= now())::boolean AS expired
FROM customers.change_requests WHERE id = @id;

-- name: LockChangeRequest :one
SELECT id, customer_id, kind, state, limit_kind, limit_currency, limit_amount_minor, new_tier, case_id,
       ledger_change_id, new_mobile, new_email, reason_code, requested_service, requested_by, requested_at,
       expires_at, decided_at, decided_by, decision_reason, request_hash,
       (expires_at <= now())::boolean AS expired
FROM customers.change_requests WHERE id = @id FOR UPDATE;

-- name: GetChangeRequestByIdempotencyKey :one
SELECT id, customer_id, kind, state, limit_kind, limit_currency, limit_amount_minor, new_tier, case_id,
       ledger_change_id, new_mobile, new_email, reason_code, requested_service, requested_by, requested_at,
       expires_at, decided_at, decided_by, decision_reason, request_hash,
       (expires_at <= now())::boolean AS expired
FROM customers.change_requests
WHERE requested_service = @service AND request_idempotency_key = @idempotency_key;

-- name: ListChangeRequests :many
-- With a state: that state. With a customer and no state: all of theirs.
-- With neither: every pending request.
SELECT id, customer_id, kind, state, limit_kind, limit_currency, limit_amount_minor, new_tier, case_id,
       ledger_change_id, new_mobile, new_email, reason_code, requested_service, requested_by, requested_at,
       expires_at, decided_at, decided_by, decision_reason, request_hash,
       (expires_at <= now())::boolean AS expired
FROM customers.change_requests
WHERE (CASE WHEN sqlc.narg(state)::text IS NOT NULL THEN state::text = sqlc.narg(state)::text
            WHEN sqlc.narg(customer_id)::uuid IS NOT NULL THEN true
            ELSE state = 'pending' END)
  AND (sqlc.narg(customer_id)::uuid IS NULL OR customer_id = sqlc.narg(customer_id)::uuid)
ORDER BY requested_at, id
LIMIT @max_rows;

-- name: SetChangeLedgerChange :exec
UPDATE customers.change_requests SET ledger_change_id = @ledger_change_id
WHERE id = @id AND state = 'pending' AND ledger_change_id IS NULL;

-- name: ApproveChangeInDB :exec
-- Approves and applies in one step (customers.approve_change).
SELECT customers.approve_change(@id::uuid);

-- name: RejectChangeRequest :exec
UPDATE customers.change_requests
SET state = 'rejected', decided_at = now(), decided_by = @decided_by, decision_reason = @decision_reason
WHERE id = @id;

-- name: ExpireChangeRequest :exec
UPDATE customers.change_requests SET state = 'expired', decided_at = now() WHERE id = @id;

-- name: ListExpiredChangeRequests :many
SELECT id FROM customers.change_requests
WHERE state = 'pending' AND expires_at <= now()
ORDER BY expires_at, id
LIMIT @max_rows;

-- name: LockCustomerForChange :one
SELECT status, tier, enhanced_due_diligence FROM customers.customers WHERE id = @id FOR UPDATE;

-- name: ListCustomerLimits :many
-- The tier's limits, each replaced by the customer's override if there is one.
SELECT t.kind, t.currency, t.amount_minor AS tier_amount_minor,
       coalesce(o.amount_minor, t.amount_minor)::bigint AS amount_minor,
       (o.customer_id IS NOT NULL)::boolean AS overridden
FROM customers.tier_limits t
LEFT JOIN customers.customer_limit_overrides o
  ON o.customer_id = @customer_id AND o.kind = t.kind AND o.currency = t.currency
WHERE t.tier = @tier
ORDER BY t.kind, t.currency;

-- name: GetLimitOverride :one
SELECT amount_minor FROM customers.customer_limit_overrides
WHERE customer_id = @customer_id AND kind = @kind AND currency = @currency;

-- name: UnsyncConfirmedCase :exec
-- A freeze lift that did not happen: the ledger may have been unfrozen before
-- the request was refused or lapsed, so the freeze is asserted again.
UPDATE customers.screening_cases SET ledger_synced_at = NULL WHERE id = @id AND state = 'confirmed';

-- name: LiftScreeningCase :exec
-- Close a confirmed case by an approved freeze lift: the maker is recorded as
-- the decider and the checker as the approver.
UPDATE customers.screening_cases
SET state = 'dismissed', decided_at = now(), decided_by = @decided_by,
    approved_at = now(), approved_by = @approved_by, lift_request_id = @lift_request_id
WHERE id = @id;
