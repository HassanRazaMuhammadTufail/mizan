-- Mizan payments schema, the first payments migration (task P3.1).
-- Explained in docs/design/payments.md. Decisions: ADR-002 (idempotency key
-- per client, committed in_progress before any external call), ADR-003 (the
-- outbox comes in phase 4), ADR-007 (counterparty IBANs and names behind
-- column grants, masked copies for everyone else).
-- Target: PostgreSQL 17.
--
-- Applied by goose AS mizan_payments_owner, never as a superuser. The roles
-- are cluster-wide, so deploy/postgres/init/04-payments-roles.sql creates
-- them once, as a superuser, and makes mizan_payments_owner the owner of the
-- payments database. migrations/README.md explains the split.
--
-- Roles. NOLOGIN group roles; each environment creates login roles that are
-- members of exactly one of them.
--   owner    owns every object; migrations run as it
--   app      the running payments service
--   reader   read-only reporting, without counterparty IBANs, names or
--            remittance text (masked copies only)
--   auditor  read-only like reader, plus the audit log and verify_audit()
--
-- SQLSTATEs raised here (domain payments.mizan, internal/payments/store):
--   MP001  payment state transition not allowed, or the payment is final
--   MP002  idempotency key change not allowed (it is final, or set-once)
--   MP003  mizan.service or mizan.actor is not set or invalid
--   MP004  payment_events is append-only
--   MP005  idempotency key cannot be deleted yet
--   MP006  payee not usable (unknown, another customer's, deleted, not
--          screened clear) or its screening result is final
--   MP007  return not allowed (original not settled, wrong kind, amount or
--          currency)
--   MP008  a set-once payment field cannot change (ledger ids, a final rail
--          status)
--
-- goose runs the whole Up section in one transaction.

-- +goose Up
-- Refuse to run as anyone but the owner: objects created by a superuser or a
-- login role would be owned by the wrong role and escape the grants below.
-- +goose StatementBegin
DO $$
BEGIN
  IF current_user <> 'mizan_payments_owner' THEN
    RAISE EXCEPTION 'payments migrations must run as mizan_payments_owner, not %', current_user;
  END IF;
END $$;
-- +goose StatementEnd

CREATE SCHEMA payments AUTHORIZATION mizan_payments_owner;
REVOKE ALL ON SCHEMA payments FROM PUBLIC;
SET LOCAL search_path = pg_catalog, payments;

-- ---------------------------------------------------------------------------
-- Identity. The service sets mizan.service (from its mTLS certificate) and
-- mizan.actor (from the verified token) per transaction, as db.WithIdentity
-- does. Rows record both from the settings, never from the request.
-- ---------------------------------------------------------------------------
-- +goose StatementBegin
CREATE FUNCTION payments.current_service() RETURNS text
LANGUAGE plpgsql STABLE SET search_path = pg_catalog AS $$
DECLARE
  v text := nullif(current_setting('mizan.service', true), '');
BEGIN
  IF v IS NULL OR v !~ '^[a-z][a-z0-9-]{1,30}$' THEN
    RAISE EXCEPTION USING ERRCODE = 'MP003', MESSAGE = 'mizan.service is not set or invalid';
  END IF;
  RETURN v;
END $$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE FUNCTION payments.current_actor() RETURNS text
LANGUAGE plpgsql STABLE SET search_path = pg_catalog AS $$
DECLARE
  v text := nullif(current_setting('mizan.actor', true), '');
BEGIN
  IF v IS NULL OR v !~ '^(user|customer|system):[A-Za-z0-9_.-]{1,64}$' THEN
    RAISE EXCEPTION USING ERRCODE = 'MP003', MESSAGE = 'mizan.actor is not set or invalid';
  END IF;
  RETURN v;
END $$;
-- +goose StatementEnd

-- ---------------------------------------------------------------------------
-- Payees (P3.7, P3.8). A customer's saved beneficiary at another bank. An
-- outbound payment can only go to a payee, and copies the payee's IBAN, name
-- and BIC when it is created, so what was screened is what is sent.
--
-- The IBAN and name are third-party personal data that the pacs.008 must
-- carry (ADR-007, wire transfer rule), so payments holds them, plaintext
-- behind column grants like the customers service: only the app selects
-- them; everyone else sees the masked copies, generated here so they cannot
-- drift. IBAN, name and BIC never change: a customer deletes the payee and
-- adds a new one, which restarts the new-payee window. created_at is set by
-- the database, so the 24 hour new-payee cap (P3.8) cannot be dodged by
-- backdating. Deleting is soft: a payment keeps its payee.
--
-- Domestic instant rail only: UAE IBANs, check digits verified as in
-- customers.customer_accounts.
-- ---------------------------------------------------------------------------
CREATE TYPE payments.screening_status AS ENUM
  ('not_screened', 'clear', 'potential_match', 'confirmed_match');

CREATE TABLE payments.payees (
  id          uuid PRIMARY KEY,
  customer_id uuid NOT NULL,                     -- customers service id; no FK across services

  -- PII, plaintext behind column grants (see above).
  iban        text NOT NULL CONSTRAINT payees_iban_valid CHECK (CASE
                WHEN iban ~ '^AE[0-9]{21}$'
                THEN (substr(iban, 5) || '1014' || substr(iban, 3, 2))::numeric % 97 = 1
                ELSE false END),
  name        text NOT NULL CHECK (length(name) BETWEEN 1 AND 140 AND name !~ '[[:cntrl:]]'
                                   AND name = btrim(name)),
  -- Masked copies, the only forms the reader, auditor, logs and events see.
  -- iban_masked matches the ledger's counterparty_ref pattern.
  iban_masked text GENERATED ALWAYS AS (substr(iban, 1, 4) || '****' || right(iban, 4)) STORED,
  name_masked text GENERATED ALWAYS AS (regexp_replace(name, '(\S)\S*', '\1***', 'g')) STORED,

  agent_bic   text NOT NULL CHECK (agent_bic ~ '^[A-Z0-9]{4}[A-Z]{2}[A-Z0-9]{2}([A-Z0-9]{3})?$'),

  -- Sanctions screening before any send (P3.7).
  screening_status       payments.screening_status NOT NULL DEFAULT 'not_screened',
  screened_at            timestamptz,
  screening_list_version text CHECK (screening_list_version ~ '^[A-Za-z0-9_.:-]{1,64}$'),

  created_service text        NOT NULL,
  created_actor   text        NOT NULL,
  created_at      timestamptz NOT NULL DEFAULT now(),
  deleted_at      timestamptz,

  CONSTRAINT payees_screened_has_time CHECK ((screening_status = 'not_screened') = (screened_at IS NULL)),
  CONSTRAINT payees_screened_has_list CHECK ((screened_at IS NULL) = (screening_list_version IS NULL)),
  CONSTRAINT payees_deleted_after_created CHECK (deleted_at IS NULL OR deleted_at >= created_at)
);
-- One live payee per customer and IBAN.
CREATE UNIQUE INDEX payees_one_live_per_iban ON payments.payees (customer_id, iban)
  WHERE deleted_at IS NULL;
