-- Payments schema, eighth migration: the refusal of a created outbound
-- payment whose hold was placed is recorded before the hold is released.
-- Explained in docs/design/payments.md ("Saga state table", decision 69,
-- which follows the owner's decision 67).
-- Target: PostgreSQL 17. Applied by goose as mizan_payments_owner.
--
-- The saga places the hold (CreateHold) and then records created -> held.
-- If the payee's screening changed in between, the database refuses the move
-- (MP006), and the saga used to release the hold first and record the
-- rejection second. If the ledger's answer to the release was lost, the
-- payment stayed created and approved; once the payee was cleared again, the
-- next attempt got the same, released, hold back from CreateHold and sent
-- the payment with nothing held: the rail settled and the customer was never
-- charged. Decision 67's defect, one step earlier.
--
-- Now refused_reason and the hold's id are written together on the created
-- payment, before the release. From then on (MP015):
--   * a refusal on a created payment is recorded only together with the hold
--     it is about to release, and the payment stays created;
--   * a created payment that has it moves only to rejected, for that reason:
--     never to held, so never to the rail;
--   * a created or rejected payment has a hold id only with a refusal
--     (payments_hold_refused).
-- The rejected payment keeps the hold's id, so its history shows the hold
-- that was placed and released. The release's own id is not kept: by
-- payments_voided_has_void only a voided payment has one; the ledger has it
-- under the payment's void key.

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
  DROP CONSTRAINT payments_refused_shape,
  ADD CONSTRAINT payments_refused_shape CHECK (refused_reason IS NULL
    OR (kind = 'outbound' AND rail_status IS NULL
        AND (state IN ('held', 'voided') OR (state IN ('created', 'rejected') AND ledger_hold_id IS NOT NULL)))),
  ADD CONSTRAINT payments_hold_refused CHECK (kind <> 'outbound' OR state NOT IN ('created', 'rejected')
    OR ledger_hold_id IS NULL OR refused_reason IS NOT NULL);

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION payments.payments_refusal_rules() RETURNS trigger
LANGUAGE plpgsql SET search_path = pg_catalog, payments AS $$
BEGIN
  IF OLD.refused_reason IS NULL THEN
    IF NEW.refused_reason IS NOT NULL THEN
      IF OLD.state = 'created' THEN
        -- 00008: the hold is placed and the payee changed. The refusal comes
        -- with the hold it is about to release, and the payment stays created.
        IF NEW.state <> 'created' OR NEW.ledger_hold_id IS NULL THEN
          RAISE EXCEPTION USING ERRCODE = 'MP015',
            MESSAGE = 'a created payment is refused only together with the hold it releases';
        END IF;
      ELSIF OLD.state <> 'held' OR NEW.state <> 'held' OR NEW.rail_status IS NOT NULL THEN
        RAISE EXCEPTION USING ERRCODE = 'MP015',
          MESSAGE = 'a refusal is recorded only on a held payment the rail has given no status for';
      END IF;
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
  -- A refused created payment is only rejected, a refused held one only
  -- voided, and for the reason recorded.
  IF NEW.state IS DISTINCT FROM OLD.state
     AND (NEW.state <> CASE OLD.state WHEN 'created' THEN 'rejected'::payments.payment_state ELSE 'voided' END
          OR NEW.reason IS DISTINCT FROM OLD.refused_reason) THEN
    RAISE EXCEPTION USING ERRCODE = 'MP015', MESSAGE = 'a refused payment can only be rejected or voided, for the reason recorded';
  END IF;
  RETURN NEW;
END $$;
-- +goose StatementEnd

RESET search_path;

-- +goose Down
-- The function as 00007 made it. The old shape is added NOT VALID: rows the
-- Up allowed (refused created or rejected payments) would fail it.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION payments.payments_refusal_rules() RETURNS trigger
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
ALTER TABLE payments.payments
  DROP CONSTRAINT payments_hold_refused,
  DROP CONSTRAINT payments_refused_shape,
  ADD CONSTRAINT payments_refused_shape CHECK (refused_reason IS NULL
    OR (kind = 'outbound' AND state IN ('held', 'voided') AND rail_status IS NULL)) NOT VALID;
