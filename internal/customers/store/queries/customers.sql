-- name: InsertCustomer :one
-- Status, screening, create_service and the timestamps come from defaults
-- and the insert trigger.
INSERT INTO customers.customers (
  id, full_name, date_of_birth, nationality, mobile, email,
  emirates_id_envelope, emirates_id_index_version, emirates_id_index_mac,
  create_idempotency_key, create_request_hash
) VALUES (
  @id, @full_name, @date_of_birth, @nationality, @mobile, @email,
  @emirates_id_envelope, @emirates_id_index_version, @emirates_id_index_mac,
  @create_idempotency_key, @create_request_hash
)
RETURNING status, tier, screening_status, created_at, updated_at;

-- name: GetCustomer :one
-- Everything but the Emirates ID envelope, with the latest KYC state.
SELECT c.id, c.status, c.tier, c.full_name, c.date_of_birth, c.nationality, c.mobile, c.email,
       c.screening_status, c.enhanced_due_diligence, c.emirates_id_index_version, c.create_request_hash,
       c.created_at, c.updated_at,
       coalesce(k.state::text, '')::text AS kyc_state
FROM customers.customers c
LEFT JOIN LATERAL (
  SELECT state FROM customers.kyc_records
  WHERE customer_id = c.id ORDER BY submitted_at DESC, id DESC LIMIT 1
) k ON true
WHERE c.id = @id;

-- name: GetCustomerIDByIdempotencyKey :one
SELECT id FROM customers.customers
WHERE create_service = @service AND create_idempotency_key = @idempotency_key;

-- name: GetEmiratesIDEnvelope :one
SELECT emirates_id_envelope FROM customers.customers WHERE id = @id;

-- name: IndexVersionsInUse :many
-- The blind index key versions any customer is indexed under; a duplicate
-- check computes the index under each (envelope.EmiratesIDIndexAt).
SELECT DISTINCT emirates_id_index_version FROM customers.customers
ORDER BY emirates_id_index_version;

-- name: FindCustomerByEmiratesIDIndex :many
SELECT id FROM customers.customers
WHERE emirates_id_index_version = @index_version AND emirates_id_index_mac = @index_mac;