CREATE INDEX payees_customer ON payments.payees (customer_id, created_at DESC);

-- +goose StatementBegin
CREATE FUNCTION payments.payees_before_insert() RETURNS trigger
LANGUAGE plpgsql SET search_path = pg_catalog, payments AS $$
BEGIN
  IF NEW.screening_status <> 'not_screened' OR NEW.deleted_at IS NOT NULL THEN
    RAISE EXCEPTION USING ERRCODE = 'MP006', MESSAGE = 'a payee starts unscreened and live';
  END IF;
  NEW.created_service := payments.current_service();
  NEW.created_actor   := payments.current_actor();
  NEW.created_at      := now();
  RETURN NEW;
END $$;
-- +goose StatementEnd
CREATE TRIGGER payees_before_insert BEFORE INSERT ON payments.payees
  FOR EACH ROW EXECUTE FUNCTION payments.payees_before_insert();

-- +goose StatementBegin
CREATE FUNCTION payments.payees_before_update() RETURNS trigger
LANGUAGE plpgsql SET search_path = pg_catalog, payments AS $$
BEGIN
  IF OLD.deleted_at IS NOT NULL THEN
    RAISE EXCEPTION USING ERRCODE = 'MP006', MESSAGE = 'payee is deleted';
  END IF;
  IF OLD.screening_status = 'confirmed_match'
     AND NEW.screening_status IS DISTINCT FROM OLD.screening_status THEN
    RAISE EXCEPTION USING ERRCODE = 'MP006', MESSAGE = 'a confirmed sanctions match is final';
  END IF;
  IF NEW.deleted_at IS NOT NULL THEN
    NEW.deleted_at := now();
  END IF;
  RETURN NEW;
END $$;
-- +goose StatementEnd
CREATE TRIGGER payees_before_update BEFORE UPDATE ON payments.payees
  FOR EACH ROW EXECUTE FUNCTION payments.payees_before_update();

-- ---------------------------------------------------------------------------
-- Payments. One row per money movement the service owns:
--   internal  customer to customer inside Mizan (P3.4): one ledger posting
--   outbound  to another bank over the rail (P3.5): hold, send, settle or void
--   inbound   from another bank (P3.6): one ledger posting on pacs.008
--   return    a pacs.004 against a settled inbound or outbound (P3.6)
--
-- Money is bigint minor units with an ISO 4217 currency, as in the ledger.
-- Ledger transaction ids are plain uuids: the ledger is another database.
-- Each saga step calls the ledger with a key derived from the payment id
-- (pay:<id>:hold, :settle, :void, :post), so a retried step never posts
-- twice (ADR-002); the ids it returns are recorded here, once.
-- ---------------------------------------------------------------------------
CREATE TYPE payments.payment_kind AS ENUM ('internal', 'outbound', 'inbound', 'return');

-- created   accepted, nothing external done yet
-- held      outbound: ledger hold placed; not known to be at the rail
-- sent      outbound: the rail accepted the pacs.008 for processing
-- unknown   outbound: the send or its answer was lost; the hold is KEPT
--           until the rail's own answer (pacs.002, a resubmission of the
--           same UETR, or camt.053) says what happened
-- settled   money moved: posted (internal, inbound, return) or the hold
--           settled after ACSC (outbound)
-- rejected  refused before any money moved; nothing to undo; final
-- voided    outbound: the hold was released; final
-- returned  a settled outbound or inbound was returned by a settled return
--           row (kind return); final
CREATE TYPE payments.payment_state AS ENUM
  ('created', 'held', 'sent', 'unknown', 'settled', 'rejected', 'voided', 'returned');

-- pacs.002 transaction statuses (internal/iso20022).
CREATE TYPE payments.rail_status AS ENUM ('ACCP', 'PDNG', 'ACSC', 'RJCT');

-- Allowed state changes per kind. The app reads it; only a migration
-- changes it.
CREATE TABLE payments.payment_transitions (
  kind       payments.payment_kind  NOT NULL,
  from_state payments.payment_state NOT NULL,
  to_state   payments.payment_state NOT NULL,
  PRIMARY KEY (kind, from_state, to_state),
  CHECK (from_state <> to_state)
);
INSERT INTO payments.payment_transitions VALUES
  ('internal', 'created',  'settled'),    -- posted (transfer)
  ('internal', 'created',  'rejected'),   -- refused: KYC, limits, fraud, ledger
  ('outbound', 'created',  'held'),       -- hold placed (payment_out pending)
  ('outbound', 'created',  'rejected'),   -- refused before the hold
  ('outbound', 'held',     'sent'),       -- rail accepted the pacs.008
  ('outbound', 'held',     'unknown'),    -- send timed out: may or may not be at the rail
  ('outbound', 'held',     'voided'),     -- rail refused the submission outright
  ('outbound', 'held',     'settled'),    -- ACSC arrived before sent was recorded
  ('outbound', 'sent',     'settled'),    -- ACSC, hold settled
  ('outbound', 'sent',     'voided'),     -- RJCT, hold voided
  ('outbound', 'sent',     'unknown'),    -- no status report in time
  ('outbound', 'unknown',  'sent'),       -- resubmitted, rail accepted
  ('outbound', 'unknown',  'settled'),    -- ACSC found
  ('outbound', 'unknown',  'voided'),     -- RJCT found
  ('outbound', 'settled',  'returned'),   -- pacs.004 from the creditor's bank
  ('inbound',  'created',  'settled'),    -- credited (payment_in)
  ('inbound',  'created',  'rejected'),   -- unknown or closed account, screening
  ('inbound',  'settled',  'returned'),   -- we sent it back (pacs.004)
  ('return',   'created',  'settled'),    -- posted (payment_return)
  ('return',   'created',  'rejected');

