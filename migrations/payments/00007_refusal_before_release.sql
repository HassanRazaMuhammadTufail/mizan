-- Payments schema, seventh migration: the refusal of a held outbound payment
-- is recorded before its hold is released. Explained in
-- docs/design/payments.md ("Saga state table", decision 67).
-- Target: PostgreSQL 17. Applied by goose as mizan_payments_owner.
--
-- The saga used to release the hold in the ledger first and record
-- held -> voided second. If it stopped between the two, the payment was
-- still held, and recovery decided again: when the refusal had gone away
-- meanwhile it sent a payment that had no hold left, so the rail settled
-- and the customer was never charged.
--
-- refused_reason is the decision, written while the payment is still held.
-- From then on (MP015):
--   * the payment can only be voided, for that reason: not sent, not
--     unknown, not settled;
--   * no rail status is recorded on it;
--   * and a held payment is voided only with a refusal recorded first, or on
--     the rail's RJCT, which is itself recorded before the release.
-- A refusal is not recorded once the rail has given a status: the rail has
-- the payment then.
-- This stops a refused payment from being sent later. It does not help one
-- that was already sent when a crash lost the record of it: held, refused and
-- voided while the rail settles it (decision 68, issue #219).
--
-- A column and not a payment_state: the state is part of the public API
-- (PaymentState), and to a customer the payment is held until its hold is
-- released. It is not the reason column either, which by its constraint
-- only a rejected or voided payment has.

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
  ADD COLUMN refused_reason text CHECK (refused_reason ~ '^[a-z][a-z0-9_]{0,63}$'),
  ADD CONSTRAINT payments_refused_shape CHECK (refused_reason IS NULL
    OR (kind = 'outbound' AND state IN ('held', 'voided') AND rail_status IS NULL));

-- +goose StatementBegin
CREATE FUNCTION payments.payments_refusal_rules() RETURNS trigger
LANGUAGE plpgsql SET search_path = pg_catalog, payments AS $$
BEGIN
  IF OLD.refused_reason IS NULL THEN
    IF NEW.refused_reason IS NOT NULL
       AND (OLD.state <> 'held' OR NEW.state <> 'held' OR NEW.rail_status IS NOT NULL) THEN
      RAISE EXCEPTION USING ERRCODE = 'MP015',
        MESSAGE = 'a refusal is recorded only on a held payment the rail has given no status for';
    END IF;
    IF OLD.state = 'held' AND NEW.state = 'voided' AND NEW.rail_status IS DISTINCT FROM 'RJCT' THEN
      RAISE EXCEPTION USING ERRCODE = 'MP015',
        MESSAGE = 'a held payment is voided only once its refusal is recorded';
    END IF;
    RETURN NEW;
  END IF;
  IF NEW.refused_reason IS DISTINCT FROM OLD.refused_reason THEN
    RAISE EXCEPTION USING ERRCODE = 'MP008', MESSAGE = 'a refusal is recorded once';
  END IF;
  IF NEW.rail_status IS NOT NULL THEN
    RAISE EXCEPTION USING ERRCODE = 'MP015', MESSAGE = 'a refused payment takes no rail status';
  END IF;
  IF NEW.state IS DISTINCT FROM OLD.state
     AND (NEW.state <> 'voided' OR NEW.reason IS DISTINCT FROM OLD.refused_reason) THEN
    RAISE EXCEPTION USING ERRCODE = 'MP015', MESSAGE = 'a refused payment can only be voided, for the reason recorded';
  END IF;
  RETURN NEW;
END $$;
-- +goose StatementEnd
CREATE TRIGGER payments_refusal_rules BEFORE UPDATE ON payments.payments
  FOR EACH ROW WHEN (OLD.kind = 'outbound')
  EXECUTE FUNCTION payments.payments_refusal_rules();

REVOKE EXECUTE ON FUNCTION payments.payments_refusal_rules() FROM PUBLIC;

GRANT UPDATE (refused_reason) ON payments.payments TO mizan_payments_app;
GRANT SELECT (refused_reason) ON payments.payments TO mizan_payments_reader, mizan_payments_auditor;

RESET search_path;

-- +goose Down
DROP TRIGGER payments_refusal_rules ON payments.payments;
DROP FUNCTION payments.payments_refusal_rules();
ALTER TABLE payments.payments DROP COLUMN refused_reason;
