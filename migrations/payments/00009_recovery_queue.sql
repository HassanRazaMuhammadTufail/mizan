-- Payments schema, ninth migration: a payment recovery looked at and left as
-- it was goes to the back of recovery's queue. Explained in
-- docs/design/payments.md ("Recovery queue", decision 70).
-- Target: PostgreSQL 17. Applied by goose as mizan_payments_owner.
--
-- A recovery pass takes the 100 open payments unchanged longest
-- (updated_at). An unknown payment whose originator customers refuses, or
-- whose resubmission the rail refuses, is looked at on every pass and does
-- not change, so it stays at the front; a hundred of them kept recovery from
-- every other payment.
--
-- recovery_attempted_at is when recovery last looked at the payment and left
-- it as it was. The queue is ordered by the later of it and updated_at, so a
-- payment looked at goes behind every payment that waited longer. Which
-- payments are due does not change: still every open payment unchanged for
-- longer than the lease, so a blocked payment is still looked at, and still
-- logs its incident, whenever the pass has room for it.
--
-- Writing it is not a change of the payment (MP016): nothing else may change
-- in the same update, updated_at keeps its value, and the database sets the
-- time. No payment_events row is written (that trigger records only a change
-- of state or rail status).
--
-- SQLSTATE added: MP016  a recovery attempt changes nothing else, and only an
-- open payment's.

-- +goose Up
-- +goose StatementBegin
DO $$
BEGIN
  IF current_user <> 'mizan_payments_owner' THEN
    RAISE EXCEPTION 'payments migrations must run as mizan_payments_owner, not %', current_user;
  END IF;
END $$;
-- +goose StatementEnd

SET LOCAL search_path = pg_catalog, payments;

ALTER TABLE payments.payments ADD COLUMN recovery_attempted_at timestamptz;

-- Recovery's work list: open payments by the later of their last change and
-- recovery's last look (greatest ignores a NULL). Replaces payments_open,
-- which only this list used.
CREATE INDEX payments_recovery_queue ON payments.payments (greatest(updated_at, recovery_attempted_at), id)
  WHERE state IN ('created', 'held', 'sent', 'unknown') AND NOT (kind = 'inbound' AND state = 'held');
DROP INDEX payments.payments_open;

-- +goose StatementBegin
CREATE FUNCTION payments.payments_recovery_attempt() RETURNS trigger
LANGUAGE plpgsql SET search_path = pg_catalog, payments AS $$
DECLARE
  o payments.payments := OLD;
  n payments.payments := NEW;
BEGIN
  -- Named to run after payments_before_update, which sets updated_at. The
  -- generated (masked) columns are not computed yet in a BEFORE trigger; they
  -- follow the columns compared here.
  o.updated_at := NULL; n.updated_at := NULL;
  o.recovery_attempted_at := NULL; n.recovery_attempted_at := NULL;
  o.counterparty_iban_masked := NULL; n.counterparty_iban_masked := NULL;
  o.counterparty_name_masked := NULL; n.counterparty_name_masked := NULL;
  o.creditor_iban_masked := NULL; n.creditor_iban_masked := NULL;
  IF n IS DISTINCT FROM o OR NEW.recovery_attempted_at IS NULL
     OR OLD.state NOT IN ('created', 'held', 'sent', 'unknown') THEN
    RAISE EXCEPTION USING ERRCODE = 'MP016',
      MESSAGE = 'a recovery attempt is recorded on an open payment and changes nothing else';
  END IF;
  NEW.recovery_attempted_at := now();
  NEW.updated_at := OLD.updated_at;
  RETURN NEW;
END $$;
-- +goose StatementEnd
CREATE TRIGGER payments_recovery_attempt BEFORE UPDATE ON payments.payments
  FOR EACH ROW WHEN (NEW.recovery_attempted_at IS DISTINCT FROM OLD.recovery_attempted_at)
  EXECUTE FUNCTION payments.payments_recovery_attempt();

REVOKE EXECUTE ON FUNCTION payments.payments_recovery_attempt() FROM PUBLIC;

GRANT UPDATE (recovery_attempted_at) ON payments.payments TO mizan_payments_app;
GRANT SELECT (recovery_attempted_at) ON payments.payments TO mizan_payments_reader, mizan_payments_auditor;

RESET search_path;

-- +goose Down
DROP TRIGGER payments_recovery_attempt ON payments.payments;
DROP FUNCTION payments.payments_recovery_attempt();
CREATE INDEX payments_open ON payments.payments (updated_at)
  WHERE state IN ('created', 'held', 'sent', 'unknown');
DROP INDEX payments.payments_recovery_queue;
ALTER TABLE payments.payments DROP COLUMN recovery_attempted_at;