CREATE TABLE payments.payments (
  id    uuid                   PRIMARY KEY,   -- UUIDv7, generated by the service
  kind  payments.payment_kind  NOT NULL,
  state payments.payment_state NOT NULL DEFAULT 'created',

  amount_minor bigint  NOT NULL CHECK (amount_minor > 0),
  currency     char(3) NOT NULL CHECK (currency ~ '^[A-Z]{3}$'),

  -- Mizan's side: the customer and their ledger accounts.
  customer_id         uuid,                  -- payer (internal, outbound) or payee (inbound, return)
  debtor_account_id   uuid,                  -- ledger account debited
  creditor_account_id uuid,                  -- ledger account credited

  -- The other bank's side. Outbound: copied from the payee by the insert
  -- trigger. Inbound: the debtor in the pacs.008. PII, behind column grants.
  payee_id               uuid REFERENCES payments.payees (id),
  counterparty_iban      text CONSTRAINT payments_counterparty_iban_valid CHECK (counterparty_iban IS NULL OR CASE
                           WHEN counterparty_iban ~ '^AE[0-9]{21}$'
                           THEN (substr(counterparty_iban, 5) || '1014' || substr(counterparty_iban, 3, 2))::numeric % 97 = 1
                           ELSE false END),
  counterparty_name      text CHECK (length(counterparty_name) BETWEEN 1 AND 140
                                     AND counterparty_name !~ '[[:cntrl:]]'),
  counterparty_agent_bic text CHECK (counterparty_agent_bic ~ '^[A-Z0-9]{4}[A-Z]{2}[A-Z0-9]{2}([A-Z0-9]{3})?$'),
  counterparty_iban_masked text GENERATED ALWAYS AS
    (substr(counterparty_iban, 1, 4) || '****' || right(counterparty_iban, 4)) STORED,
  counterparty_name_masked text GENERATED ALWAYS AS
    (regexp_replace(counterparty_name, '(\S)\S*', '\1***', 'g')) STORED,
  -- Free text from the payer: attacker-controlled and possibly personal, so
  -- app-only like the name.
  remittance_info text CHECK (length(remittance_info) BETWEEN 1 AND 140
                              AND remittance_info !~ '[[:cntrl:]]'),

  -- ISO 20022 references (outbound, inbound). The UETR is the rail's
  -- idempotency key and reconciliation's join key: unique across every kind,
  -- so an inbound pacs.008 is credited once and a payment can never meet
  -- its own UETR coming back.
  uetr          text CONSTRAINT payments_uetr_format
                CHECK (uetr ~ '^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$'),
  end_to_end_id text CHECK (length(end_to_end_id) BETWEEN 1 AND 35 AND end_to_end_id !~ '[[:cntrl:]]'),

  -- Returns (kind return): the payment returned and the pacs.004 reason.
  original_payment_id uuid REFERENCES payments.payments (id),
  return_reason_code  text CHECK (return_reason_code ~ '^[A-Z0-9]{2,4}$'),

  -- Ledger references, each set once.
  ledger_hold_id uuid,                       -- outbound: the pending transaction
  ledger_txn_id  uuid,                       -- the posting, or the hold's settlement
  ledger_void_id uuid,                       -- outbound: the hold's release

  -- Outbound: the last pacs.002 status. ACSC and RJCT are final.
  rail_status      payments.rail_status,
  rail_reason_code text CHECK (rail_reason_code ~ '^[A-Z0-9]{2,4}$'),

  -- Why a payment was rejected or voided: a code, never free text.
  reason text CHECK (reason ~ '^[a-z][a-z0-9_]{0,63}$'),

  created_service text        NOT NULL,
  created_actor   text        NOT NULL,
  created_at      timestamptz NOT NULL DEFAULT now(),
  updated_at      timestamptz NOT NULL DEFAULT now(),

  CONSTRAINT payments_uetr_key UNIQUE (uetr),
  CONSTRAINT payments_shape CHECK (CASE kind
    WHEN 'internal' THEN
      customer_id IS NOT NULL AND debtor_account_id IS NOT NULL AND creditor_account_id IS NOT NULL
      AND debtor_account_id <> creditor_account_id
      AND num_nonnulls(payee_id, counterparty_iban, counterparty_name, counterparty_agent_bic,
                       uetr, end_to_end_id, original_payment_id, return_reason_code) = 0
    WHEN 'outbound' THEN
      customer_id IS NOT NULL AND debtor_account_id IS NOT NULL AND creditor_account_id IS NULL
      AND payee_id IS NOT NULL
      AND num_nonnulls(counterparty_iban, counterparty_name, counterparty_agent_bic, uetr, end_to_end_id) = 5
      AND num_nonnulls(original_payment_id, return_reason_code) = 0
    WHEN 'inbound' THEN
      debtor_account_id IS NULL AND payee_id IS NULL
      AND num_nonnulls(counterparty_iban, counterparty_name, counterparty_agent_bic, uetr, end_to_end_id) = 5
      AND num_nonnulls(original_payment_id, return_reason_code) = 0
      AND (state NOT IN ('settled', 'returned') OR (creditor_account_id IS NOT NULL AND customer_id IS NOT NULL))
    WHEN 'return' THEN
      original_payment_id IS NOT NULL AND return_reason_code IS NOT NULL
      AND num_nonnulls(payee_id, counterparty_iban, counterparty_name, counterparty_agent_bic,
                       uetr, remittance_info) = 0
      AND (state <> 'settled' OR (num_nonnulls(debtor_account_id, creditor_account_id) = 1 AND customer_id IS NOT NULL))
    END),
  -- Money moved exactly when there is a ledger posting or settlement.
  CONSTRAINT payments_settled_has_txn CHECK ((state IN ('settled', 'returned')) = (ledger_txn_id IS NOT NULL)),
  CONSTRAINT payments_voided_has_void CHECK ((state = 'voided') = (ledger_void_id IS NOT NULL)),
  -- Only outbound payments hold; every outbound past created/rejected has one.
  CONSTRAINT payments_hold_outbound_only CHECK (kind = 'outbound' OR ledger_hold_id IS NULL),
  CONSTRAINT payments_outbound_has_hold CHECK (kind <> 'outbound' OR state IN ('created', 'rejected')
                                               OR ledger_hold_id IS NOT NULL),
  CONSTRAINT payments_rail_outbound_only CHECK (kind = 'outbound' OR rail_status IS NULL),
  CONSTRAINT payments_rjct_has_reason CHECK ((rail_status IS NOT DISTINCT FROM 'RJCT') = (rail_reason_code IS NOT NULL)),
  -- An outbound payment settles only on the rail's ACSC, and is never voided
  -- after it: the rail's settlement is final.
  CONSTRAINT payments_outbound_settled_on_acsc CHECK (kind <> 'outbound' OR state NOT IN ('settled', 'returned')
                                                      OR rail_status IS NOT DISTINCT FROM 'ACSC'),
  CONSTRAINT payments_never_void_acsc CHECK (state <> 'voided' OR rail_status IS DISTINCT FROM 'ACSC'),
  CONSTRAINT payments_reason_when_refused CHECK ((state IN ('rejected', 'voided')) = (reason IS NOT NULL))
);
-- One live return per payment: a pacs.004 is posted once. A rejected return
-- row does not block a later, valid one.
CREATE UNIQUE INDEX payments_one_return_per_original ON payments.payments (original_payment_id)
  WHERE kind = 'return' AND state <> 'rejected';
