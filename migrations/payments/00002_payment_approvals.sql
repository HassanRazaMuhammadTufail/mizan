-- Payments schema, second migration (task P3.4): limit approvals, and an
-- index for listing the payments a customer received. Explained in
-- docs/design/payments.md ("Internal transfers").
-- Target: PostgreSQL 17. Applied by goose as mizan_payments_owner.
--
-- An approval is the durable record that a payment passed the debtor's
-- limits, written before the ledger is called:
--   * Limits are checked here, under a per-customer lock, against the sum
--     of the customer's approved payments today and this month (Asia/Dubai)
--     that were not rejected or voided. Two payments of one customer are
--     approved one after the other, so their sum can never pass a limit.
--   * A payment with an approval has been decided: recovery after a crash
--     posts it (with the same ledger key) and never decides again, so a
--     posting the ledger made before the crash is never followed by a
--     refusal. A payment without one has not reached the ledger.
--   * An internal payment cannot settle without an approval.
--
-- SQLSTATEs added (domain payments.mizan, internal/payments/store):
--   MP009  single payment limit exceeded
--   MP010  daily outflow limit exceeded
--   MP011  monthly outflow limit exceeded
--   MP012  approval not allowed (payment not created, wrong kind) or a
--          payment settled without one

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

CREATE TABLE payments.payment_approvals (
  payment_id    uuid    PRIMARY KEY REFERENCES payments.payments (id),
  -- Copied from the payment by the insert trigger, so the app cannot misstate them.
  customer_id   uuid    NOT NULL,
  currency      char(3) NOT NULL,
  amount_minor  bigint  NOT NULL CHECK (amount_minor > 0),
  -- The calendar day in Asia/Dubai the limits were counted for, from the
  -- database clock.
  business_date date    NOT NULL,
  -- The limits that applied (customers.GetCustomerLimits), in currency.
  single_limit_minor  bigint NOT NULL CHECK (single_limit_minor > 0),
  daily_limit_minor   bigint NOT NULL CHECK (daily_limit_minor > 0),
  monthly_limit_minor bigint NOT NULL CHECK (monthly_limit_minor > 0),
  -- What was already approved, excluding this payment, when it was approved.
  day_total_before_minor   bigint NOT NULL,
  month_total_before_minor bigint NOT NULL,
  service     text        NOT NULL,
  actor       text        NOT NULL,
  approved_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX payment_approvals_customer_day ON payments.payment_approvals (customer_id, currency, business_date);

-- +goose StatementBegin
CREATE FUNCTION payments.payment_approvals_before_insert() RETURNS trigger
LANGUAGE plpgsql SET search_path = pg_catalog, payments AS $$
DECLARE
  v_pay   payments.payments;
  v_today date := (now() AT TIME ZONE 'Asia/Dubai')::date;
  v_day   bigint;
  v_month bigint;
BEGIN
  SELECT * INTO v_pay FROM payments.payments WHERE id = NEW.payment_id;
  IF NOT FOUND OR v_pay.state <> 'created' OR v_pay.kind NOT IN ('internal', 'outbound')
     OR v_pay.customer_id IS NULL THEN
    RAISE EXCEPTION USING ERRCODE = 'MP012', MESSAGE = 'only a created internal or outbound payment is approved';
  END IF;
  NEW.customer_id   := v_pay.customer_id;
  NEW.currency      := v_pay.currency;
  NEW.amount_minor  := v_pay.amount_minor;
  NEW.business_date := v_today;
  NEW.service       := payments.current_service();
  NEW.actor         := payments.current_actor();
  NEW.approved_at   := now();

  -- One approval at a time per customer, held to commit, so each sees every
  -- approval committed before it. (Statements under READ COMMITTED take a
  -- new snapshot after the lock is granted.)
  PERFORM pg_advisory_xact_lock(hashtextextended('payments.limits:' || NEW.customer_id::text, 0));

  SELECT coalesce(sum(a.amount_minor) FILTER (WHERE a.business_date = v_today), 0),
         coalesce(sum(a.amount_minor), 0)
    INTO v_day, v_month
  FROM payments.payment_approvals a
  JOIN payments.payments p ON p.id = a.payment_id
  WHERE a.customer_id = NEW.customer_id AND a.currency = NEW.currency
    AND a.business_date >= date_trunc('month', v_today)::date
    AND p.state NOT IN ('rejected', 'voided');
  NEW.day_total_before_minor   := v_day;
  NEW.month_total_before_minor := v_month;

  IF NEW.amount_minor > NEW.single_limit_minor THEN
    RAISE EXCEPTION USING ERRCODE = 'MP009', MESSAGE = 'single payment limit exceeded';
  END IF;
  IF v_day + NEW.amount_minor > NEW.daily_limit_minor THEN
    RAISE EXCEPTION USING ERRCODE = 'MP010', MESSAGE = 'daily outflow limit exceeded';
  END IF;
  IF v_month + NEW.amount_minor > NEW.monthly_limit_minor THEN
    RAISE EXCEPTION USING ERRCODE = 'MP011', MESSAGE = 'monthly outflow limit exceeded';
  END IF;
  RETURN NEW;
END $$;
-- +goose StatementEnd
CREATE TRIGGER payment_approvals_before_insert BEFORE INSERT ON payments.payment_approvals
  FOR EACH ROW EXECUTE FUNCTION payments.payment_approvals_before_insert();

-- Append-only, even for the owner (the function from 00001 names the table).
CREATE TRIGGER payment_approvals_no_change BEFORE UPDATE OR DELETE ON payments.payment_approvals
  FOR EACH ROW EXECUTE FUNCTION payments.payment_events_reject_change();
CREATE TRIGGER payment_approvals_no_truncate BEFORE TRUNCATE ON payments.payment_approvals
  FOR EACH STATEMENT EXECUTE FUNCTION payments.payment_events_reject_change();

-- An internal payment settles only once approved.
-- +goose StatementBegin
CREATE FUNCTION payments.payments_settle_needs_approval() RETURNS trigger
LANGUAGE plpgsql SET search_path = pg_catalog, payments AS $$
BEGIN
  IF NOT EXISTS (SELECT 1 FROM payments.payment_approvals WHERE payment_id = OLD.id) THEN
    RAISE EXCEPTION USING ERRCODE = 'MP012', MESSAGE = 'an internal payment settles only once approved';
  END IF;
  RETURN NEW;
END $$;
-- +goose StatementEnd
CREATE TRIGGER payments_settle_needs_approval BEFORE UPDATE OF state ON payments.payments
  FOR EACH ROW WHEN (OLD.kind = 'internal' AND NEW.state = 'settled' AND OLD.state IS DISTINCT FROM NEW.state)
  EXECUTE FUNCTION payments.payments_settle_needs_approval();

-- ListPayments: payments a customer received into one of their accounts.
CREATE INDEX payments_creditor_account ON payments.payments (creditor_account_id, created_at)
  WHERE creditor_account_id IS NOT NULL;

REVOKE EXECUTE ON FUNCTION payments.payment_approvals_before_insert(),
  payments.payments_settle_needs_approval() FROM PUBLIC;
GRANT SELECT ON payments.payment_approvals TO mizan_payments_app, mizan_payments_reader, mizan_payments_auditor;
GRANT INSERT (payment_id, single_limit_minor, daily_limit_minor, monthly_limit_minor)
  ON payments.payment_approvals TO mizan_payments_app;

RESET search_path;

-- +goose Down
DROP INDEX payments.payments_creditor_account;
DROP TRIGGER payments_settle_needs_approval ON payments.payments;
DROP FUNCTION payments.payments_settle_needs_approval();
DROP TABLE payments.payment_approvals;
DROP FUNCTION payments.payment_approvals_before_insert();
