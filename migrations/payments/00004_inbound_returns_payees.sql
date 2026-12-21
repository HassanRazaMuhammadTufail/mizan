-- Payments schema, fourth migration (tasks P3.6 and P3.7): inbound
-- payments and the pacs.004 returns Mizan owes the rail. Explained in
-- docs/design/payments.md ("Inbound payments and returns (P3.6)").
-- Target: PostgreSQL 17. Applied by goose as mizan_payments_owner.
--
-- The rail settles an inbound transfer before it delivers the pacs.008 and
-- never delivers it again, so the message is stored first (state created)
-- and decided afterwards:
--   * creditor_iban is the Mizan IBAN the pacs.008 names. It is kept so a
--     payment stored while the customers service was unreachable can be
--     resolved later; app-only like the counterparty IBAN, with a masked
--     copy for everyone else.
--   * The decision (the debtor's screening result and the resolved
--     customer and account) is recorded once, before any ledger call, so a
--     retry posts the same thing to the same account even if the list or
--     the customer changed in between.
--   * An inbound payment is credited only once screened clear, and held in
--     the suspense account (created -> held, ledger_suspense_txn_id) only on
--     a potential match.
--   * A rejected inbound payment owes the rail a pacs.004:
--     payments.inbound_returns, written in the transaction that rejects it.
--
-- SQLSTATE added (domain payments.mizan, internal/payments/store):
--   MP013  inbound decision not allowed (credited without a clear
--          screening, held without a potential match, or a pacs.004 owed
--          for a payment that is not a rejected inbound payment)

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

ALTER TABLE payments.payments
  -- Inbound: the Mizan account the pacs.008 credits. PII-adjacent: app only.
  ADD COLUMN creditor_iban text CONSTRAINT payments_creditor_iban_valid CHECK (creditor_iban IS NULL OR CASE
                WHEN creditor_iban ~ '^AE[0-9]{21}$'
                THEN (substr(creditor_iban, 5) || '1014' || substr(creditor_iban, 3, 2))::numeric % 97 = 1
                ELSE false END),
  ADD COLUMN creditor_iban_masked text GENERATED ALWAYS AS
    (substr(creditor_iban, 1, 4) || '****' || right(creditor_iban, 4)) STORED,
  -- Inbound: the debtor's sanctions screening, recorded with the decision.
  ADD COLUMN screening_status       payments.screening_status,
  ADD COLUMN screening_list_version text CHECK (screening_list_version ~ '^[A-Za-z0-9_.:-]{1,64}$'),
  -- Inbound: the posting into the suspense account on a potential match.
  ADD COLUMN ledger_suspense_txn_id uuid,
  ADD CONSTRAINT payments_creditor_iban_inbound CHECK ((kind = 'inbound') = (creditor_iban IS NOT NULL)),
  ADD CONSTRAINT payments_screening_inbound_only CHECK (kind = 'inbound'
                                                       OR num_nonnulls(screening_status, screening_list_version) = 0),
  ADD CONSTRAINT payments_screening_has_list CHECK ((screening_status IS NULL) = (screening_list_version IS NULL)),
  ADD CONSTRAINT payments_screening_is_result CHECK (screening_status IS DISTINCT FROM 'not_screened'),
  ADD CONSTRAINT payments_suspense_inbound_only CHECK (kind = 'inbound' OR ledger_suspense_txn_id IS NULL),
  -- Money reaches a customer, or suspense, only after a decision.
  ADD CONSTRAINT payments_inbound_moved_was_screened CHECK (kind <> 'inbound' OR state NOT IN ('settled', 'held', 'returned')
                                                            OR screening_status IS NOT NULL),
  ADD CONSTRAINT payments_inbound_held_shape CHECK (kind <> 'inbound' OR state <> 'held'
                                                    OR (ledger_suspense_txn_id IS NOT NULL AND creditor_account_id IS NOT NULL
                                                        AND customer_id IS NOT NULL));

INSERT INTO payments.payment_transitions VALUES
  ('inbound', 'created', 'held');   -- potential sanctions match: posted to suspense

