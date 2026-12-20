-- name: InsertApproval :one
-- The insert trigger copies the payment's customer, currency and amount,
-- takes the customer's limits lock, sums what is already approved today and
-- this month, and refuses with MP009, MP010 or MP011 past a limit.
INSERT INTO payments.payment_approvals (payment_id, single_limit_minor, daily_limit_minor, monthly_limit_minor)
VALUES (@payment_id, @single_limit_minor, @daily_limit_minor, @monthly_limit_minor)
RETURNING *;

-- name: GetApproval :one
SELECT * FROM payments.payment_approvals WHERE payment_id = @payment_id;
