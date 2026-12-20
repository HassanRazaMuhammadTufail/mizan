-- name: InsertKycRecord :one
-- state, submitted_at and submit_service come from defaults and the insert trigger.
INSERT INTO customers.kyc_records (
  id, customer_id, method, document_expires_on, submit_idempotency_key, submit_request_hash
) VALUES (
  @id, @customer_id, @method, @document_expires_on, @submit_idempotency_key, @submit_request_hash
)
RETURNING id, customer_id, method, state, document_expires_on, submitted_at, decided_at,
          decided_by, rejection_reason, expires_at, submit_request_hash;

-- name: GetKycRecordByIdempotencyKey :one
SELECT id, customer_id, method, state, document_expires_on, submitted_at, decided_at,
       decided_by, rejection_reason, expires_at, submit_request_hash
FROM customers.kyc_records
WHERE submit_service = @service AND submit_idempotency_key = @idempotency_key;

-- name: GetLatestKycRecord :one
SELECT id, customer_id, method, state, document_expires_on, submitted_at, decided_at,
       decided_by, rejection_reason, expires_at, submit_request_hash
FROM customers.kyc_records
WHERE customer_id = @customer_id
ORDER BY submitted_at DESC, id DESC LIMIT 1;

-- name: LockKycRecord :one
-- Serialises concurrent decisions on one record.
SELECT id, customer_id, method, state, document_expires_on, submitted_at, decided_at,
       decided_by, rejection_reason, expires_at, submit_request_hash
FROM customers.kyc_records
WHERE id = @id
FOR UPDATE;

-- name: LockCustomer :one
SELECT status, tier, screening_status FROM customers.customers WHERE id = @id FOR UPDATE;

-- name: VerifyKycRecord :exec
UPDATE customers.kyc_records
SET state = 'verified', decided_at = now(), decided_by = @decided_by, expires_at = @expires_at
WHERE id = @id;

-- name: RejectKycRecord :exec
UPDATE customers.kyc_records
SET state = 'rejected', decided_at = now(), decided_by = @decided_by, rejection_reason = @rejection_reason
WHERE id = @id;

-- name: ExpireKycRecord :exec
UPDATE customers.kyc_records SET state = 'expired' WHERE id = @id;

-- name: SetCustomerStatusAndTier :exec
UPDATE customers.customers SET status = @status, tier = @tier WHERE id = @id;

-- name: ListExpiredKycRecords :many
-- Verified records whose lapse time has passed, oldest first.
SELECT id, customer_id FROM customers.kyc_records
WHERE state = 'verified' AND expires_at <= @now
ORDER BY expires_at, id
LIMIT @max_rows;

-- name: ListUnlinkedVerifiedCustomers :many
-- Active customers whose open KYC is verified but who have no account for
-- the currency and product yet: a verification that did not finish.
SELECT c.id AS customer_id, k.id AS kyc_record_id
FROM customers.customers c
JOIN customers.kyc_records k ON k.customer_id = c.id AND k.state = 'verified'
WHERE c.status = 'active'
  AND NOT EXISTS (
    SELECT 1 FROM customers.customer_accounts a
    WHERE a.customer_id = c.id AND a.currency = @currency AND a.product_code = @product_code)
ORDER BY k.decided_at, k.id
LIMIT @max_rows;

-- name: NextAccountNumber :one
SELECT nextval('customers.account_number_seq')::bigint AS n;

-- name: InsertCustomerAccount :execrows
-- A retried verification links the same account again: that is a no-op.
INSERT INTO customers.customer_accounts (ledger_account_id, customer_id, iban, currency, product_code)
VALUES (@ledger_account_id, @customer_id, @iban, @currency, @product_code)
ON CONFLICT (customer_id, currency, product_code) DO NOTHING;

-- name: ListCustomerAccounts :many
SELECT ledger_account_id, customer_id, iban, currency, product_code, opened_at
FROM customers.customer_accounts
WHERE customer_id = @customer_id
ORDER BY opened_at, ledger_account_id;

-- name: ListTierLimits :many
SELECT kind::text AS kind, currency, amount_minor
FROM customers.tier_limits
WHERE tier = @tier
ORDER BY kind, currency;
