-- name: InsertPayee :one
-- Screening, the calling service and actor and created_at come from
-- defaults and the insert trigger.
INSERT INTO payments.payees (id, customer_id, iban, name, agent_bic)
VALUES (@id, @customer_id, @iban, @name, @agent_bic)
RETURNING *;

-- name: GetPayee :one
SELECT * FROM payments.payees WHERE id = @id;

-- name: ListPayees :many
-- A customer's live payees, newest first.
SELECT * FROM payments.payees
WHERE customer_id = @customer_id AND deleted_at IS NULL
ORDER BY created_at DESC, id;

-- name: RecordPayeeScreening :one
UPDATE payments.payees
SET screening_status = @screening_status, screened_at = now(),
    screening_list_version = @screening_list_version
WHERE id = @id AND deleted_at IS NULL
RETURNING *;

-- name: DeletePayee :one
-- Soft delete; the trigger stamps the time. No row if already deleted or
-- not the customer's.
UPDATE payments.payees SET deleted_at = now()
WHERE id = @id AND customer_id = @customer_id AND deleted_at IS NULL
RETURNING *;

-- name: GetLivePayeeByIBAN :one
SELECT * FROM payments.payees
WHERE customer_id = @customer_id AND iban = @iban AND deleted_at IS NULL;
