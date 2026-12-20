-- Mizan customers schema, the first customers migration (task P2.2).
-- Explained in docs/design/customers.md. Decisions: ADR-007 (PII only here,
-- Emirates ID numbers envelope-encrypted, reads of PII audited).
-- Target: PostgreSQL 17.
--
-- Applied by goose AS mizan_customers_owner, never as a superuser. The roles
-- are cluster-wide, so deploy/postgres/init/03-customers-roles.sql creates
-- them once, as a superuser, and makes mizan_customers_owner the owner of the
-- customers database. migrations/README.md explains the split.
--
-- Roles. NOLOGIN group roles; each environment creates login roles that are
-- members of exactly one of them.
--   owner    owns every object; migrations run as it
--   app      the running customers service
--   reader   read-only reporting, without the PII columns
--   auditor  read-only like reader, plus the audit log and verify_audit()
--
-- SQLSTATEs raised here (domain customers.mizan, internal/customers/store):
--   MC001  KYC state transition not allowed, or the record is final
--   MC002  customer status transition not allowed
--   MC003  mizan.service is not set or invalid
--
-- goose runs the whole Up section in one transaction.

-- +goose Up
-- Refuse to run as anyone but the owner: objects created by a superuser or a
-- login role would be owned by the wrong role and escape the grants below.
-- +goose StatementBegin
DO $$
BEGIN
  IF current_user <> 'mizan_customers_owner' THEN
    RAISE EXCEPTION 'customers migrations must run as mizan_customers_owner, not %', current_user;
  END IF;
END $$;
-- +goose StatementEnd

CREATE SCHEMA customers AUTHORIZATION mizan_customers_owner;
REVOKE ALL ON SCHEMA customers FROM PUBLIC;
SET LOCAL search_path = pg_catalog, customers;

-- ---------------------------------------------------------------------------
-- Identity. The service sets mizan.service (from its mTLS certificate) and
-- mizan.actor (from the verified token) per transaction, as db.WithIdentity
-- does. Rows record the service from the setting, never from the request.
-- ---------------------------------------------------------------------------
-- +goose StatementBegin
CREATE FUNCTION customers.current_service() RETURNS text
LANGUAGE plpgsql STABLE SET search_path = pg_catalog AS $$
DECLARE
  v text := nullif(current_setting('mizan.service', true), '');
BEGIN
  IF v IS NULL OR v !~ '^[a-z][a-z0-9-]{1,30}$' THEN
    RAISE EXCEPTION USING ERRCODE = 'MC003', MESSAGE = 'mizan.service is not set or invalid';
  END IF;
  RETURN v;
END $$;
-- +goose StatementEnd

-- ---------------------------------------------------------------------------
-- Tiers and their limits. Configuration, seeded here; the app reads them and
-- cannot change them. Money is bigint minor units (fils for AED) with an ISO
-- 4217 currency, as in the ledger.
-- ---------------------------------------------------------------------------
CREATE TABLE customers.tiers (
  code        text PRIMARY KEY CHECK (code ~ '^[a-z][a-z0-9_]{0,31}$'),
  description text NOT NULL CHECK (length(description) BETWEEN 1 AND 200)
);
INSERT INTO customers.tiers VALUES
  ('basic',    'Before KYC is verified: low limits, no outbound transfers to new payees'),
  ('standard', 'KYC verified'),
  ('premium',  'KYC verified, enhanced due diligence done');

CREATE TYPE customers.limit_kind AS ENUM
  ('single_payment', 'daily_outflow', 'monthly_outflow', 'max_balance');

CREATE TABLE customers.tier_limits (
  tier         text                 NOT NULL REFERENCES customers.tiers (code),
  kind         customers.limit_kind NOT NULL,
  currency     char(3)              NOT NULL CHECK (currency ~ '^[A-Z]{3}$'),
  amount_minor bigint               NOT NULL CHECK (amount_minor >= 0),
  PRIMARY KEY (tier, kind, currency)
);
-- Every tier has every kind in AED. Illustrative amounts, not a bank's policy.
INSERT INTO customers.tier_limits (tier, kind, amount_minor, currency) VALUES
  ('basic',    'single_payment',     500000, 'AED'),
  ('basic',    'daily_outflow',     1000000, 'AED'),
  ('basic',    'monthly_outflow',   2000000, 'AED'),
  ('basic',    'max_balance',       2000000, 'AED'),
  ('standard', 'single_payment',    5000000, 'AED'),
  ('standard', 'daily_outflow',    10000000, 'AED'),
  ('standard', 'monthly_outflow',  50000000, 'AED'),
  ('standard', 'max_balance',     100000000, 'AED'),
  ('premium',  'single_payment',   20000000, 'AED'),
  ('premium',  'daily_outflow',    50000000, 'AED'),
  ('premium',  'monthly_outflow', 200000000, 'AED'),
  ('premium',  'max_balance',    1000000000, 'AED');