-- Saga recovery (P3.5): payments not yet final or settled.
CREATE INDEX payments_open ON payments.payments (updated_at)
  WHERE state IN ('created', 'held', 'sent', 'unknown');
-- Limits and fraud rules (P3.4, P3.8): a customer's recent payments.
CREATE INDEX payments_customer_recent ON payments.payments (customer_id, created_at);
CREATE INDEX payments_payee ON payments.payments (payee_id) WHERE payee_id IS NOT NULL;

-- +goose StatementBegin
CREATE FUNCTION payments.payments_before_insert() RETURNS trigger
LANGUAGE plpgsql SET search_path = pg_catalog, payments AS $$
DECLARE
  v_payee payments.payees;
  v_orig  payments.payments;
BEGIN
  IF NEW.state <> 'created' THEN
    RAISE EXCEPTION USING ERRCODE = 'MP001', MESSAGE = 'a payment starts created';
  END IF;
  IF num_nonnulls(NEW.ledger_hold_id, NEW.ledger_txn_id, NEW.ledger_void_id,
                  NEW.rail_status, NEW.rail_reason_code, NEW.reason) > 0 THEN
    RAISE EXCEPTION USING ERRCODE = 'MP001', MESSAGE = 'a new payment has no outcome yet';
  END IF;

  IF NEW.kind = 'outbound' THEN
    -- The payee must be the payer's own, and live. Its details are copied,
    -- so the app cannot send to an IBAN other than the one screened.
    SELECT * INTO v_payee FROM payments.payees WHERE id = NEW.payee_id;
    IF NOT FOUND OR v_payee.customer_id IS DISTINCT FROM NEW.customer_id
       OR v_payee.deleted_at IS NOT NULL THEN
      RAISE EXCEPTION USING ERRCODE = 'MP006', MESSAGE = 'payee not usable for this payment';
    END IF;
    NEW.counterparty_iban      := v_payee.iban;
    NEW.counterparty_name      := v_payee.name;
    NEW.counterparty_agent_bic := v_payee.agent_bic;
  ELSIF NEW.kind = 'return' THEN
    SELECT * INTO v_orig FROM payments.payments WHERE id = NEW.original_payment_id;
    IF NOT FOUND OR v_orig.kind NOT IN ('outbound', 'inbound') OR v_orig.state <> 'settled'
       OR v_orig.currency <> NEW.currency OR NEW.amount_minor > v_orig.amount_minor THEN
      RAISE EXCEPTION USING ERRCODE = 'MP007',
        MESSAGE = 'return needs a settled outbound or inbound payment, same currency, amount not above it';
    END IF;
  END IF;

  NEW.created_service := payments.current_service();
  NEW.created_actor   := payments.current_actor();
  NEW.created_at      := now();
  NEW.updated_at      := now();
  RETURN NEW;
END $$;
-- +goose StatementEnd
CREATE TRIGGER payments_before_insert BEFORE INSERT ON payments.payments
  FOR EACH ROW EXECUTE FUNCTION payments.payments_before_insert();

-- +goose StatementBegin
CREATE FUNCTION payments.payments_before_update() RETURNS trigger
LANGUAGE plpgsql SET search_path = pg_catalog, payments AS $$
DECLARE
  v_screening payments.screening_status;
  v_deleted   timestamptz;
