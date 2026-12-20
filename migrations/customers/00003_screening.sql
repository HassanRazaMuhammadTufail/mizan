-- Customers schema, third migration (task P2.6): sanctions and PEP screening.
-- Results of each screening, cases a person must decide, the enhanced due
-- diligence flag, and one more allowed status change. Explained in
-- docs/design/customers.md ("Sanctions and PEP screening").
-- Target: PostgreSQL 17. Applied by goose as mizan_customers_owner.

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

-- A customer suspended at onboarding by a potential match goes back to
-- pending when the match is dismissed and KYC has not been verified.
INSERT INTO customers.customer_status_transitions VALUES ('suspended', 'pending');

CREATE TYPE customers.screening_band    AS ENUM ('clear', 'potential', 'strong');
CREATE TYPE customers.screening_trigger AS ENUM ('onboarding', 'kyc', 'rescreen');
CREATE TYPE customers.screening_case_state AS ENUM ('open', 'confirmed', 'dismissal_requested', 'dismissed');

-- A politically exposed person needs enhanced due diligence. It is a flag
-- for staff, not a block: nothing freezes or suspends on it.
ALTER TABLE customers.customers ADD COLUMN enhanced_due_diligence boolean NOT NULL DEFAULT false;

-- One row per screening of a customer: the best sanctions candidate and the
-- best PEP candidate, with which list version produced them. It holds ids,
-- scores and coarse signals only: never a name, a name token or the engine's
-- explanation, so it is not personal data and may be read by reporting.
CREATE TABLE customers.screening_results (
  id          uuid PRIMARY KEY,
  customer_id uuid NOT NULL REFERENCES customers.customers (id),
  trigger     customers.screening_trigger NOT NULL,
  screened_at timestamptz NOT NULL DEFAULT now(),
  -- The label stored on the customer, and the digests of the two list files
  -- it was made from (SHA-256 of the bytes loaded).
  list_version    text  NOT NULL CHECK (list_version ~ '^[A-Za-z0-9_.:-]{1,64}$'),
  un_list_sha256  bytea NOT NULL CHECK (length(un_list_sha256) = 32),
  pep_list_sha256 bytea NOT NULL CHECK (length(pep_list_sha256) = 32),

  sanctions_band        customers.screening_band NOT NULL,
  sanctions_score_bp    integer      CHECK (sanctions_score_bp BETWEEN 0 AND 10000),
  sanctions_entry_id    text         CHECK (sanctions_entry_id ~ '^[A-Za-z0-9_.:-]{1,64}$'),
  sanctions_name_match  text         CHECK (sanctions_name_match IN ('primary', 'alias (good)', 'alias (low)')),
  sanctions_dob         text         CHECK (sanctions_dob IN ('unknown', 'exact', 'year', 'mismatch', 'ignored')),
  sanctions_nationality text         CHECK (sanctions_nationality IN ('unknown', 'match', 'mismatch', 'ignored')),

  pep_band     customers.screening_band NOT NULL,
  pep_score_bp integer      CHECK (pep_score_bp BETWEEN 0 AND 10000),
  pep_entry_id text         CHECK (pep_entry_id ~ '^[A-Za-z0-9_.:-]{1,64}$'),

  -- A clear band names no entry; any other band names one.
  CONSTRAINT sanctions_entry_iff_hit CHECK (
    (sanctions_band = 'clear') = (sanctions_entry_id IS NULL)
    AND (sanctions_band = 'clear') = (sanctions_score_bp IS NULL)),
  CONSTRAINT pep_entry_iff_hit CHECK (
    (pep_band = 'clear') = (pep_entry_id IS NULL)
    AND (pep_band = 'clear') = (pep_score_bp IS NULL))
);
CREATE INDEX screening_results_customer ON customers.screening_results (customer_id, screened_at DESC);

