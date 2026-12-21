-- Mizan reconciliation (task P8.2): breaks to suspense, maker-checker.
-- Explained in docs/design/reconciliation.md, "Breaks to suspense".
-- Target: PostgreSQL 17. Applied by goose AS mizan_recon_owner.
--
-- One row per proposal to post a break's money difference (rail net less
-- ledger net) between the rail settlement account and the suspense account,
-- so the settlement account agrees with the rail until the break is
-- resolved. A proposal is approved or rejected by a staff user other than
-- the one who proposed it, posted to the ledger under a key derived from
-- (business date, break id, seq), and reversed when the break is resolved or
-- cleared. No personal data: ids, amounts, actors and reasons.

-- +goose Up
-- +goose StatementBegin
DO $$
BEGIN
  IF current_user <> 'mizan_recon_owner' THEN
    RAISE EXCEPTION 'recon migrations must run as mizan_recon_owner, not %', current_user;
  END IF;
END $$;
-- +goose StatementEnd

SET LOCAL search_path = pg_catalog, recon;

-- proposed   the reconciler (system:) or a staff user (user:) proposed it
-- approved   a different staff user approved it; the ledger posting follows
-- posted     the ledger posted it (ledger_txn_id)
-- rejected   a different staff user rejected it; final, nothing posted
-- withdrawn  the break was resolved or cleared before approval; final, nothing posted
-- cleared    the break was resolved or cleared and the posting reversed (reversal_txn_id); final
CREATE TYPE recon.suspense_status AS ENUM ('proposed', 'approved', 'posted', 'rejected', 'withdrawn', 'cleared');

CREATE TABLE recon.suspense_items (
  id                    uuid                  PRIMARY KEY DEFAULT gen_random_uuid(),
  break_id              uuid                  NOT NULL REFERENCES recon.breaks (id),
  -- 1 for a break's first proposal; a break reopened after its item was
  -- cleared, or re-proposed after a rejection, gets the next. Part of the
  -- ledger idempotency key, so a new proposal never replays an old posting.
  seq                   int                   NOT NULL CHECK (seq >= 1),
  business_date         date                  NOT NULL,
  currency              char(3)               NOT NULL CHECK (currency ~ '^[A-Z]{3}$'),
  -- Rail net less ledger net, minor units: positive debits the settlement
  -- account and credits suspense; negative the other way.
  amount_minor          bigint                NOT NULL CHECK (amount_minor <> 0),
  settlement_account_id uuid                  NOT NULL,
  suspense_account_id   uuid                  NOT NULL CHECK (suspense_account_id <> settlement_account_id),
  status                recon.suspense_status NOT NULL DEFAULT 'proposed',
  proposed_by           text                  NOT NULL CHECK (proposed_by ~ '^(user|system):[A-Za-z0-9_.-]{1,64}$'),
  proposed_at           timestamptz           NOT NULL DEFAULT now(),
  decided_by            text                  CHECK (decided_by ~ '^user:[A-Za-z0-9_.-]{1,64}$'),
  decided_at            timestamptz,
  decision_reason       text                  CHECK (length(decision_reason) BETWEEN 1 AND 200 AND decision_reason !~ '[[:cntrl:]]'),
  ledger_txn_id         uuid,
  posted_at             timestamptz,
  reversal_txn_id       uuid,
  closed_by             text                  CHECK (closed_by ~ '^(user|system):[A-Za-z0-9_.-]{1,64}$'),
  closed_at             timestamptz,
  closed_reason         text                  CHECK (length(closed_reason) BETWEEN 1 AND 200 AND closed_reason !~ '[[:cntrl:]]'),
  created_at            timestamptz           NOT NULL DEFAULT now(),
  UNIQUE (break_id, seq),
  -- Maker-checker: the checker is staff and never the maker.
  CHECK (decided_by IS NULL OR decided_by <> proposed_by),
  CHECK (status IN ('proposed', 'withdrawn') OR (decided_by IS NOT NULL AND decided_at IS NOT NULL AND decision_reason IS NOT NULL)),
  CHECK (status NOT IN ('posted', 'cleared') OR (ledger_txn_id IS NOT NULL AND posted_at IS NOT NULL)),
  CHECK (status <> 'cleared' OR reversal_txn_id IS NOT NULL),
  CHECK (status NOT IN ('withdrawn', 'cleared') OR (closed_by IS NOT NULL AND closed_at IS NOT NULL AND closed_reason IS NOT NULL))
);
-- At most one live item per break.
CREATE UNIQUE INDEX suspense_items_live ON recon.suspense_items (break_id)
  WHERE status IN ('proposed', 'approved', 'posted');

-- What an item is never changes; the amount, currency and date are the
-- break's own; status moves only along these edges, and a field once set
-- stays. SQLSTATE MR003.
-- +goose StatementBegin
CREATE FUNCTION recon.suspense_guard() RETURNS trigger
LANGUAGE plpgsql SET search_path = pg_catalog, recon AS $$
DECLARE
  b recon.breaks;