-- ---------------------------------------------------------------------------
-- Customers. The only place in Mizan where personal data lives (ADR-007).
--
-- PII columns: full_name, date_of_birth, nationality, mobile, email, and the
-- Emirates ID number. The number is stored only as an envelope
-- (internal/platform/envelope: AES-256-GCM under a per-record data key
-- wrapped by OpenBao transit key customers-pii, bound to this table, column
-- and the row's id) and a blind index (HMAC-SHA256 under transit key
-- customers-index, with that key's version). The other PII columns are
-- plaintext, protected by column grants (reader and auditor cannot select
-- them), masked API responses and audited full reads; docs/design/customers.md
-- says why, and lists it for review.
-- ---------------------------------------------------------------------------
CREATE TYPE customers.customer_status AS ENUM ('pending', 'active', 'suspended', 'closed');
CREATE TYPE customers.screening_status AS ENUM
  ('not_screened', 'clear', 'potential_match', 'confirmed_match');

-- Allowed customer status changes. The app reads it; only a migration
-- changes it.
CREATE TABLE customers.customer_status_transitions (
  from_status customers.customer_status NOT NULL,
  to_status   customers.customer_status NOT NULL,
  PRIMARY KEY (from_status, to_status),
  CHECK (from_status <> to_status)
);
INSERT INTO customers.customer_status_transitions VALUES
  ('pending',   'active'),     -- KYC verified, account opened (P2.5)
  ('pending',   'closed'),     -- KYC rejected or abandoned
  ('pending',   'suspended'),  -- potential sanctions match at onboarding (P2.6)
  ('active',    'suspended'),  -- potential match, KYC expired
  ('suspended', 'active'),     -- cleared (maker-checker, P2.7)
  ('active',    'closed'),
  ('suspended', 'closed');

CREATE TABLE customers.customers (
  id      uuid                      PRIMARY KEY,
  status  customers.customer_status NOT NULL DEFAULT 'pending',
  tier    text                      NOT NULL DEFAULT 'basic' REFERENCES customers.tiers (code),

  -- PII, plaintext (see above).
  full_name     text    NOT NULL CHECK (length(full_name) BETWEEN 1 AND 200
                                        AND full_name !~ '[[:cntrl:]]'),
  date_of_birth date    NOT NULL CHECK (date_of_birth >= DATE '1900-01-01'),
  nationality   char(2) NOT NULL CHECK (nationality ~ '^[A-Z]{2}$'),          -- ISO 3166-1 alpha-2
  mobile        text    NOT NULL CHECK (mobile ~ '^\+[1-9][0-9]{7,14}$'),      -- E.164
  email         text    NOT NULL CHECK (length(email) <= 254
                                        AND email ~ '^[^@[:space:][:upper:]]+@[^@[:space:][:upper:]]+\.[a-z]{2,}$'),

  -- Emirates ID: envelope and blind index only, never the number.
  emirates_id_envelope      bytea   NOT NULL CHECK (length(emirates_id_envelope) BETWEEN 32 AND 2048
                                                    AND get_byte(emirates_id_envelope, 0) = 1),
  emirates_id_index_version integer NOT NULL CHECK (emirates_id_index_version > 0),
  emirates_id_index_mac     bytea   NOT NULL CHECK (length(emirates_id_index_mac) = 32),

  -- Sanctions and PEP screening, filled in by P2.6.
  screening_status       customers.screening_status NOT NULL DEFAULT 'not_screened',
  screened_at            timestamptz,
  screening_list_version text CHECK (screening_list_version ~ '^[A-Za-z0-9_.:-]{1,64}$'),

  -- CreateCustomer is idempotent per (calling service, key). The service is
  -- set by the insert trigger from mizan.service. The request hash never
  -- covers the Emirates ID number itself, only its blind index, so it cannot
  -- be used to test guesses without OpenBao.
  create_service         text  NOT NULL,
  create_idempotency_key text  NOT NULL CHECK (create_idempotency_key ~ '^[A-Za-z0-9_.:-]{1,128}$'),
  create_request_hash    bytea NOT NULL CHECK (length(create_request_hash) = 32),

  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now(),

  CONSTRAINT customers_idempotency_per_service UNIQUE (create_service, create_idempotency_key),
  -- One number gives one MAC under one index key version, so this refuses
  -- duplicates within a version. While an index key rotation is being
  -- backfilled one number can have MACs under two versions; the service
  -- then checks every version in use (envelope.EmiratesIDIndexAt).
  CONSTRAINT customers_emirates_id_index_key UNIQUE (emirates_id_index_version, emirates_id_index_mac),
  CONSTRAINT screened_has_time CHECK ((screening_status = 'not_screened') = (screened_at IS NULL)),
  CONSTRAINT screened_has_list CHECK ((screened_at IS NULL) = (screening_list_version IS NULL))
);
CREATE INDEX customers_index_version ON customers.customers (emirates_id_index_version);

-- +goose StatementBegin
CREATE FUNCTION customers.customers_before_insert() RETURNS trigger
LANGUAGE plpgsql SET search_path = pg_catalog, customers AS $$
BEGIN
  NEW.create_service := customers.current_service();
  NEW.created_at := now();
  NEW.updated_at := now();
  RETURN NEW;
END $$;
-- +goose StatementEnd
CREATE TRIGGER customers_before_insert BEFORE INSERT ON customers.customers
  FOR EACH ROW EXECUTE FUNCTION customers.customers_before_insert();

-- +goose StatementBegin
CREATE FUNCTION customers.customers_before_update() RETURNS trigger
LANGUAGE plpgsql SET search_path = pg_catalog, customers AS $$
BEGIN
  IF NEW.status IS DISTINCT FROM OLD.status AND NOT EXISTS (
       SELECT 1 FROM customers.customer_status_transitions
       WHERE from_status = OLD.status AND to_status = NEW.status) THEN
    RAISE EXCEPTION USING ERRCODE = 'MC002',
      MESSAGE = format('customer status %s -> %s is not allowed', OLD.status, NEW.status);
  END IF;
  NEW.updated_at := now();
  RETURN NEW;
END $$;
-- +goose StatementEnd
CREATE TRIGGER customers_before_update BEFORE UPDATE ON customers.customers
  FOR EACH ROW EXECUTE FUNCTION customers.customers_before_update();

-- ---------------------------------------------------------------------------
-- KYC records. One row per submission; a rejected or expired record is
-- final, and the customer submits again as a new record. At most one record
-- per customer is open (pending or verified).
-- ---------------------------------------------------------------------------
CREATE TYPE customers.kyc_state AS ENUM ('pending', 'verified', 'rejected', 'expired');
CREATE TYPE customers.kyc_method AS ENUM ('emirates_id_mock');

CREATE TABLE customers.kyc_transitions (
  from_state customers.kyc_state NOT NULL,
  to_state   customers.kyc_state NOT NULL,
  PRIMARY KEY (from_state, to_state),
  CHECK (from_state <> to_state)
);
INSERT INTO customers.kyc_transitions VALUES
  ('pending',  'verified'),
  ('pending',  'rejected'),
  ('pending',  'expired'),    -- abandoned, or the document expired before a decision
  ('verified', 'expired');    -- document or periodic review lapsed

CREATE TABLE customers.kyc_records (
  id          uuid                 PRIMARY KEY,
  customer_id uuid                 NOT NULL REFERENCES customers.customers (id),
  method      customers.kyc_method NOT NULL,
  state       customers.kyc_state  NOT NULL DEFAULT 'pending',
  -- Expiry date of the identity document checked. Not PII on its own.
  document_expires_on date,
  submitted_at timestamptz NOT NULL DEFAULT now(),
  -- When and by whom the record left pending; a person or a job, never a
  -- service alone.
  decided_at  timestamptz,
  decided_by  text CHECK (decided_by ~ '^(user|system):[A-Za-z0-9_.-]{1,64}$'),
  -- A code, never free text, so no PII can be written here.
  rejection_reason text CHECK (rejection_reason ~ '^[a-z][a-z0-9_]{0,63}$'),
  -- When a verified KYC lapses and must be renewed.
  expires_at  timestamptz,

  submit_service         text  NOT NULL,
  submit_idempotency_key text  NOT NULL CHECK (submit_idempotency_key ~ '^[A-Za-z0-9_.:-]{1,128}$'),
  submit_request_hash    bytea NOT NULL CHECK (length(submit_request_hash) = 32),

  CONSTRAINT kyc_idempotency_per_service UNIQUE (submit_service, submit_idempotency_key),
  CONSTRAINT kyc_decided_iff_not_pending CHECK ((state = 'pending') = (decided_at IS NULL)),
  CONSTRAINT kyc_decided_by_with_decision CHECK ((decided_at IS NULL) = (decided_by IS NULL)),
  CONSTRAINT kyc_decided_after_submitted CHECK (decided_at IS NULL OR decided_at >= submitted_at),
  CONSTRAINT kyc_rejected_has_reason CHECK ((state = 'rejected') = (rejection_reason IS NOT NULL)),
  CONSTRAINT kyc_verified_has_expiry CHECK (state <> 'verified' OR expires_at IS NOT NULL)
);
CREATE UNIQUE INDEX kyc_one_open_per_customer ON customers.kyc_records (customer_id)
  WHERE state IN ('pending', 'verified');
CREATE INDEX kyc_records_customer ON customers.kyc_records (customer_id, submitted_at DESC);

-- +goose StatementBegin
CREATE FUNCTION customers.kyc_before_insert() RETURNS trigger
LANGUAGE plpgsql SET search_path = pg_catalog, customers AS $$
BEGIN
  IF NEW.state <> 'pending' THEN
    RAISE EXCEPTION USING ERRCODE = 'MC001', MESSAGE = 'a KYC record starts pending';
  END IF;
  NEW.submit_service := customers.current_service();
  NEW.submitted_at := now();
  RETURN NEW;
END $$;
-- +goose StatementEnd
CREATE TRIGGER kyc_before_insert BEFORE INSERT ON customers.kyc_records
  FOR EACH ROW EXECUTE FUNCTION customers.kyc_before_insert();

-- +goose StatementBegin
CREATE FUNCTION customers.kyc_before_update() RETURNS trigger
LANGUAGE plpgsql SET search_path = pg_catalog, customers AS $$
BEGIN
  IF OLD.state IN ('rejected', 'expired') THEN
    RAISE EXCEPTION USING ERRCODE = 'MC001',
      MESSAGE = format('KYC record is final (%s)', OLD.state);
  END IF;
  IF NEW.state IS DISTINCT FROM OLD.state AND NOT EXISTS (
       SELECT 1 FROM customers.kyc_transitions
       WHERE from_state = OLD.state AND to_state = NEW.state) THEN
    RAISE EXCEPTION USING ERRCODE = 'MC001',
      MESSAGE = format('KYC state %s -> %s is not allowed', OLD.state, NEW.state);
  END IF;
  RETURN NEW;
END $$;
-- +goose StatementEnd
CREATE TRIGGER kyc_before_update BEFORE UPDATE ON customers.kyc_records
  FOR EACH ROW EXECUTE FUNCTION customers.kyc_before_update();

-- ---------------------------------------------------------------------------
-- A customer's ledger accounts and their IBANs (P2.3, P2.5). The ledger
-- account is opened through the ledger API; this is the link. Append-only
-- for the app. The IBAN check digits are verified here as well as in
-- internal/iban: the rearranged UAE IBAN (BBAN, then A=10, E=14, then the
-- check digits) must be 1 modulo 97.
-- ---------------------------------------------------------------------------
CREATE TABLE customers.customer_accounts (
  ledger_account_id uuid    PRIMARY KEY,
  customer_id       uuid    NOT NULL REFERENCES customers.customers (id),
  iban              text    NOT NULL CONSTRAINT customer_accounts_iban_key UNIQUE
                            CONSTRAINT customer_accounts_iban_valid CHECK (CASE
                              WHEN iban ~ '^AE[0-9]{21}$'
                              THEN (substr(iban, 5) || '1014' || substr(iban, 3, 2))::numeric % 97 = 1
                              ELSE false END),
  currency          char(3) NOT NULL CHECK (currency ~ '^[A-Z]{3}$'),
  product_code      text    NOT NULL CHECK (product_code ~ '^[a-z][a-z0-9_]{0,31}$'),
  opened_at         timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX customer_accounts_customer ON customers.customer_accounts (customer_id);

-- ---------------------------------------------------------------------------
-- Audit log. Maker-checker requests for staff actions are left to P2.7.
-- ---------------------------------------------------------------------------
-- BEGIN audit.SQL("customers")
-- Rendered once from internal/platform/audit as of commit 81fd18b (P2.1, #89)
-- and pasted verbatim. TestMigrationAuditBlockIsCurrent fails if it differs from
-- audit.SQL("customers"); a change to the audit package needs a new migration.
-- Shared audit log for schema customers, rendered by audit.SQL (internal/platform/audit).
-- Same design as the ledger's audit_log (migrations/ledger/00001): append-only,
-- hash-chained in commit order under a per-schema advisory lock, written only
-- through customers.audit(), verified by customers.verify_audit().
--
-- Expects the schema to exist, owned by the role running this migration, and
-- the roles mizan_customers_app and mizan_customers_auditor to exist.
-- Advisory lock key 5573769143106612689 is derived from the schema name (audit.LockKey).

CREATE TABLE customers.audit_log (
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
CREATE FUNCTION customers.audit_row_hash(p_prev bytea, p customers.audit_log) RETURNS bytea
LANGUAGE sql IMMUTABLE SET search_path = pg_catalog, customers AS $$
  SELECT sha256(coalesce(p_prev, '\x'::bytea) || convert_to(concat_ws('|',
    p.seq, to_char(p.at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US'),
    p.service, p.actor, p.action, p.subject, p.details::text), 'UTF8'));
$$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE FUNCTION customers.audit_before_insert() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, customers AS $$
DECLARE
  v_last customers.audit_log;
BEGIN
  -- Held to commit, so rows join the chain in commit order. Under READ
  -- COMMITTED the next statement sees every row committed before the lock.
  PERFORM pg_advisory_xact_lock(5573769143106612689);
  SELECT * INTO v_last FROM customers.audit_log ORDER BY seq DESC LIMIT 1;
  NEW.seq       := coalesce(v_last.seq, 0) + 1;
  NEW.at        := now();
  NEW.prev_hash := v_last.hash;
  NEW.hash      := customers.audit_row_hash(NEW.prev_hash, NEW);
  RETURN NEW;
END $$;
-- +goose StatementEnd
CREATE TRIGGER audit_before_insert BEFORE INSERT ON customers.audit_log
  FOR EACH ROW EXECUTE FUNCTION customers.audit_before_insert();

-- Append-only, even for the table owner.
-- +goose StatementBegin
CREATE FUNCTION customers.audit_reject_change() RETURNS trigger
LANGUAGE plpgsql SET search_path = pg_catalog, customers AS $$
BEGIN
  RAISE EXCEPTION USING ERRCODE = 'ML014',
    MESSAGE = format('%s is append-only: %s is not allowed', TG_TABLE_NAME, TG_OP);
END $$;
-- +goose StatementEnd
CREATE TRIGGER audit_log_no_change BEFORE UPDATE OR DELETE ON customers.audit_log
  FOR EACH ROW EXECUTE FUNCTION customers.audit_reject_change();
CREATE TRIGGER audit_log_no_truncate BEFORE TRUNCATE ON customers.audit_log
  FOR EACH STATEMENT EXECUTE FUNCTION customers.audit_reject_change();

-- The service's way in: records the current identity (mizan.service,
-- mizan.actor), as set by db.WithIdentity. Raises if either is missing.
-- +goose StatementBegin
CREATE FUNCTION customers.audit(p_action text, p_subject text, p_details jsonb DEFAULT '{}')
RETURNS void LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, customers AS $$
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
  INSERT INTO customers.audit_log (service, actor, action, subject, details)
  VALUES (v_service, v_actor, p_action, p_subject, coalesce(p_details, '{}'));
END $$;
-- +goose StatementEnd

-- One row per problem. Run as the read-only auditor role.
-- +goose StatementBegin
CREATE FUNCTION customers.verify_audit()
RETURNS TABLE (problem text, subject text)
LANGUAGE plpgsql STABLE SET search_path = pg_catalog, customers AS $$
DECLARE
  a      customers.audit_log;
  v_prev bytea;
  v_seen bigint := 0;
BEGIN
  FOR a IN SELECT * FROM customers.audit_log ORDER BY seq LOOP
    v_seen := v_seen + 1;
    IF a.seq <> v_seen OR a.prev_hash IS DISTINCT FROM v_prev
       OR a.hash <> customers.audit_row_hash(a.prev_hash, a) THEN
      problem := 'audit log chain broken'; subject := a.seq::text; RETURN NEXT;
    END IF;
    v_seen := a.seq;   -- resync, so one gap is one problem, not one per later row
    v_prev := a.hash;
  END LOOP;
END $$;
-- +goose StatementEnd

-- Grants. Nothing executes by default; the app role never gets INSERT.
REVOKE EXECUTE ON FUNCTION customers.audit_row_hash(bytea, customers.audit_log),
  customers.audit_before_insert(), customers.audit_reject_change(),
  customers.audit(text, text, jsonb), customers.verify_audit() FROM PUBLIC;
GRANT USAGE ON SCHEMA customers TO mizan_customers_app, mizan_customers_auditor;
GRANT SELECT ON customers.audit_log TO mizan_customers_app, mizan_customers_auditor;
GRANT EXECUTE ON FUNCTION customers.audit(text, text, jsonb) TO mizan_customers_app;
GRANT EXECUTE ON FUNCTION customers.verify_audit(),
  customers.audit_row_hash(bytea, customers.audit_log) TO mizan_customers_auditor;
-- END audit.SQL("customers")

-- ---------------------------------------------------------------------------
-- Grants. Nothing executes by default. The app inserts only the columns it
-- supplies (status, screening, the calling service and timestamps come from
-- defaults and triggers) and updates only the columns its later workflows
-- change: status and tier (P2.5, P2.7), screening (P2.6), and the Emirates ID
-- envelope and index (key rotation: rewrap and index backfill, P2.4). Names,
-- date of birth, nationality, contact details and the idempotency columns
-- are never updated by the app; deleting is never granted.
-- ---------------------------------------------------------------------------
REVOKE EXECUTE ON ALL FUNCTIONS IN SCHEMA customers FROM PUBLIC;
GRANT USAGE ON SCHEMA customers TO mizan_customers_app, mizan_customers_reader, mizan_customers_auditor;
-- Called by the insert triggers, which run as the inserting role.
GRANT EXECUTE ON FUNCTION customers.current_service() TO mizan_customers_app;

GRANT SELECT ON customers.customers, customers.kyc_records, customers.customer_accounts,
  customers.tiers, customers.tier_limits, customers.kyc_transitions,
  customers.customer_status_transitions TO mizan_customers_app;
GRANT INSERT (id, tier, full_name, date_of_birth, nationality, mobile, email,
  emirates_id_envelope, emirates_id_index_version, emirates_id_index_mac,
  create_idempotency_key, create_request_hash) ON customers.customers TO mizan_customers_app;
GRANT UPDATE (status, tier, screening_status, screened_at, screening_list_version,
  emirates_id_envelope, emirates_id_index_version, emirates_id_index_mac)
  ON customers.customers TO mizan_customers_app;
GRANT INSERT (id, customer_id, method, document_expires_on, submit_idempotency_key,
  submit_request_hash) ON customers.kyc_records TO mizan_customers_app;
GRANT UPDATE (state, decided_at, decided_by, rejection_reason, expires_at)
  ON customers.kyc_records TO mizan_customers_app;
GRANT INSERT (ledger_account_id, customer_id, iban, currency, product_code)
  ON customers.customer_accounts TO mizan_customers_app;

-- Reporting and audit see no PII column: not the name, date of birth,
-- nationality, contact details, Emirates ID envelope or index, nor the IBAN.
GRANT SELECT (id, status, tier, screening_status, screened_at, screening_list_version,
  created_at, updated_at) ON customers.customers TO mizan_customers_reader, mizan_customers_auditor;
GRANT SELECT ON customers.kyc_records, customers.tiers, customers.tier_limits,
  customers.kyc_transitions, customers.customer_status_transitions
  TO mizan_customers_reader, mizan_customers_auditor;
GRANT SELECT (ledger_account_id, customer_id, currency, product_code, opened_at)
  ON customers.customer_accounts TO mizan_customers_reader, mizan_customers_auditor;

-- CONNECT for the group roles; the database name differs per environment.
-- +goose StatementBegin
DO $$
BEGIN
  EXECUTE format('GRANT CONNECT ON DATABASE %I TO mizan_customers_app, mizan_customers_reader, mizan_customers_auditor',
                 current_database());
END $$;
-- +goose StatementEnd

-- goose records the version in public.goose_db_version in this transaction.
RESET search_path;

-- +goose Down
-- Drops every customers object and the data in it. Only the owner can, and
-- production never runs a Down.
-- +goose StatementBegin
DO $$
BEGIN
  EXECUTE format('REVOKE CONNECT ON DATABASE %I FROM mizan_customers_app, mizan_customers_reader, mizan_customers_auditor',
                 current_database());
END $$;
-- +goose StatementEnd
DROP SCHEMA customers CASCADE;
