-- Account queries. The app role may insert only the columns listed in the
-- migration's GRANT; status, counters and version start at their defaults.

-- name: OpenAccount :one
INSERT INTO ledger.accounts (id, code, type, account_class, currency, customer_id,
                             product_code, balance_limit, overdraft_limit, is_hot)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
RETURNING id;

-- name: GetAccount :one
-- Balances come from the account_balances view, which is exact for hot
-- accounts too (stored counters plus waiting deltas). pending_balance is the
-- money held on the side that reduces what can be spent.
SELECT a.id, a.code, a.type, a.account_class, a.currency, a.customer_id,
       a.product_code, a.balance_limit, a.overdraft_limit, a.is_hot,
       a.status, a.status_reason, a.created_at,
       b.posted_balance::bigint AS posted_balance,
       CASE WHEN a.type IN ('asset', 'expense') THEN b.credits_pending
            ELSE b.debits_pending END::bigint AS pending_balance,
       b.available_balance::bigint AS available_balance
FROM ledger.accounts a
JOIN ledger.account_balances b ON b.id = a.id
WHERE a.id = $1;

-- name: GetAccountByCode :one
SELECT id FROM ledger.accounts WHERE code = $1;

-- name: ListAccountsByCustomer :many
SELECT a.id, a.code, a.currency, a.status, b.posted_balance::bigint AS posted_balance, b.available_balance::bigint AS available_balance
FROM ledger.accounts a
JOIN ledger.account_balances b ON b.id = a.id
WHERE a.customer_id = $1
ORDER BY a.code;

-- name: GetAccountsByIDs :many
-- What the service needs to check before posting: existence, currency, status.
SELECT id, currency, status, status_reason, is_hot
FROM ledger.accounts
WHERE id = ANY (sqlc.arg('ids')::uuid[])
ORDER BY id;

-- name: LockAccounts :exec
-- R9: locks every non-hot account the transaction touches, in id order, plus
-- the accounts of the hold being settled or voided. Must run before any insert.
SELECT ledger.lock_accounts(sqlc.arg('ids')::uuid[], sqlc.narg('pending_id')::uuid);

-- name: RequestAccountChange :one
SELECT ledger.request_account_change(
  sqlc.arg('account_id')::uuid,
  sqlc.narg('status')::ledger.account_status,
  sqlc.narg('reason')::ledger.status_reason,
  sqlc.narg('balance_limit')::ledger.balance_limit,
  sqlc.narg('overdraft_limit')::bigint
)::uuid AS request_id;

-- name: ApproveAccountChange :exec
SELECT ledger.approve_account_change(sqlc.arg('request_id')::uuid);

-- name: GetAccountChange :one
SELECT r.id, r.account_id, r.new_status, r.new_status_reason, r.new_balance_limit,
       r.new_overdraft_limit, r.requested_service, r.requested_by, r.requested_at,
       r.applied_at_request,
       p.approved_service, p.approved_by, p.approved_at
FROM ledger.account_change_requests r
LEFT JOIN ledger.account_change_approvals p ON p.request_id = r.id
WHERE r.id = $1;
