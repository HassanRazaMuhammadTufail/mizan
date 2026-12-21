-- name: ClaimIdempotencyKey :one
-- The claim (ADR-002): returns the new row, or no row if the key exists.
-- The service comes from mizan.service (insert trigger), and is part of the
-- conflict target. A concurrent claim of the same key waits here until the
-- first commits or rolls back.
INSERT INTO payments.idempotency_keys (client_id, key, operation, request_hash, payment_id)
VALUES (@client_id, @key, @operation, @request_hash, sqlc.narg(payment_id))
ON CONFLICT (service, client_id, key) DO NOTHING
RETURNING *;

-- name: GetIdempotencyKey :one
SELECT * FROM payments.idempotency_keys
WHERE service = payments.current_service() AND client_id = @client_id AND key = @key;

-- name: FinishIdempotencyKey :one
-- Completes or fails a key still in progress; no row if it is not.
UPDATE payments.idempotency_keys
SET state = @state, response_code = @response_code, response_body = @response_body
WHERE service = payments.current_service() AND client_id = @client_id AND key = @key
  AND state = 'in_progress'
RETURNING *;

-- name: ReclaimIdempotencyKey :one
-- Recovery takes over an attempt that has held the key since before
-- stale_before; no row if it is final or still fresh.
UPDATE payments.idempotency_keys
SET locked_at = now()
WHERE service = payments.current_service() AND client_id = @client_id AND key = @key
  AND state = 'in_progress' AND locked_at < @stale_before
RETURNING *;

-- name: ReapIdempotencyKeys :execrows
-- Deletes final keys completed before completed_before (at most 24 hours
-- ago; the delete trigger refuses anything younger).
DELETE FROM payments.idempotency_keys
WHERE state <> 'in_progress' AND completed_at < @completed_before;

-- name: ListStaleKeys :many
-- Saga recovery: keys of any service still in progress whose attempt has
-- held them since before stale_before, oldest first.
SELECT * FROM payments.idempotency_keys
WHERE state = 'in_progress' AND locked_at < @stale_before
ORDER BY locked_at
LIMIT @max_rows;