-- A sanctions candidate a person must decide. At most one is live per
-- customer (everything but dismissed), so a confirmed match is not reopened
-- and a customer under review is not flagged twice.
--   open                 suspended, awaiting a decision
--   confirmed            frozen: the customer stays suspended and their ledger
--                        accounts are frozen; only P2.7 lifts it
--   dismissal_requested  a person dismissed it and the ledger unblock waits
--                        for a second person (the ledger's maker-checker)
--   dismissed            customer restored
CREATE TABLE customers.screening_cases (
  id          uuid PRIMARY KEY,
  customer_id uuid NOT NULL REFERENCES customers.customers (id),
  result_id   uuid NOT NULL REFERENCES customers.screening_results (id),
  state       customers.screening_case_state NOT NULL DEFAULT 'open',
  -- The status to go back to on dismissal.
  previous_status customers.customer_status NOT NULL,
  opened_at   timestamptz NOT NULL DEFAULT now(),
  -- The person who confirmed or first dismissed it, and when.
  decided_at  timestamptz,
  decided_by  text CHECK (decided_by ~ '^user:[A-Za-z0-9_.-]{1,64}$'),
  -- The second person who approved a dismissal, and when.
  approved_at timestamptz,
  approved_by text CHECK (approved_by ~ '^user:[A-Za-z0-9_.-]{1,64}$'),
  -- The ledger's request to lift the block, while it waits for approval.
  ledger_change_id uuid,
  -- Set when the ledger accounts reflect the state (blocked for open,
  -- frozen for confirmed); cleared whenever the state changes. A pass finishes
  -- the cases where it is null.
  ledger_synced_at timestamptz,

  CONSTRAINT case_decided_iff_decision CHECK ((state = 'open') = (decided_at IS NULL)),
  CONSTRAINT case_decided_by_with_decision CHECK ((decided_at IS NULL) = (decided_by IS NULL)),
  CONSTRAINT case_approval_complete CHECK ((approved_at IS NULL) = (approved_by IS NULL)),
  CONSTRAINT case_approver_is_second_person CHECK (approved_by IS NULL OR approved_by <> decided_by),
  CONSTRAINT case_change_only_when_waiting CHECK (ledger_change_id IS NULL OR state IN ('dismissal_requested', 'dismissed'))
);
CREATE UNIQUE INDEX screening_one_live_case ON customers.screening_cases (customer_id)
  WHERE state <> 'dismissed';
CREATE INDEX screening_cases_unsynced ON customers.screening_cases (opened_at)
  WHERE ledger_synced_at IS NULL AND state IN ('open', 'confirmed');
CREATE INDEX screening_cases_state ON customers.screening_cases (state, opened_at);

CREATE TABLE customers.screening_case_transitions (
  from_state customers.screening_case_state NOT NULL,
  to_state   customers.screening_case_state NOT NULL,
  PRIMARY KEY (from_state, to_state),
  CHECK (from_state <> to_state)
);
INSERT INTO customers.screening_case_transitions VALUES
  ('open',                'confirmed'),
  ('open',                'dismissal_requested'),
  ('open',                'dismissed'),             -- nothing on the ledger to unblock
  ('dismissal_requested', 'dismissed'),
  ('dismissal_requested', 'confirmed');             -- the second person disagrees

-- +goose StatementBegin
CREATE FUNCTION customers.screening_cases_before_update() RETURNS trigger
LANGUAGE plpgsql SET search_path = pg_catalog, customers AS $$
BEGIN
  IF NEW.state IS DISTINCT FROM OLD.state AND NOT EXISTS (
       SELECT 1 FROM customers.screening_case_transitions
       WHERE from_state = OLD.state AND to_state = NEW.state) THEN
    RAISE EXCEPTION USING ERRCODE = 'MC004',
      MESSAGE = format('screening case state %s -> %s is not allowed', OLD.state, NEW.state);
  END IF;
  IF NEW.customer_id <> OLD.customer_id OR NEW.result_id <> OLD.result_id
     OR NEW.previous_status <> OLD.previous_status THEN
    RAISE EXCEPTION USING ERRCODE = 'MC004', MESSAGE = 'a screening case cannot change its customer, result or previous status';
  END IF;
  RETURN NEW;
END $$;
-- +goose StatementEnd
CREATE TRIGGER screening_cases_before_update BEFORE UPDATE ON customers.screening_cases
  FOR EACH ROW EXECUTE FUNCTION customers.screening_cases_before_update();

-- Results are append-only: nobody updates or deletes one.
-- +goose StatementBegin
CREATE FUNCTION customers.screening_results_reject_change() RETURNS trigger
LANGUAGE plpgsql SET search_path = pg_catalog, customers AS $$
BEGIN
  RAISE EXCEPTION USING ERRCODE = 'MC004', MESSAGE = 'screening_results is append-only';
END $$;
-- +goose StatementEnd
CREATE TRIGGER screening_results_no_change BEFORE UPDATE OR DELETE ON customers.screening_results
  FOR EACH ROW EXECUTE FUNCTION customers.screening_results_reject_change();
CREATE TRIGGER screening_results_no_truncate BEFORE TRUNCATE ON customers.screening_results
  FOR EACH STATEMENT EXECUTE FUNCTION customers.screening_results_reject_change();

-- Grants. The app inserts results and cases, and updates only the columns
-- of a case that a decision changes; nothing is deleted.
REVOKE EXECUTE ON FUNCTION customers.screening_cases_before_update(),
  customers.screening_results_reject_change() FROM PUBLIC;
GRANT SELECT, INSERT ON customers.screening_results TO mizan_customers_app;
GRANT SELECT ON customers.screening_cases, customers.screening_case_transitions TO mizan_customers_app;
GRANT INSERT (id, customer_id, result_id, previous_status) ON customers.screening_cases TO mizan_customers_app;
GRANT UPDATE (state, decided_at, decided_by, approved_at, approved_by, ledger_change_id, ledger_synced_at)
  ON customers.screening_cases TO mizan_customers_app;
GRANT UPDATE (enhanced_due_diligence) ON customers.customers TO mizan_customers_app;
GRANT SELECT (enhanced_due_diligence) ON customers.customers TO mizan_customers_reader, mizan_customers_auditor;
GRANT SELECT ON customers.screening_results, customers.screening_cases,
  customers.screening_case_transitions TO mizan_customers_reader, mizan_customers_auditor;

RESET search_path;

-- +goose Down
DELETE FROM customers.customer_status_transitions WHERE from_status = 'suspended' AND to_status = 'pending';
DROP TABLE customers.screening_case_transitions;
DROP TABLE customers.screening_cases;
DROP TABLE customers.screening_results;
DROP FUNCTION customers.screening_cases_before_update();
DROP FUNCTION customers.screening_results_reject_change();
ALTER TABLE customers.customers DROP COLUMN enhanced_due_diligence;
DROP TYPE customers.screening_case_state;
DROP TYPE customers.screening_trigger;
DROP TYPE customers.screening_band;
