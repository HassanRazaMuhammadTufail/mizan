-- Customers schema, fifth migration (issue #123 and task P2.8): the customer
-- identity subject a `customer:` actor is bound to, an index for the daily cap
-- on staff reveals of personal data, and anonymisation of a closed customer's
-- contact details. Explained in docs/design/customers.md ("Customer actors"
-- and "PII protection").
-- Target: PostgreSQL 17. Applied by goose as mizan_customers_owner.
--
-- SQLSTATEs raised here (domain customers.mizan, internal/customers/customerserr):
--   MC007  (existing) the customer's state does not allow this change: here,
--          anonymising a customer who is not closed

-- +goose Up
-- +goose StatementBegin
DO $$
BEGIN
  IF current_user <> 'mizan_customers_owner' THEN
    RAISE EXCEPTION 'customers migrations must run as mizan_customers_owner, not %', current_user;
  END IF;
END $$;
-- +goose StatementEnd

SET LOCAL search_path = pg_catalog, customers;

-- The customer identity provider's subject (the `sub` of the customer token,
-- which Kong forwards as `x-mizan-actor: customer:<sub>`). Set once, at
-- creation, when a customer actor creates their own record; empty for
-- customers created by staff or a job. One customer per subject. It is a
-- pseudonymous identifier that links this record to the identity provider's,
-- so reporting and audit roles cannot select it.
ALTER TABLE customers.customers
  ADD COLUMN identity_subject text
    CONSTRAINT customers_identity_subject_shape CHECK (identity_subject ~ '^[A-Za-z0-9_.-]{1,64}$'),
  ADD CONSTRAINT customers_identity_subject_key UNIQUE (identity_subject),
  -- When the contact details were replaced by placeholders (closed customers
  -- only; see customers.anonymise_contact()).
  ADD COLUMN contact_anonymised_at timestamptz,
  ADD CONSTRAINT anonymised_only_when_closed CHECK (contact_anonymised_at IS NULL OR status = 'closed');

-- The subject never changes once set.
-- +goose StatementBegin
CREATE FUNCTION customers.customers_subject_fixed() RETURNS trigger
LANGUAGE plpgsql SET search_path = pg_catalog, customers AS $$
BEGIN
  IF NEW.identity_subject IS DISTINCT FROM OLD.identity_subject THEN
    RAISE EXCEPTION USING ERRCODE = 'MC007', MESSAGE = 'a customer''s identity subject is set once, at creation';
  END IF;
  RETURN NEW;
END $$;
-- +goose StatementEnd
CREATE TRIGGER customers_subject_fixed BEFORE UPDATE ON customers.customers
  FOR EACH ROW EXECUTE FUNCTION customers.customers_subject_fixed();

-- Counting one staff member's reveals today reads the audit log; this keeps
-- it to that person's rows.
CREATE INDEX audit_log_pii_reveals ON customers.audit_log (actor, at) WHERE action = 'pii.revealed';

-- Replaces a closed customer's mobile and email with fixed placeholders that
-- satisfy the columns' checks and reach nobody (+999 is not an assigned
-- country code; .invalid is reserved). Name, date of birth, nationality and
-- the Emirates ID stay: they are the KYC record the AML rule keeps for five
-- years after the relationship ends. Runs as the owner because the app has
-- no grant on the contact columns; writes its own audit row. Repeating it is
-- a no-op (no second audit row).
-- +goose StatementBegin
CREATE FUNCTION customers.anonymise_contact(p_customer uuid) RETURNS boolean
LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, customers AS $$
DECLARE
  v_status customers.customer_status;
  v_done   timestamptz;
BEGIN
  SELECT status, contact_anonymised_at INTO v_status, v_done FROM customers.customers WHERE id = p_customer FOR UPDATE;
  IF NOT FOUND THEN
    RETURN false;
  END IF;
  IF v_status <> 'closed' THEN
    RAISE EXCEPTION USING ERRCODE = 'MC007', MESSAGE = 'only a closed customer''s contact details are anonymised';
  END IF;
  IF v_done IS NOT NULL THEN
    RETURN true;
  END IF;
  UPDATE customers.customers
  SET mobile = '+99900000000', email = 'anonymised@customer.invalid', contact_anonymised_at = now()
  WHERE id = p_customer;
  PERFORM customers.audit('customer.contact_anonymised', p_customer::text, '{"fields":["mobile","email"]}'::jsonb);
  RETURN true;
END $$;
-- +goose StatementEnd

REVOKE EXECUTE ON FUNCTION customers.customers_subject_fixed(), customers.anonymise_contact(uuid) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION customers.anonymise_contact(uuid) TO mizan_customers_app;
GRANT INSERT (identity_subject) ON customers.customers TO mizan_customers_app;
GRANT SELECT (contact_anonymised_at) ON customers.customers TO mizan_customers_reader, mizan_customers_auditor;

RESET search_path;

-- +goose Down
DROP FUNCTION customers.anonymise_contact(uuid);
DROP INDEX customers.audit_log_pii_reveals;
DROP TRIGGER customers_subject_fixed ON customers.customers;
DROP FUNCTION customers.customers_subject_fixed();
ALTER TABLE customers.customers
  DROP CONSTRAINT anonymised_only_when_closed,
  DROP COLUMN contact_anonymised_at,
  DROP CONSTRAINT customers_identity_subject_key,
  DROP COLUMN identity_subject;