BEGIN
  IF TG_OP = 'INSERT' THEN
    SELECT * INTO b FROM recon.breaks WHERE id = NEW.break_id;
    IF NEW.status <> 'proposed' OR NEW.decided_by IS NOT NULL OR NEW.ledger_txn_id IS NOT NULL
       OR NEW.reversal_txn_id IS NOT NULL OR NEW.closed_by IS NOT NULL THEN
      RAISE EXCEPTION USING ERRCODE = 'MR003', MESSAGE = 'a suspense item is inserted proposed';
    END IF;
    IF b.status NOT IN ('open', 'explained') THEN
      RAISE EXCEPTION USING ERRCODE = 'MR003', MESSAGE = format('break is %s, not open or explained', b.status);
    END IF;
    IF (NEW.business_date, NEW.currency, NEW.amount_minor)
       IS DISTINCT FROM (b.business_date, b.currency, b.rail_net_minor - b.ledger_net_minor) THEN
      RAISE EXCEPTION USING ERRCODE = 'MR003', MESSAGE = 'a suspense item carries its break''s date, currency and rail less ledger net';
    END IF;
    RETURN NEW;
  END IF;
  IF (NEW.id, NEW.break_id, NEW.seq, NEW.business_date, NEW.currency, NEW.amount_minor, NEW.settlement_account_id,
      NEW.suspense_account_id, NEW.proposed_by, NEW.proposed_at, NEW.created_at)
     IS DISTINCT FROM
     (OLD.id, OLD.break_id, OLD.seq, OLD.business_date, OLD.currency, OLD.amount_minor, OLD.settlement_account_id,
      OLD.suspense_account_id, OLD.proposed_by, OLD.proposed_at, OLD.created_at) THEN
    RAISE EXCEPTION USING ERRCODE = 'MR003', MESSAGE = 'what a suspense item is cannot change';
  END IF;
  IF (OLD.decided_by IS NOT NULL AND (NEW.decided_by, NEW.decided_at, NEW.decision_reason) IS DISTINCT FROM (OLD.decided_by, OLD.decided_at, OLD.decision_reason))
     OR (OLD.ledger_txn_id IS NOT NULL AND (NEW.ledger_txn_id, NEW.posted_at) IS DISTINCT FROM (OLD.ledger_txn_id, OLD.posted_at))
     OR (OLD.reversal_txn_id IS NOT NULL AND NEW.reversal_txn_id IS DISTINCT FROM OLD.reversal_txn_id)
     OR (OLD.closed_by IS NOT NULL AND (NEW.closed_by, NEW.closed_at, NEW.closed_reason) IS DISTINCT FROM (OLD.closed_by, OLD.closed_at, OLD.closed_reason)) THEN
    RAISE EXCEPTION USING ERRCODE = 'MR003', MESSAGE = 'a suspense item field, once set, stays';
  END IF;
  IF NEW.status = OLD.status THEN
    IF NEW IS DISTINCT FROM OLD THEN
      RAISE EXCEPTION USING ERRCODE = 'MR003', MESSAGE = 'suspense item fields change only with the status';
    END IF;
    RETURN NEW;
  END IF;
  IF NOT ((OLD.status = 'proposed' AND NEW.status IN ('approved', 'rejected', 'withdrawn'))
       OR (OLD.status = 'approved' AND NEW.status = 'posted')
       OR (OLD.status = 'posted'   AND NEW.status = 'cleared')) THEN
    RAISE EXCEPTION USING ERRCODE = 'MR003',
      MESSAGE = format('suspense item status %s -> %s is not allowed', OLD.status, NEW.status);
  END IF;
  RETURN NEW;
END $$;
-- +goose StatementEnd
CREATE TRIGGER suspense_guard BEFORE INSERT OR UPDATE ON recon.suspense_items
  FOR EACH ROW EXECUTE FUNCTION recon.suspense_guard();
CREATE TRIGGER suspense_no_delete BEFORE DELETE ON recon.suspense_items
  FOR EACH ROW EXECUTE FUNCTION recon.reject_change();
CREATE TRIGGER no_truncate BEFORE TRUNCATE ON recon.suspense_items
  FOR EACH STATEMENT EXECUTE FUNCTION recon.reject_change();

REVOKE EXECUTE ON FUNCTION recon.suspense_guard() FROM PUBLIC;
GRANT SELECT ON recon.suspense_items TO mizan_recon_app, mizan_recon_auditor;
GRANT INSERT (break_id, seq, business_date, currency, amount_minor, settlement_account_id, suspense_account_id, proposed_by)
  ON recon.suspense_items TO mizan_recon_app;
GRANT UPDATE (status, decided_by, decided_at, decision_reason, ledger_txn_id, posted_at, reversal_txn_id,
  closed_by, closed_at, closed_reason) ON recon.suspense_items TO mizan_recon_app;

RESET search_path;

-- +goose Down
DROP TABLE recon.suspense_items;
DROP FUNCTION recon.suspense_guard();
DROP TYPE recon.suspense_status;
