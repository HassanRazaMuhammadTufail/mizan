-- name: InsertCard :one
INSERT INTO cards.cards (token, customer_id, account_id, currency, expiry)
VALUES (@token, @customer_id, @account_id, @currency, @expiry)
ON CONFLICT (token) DO NOTHING
RETURNING *;

-- name: GetCard :one
SELECT * FROM cards.cards WHERE token = @token;

-- name: SetCardStatus :execrows
UPDATE cards.cards SET status = @status, updated_at = now() WHERE token = @token;

-- name: InsertAuthorisation :one
INSERT INTO cards.authorisations (
  id, token, account_id, acquirer_id, stan, transmission_time, rrn, merchant_id, amount_minor,
  currency, state, response_code, auth_code, stand_in, expires_at, flags
) VALUES (
  @id, @token, @account_id, @acquirer_id, @stan, @transmission_time, @rrn, @merchant_id,
  @amount_minor, @currency, @state, @response_code, sqlc.narg(auth_code), @stand_in, @expires_at, @flags
)
RETURNING *;

-- name: GetAuthorisation :one
SELECT * FROM cards.authorisations WHERE id = @id;

-- name: GetAuthorisationByKey :one
SELECT * FROM cards.authorisations
WHERE acquirer_id = @acquirer_id AND stan = @stan AND transmission_time = @transmission_time;

-- name: FindAuthorisationsBySTANRRN :many
SELECT * FROM cards.authorisations WHERE stan = @stan AND rrn = @rrn ORDER BY created_at;

-- name: SetAuthorisationHold :exec
UPDATE cards.authorisations SET hold_id = sqlc.narg(hold_id), hold_open_minor = @hold_open_minor, updated_at = now()
WHERE id = @id;

-- name: UpdateAuthorisation :exec
-- Everything a finished message can change, except the hold (which steps set).
UPDATE cards.authorisations SET
  state = @state, response_code = @response_code, auth_code = sqlc.narg(auth_code), stand_in = @stand_in,
  captured_minor = @captured_minor, reversed_minor = @reversed_minor, refunded_minor = @refunded_minor,
  charged_back_minor = @charged_back_minor, flags = @flags, updated_at = now()
WHERE id = @id;

-- name: InsertMessage :one
INSERT INTO cards.messages (
  id, mti, acquirer_id, stan, rrn, transmission_time, auth_key, auth_id, processing_code, terminal_id,
  amount_minor, currency, effect_minor, state, steps, response_code, response, outcome, done_at
) VALUES (
  @id, @mti, @acquirer_id, @stan, @rrn, @transmission_time, @auth_key, sqlc.narg(auth_id),
  @processing_code, @terminal_id, @amount_minor, @currency, @effect_minor, @state, @steps, sqlc.narg(response_code),
  sqlc.narg(response), sqlc.narg(outcome), sqlc.narg(done_at)
)
ON CONFLICT ON CONSTRAINT messages_dedupe DO NOTHING
RETURNING *;

-- name: GetMessageByKey :one
SELECT * FROM cards.messages
WHERE mti = @mti AND stan = @stan AND rrn = @rrn AND transmission_time = @transmission_time
  AND acquirer_id = @acquirer_id;

-- name: GetMessage :one
SELECT * FROM cards.messages WHERE id = @id;

-- name: OpenMessagesForAuthKey :many
-- Messages about one authorisation that are not done, oldest first.
SELECT * FROM cards.messages WHERE auth_key = @auth_key AND state <> 'done' ORDER BY received_at, id;

-- name: StalePendingMessages :many
SELECT * FROM cards.messages WHERE state = 'pending' AND received_at < @before ORDER BY received_at LIMIT @max_rows;

-- name: SetMessageSteps :exec
UPDATE cards.messages SET steps = @steps WHERE id = @id;

-- name: UpdateMessage :exec
UPDATE cards.messages SET
  auth_id = sqlc.narg(auth_id), effect_minor = @effect_minor, state = @state, steps = @steps,
  response_code = sqlc.narg(response_code), response = sqlc.narg(response), outcome = sqlc.narg(outcome),
  done_at = sqlc.narg(done_at)
WHERE id = @id;

-- name: InsertDispute :one
INSERT INTO cards.disputes (id, chargeback_id, request_hash, auth_id, reason, amount_minor, currency, state, steps)
VALUES (@id, @chargeback_id, @request_hash, @auth_id, @reason, @amount_minor, @currency, 'pending', @steps)
ON CONFLICT (chargeback_id) DO NOTHING
RETURNING *;

-- name: GetDisputeByChargeback :one
SELECT * FROM cards.disputes WHERE chargeback_id = @chargeback_id;

-- name: StalePendingDisputes :many
SELECT * FROM cards.disputes WHERE state = 'pending' AND received_at < @before ORDER BY received_at LIMIT @max_rows;

-- name: SetDisputeSteps :exec
UPDATE cards.disputes SET steps = @steps WHERE id = @id;

-- name: FinishDispute :exec
UPDATE cards.disputes SET credited_minor = @credited_minor, state = @state, steps = @steps, done_at = now()
WHERE id = @id;

-- name: PendingDisputesForAuthorisation :many
SELECT * FROM cards.disputes WHERE auth_id = @auth_id AND state = 'pending' ORDER BY received_at;