BEGIN
  IF OLD.state IN ('rejected', 'voided', 'returned') THEN
    RAISE EXCEPTION USING ERRCODE = 'MP001', MESSAGE = format('payment is final (%s)', OLD.state);
  END IF;

  -- Set-once references.
  IF (OLD.ledger_hold_id IS NOT NULL AND NEW.ledger_hold_id IS DISTINCT FROM OLD.ledger_hold_id)
     OR (OLD.ledger_txn_id IS NOT NULL AND NEW.ledger_txn_id IS DISTINCT FROM OLD.ledger_txn_id)
     OR (OLD.ledger_void_id IS NOT NULL AND NEW.ledger_void_id IS DISTINCT FROM OLD.ledger_void_id) THEN
    RAISE EXCEPTION USING ERRCODE = 'MP008', MESSAGE = 'a ledger reference is set once';
  END IF;
  -- A pacs.002 status arrives only for an outbound payment at or past the
  -- send, and ACSC and RJCT are final.
  IF NEW.rail_status IS DISTINCT FROM OLD.rail_status
     OR NEW.rail_reason_code IS DISTINCT FROM OLD.rail_reason_code THEN
    IF OLD.rail_status IN ('ACSC', 'RJCT') THEN
      RAISE EXCEPTION USING ERRCODE = 'MP008', MESSAGE = format('rail status %s is final', OLD.rail_status);
    END IF;
    IF OLD.state NOT IN ('held', 'sent', 'unknown') THEN
      RAISE EXCEPTION USING ERRCODE = 'MP001',
        MESSAGE = format('no rail status in state %s', OLD.state);
    END IF;
  END IF;

  IF NEW.state IS DISTINCT FROM OLD.state THEN
    IF NOT EXISTS (SELECT 1 FROM payments.payment_transitions
                   WHERE kind = OLD.kind AND from_state = OLD.state AND to_state = NEW.state) THEN
      RAISE EXCEPTION USING ERRCODE = 'MP001',
        MESSAGE = format('%s payment %s -> %s is not allowed', OLD.kind, OLD.state, NEW.state);
    END IF;
    -- Screening before the money leaves (P3.7): the hold is placed only
    -- for a live payee screened clear.
    IF OLD.kind = 'outbound' AND NEW.state = 'held' THEN
      SELECT screening_status, deleted_at INTO v_screening, v_deleted
      FROM payments.payees WHERE id = OLD.payee_id;
      IF v_screening IS DISTINCT FROM 'clear' OR v_deleted IS NOT NULL THEN
        RAISE EXCEPTION USING ERRCODE = 'MP006', MESSAGE = 'payee is not screened clear';
      END IF;
    END IF;
    -- Once the payment may be at the rail, only the rail's RJCT releases the
    -- hold: an unknown outcome keeps it.
    IF NEW.state = 'voided' AND OLD.state IN ('sent', 'unknown')
       AND NEW.rail_status IS DISTINCT FROM 'RJCT' THEN
      RAISE EXCEPTION USING ERRCODE = 'MP001',
        MESSAGE = format('a %s payment is voided only on the rail''s RJCT', OLD.state);
    END IF;
    -- Returned only once a settled return row exists for it.
    IF NEW.state = 'returned' AND NOT EXISTS (
         SELECT 1 FROM payments.payments
         WHERE original_payment_id = OLD.id AND kind = 'return' AND state = 'settled') THEN
      RAISE EXCEPTION USING ERRCODE = 'MP007', MESSAGE = 'returned needs a settled return';
    END IF;
  END IF;

  NEW.updated_at := now();
  RETURN NEW;
END $$;
-- +goose StatementEnd
CREATE TRIGGER payments_before_update BEFORE UPDATE ON payments.payments
  FOR EACH ROW EXECUTE FUNCTION payments.payments_before_update();

-- ---------------------------------------------------------------------------
-- Payment history. One row per payment created and per change of state or
-- rail status, written by a trigger on payments, so the app cannot skip or
-- forge it (it has no INSERT here). Append-only even for the owner. Ids and
-- codes only, never PII.
-- ---------------------------------------------------------------------------
CREATE TABLE payments.payment_events (
  id               bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  payment_id       uuid                   NOT NULL REFERENCES payments.payments (id),
  at               timestamptz            NOT NULL DEFAULT now(),
  from_state       payments.payment_state,           -- NULL when created
  to_state         payments.payment_state NOT NULL,
  rail_status      payments.rail_status,
  rail_reason_code text,
  reason           text,
  ledger_hold_id   uuid,
  ledger_txn_id    uuid,
  ledger_void_id   uuid,
  service          text                   NOT NULL,
  actor            text                   NOT NULL
);
CREATE INDEX payment_events_payment ON payments.payment_events (payment_id, id);

-- +goose StatementBegin
CREATE FUNCTION payments.payments_record_event() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, payments AS $$
BEGIN
  IF TG_OP = 'UPDATE' AND NEW.state IS NOT DISTINCT FROM OLD.state
     AND NEW.rail_status IS NOT DISTINCT FROM OLD.rail_status THEN
    RETURN NULL;
  END IF;
  INSERT INTO payments.payment_events (payment_id, from_state, to_state, rail_status, rail_reason_code,
                                       reason, ledger_hold_id, ledger_txn_id, ledger_void_id, service, actor)
  VALUES (NEW.id, CASE WHEN TG_OP = 'UPDATE' THEN OLD.state END, NEW.state, NEW.rail_status,
          NEW.rail_reason_code, NEW.reason, NEW.ledger_hold_id, NEW.ledger_txn_id, NEW.ledger_void_id,
          payments.current_service(), payments.current_actor());
  RETURN NULL;
END $$;
-- +goose StatementEnd
CREATE TRIGGER payments_record_event AFTER INSERT OR UPDATE ON payments.payments
  FOR EACH ROW EXECUTE FUNCTION payments.payments_record_event();

-- +goose StatementBegin
CREATE FUNCTION payments.payment_events_reject_change() RETURNS trigger
LANGUAGE plpgsql SET search_path = pg_catalog, payments AS $$
BEGIN
  RAISE EXCEPTION USING ERRCODE = 'MP004',
    MESSAGE = format('%s is append-only: %s is not allowed', TG_TABLE_NAME, TG_OP);
END $$;
-- +goose StatementEnd
CREATE TRIGGER payment_events_no_change BEFORE UPDATE OR DELETE ON payments.payment_events
  FOR EACH ROW EXECUTE FUNCTION payments.payment_events_reject_change();
