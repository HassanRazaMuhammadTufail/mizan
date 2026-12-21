-- Payments schema, third migration (task P3.5): an outbound payment is held
-- only once approved. Explained in docs/design/payments.md ("Outbound
-- payments").
-- Target: PostgreSQL 17. Applied by goose as mizan_payments_owner.
--
-- The saga records the limit approval (00002) before it asks the ledger for
-- the hold, exactly as an internal transfer records it before the posting.
-- This makes the order a database rule: created -> held is refused (MP012)
-- for an outbound payment that has no approval, so no code path can hold,
-- and then send, money that was never checked against the limits.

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

-- +goose StatementBegin
CREATE FUNCTION payments.payments_hold_needs_approval() RETURNS trigger
LANGUAGE plpgsql SET search_path = pg_catalog, payments AS $$
BEGIN
  IF NOT EXISTS (SELECT 1 FROM payments.payment_approvals WHERE payment_id = OLD.id) THEN
    RAISE EXCEPTION USING ERRCODE = 'MP012', MESSAGE = 'an outbound payment is held only once approved';
  END IF;
  RETURN NEW;
END $$;
-- +goose StatementEnd
CREATE TRIGGER payments_hold_needs_approval BEFORE UPDATE OF state ON payments.payments
  FOR EACH ROW WHEN (OLD.kind = 'outbound' AND NEW.state = 'held' AND OLD.state IS DISTINCT FROM NEW.state)
  EXECUTE FUNCTION payments.payments_hold_needs_approval();

REVOKE EXECUTE ON FUNCTION payments.payments_hold_needs_approval() FROM PUBLIC;

RESET search_path;

-- +goose Down
DROP TRIGGER payments_hold_needs_approval ON payments.payments;
DROP FUNCTION payments.payments_hold_needs_approval();