-- +goose StatementBegin
CREATE FUNCTION payments.payments_inbound_rules() RETURNS trigger
LANGUAGE plpgsql SET search_path = pg_catalog, payments AS $$
BEGIN
  -- The decision columns are set once, on a created inbound payment.
  IF (NEW.customer_id IS DISTINCT FROM OLD.customer_id AND OLD.customer_id IS NOT NULL)
     OR (NEW.creditor_account_id IS DISTINCT FROM OLD.creditor_account_id AND OLD.creditor_account_id IS NOT NULL)
     OR (NEW.screening_status IS DISTINCT FROM OLD.screening_status AND OLD.screening_status IS NOT NULL)
     OR (NEW.screening_list_version IS DISTINCT FROM OLD.screening_list_version AND OLD.screening_list_version IS NOT NULL)
     OR (NEW.ledger_suspense_txn_id IS DISTINCT FROM OLD.ledger_suspense_txn_id AND OLD.ledger_suspense_txn_id IS NOT NULL) THEN
    RAISE EXCEPTION USING ERRCODE = 'MP008', MESSAGE = 'an inbound decision is set once';
  END IF;
  IF (NEW.customer_id IS DISTINCT FROM OLD.customer_id
      OR NEW.creditor_account_id IS DISTINCT FROM OLD.creditor_account_id
      OR NEW.screening_status IS DISTINCT FROM OLD.screening_status)
     AND (OLD.kind <> 'inbound' OR OLD.state <> 'created') THEN
    RAISE EXCEPTION USING ERRCODE = 'MP008', MESSAGE = 'only a created inbound payment is decided';
  END IF;
  IF OLD.kind = 'inbound' AND NEW.state IS DISTINCT FROM OLD.state THEN
    IF NEW.state = 'settled' AND OLD.state = 'created' AND NEW.screening_status IS DISTINCT FROM 'clear' THEN
      RAISE EXCEPTION USING ERRCODE = 'MP013', MESSAGE = 'an inbound payment is credited only once screened clear';
    END IF;
    IF NEW.state = 'held' AND NEW.screening_status IS DISTINCT FROM 'potential_match' THEN
      RAISE EXCEPTION USING ERRCODE = 'MP013', MESSAGE = 'an inbound payment is held in suspense only on a potential match';
    END IF;
  END IF;
  RETURN NEW;
END $$;
-- +goose StatementEnd
CREATE TRIGGER payments_inbound_rules BEFORE UPDATE ON payments.payments
  FOR EACH ROW EXECUTE FUNCTION payments.payments_inbound_rules();

-- ---------------------------------------------------------------------------
-- pacs.004 messages Mizan owes the rail: one per inbound payment it did not
-- credit (unknown or closed account, other currency, sanctions match). The
-- row is written in the transaction that rejects the payment, then the
-- message is sent; recovery sends it again until the rail has answered.
-- sent_at (the rail accepted it) and rail_refused_status (it refused it,
-- an incident) are final. Ids and codes only.
-- ---------------------------------------------------------------------------
CREATE TABLE payments.inbound_returns (
  payment_id          uuid        PRIMARY KEY REFERENCES payments.payments (id),
  reason_code         text        NOT NULL CHECK (reason_code ~ '^[A-Z0-9]{2,4}$'),
  created_service     text        NOT NULL,
  created_actor       text        NOT NULL,
  created_at          timestamptz NOT NULL DEFAULT now(),
  sent_at             timestamptz,
  rail_refused_status integer CHECK (rail_refused_status BETWEEN 400 AND 499),
  CONSTRAINT inbound_returns_one_outcome CHECK (sent_at IS NULL OR rail_refused_status IS NULL)
);
CREATE INDEX inbound_returns_due ON payments.inbound_returns (created_at)
  WHERE sent_at IS NULL AND rail_refused_status IS NULL;