CREATE TRIGGER payment_events_no_truncate BEFORE TRUNCATE ON payments.payment_events
  FOR EACH STATEMENT EXECUTE FUNCTION payments.payment_events_reject_change();

-- ---------------------------------------------------------------------------
-- Idempotency keys (ADR-002). One row per (calling service, API client,
-- key). The service is taken from mizan.service; the client id is the
-- authenticated API client the gateway identified (Kong consumer), or the
-- service's own name for internal callers, never a value from the body.
--
-- The claim is an INSERT ... ON CONFLICT DO NOTHING, committed as
-- in_progress (with the payment row in state created, when there is one)
-- before anything leaves the service. A concurrent duplicate's INSERT waits
-- for the claim to commit and then sees it. Then:
--   completed  the operation finished; response_code 0 and the stored
--              response, replayed verbatim to a retry
--   failed     the operation ended in an error that is itself the answer
--              (a refusal, a rejected payment); the error code and body
--              are replayed, the operation never re-runs
-- A key left in_progress by a crash is picked up by recovery (P3.5), which
-- takes the lease by moving locked_at forward, finishes the payment from
-- its last committed state, then completes the key. Final keys are deleted
-- 24 hours after completion, never earlier (MP005).
-- ---------------------------------------------------------------------------
CREATE TYPE payments.idempotency_state AS ENUM ('in_progress', 'completed', 'failed');

CREATE TABLE payments.idempotency_keys (
  service         text                       NOT NULL,
  client_id       text                       NOT NULL CHECK (client_id ~ '^[A-Za-z0-9_.:-]{1,64}$'),
  key             text                       NOT NULL CHECK (key ~ '^[A-Za-z0-9_.:-]{1,128}$'),
  -- What the key was used for (create_transfer, create_payment, add_payee),
  -- so a key reused for another operation is refused like a changed body.
  operation       text                       NOT NULL CHECK (operation ~ '^[a-z][a-z0-9_]{0,31}$'),
  -- SHA-256 of the canonical request, computed by the service.
  request_hash    bytea                      NOT NULL CHECK (length(request_hash) = 32),
  state           payments.idempotency_state NOT NULL DEFAULT 'in_progress',
  payment_id      uuid REFERENCES payments.payments (id) DEFERRABLE INITIALLY DEFERRED,
  -- The answer replayed to a retry: a gRPC status code and the serialised
  -- response or status. It holds what the API returned, which is masked.
  response_code   integer CHECK (response_code BETWEEN 0 AND 16),
  response_body   bytea   CHECK (length(response_body) <= 65536),
  created_at      timestamptz NOT NULL DEFAULT now(),
  -- When the current attempt claimed the key: set at the claim, moved by a
  -- recovery worker taking over a stale attempt.
  locked_at       timestamptz NOT NULL DEFAULT now(),
  completed_at    timestamptz,

  PRIMARY KEY (service, client_id, key),
  CONSTRAINT idempotency_final_has_response CHECK ((state = 'in_progress') = (response_code IS NULL)),
  CONSTRAINT idempotency_final_has_time CHECK ((state = 'in_progress') = (completed_at IS NULL)),
  CONSTRAINT idempotency_completed_is_ok CHECK (state <> 'completed' OR response_code = 0),
  CONSTRAINT idempotency_failed_is_error CHECK (state <> 'failed' OR response_code <> 0)
);
CREATE INDEX idempotency_keys_stale ON payments.idempotency_keys (locked_at) WHERE state = 'in_progress';
CREATE INDEX idempotency_keys_reap ON payments.idempotency_keys (completed_at) WHERE state <> 'in_progress';

-- +goose StatementBegin
CREATE FUNCTION payments.idempotency_before_insert() RETURNS trigger
LANGUAGE plpgsql SET search_path = pg_catalog, payments AS $$
BEGIN
  IF NEW.state <> 'in_progress' OR NEW.response_code IS NOT NULL OR NEW.response_body IS NOT NULL THEN
    RAISE EXCEPTION USING ERRCODE = 'MP002', MESSAGE = 'an idempotency key starts in_progress';
  END IF;
  NEW.service    := payments.current_service();
  NEW.created_at := now();
  NEW.locked_at  := now();
  RETURN NEW;
END $$;
-- +goose StatementEnd
CREATE TRIGGER idempotency_before_insert BEFORE INSERT ON payments.idempotency_keys
  FOR EACH ROW EXECUTE FUNCTION payments.idempotency_before_insert();

-- +goose StatementBegin
CREATE FUNCTION payments.idempotency_before_update() RETURNS trigger
LANGUAGE plpgsql SET search_path = pg_catalog, payments AS $$
BEGIN
  IF OLD.state <> 'in_progress' THEN
    RAISE EXCEPTION USING ERRCODE = 'MP002', MESSAGE = format('idempotency key is final (%s)', OLD.state);
  END IF;
  IF OLD.payment_id IS NOT NULL AND NEW.payment_id IS DISTINCT FROM OLD.payment_id THEN
    RAISE EXCEPTION USING ERRCODE = 'MP002', MESSAGE = 'an idempotency key''s payment is set once';
  END IF;
  IF NEW.locked_at IS DISTINCT FROM OLD.locked_at THEN
    NEW.locked_at := now();
  END IF;
  IF NEW.state <> 'in_progress' THEN
    NEW.completed_at := now();
  END IF;
  RETURN NEW;
END $$;
-- +goose StatementEnd
CREATE TRIGGER idempotency_before_update BEFORE UPDATE ON payments.idempotency_keys
  FOR EACH ROW EXECUTE FUNCTION payments.idempotency_before_update();

-- +goose StatementBegin
CREATE FUNCTION payments.idempotency_before_delete() RETURNS trigger
LANGUAGE plpgsql SET search_path = pg_catalog, payments AS $$
BEGIN
  IF OLD.state = 'in_progress' OR OLD.completed_at > now() - interval '24 hours' THEN
    RAISE EXCEPTION USING ERRCODE = 'MP005',
      MESSAGE = 'an idempotency key is kept until 24 hours after it completes';
  END IF;
  RETURN OLD;
