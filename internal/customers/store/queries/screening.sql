-- name: LockCustomerForScreening :one
SELECT status, tier, screening_status, enhanced_due_diligence
FROM customers.customers WHERE id = @id FOR UPDATE;

-- name: InsertScreeningResult :exec
-- Ids, bands and scores only: never a name or the engine's explanation.
INSERT INTO customers.screening_results (
  id, customer_id, trigger, list_version, un_list_sha256, pep_list_sha256,
  sanctions_band, sanctions_score_bp, sanctions_entry_id, sanctions_name_match,
  sanctions_dob, sanctions_nationality, pep_band, pep_score_bp, pep_entry_id
) VALUES (
  @id, @customer_id, @trigger, @list_version, @un_list_sha256, @pep_list_sha256,
  @sanctions_band, sqlc.narg(sanctions_score_bp), sqlc.narg(sanctions_entry_id), sqlc.narg(sanctions_name_match),
  sqlc.narg(sanctions_dob), sqlc.narg(sanctions_nationality), @pep_band, sqlc.narg(pep_score_bp), sqlc.narg(pep_entry_id)
);

-- name: SetCustomerScreening :exec
-- The outcome of a screening: status (suspension), result columns and the
-- enhanced due diligence flag.
UPDATE customers.customers
SET status = @status, screening_status = @screening_status, screened_at = now(),
    screening_list_version = @list_version, enhanced_due_diligence = @enhanced_due_diligence
WHERE id = @id;

-- name: SetCustomerScreeningState :exec
-- A decision on a case: status and screening status only.
UPDATE customers.customers SET status = @status, screening_status = @screening_status, tier = @tier
WHERE id = @id;

-- name: InsertScreeningCase :exec
INSERT INTO customers.screening_cases (id, customer_id, result_id, previous_status)
VALUES (@id, @customer_id, @result_id, @previous_status);

-- name: LiveScreeningCaseForCustomer :one
SELECT id, state FROM customers.screening_cases
WHERE customer_id = @customer_id AND state <> 'dismissed';

-- name: GetScreeningCase :one
SELECT c.id, c.customer_id, c.state, c.previous_status, c.opened_at, c.decided_at, c.decided_by,
       c.approved_at, c.approved_by, c.ledger_change_id, c.ledger_synced_at,
       r.sanctions_band AS band, r.sanctions_score_bp AS score_bp, r.sanctions_entry_id AS entry_id,
       r.list_version
FROM customers.screening_cases c
JOIN customers.screening_results r ON r.id = c.result_id
WHERE c.id = @id;

-- name: LockScreeningCase :one
SELECT c.id, c.customer_id, c.state, c.previous_status, c.opened_at, c.decided_at, c.decided_by,
       c.approved_at, c.approved_by, c.ledger_change_id, c.ledger_synced_at,
       r.sanctions_band AS band, r.sanctions_score_bp AS score_bp, r.sanctions_entry_id AS entry_id,
       r.list_version
FROM customers.screening_cases c
JOIN customers.screening_results r ON r.id = c.result_id
WHERE c.id = @id
FOR UPDATE OF c;

-- name: ListScreeningCases :many
-- With a state: that state. With a customer and no state: all of theirs.
-- With neither: every case still live (not dismissed).
SELECT c.id, c.customer_id, c.state, c.previous_status, c.opened_at, c.decided_at, c.decided_by,
       c.approved_at, c.approved_by, c.ledger_change_id, c.ledger_synced_at,
       r.sanctions_band AS band, r.sanctions_score_bp AS score_bp, r.sanctions_entry_id AS entry_id,
       r.list_version
FROM customers.screening_cases c
JOIN customers.screening_results r ON r.id = c.result_id
WHERE (CASE WHEN sqlc.narg(state)::text IS NOT NULL THEN c.state::text = sqlc.narg(state)::text
            WHEN sqlc.narg(customer_id)::uuid IS NOT NULL THEN true
            ELSE c.state <> 'dismissed' END)
  AND (sqlc.narg(customer_id)::uuid IS NULL OR c.customer_id = sqlc.narg(customer_id)::uuid)
ORDER BY c.opened_at, c.id
LIMIT @max_rows;

-- name: ConfirmScreeningCase :exec
UPDATE customers.screening_cases
SET state = 'confirmed', decided_at = now(), decided_by = @decided_by,
    approved_at = NULL, approved_by = NULL, ledger_change_id = NULL, ledger_synced_at = NULL
WHERE id = @id;

-- name: RequestCaseDismissal :exec
UPDATE customers.screening_cases
SET state = 'dismissal_requested', decided_at = now(), decided_by = @decided_by
WHERE id = @id;

-- name: SetCaseLedgerChange :exec
UPDATE customers.screening_cases SET ledger_change_id = @ledger_change_id WHERE id = @id;

-- name: DismissScreeningCaseDirect :exec
-- Nothing on the ledger to unblock: one person's decision is enough.
UPDATE customers.screening_cases
SET state = 'dismissed', decided_at = now(), decided_by = @decided_by
WHERE id = @id;

-- name: FinishScreeningCaseDismissal :exec
-- The second person's approval (or none, when the ledger needed no change).
UPDATE customers.screening_cases
SET state = 'dismissed', approved_at = now(), approved_by = sqlc.narg(approved_by)
WHERE id = @id;

-- name: MarkScreeningCaseSynced :exec
UPDATE customers.screening_cases SET ledger_synced_at = now() WHERE id = @id AND ledger_synced_at IS NULL;

-- name: ListScreeningCasesToSync :many
SELECT id, customer_id, state FROM customers.screening_cases
WHERE ledger_synced_at IS NULL AND state IN ('open', 'confirmed')
ORDER BY opened_at, id
LIMIT @max_rows;

-- name: ListCustomersForScreening :many
-- Everyone not closed, in id order, after the given id (nil UUID for the first page).
SELECT id, full_name, date_of_birth, nationality
FROM customers.customers
WHERE id > @after AND status <> 'closed'
ORDER BY id
LIMIT @max_rows;

-- name: ListUnscreenedCustomers :many
SELECT id, full_name, date_of_birth, nationality
FROM customers.customers
WHERE screening_status = 'not_screened' AND status <> 'closed'
ORDER BY id
LIMIT @max_rows;
