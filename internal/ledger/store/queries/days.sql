-- Business days and the account list (issue #126). Read-only: the day is
-- closed through ledger.close_business_date(), which sqlc cannot see (it
-- reads only 00001, see sqlc.yaml), so that call is in store/days.go.

-- name: GetBusinessDay :one
-- The open day when business_date is NULL. Expired holds are counted as of
-- the close for a closed day and as of now for the open day, with the
-- condition ledger.expire_holds() uses.
SELECT d.business_date, d.status, d.opened_at, d.closed_at,
       EXISTS (SELECT 1 FROM ledger.seal_signatures s WHERE s.business_date = d.business_date) AS seal_signed,
       (SELECT count(*) FROM ledger.transactions t
        WHERE t.kind = 'pending' AND t.expires_at <= coalesce(d.closed_at, ledger.clock_now())
          AND NOT EXISTS (SELECT 1 FROM ledger.transactions r WHERE r.pending_id = t.id))::bigint
         AS unresolved_expired_holds
FROM ledger.business_days d
WHERE CASE WHEN sqlc.narg('business_date')::date IS NULL THEN d.status = 'open'
           ELSE d.business_date = sqlc.narg('business_date')::date END;

-- name: ListAccounts :many
-- One page of accounts in id order, after after_id. No balances are read.
SELECT a.id, a.code, a.type, a.account_class, a.currency, a.customer_id,
       a.product_code, a.status, a.status_reason
FROM ledger.accounts a
WHERE a.id > sqlc.arg('after_id')::uuid
  AND (sqlc.narg('account_class')::ledger.account_class IS NULL
       OR a.account_class = sqlc.narg('account_class')::ledger.account_class)
  AND (sqlc.narg('active_through')::date IS NULL
       OR EXISTS (SELECT 1 FROM ledger.entries e
                  WHERE e.account_id = a.id AND e.effective_date <= sqlc.narg('active_through')::date))
ORDER BY a.id
LIMIT sqlc.arg('page_limit');