END $$;
-- +goose StatementEnd
CREATE TRIGGER idempotency_before_delete BEFORE DELETE ON payments.idempotency_keys
  FOR EACH ROW EXECUTE FUNCTION payments.idempotency_before_delete();

-- ---------------------------------------------------------------------------
-- Outbox: not here. Phase 4 (ADR-003) adds payments.outbox in a new
-- migration; payment transitions will then write their event to it in the
-- same transaction as the state change. payment_events is the history, not
-- the outbox, and is never published or deleted.
--
-- Reconciliation (P3.9) adds its own tables for camt.053 statements and
-- breaks; it joins on payments.uetr.
-- ---------------------------------------------------------------------------

-- ---------------------------------------------------------------------------
-- Audit log: staff and customer actions on payees and reads of personal
-- data. Payment state changes are recorded in payment_events instead, so
-- the payment path does not take the audit chain lock on every step.
-- ---------------------------------------------------------------------------
-- BEGIN audit.SQL("payments")
-- Rendered once from internal/platform/audit as of commit 81fd18b (P2.1, #89)
-- and pasted verbatim. TestMigrationAuditBlockIsCurrent fails if it differs from
-- audit.SQL("payments"); a change to the audit package needs a new migration.
-- Shared audit log for schema payments, rendered by audit.SQL (internal/platform/audit).
-- Same design as the ledger's audit_log (migrations/ledger/00001): append-only,
-- hash-chained in commit order under a per-schema advisory lock, written only
-- through payments.audit(), verified by payments.verify_audit().
--
-- Expects the schema to exist, owned by the role running this migration, and
-- the roles mizan_payments_app and mizan_payments_auditor to exist.
-- Advisory lock key 5573919891709084707 is derived from the schema name (audit.LockKey).

CREATE TABLE payments.audit_log (
  seq       bigint      PRIMARY KEY,           -- assigned under the chain lock
  at        timestamptz NOT NULL DEFAULT now(),
  service   text        NOT NULL,
  actor     text        NOT NULL,
  action    text        NOT NULL CHECK (action ~ '^[a-z_]+\.[a-z_]+$'),
  subject   text        NOT NULL,              -- ids only, never PII
  details   jsonb       NOT NULL DEFAULT '{}',
  prev_hash bytea,
  hash      bytea       NOT NULL
);

-- +goose StatementBegin
CREATE FUNCTION payments.audit_row_hash(p_prev bytea, p payments.audit_log) RETURNS bytea
LANGUAGE sql IMMUTABLE SET search_path = pg_catalog, payments AS $$
  SELECT sha256(coalesce(p_prev, '\x'::bytea) || convert_to(concat_ws('|',
    p.seq, to_char(p.at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US'),
    p.service, p.actor, p.action, p.subject, p.details::text), 'UTF8'));
$$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE FUNCTION payments.audit_before_insert() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, payments AS $$
DECLARE
  v_last payments.audit_log;
BEGIN
  -- Held to commit, so rows join the chain in commit order. Under READ
  -- COMMITTED the next statement sees every row committed before the lock.
  PERFORM pg_advisory_xact_lock(5573919891709084707);
  SELECT * INTO v_last FROM payments.audit_log ORDER BY seq DESC LIMIT 1;
  NEW.seq       := coalesce(v_last.seq, 0) + 1;
  NEW.at        := now();
  NEW.prev_hash := v_last.hash;
  NEW.hash      := payments.audit_row_hash(NEW.prev_hash, NEW);
  RETURN NEW;
END $$;
-- +goose StatementEnd
CREATE TRIGGER audit_before_insert BEFORE INSERT ON payments.audit_log
  FOR EACH ROW EXECUTE FUNCTION payments.audit_before_insert();

-- Append-only, even for the table owner.
-- +goose StatementBegin
CREATE FUNCTION payments.audit_reject_change() RETURNS trigger
LANGUAGE plpgsql SET search_path = pg_catalog, payments AS $$
BEGIN
  RAISE EXCEPTION USING ERRCODE = 'ML014',
    MESSAGE = format('%s is append-only: %s is not allowed', TG_TABLE_NAME, TG_OP);
END $$;
-- +goose StatementEnd
CREATE TRIGGER audit_log_no_change BEFORE UPDATE OR DELETE ON payments.audit_log
  FOR EACH ROW EXECUTE FUNCTION payments.audit_reject_change();
CREATE TRIGGER audit_log_no_truncate BEFORE TRUNCATE ON payments.audit_log
  FOR EACH STATEMENT EXECUTE FUNCTION payments.audit_reject_change();

-- The service's way in: records the current identity (mizan.service,
-- mizan.actor), as set by db.WithIdentity. Raises if either is missing.
-- +goose StatementBegin
CREATE FUNCTION payments.audit(p_action text, p_subject text, p_details jsonb DEFAULT '{}')
RETURNS void LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, payments AS $$
DECLARE
  v_service text := nullif(current_setting('mizan.service', true), '');
  v_actor   text := nullif(current_setting('mizan.actor', true), '');
BEGIN
  IF v_service IS NULL OR v_service !~ '^[a-z][a-z0-9-]{1,30}$' THEN
    RAISE EXCEPTION USING ERRCODE = 'ML017', MESSAGE = 'mizan.service is not set or invalid';
  END IF;
  IF v_actor IS NULL OR v_actor !~ '^(user|customer|system):[A-Za-z0-9_.-]{1,64}$' THEN
    RAISE EXCEPTION USING ERRCODE = 'ML017', MESSAGE = 'mizan.actor is not set or invalid';
  END IF;
  INSERT INTO payments.audit_log (service, actor, action, subject, details)
  VALUES (v_service, v_actor, p_action, p_subject, coalesce(p_details, '{}'));
END $$;
-- +goose StatementEnd

-- One row per problem. Run as the read-only auditor role.
-- +goose StatementBegin
CREATE FUNCTION payments.verify_audit()
RETURNS TABLE (problem text, subject text)
LANGUAGE plpgsql STABLE SET search_path = pg_catalog, payments AS $$
DECLARE
  a      payments.audit_log;
  v_prev bytea;
  v_seen bigint := 0;
BEGIN
  FOR a IN SELECT * FROM payments.audit_log ORDER BY seq LOOP
    v_seen := v_seen + 1;
    IF a.seq <> v_seen OR a.prev_hash IS DISTINCT FROM v_prev
       OR a.hash <> payments.audit_row_hash(a.prev_hash, a) THEN
      problem := 'audit log chain broken'; subject := a.seq::text; RETURN NEXT;
    END IF;
    v_seen := a.seq;   -- resync, so one gap is one problem, not one per later row
    v_prev := a.hash;
  END LOOP;
END $$;
-- +goose StatementEnd

-- Grants. Nothing executes by default; the app role never gets INSERT.
REVOKE EXECUTE ON FUNCTION payments.audit_row_hash(bytea, payments.audit_log),
  payments.audit_before_insert(), payments.audit_reject_change(),
  payments.audit(text, text, jsonb), payments.verify_audit() FROM PUBLIC;
GRANT USAGE ON SCHEMA payments TO mizan_payments_app, mizan_payments_auditor;
GRANT SELECT ON payments.audit_log TO mizan_payments_app, mizan_payments_auditor;
GRANT EXECUTE ON FUNCTION payments.audit(text, text, jsonb) TO mizan_payments_app;
GRANT EXECUTE ON FUNCTION payments.verify_audit(),
  payments.audit_row_hash(bytea, payments.audit_log) TO mizan_payments_auditor;
-- END audit.SQL("payments")

-- ---------------------------------------------------------------------------
-- Grants. Nothing executes by default. The app inserts only the columns it
-- supplies (state, outcome, the calling service and actor, timestamps and
-- an outbound payment's counterparty come from defaults and triggers) and
-- updates only what the saga changes: state, ledger references, rail status
-- and the reason. It never updates amounts, accounts, counterparties or
-- references, never writes payment_events or the audit log directly, and
-- never deletes a payment or a payee. It deletes idempotency keys only once
-- they have expired (trigger).
-- ---------------------------------------------------------------------------
REVOKE EXECUTE ON ALL FUNCTIONS IN SCHEMA payments FROM PUBLIC;
GRANT USAGE ON SCHEMA payments TO mizan_payments_app, mizan_payments_reader, mizan_payments_auditor;
-- Called by the triggers, which run as the writing role.
GRANT EXECUTE ON FUNCTION payments.current_service(), payments.current_actor() TO mizan_payments_app;

GRANT SELECT ON payments.payments, payments.payment_events, payments.payees,
  payments.payment_transitions, payments.idempotency_keys TO mizan_payments_app;

GRANT INSERT (id, kind, amount_minor, currency, customer_id, debtor_account_id, creditor_account_id,
  payee_id, counterparty_iban, counterparty_name, counterparty_agent_bic, remittance_info,
  uetr, end_to_end_id, original_payment_id, return_reason_code)
  ON payments.payments TO mizan_payments_app;
GRANT UPDATE (state, ledger_hold_id, ledger_txn_id, ledger_void_id, rail_status, rail_reason_code, reason)
  ON payments.payments TO mizan_payments_app;

GRANT INSERT (id, customer_id, iban, name, agent_bic) ON payments.payees TO mizan_payments_app;
GRANT UPDATE (screening_status, screened_at, screening_list_version, deleted_at)
  ON payments.payees TO mizan_payments_app;

GRANT INSERT (client_id, key, operation, request_hash, payment_id)
  ON payments.idempotency_keys TO mizan_payments_app;
GRANT UPDATE (state, payment_id, response_code, response_body, locked_at)
  ON payments.idempotency_keys TO mizan_payments_app;
GRANT DELETE ON payments.idempotency_keys TO mizan_payments_app;

-- Reporting and audit see no counterparty IBAN, name or remittance text,
-- only the masked copies, and no stored API responses or request hashes.
GRANT SELECT (id, kind, state, amount_minor, currency, customer_id, debtor_account_id,
  creditor_account_id, payee_id, counterparty_iban_masked, counterparty_name_masked,
  counterparty_agent_bic, uetr, end_to_end_id, original_payment_id, return_reason_code,
  ledger_hold_id, ledger_txn_id, ledger_void_id, rail_status, rail_reason_code, reason,
  created_service, created_actor, created_at, updated_at)
  ON payments.payments TO mizan_payments_reader, mizan_payments_auditor;
GRANT SELECT (id, customer_id, iban_masked, name_masked, agent_bic, screening_status, screened_at,
  screening_list_version, created_service, created_actor, created_at, deleted_at)
  ON payments.payees TO mizan_payments_reader, mizan_payments_auditor;
GRANT SELECT (service, client_id, operation, state, payment_id, response_code, created_at,
  locked_at, completed_at)
  ON payments.idempotency_keys TO mizan_payments_reader, mizan_payments_auditor;
GRANT SELECT ON payments.payment_events, payments.payment_transitions
  TO mizan_payments_reader, mizan_payments_auditor;

-- CONNECT for the group roles; the database name differs per environment.
-- +goose StatementBegin
DO $$
BEGIN
  EXECUTE format('GRANT CONNECT ON DATABASE %I TO mizan_payments_app, mizan_payments_reader, mizan_payments_auditor',
                 current_database());
END $$;
-- +goose StatementEnd

-- goose records the version in public.goose_db_version in this transaction.
RESET search_path;

-- +goose Down
-- Drops every payments object and the data in it. Only the owner can, and
-- production never runs a Down.
-- +goose StatementBegin
DO $$
BEGIN
  EXECUTE format('REVOKE CONNECT ON DATABASE %I FROM mizan_payments_app, mizan_payments_reader, mizan_payments_auditor',
                 current_database());
END $$;
-- +goose StatementEnd
DROP SCHEMA payments CASCADE;
