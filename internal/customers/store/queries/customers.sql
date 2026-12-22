-- name: InsertCustomer :one
-- Status, screening, create_service and the timestamps come from defaults
-- and the insert trigger.
INSERT INTO customers.customers (
  id, full_name, date_of_birth, nationality, mobile, email,
  emirates_id_envelope, emirates_id_index_version, emirates_id_index_mac,
  create_idempotency_key, create_request_hash, identity_subject
) VALUES (
  @id, @full_name, @date_of_birth, @nationality, @mobile, @email,
  @emirates_id_envelope, @emirates_id_index_version, @emirates_id_index_mac,
  @create_idempotency_key, @create_request_hash, sqlc.narg(identity_subject)
)
RETURNING status, tier, screening_status, created_at, updated_at;

-- name: GetCustomer :one
-- Everything but the Emirates ID envelope, with the latest KYC state.
SELECT c.id, c.status, c.tier, c.full_name, c.date_of_birth, c.nationality, c.mobile, c.email,
       c.screening_status, c.enhanced_due_diligence, c.emirates_id_index_version, c.create_request_hash,
       c.created_at, c.updated_at, c.identity_subject,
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

-- name: GetCustomerIDBySubject :one
-- The customer a customer identity subject is bound to (customer actors).
SELECT id FROM customers.customers WHERE identity_subject = @subject;

-- name: GetCustomerPii :one
-- The full personal data RevealCustomerPii returns, with the Emirates ID
-- envelope the service opens.
SELECT id, full_name, date_of_birth, nationality, mobile, email, emirates_id_envelope,
       contact_anonymised_at
FROM customers.customers WHERE id = @id;

-- name: LockPiiReveals :exec
-- Serialises reveals so the daily count below cannot be raced: the audit
-- log's own chain lock (audit.LockKey("customers")), which the audit row
-- written in the same transaction takes anyway.
SELECT pg_advisory_xact_lock(5573769143106612689);

-- name: CountPiiReveals :one
-- How many reveals this person has made since the start of the day.
SELECT count(*) FROM customers.audit_log
WHERE action = 'pii.revealed' AND actor = @actor AND at >= @since;

-- name: AnonymiseContact :one
SELECT customers.anonymise_contact(@customer_id)::boolean AS found;

-- name: GetOriginatorCustomer :one
-- What GetPaymentOriginator needs of the customer: whether they may
-- originate a payment, and their name.
SELECT status, screening_status, full_name FROM customers.customers WHERE id = @id;

-- name: GetOriginatorAccountIBAN :one
-- The IBAN of one of the customer's accounts; no row if the account is not
-- theirs.
SELECT iban FROM customers.customer_accounts
WHERE customer_id = @customer_id AND ledger_account_id = @ledger_account_id;

-- name: GetAccountByIBAN :one
-- The account with a Mizan IBAN (unique) and its customer's status, for
-- ResolveAccount. Nothing about the person.
SELECT a.customer_id, a.ledger_account_id, a.iban, a.currency, a.product_code, c.status
FROM customers.customer_accounts a
JOIN customers.customers c ON c.id = a.customer_id
WHERE a.iban = @iban;
