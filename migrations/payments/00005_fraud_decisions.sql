-- Payments schema, fifth migration (task P3.8, issue #32): the pre-payment
-- fraud decision. Explained in docs/design/payments.md ("Fraud rules
-- (P3.8)") and docs/design/fraud-rules.md ("Wiring into payments").
-- Target: PostgreSQL 17. Applied by goose as mizan_payments_owner.
--
-- Every internal transfer and outbound payment is decided by
-- internal/fraud before its limit approval (00002), so before any ledger
-- posting or hold. The decision is recorded here, once per payment:
--   * the outcome, the reason codes, the reasons (rule, code, outcome,
--     satisfied, numbers-only detail), whether step-ups escalated to
--     review, and the fingerprint of the thresholds used. No personal data:
--     codes and numbers only, never a name, IBAN, country or device id.
--   * The first decision recorded for a payment is its decision: a retry
--     or recovery that runs the decision step again reads it back rather
--     than deciding again, as an approval is never decided again.
--   * step_up_payment_id names the payment whose FRAUD_STEP_UP_REQUIRED
--     refusal this payment's step-up answered. It is unique, so a step-up
--     confirmation is spent once, and the trigger accepts only a payment
--     of the same customer that was rejected for step-up.
--   * An internal or outbound payment is approved (00002) only once it has
--     an 'allow' decision, so no code path can post or hold money the rules
--     did not allow.
--
-- SQLSTATE added (domain payments.mizan, internal/payments/store):
--   MP014  fraud decision not allowed (payment not a created internal or
--          outbound payment, a step-up for another customer's payment or one
--          not refused for step-up), or an approval without an 'allow'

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

CREATE TABLE payments.fraud_decisions (
  payment_id     uuid    PRIMARY KEY REFERENCES payments.payments (id),
  -- Copied from the payment by the insert trigger.
  customer_id    uuid    NOT NULL,
  outcome        text    NOT NULL CHECK (outcome IN ('allow', 'step_up', 'review', 'block')),
  -- The reason codes in rule order, e.g. {FRAUD_NEW_PAYEE_AMOUNT}.
  reason_codes   text[]  NOT NULL CHECK (array_to_string(reason_codes, ',') ~ '^(FRAUD_[A-Z_]{1,40}(,FRAUD_[A-Z_]{1,40})*)?$'
                                         AND cardinality(reason_codes) <= 16),
  -- [{"rule","code","outcome","satisfied","detail"}]: rule ids, codes and
  -- numbers only (fraud.Reason).
  reasons        jsonb   NOT NULL CHECK (jsonb_typeof(reasons) = 'array'),
  escalated      boolean NOT NULL,
  config_version text    NOT NULL CHECK (config_version ~ '^[0-9a-f]{4,64}$'),
  -- The refused payment whose step-up this payment passed; spent once.
  step_up_payment_id uuid UNIQUE REFERENCES payments.payments (id),
  service    text        NOT NULL,
  actor      text        NOT NULL,
  decided_at timestamptz NOT NULL DEFAULT now(),
  CONSTRAINT fraud_decisions_step_up_not_self CHECK (step_up_payment_id IS DISTINCT FROM payment_id)
);
CREATE INDEX fraud_decisions_customer ON payments.fraud_decisions (customer_id, decided_at);

-- +goose StatementBegin
CREATE FUNCTION payments.fraud_decisions_before_insert() RETURNS trigger
LANGUAGE plpgsql SET search_path = pg_catalog, payments AS $$
DECLARE
  v_pay payments.payments;
  v_su  payments.payments;
BEGIN
  SELECT * INTO v_pay FROM payments.payments WHERE id = NEW.payment_id;
  IF NOT FOUND OR v_pay.state <> 'created' OR v_pay.kind NOT IN ('internal', 'outbound')
     OR v_pay.customer_id IS NULL THEN
    RAISE EXCEPTION USING ERRCODE = 'MP014', MESSAGE = 'only a created internal or outbound payment is decided';
  END IF;
  IF NEW.step_up_payment_id IS NOT NULL THEN
    SELECT * INTO v_su FROM payments.payments WHERE id = NEW.step_up_payment_id;
    IF NOT FOUND OR v_su.customer_id IS DISTINCT FROM v_pay.customer_id OR v_su.state <> 'rejected'
       OR v_su.reason IS DISTINCT FROM 'fraud_step_up_required' THEN
      RAISE EXCEPTION USING ERRCODE = 'MP014', MESSAGE = 'a step-up answers a payment of the same customer refused for step-up';
    END IF;
  END IF;
  NEW.customer_id := v_pay.customer_id;
  NEW.service     := payments.current_service();
  NEW.actor       := payments.current_actor();
  NEW.decided_at  := now();
  RETURN NEW;
END $$;
-- +goose StatementEnd
CREATE TRIGGER fraud_decisions_before_insert BEFORE INSERT ON payments.fraud_decisions
  FOR EACH ROW EXECUTE FUNCTION payments.fraud_decisions_before_insert();

-- Append-only, even for the owner (the function from 00001 names the table).
CREATE TRIGGER fraud_decisions_no_change BEFORE UPDATE OR DELETE ON payments.fraud_decisions
  FOR EACH ROW EXECUTE FUNCTION payments.payment_events_reject_change();
CREATE TRIGGER fraud_decisions_no_truncate BEFORE TRUNCATE ON payments.fraud_decisions
  FOR EACH STATEMENT EXECUTE FUNCTION payments.payment_events_reject_change();

-- An internal or outbound payment is approved (and so posted or held) only
-- once the fraud rules allowed it.
-- +goose StatementBegin
CREATE FUNCTION payments.payment_approvals_need_fraud_allow() RETURNS trigger
LANGUAGE plpgsql SET search_path = pg_catalog, payments AS $$
BEGIN
  IF NOT EXISTS (SELECT 1 FROM payments.fraud_decisions WHERE payment_id = NEW.payment_id AND outcome = 'allow') THEN
    RAISE EXCEPTION USING ERRCODE = 'MP014', MESSAGE = 'a payment is approved only once the fraud rules allowed it';
  END IF;
  RETURN NEW;
END $$;
-- +goose StatementEnd
-- Fires after payment_approvals_before_insert (name order), so a payment
-- that cannot be approved at all is still MP012.
CREATE TRIGGER payment_approvals_need_fraud_allow BEFORE INSERT ON payments.payment_approvals
  FOR EACH ROW EXECUTE FUNCTION payments.payment_approvals_need_fraud_allow();

-- The rules' history reads need no new index: the customer's activity uses
-- payments_customer_recent and a payee's first use payments_payee (00001).

REVOKE EXECUTE ON FUNCTION payments.fraud_decisions_before_insert(),
  payments.payment_approvals_need_fraud_allow() FROM PUBLIC;
GRANT SELECT ON payments.fraud_decisions TO mizan_payments_app, mizan_payments_reader, mizan_payments_auditor;
GRANT INSERT (payment_id, outcome, reason_codes, reasons, escalated, config_version, step_up_payment_id)
  ON payments.fraud_decisions TO mizan_payments_app;

RESET search_path;

-- +goose Down
DROP TRIGGER payment_approvals_need_fraud_allow ON payments.payment_approvals;
DROP FUNCTION payments.payment_approvals_need_fraud_allow();
DROP TABLE payments.fraud_decisions;
DROP FUNCTION payments.fraud_decisions_before_insert();
