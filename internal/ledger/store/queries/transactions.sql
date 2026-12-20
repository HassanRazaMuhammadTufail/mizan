-- Transaction and entry queries. Write order is fixed by the schema:
-- LockAccounts, InsertTransaction, InsertEntry (one per leg), InsertOutboxEvent.
-- effective_date, posted_at, created_xid and initiated_* are set by the
-- database and are not insertable.

-- name: InsertTransaction :one
INSERT INTO ledger.transactions (id, kind, code, idempotency_key, request_hash, pending_id,
                                 expires_at, reverses_id, description, external_ref,
                                 counterparty_ref)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
RETURNING effective_date, posted_at, initiated_service, initiated_actor;

-- name: InsertEntry :exec
INSERT INTO ledger.entries (transaction_id, account_id, currency, side, amount)
VALUES ($1, $2, $3, $4, $5);

-- name: InsertOutboxEvent :exec
INSERT INTO ledger.outbox (event_id, topic, aggregate_id, event_type, payload, headers)
VALUES ($1, $2, $3, $4, $5, $6);

-- name: GetTransaction :one
SELECT id, kind, code, idempotency_key, request_hash, pending_id, expires_at, reverses_id,
       description, external_ref, counterparty_ref, effective_date, posted_at,
       initiated_service, initiated_actor
FROM ledger.transactions
WHERE id = $1;

-- name: GetTransactionByKey :one
-- Replay lookup: the same service and key. The caller compares request_hash.
SELECT id, kind, code, idempotency_key, request_hash, pending_id, expires_at, reverses_id,
       description, external_ref, counterparty_ref, effective_date, posted_at,
       initiated_service, initiated_actor
FROM ledger.transactions
WHERE initiated_service = $1 AND idempotency_key = $2;

-- name: ListTransactionEntries :many
SELECT id, account_id, currency, side, amount
FROM ledger.entries
WHERE transaction_id = $1
ORDER BY id;

-- name: GetHold :one
-- A hold with how it was resolved, if it was. resolution_* are NULL while open.
SELECT t.id, t.kind, t.code, t.expires_at, t.effective_date, t.posted_at,
       r.id AS resolution_id, r.kind AS resolution_kind
FROM ledger.transactions t
LEFT JOIN ledger.transactions r ON r.pending_id = t.id
WHERE t.id = $1;

-- name: ListAccountEntries :many
-- Newest first, keyset paged on the entry id: pass 0 for the first page, then
-- the id of the last entry returned.
SELECT e.id AS entry_id, e.account_id, e.currency, e.side, e.amount,
       t.id AS transaction_id, t.kind, t.code, t.description, t.external_ref,
       t.effective_date, t.posted_at
FROM ledger.entries e
JOIN ledger.transactions t ON t.id = e.transaction_id
WHERE e.account_id = sqlc.arg('account_id')
  AND (sqlc.arg('before_id')::bigint = 0 OR e.id < sqlc.arg('before_id')::bigint)
ORDER BY e.id DESC
LIMIT sqlc.arg('page_limit')::int;
