-- name: InsertInboundReturn :one
-- The insert trigger checks the payment is a rejected inbound payment and
-- stamps the calling service, actor and time.
INSERT INTO payments.inbound_returns (payment_id, reason_code)
VALUES (@payment_id, @reason_code)
RETURNING *;

-- name: GetInboundReturn :one
SELECT * FROM payments.inbound_returns WHERE payment_id = @payment_id;

-- name: ListDueInboundReturns :many
-- pacs.004 messages the rail has not answered yet, created before
-- created_before, oldest first.
SELECT * FROM payments.inbound_returns
WHERE sent_at IS NULL AND rail_refused_status IS NULL AND created_at < @created_before
ORDER BY created_at
LIMIT @max_rows;

-- name: MarkInboundReturnSent :one
UPDATE payments.inbound_returns SET sent_at = now()
WHERE payment_id = @payment_id AND sent_at IS NULL AND rail_refused_status IS NULL
RETURNING *;

-- name: MarkInboundReturnRefused :one
UPDATE payments.inbound_returns SET rail_refused_status = @rail_refused_status
WHERE payment_id = @payment_id AND sent_at IS NULL AND rail_refused_status IS NULL
RETURNING *;