-- +goose StatementBegin
CREATE FUNCTION payments.inbound_returns_before_insert() RETURNS trigger
LANGUAGE plpgsql SET search_path = pg_catalog, payments AS $$
BEGIN
  IF NOT EXISTS (SELECT 1 FROM payments.payments WHERE id = NEW.payment_id AND kind = 'inbound' AND state = 'rejected') THEN
    RAISE EXCEPTION USING ERRCODE = 'MP013', MESSAGE = 'a pacs.004 is owed only for a rejected inbound payment';
  END IF;
  IF NEW.sent_at IS NOT NULL OR NEW.rail_refused_status IS NOT NULL THEN
    RAISE EXCEPTION USING ERRCODE = 'MP013', MESSAGE = 'a pacs.004 starts unsent';
  END IF;
  NEW.created_service := payments.current_service();
  NEW.created_actor   := payments.current_actor();
  NEW.created_at      := now();
  RETURN NEW;
END $$;
-- +goose StatementEnd
CREATE TRIGGER inbound_returns_before_insert BEFORE INSERT ON payments.inbound_returns
  FOR EACH ROW EXECUTE FUNCTION payments.inbound_returns_before_insert();

-- +goose StatementBegin
CREATE FUNCTION payments.inbound_returns_before_update() RETURNS trigger
LANGUAGE plpgsql SET search_path = pg_catalog, payments AS $$
BEGIN
  IF OLD.sent_at IS NOT NULL OR OLD.rail_refused_status IS NOT NULL THEN
    RAISE EXCEPTION USING ERRCODE = 'MP008', MESSAGE = 'the rail''s answer to a pacs.004 is final';
  END IF;
  IF NEW.sent_at IS NOT NULL THEN
    NEW.sent_at := now();
  END IF;
  RETURN NEW;
END $$;
-- +goose StatementEnd
CREATE TRIGGER inbound_returns_before_update BEFORE UPDATE ON payments.inbound_returns
  FOR EACH ROW EXECUTE FUNCTION payments.inbound_returns_before_update();

REVOKE EXECUTE ON FUNCTION payments.payments_inbound_rules(), payments.inbound_returns_before_insert(),
  payments.inbound_returns_before_update() FROM PUBLIC;

-- Grants. The app inserts the creditor IBAN and records the decision; it
-- never deletes a pacs.004 it owes.
GRANT INSERT (creditor_iban) ON payments.payments TO mizan_payments_app;
GRANT UPDATE (customer_id, creditor_account_id, screening_status, screening_list_version, ledger_suspense_txn_id)
  ON payments.payments TO mizan_payments_app;
GRANT SELECT (creditor_iban_masked, screening_status, screening_list_version, ledger_suspense_txn_id)
  ON payments.payments TO mizan_payments_reader, mizan_payments_auditor;

GRANT SELECT ON payments.inbound_returns TO mizan_payments_app, mizan_payments_reader, mizan_payments_auditor;
GRANT INSERT (payment_id, reason_code) ON payments.inbound_returns TO mizan_payments_app;
GRANT UPDATE (sent_at, rail_refused_status) ON payments.inbound_returns TO mizan_payments_app;

RESET search_path;

-- +goose Down
DROP TABLE payments.inbound_returns;
DROP FUNCTION payments.inbound_returns_before_insert();
DROP FUNCTION payments.inbound_returns_before_update();
DROP TRIGGER payments_inbound_rules ON payments.payments;
DROP FUNCTION payments.payments_inbound_rules();
DELETE FROM payments.payment_transitions WHERE kind = 'inbound' AND from_state = 'created' AND to_state = 'held';
ALTER TABLE payments.payments
  DROP CONSTRAINT payments_inbound_held_shape,
  DROP CONSTRAINT payments_inbound_moved_was_screened,
  DROP CONSTRAINT payments_suspense_inbound_only,
  DROP CONSTRAINT payments_screening_is_result,
  DROP CONSTRAINT payments_screening_has_list,
  DROP CONSTRAINT payments_screening_inbound_only,
  DROP CONSTRAINT payments_creditor_iban_inbound,
  DROP COLUMN ledger_suspense_txn_id,
  DROP COLUMN screening_list_version,
  DROP COLUMN screening_status,
  DROP COLUMN creditor_iban_masked,
  DROP COLUMN creditor_iban;
