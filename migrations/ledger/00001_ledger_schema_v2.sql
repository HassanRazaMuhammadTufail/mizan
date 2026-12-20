-- Mizan ledger schema v2, the first ledger migration.
-- Explained in docs/design/ledger-schema.md. Requirements R1–R24 are listed
-- there; each section below names the requirements it serves.
-- Decisions: ADR-001, ADR-005, ADR-006, ADR-007. Target: PostgreSQL 17.
--
-- Applied by goose AS mizan_ledger_owner, never as a superuser. The roles are
-- cluster-wide, so they are not created here: deploy/postgres/init/02-ledger-roles.sql
-- creates them once, as a superuser, and makes mizan_ledger_owner the owner
-- of the ledger database. migrations/README.md explains the split.
--
-- Roles (R21). NOLOGIN group roles; each environment creates login roles that
-- are members of exactly one of them.
--   owner    owns every object; migrations run as it
--   app      the running ledger service
--   reader   read-only reporting
--   auditor  read-only, runs verify_ledger()
--
-- goose runs the whole Up section in one transaction.

-- +goose Up
-- Refuse to run as anyone but the owner: objects created by a superuser or a
-- login role would be owned by the wrong role and escape the grants below.
-- +goose StatementBegin
DO $$
BEGIN
  IF current_user <> 'mizan_ledger_owner' THEN
    RAISE EXCEPTION 'ledger migrations must run as mizan_ledger_owner, not %', current_user;
  END IF;
END $$;
-- +goose StatementEnd

CREATE SCHEMA ledger AUTHORIZATION mizan_ledger_owner;
REVOKE ALL ON SCHEMA ledger FROM PUBLIC;
SET LOCAL search_path = pg_catalog, ledger;

-- Advisory lock keys used below.
--   7243001  business day: postings take it shared, the day close exclusive (R15)
--   7243002  audit log hash chain (R16)
--   7243003  hot-account delta worker, one at a time (R7)

-- ---------------------------------------------------------------------------
-- Reference data: currencies (R6), clock (R22), business days (R15)
-- ---------------------------------------------------------------------------
CREATE TABLE ledger.currencies (
  code        char(3)  PRIMARY KEY CHECK (code ~ '^[A-Z]{3}$'),   -- ISO 4217
  minor_units smallint NOT NULL CHECK (minor_units BETWEEN 0 AND 4)
);
INSERT INTO ledger.currencies VALUES ('AED', 2), ('USD', 2);

-- R22: tests set this row as the owner to move time. Empty in production;
-- the service has no write access, so it cannot move time itself.
CREATE TABLE ledger.test_clock (
  only_row boolean     PRIMARY KEY DEFAULT true CHECK (only_row),
  at       timestamptz NOT NULL
);
-- +goose StatementBegin
CREATE FUNCTION ledger.clock_now() RETURNS timestamptz
LANGUAGE sql STABLE SET search_path = pg_catalog, ledger AS $$
  SELECT coalesce((SELECT at FROM ledger.test_clock), now());
$$;
-- +goose StatementEnd

CREATE TYPE ledger.day_status AS ENUM ('open', 'closed');
CREATE TABLE ledger.business_days (
  business_date date              PRIMARY KEY,
  status        ledger.day_status NOT NULL DEFAULT 'open',
  opened_at     timestamptz       NOT NULL DEFAULT now(),
  closed_at     timestamptz,
  CHECK ((status = 'closed') = (closed_at IS NOT NULL))
);
-- At most one open day.
CREATE UNIQUE INDEX one_open_day ON ledger.business_days ((true)) WHERE status = 'open';

-- ---------------------------------------------------------------------------
-- Identity (R11). The service sets, per database transaction:
--   SET LOCAL mizan.service = 'payments';         -- from its mTLS certificate
--   SET LOCAL mizan.actor   = 'user:4821';        -- from the verified token
-- The database trusts the service to pass what it verified (ADR-007).
-- ---------------------------------------------------------------------------
-- +goose StatementBegin
CREATE FUNCTION ledger.current_identity(OUT service text, OUT actor text)
LANGUAGE plpgsql STABLE SET search_path = pg_catalog, ledger AS $$
BEGIN
  service := nullif(current_setting('mizan.service', true), '');
  actor   := nullif(current_setting('mizan.actor', true), '');
  IF service IS NULL OR service !~ '^[a-z][a-z0-9-]{1,30}$' THEN
    RAISE EXCEPTION USING ERRCODE = 'ML017', MESSAGE = 'mizan.service is not set or invalid';
  END IF;
  IF actor IS NULL OR actor !~ '^(user|customer|system):[A-Za-z0-9_.-]{1,64}$' THEN
    RAISE EXCEPTION USING ERRCODE = 'ML017', MESSAGE = 'mizan.actor is not set or invalid';
  END IF;
END $$;
-- +goose StatementEnd

-- ---------------------------------------------------------------------------
-- Audit log (R16, R17). Append-only, hash-chained in commit order.
-- ---------------------------------------------------------------------------
CREATE TABLE ledger.audit_log (
  seq       bigint      PRIMARY KEY,           -- assigned under the chain lock
  at        timestamptz NOT NULL DEFAULT now(),
  service   text        NOT NULL,
  actor     text        NOT NULL,
  action    text        NOT NULL CHECK (action ~ '^[a-z_]+\.[a-z_]+$'),
  subject   text        NOT NULL,              -- ids only (R19)
  details   jsonb       NOT NULL DEFAULT '{}',
  prev_hash bytea,
  hash      bytea       NOT NULL
);

-- +goose StatementBegin
CREATE FUNCTION ledger.audit_row_hash(p_prev bytea, p ledger.audit_log) RETURNS bytea
LANGUAGE sql IMMUTABLE SET search_path = pg_catalog, ledger AS $$
  SELECT sha256(coalesce(p_prev, '\x'::bytea) || convert_to(concat_ws('|',
    p.seq, to_char(p.at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US'),
    p.service, p.actor, p.action, p.subject, p.details::text), 'UTF8'));
$$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE FUNCTION ledger.audit_before_insert() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, ledger AS $$
DECLARE
  v_last ledger.audit_log;
BEGIN
  -- Held to commit, so rows join the chain in commit order. Under READ
  -- COMMITTED the next statement sees every row committed before the lock.
  PERFORM pg_advisory_xact_lock(7243002);
  SELECT * INTO v_last FROM ledger.audit_log ORDER BY seq DESC LIMIT 1;
  NEW.seq       := coalesce(v_last.seq, 0) + 1;
  NEW.at        := now();
  NEW.prev_hash := v_last.hash;
  NEW.hash      := ledger.audit_row_hash(NEW.prev_hash, NEW);
  RETURN NEW;
END $$;
-- +goose StatementEnd
CREATE TRIGGER audit_before_insert BEFORE INSERT ON ledger.audit_log
  FOR EACH ROW EXECUTE FUNCTION ledger.audit_before_insert();

-- The service's way in: records the current identity.
-- +goose StatementBegin
CREATE FUNCTION ledger.audit(p_action text, p_subject text, p_details jsonb DEFAULT '{}')
RETURNS void LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, ledger AS $$
DECLARE
  v_id record;
BEGIN
  SELECT * INTO v_id FROM ledger.current_identity();
  INSERT INTO ledger.audit_log (service, actor, action, subject, details)
  VALUES (v_id.service, v_id.actor, p_action, p_subject, coalesce(p_details, '{}'));
END $$;
-- +goose StatementEnd

-- ---------------------------------------------------------------------------
-- Accounts (R3, R4, R6, R7, R13, R19)
-- ---------------------------------------------------------------------------
CREATE TYPE ledger.account_type  AS ENUM ('asset', 'liability', 'equity', 'revenue', 'expense');
CREATE TYPE ledger.account_class AS ENUM ('customer', 'settlement', 'income', 'expense', 'suspense', 'capital');
CREATE TYPE ledger.balance_limit AS ENUM ('none', 'debits_within_credits', 'credits_within_debits');
-- debit_blocked: no new outflows (e.g. KYC expired); settling holds approved earlier is allowed
-- frozen:        no outflows at all (sanctions, fraud, court order); inflows still accepted
-- closed:        nothing; balances must be zero
CREATE TYPE ledger.account_status AS ENUM ('active', 'debit_blocked', 'frozen', 'closed');
CREATE TYPE ledger.status_reason  AS ENUM ('none', 'kyc_expired', 'sanctions', 'fraud',
                                           'court_order', 'customer_request', 'bank_decision');

CREATE TABLE ledger.accounts (
  id              uuid                 PRIMARY KEY,
  code            text                 NOT NULL UNIQUE,   -- 'cust:<uuid>:AED', 'settlement:aani:AED'
  type            ledger.account_type  NOT NULL,
  account_class   ledger.account_class NOT NULL,
  currency        char(3)              NOT NULL REFERENCES ledger.currencies (code),
  customer_id     uuid,                -- the customers service's id; no cross-database FK
  product_code    text,                -- e.g. 'wakala_savings', 'current'
  balance_limit   ledger.balance_limit NOT NULL DEFAULT 'none',
  overdraft_limit bigint               NOT NULL DEFAULT 0 CHECK (overdraft_limit >= 0),
  is_hot          boolean              NOT NULL DEFAULT false,
  status          ledger.account_status NOT NULL DEFAULT 'active',
  status_reason   ledger.status_reason  NOT NULL DEFAULT 'none',

  -- TigerBeetle-style counters: a cache of the entries (R3).
  debits_pending  bigint NOT NULL DEFAULT 0 CHECK (debits_pending  >= 0),
  debits_posted   bigint NOT NULL DEFAULT 0 CHECK (debits_posted   >= 0),
  credits_pending bigint NOT NULL DEFAULT 0 CHECK (credits_pending >= 0),
  credits_posted  bigint NOT NULL DEFAULT 0 CHECK (credits_posted  >= 0),
  version         bigint NOT NULL DEFAULT 0,
  created_at      timestamptz NOT NULL DEFAULT now(),

  UNIQUE (id, currency),
  CONSTRAINT customer_accounts_have_customer
    CHECK ((account_class = 'customer') = (customer_id IS NOT NULL)),
  CONSTRAINT hot_accounts_have_no_limit CHECK (NOT is_hot OR balance_limit = 'none'),
  CONSTRAINT hot_accounts_stay_active   CHECK (NOT is_hot OR status = 'active'),
  CONSTRAINT status_has_reason          CHECK ((status = 'active') = (status_reason = 'none')),
  CONSTRAINT closed_accounts_are_empty
    CHECK (status <> 'closed' OR (debits_pending = 0 AND credits_pending = 0
                                  AND debits_posted = credits_posted)),
  CONSTRAINT debits_within_credits
    CHECK (balance_limit <> 'debits_within_credits'
           OR debits_posted + debits_pending <= credits_posted + overdraft_limit),
  CONSTRAINT credits_within_debits
    CHECK (balance_limit <> 'credits_within_debits'
           OR credits_posted + credits_pending <= debits_posted + overdraft_limit)
);
CREATE INDEX accounts_customer ON ledger.accounts (customer_id) WHERE customer_id IS NOT NULL;

-- +goose StatementBegin
CREATE FUNCTION ledger.account_after_insert() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, ledger AS $$
BEGIN
  PERFORM ledger.audit('account.opened', NEW.id::text,
    jsonb_build_object('code', NEW.code, 'class', NEW.account_class,
                       'currency', NEW.currency, 'product', NEW.product_code));
  RETURN NULL;
END $$;
-- +goose StatementEnd
CREATE TRIGGER account_after_insert AFTER INSERT ON ledger.accounts
  FOR EACH ROW EXECUTE FUNCTION ledger.account_after_insert();

-- ---------------------------------------------------------------------------
-- Transaction codes (R12): which service may post which kind, touching which
-- account classes. Changed only by a migration.
-- ---------------------------------------------------------------------------
-- posted        an ordinary movement of money
-- pending       a hold: its entries fill the *_pending counters only
-- post_pending  settles a hold, for its full amount or less
-- void_pending  cancels or expires a hold; has no entries
CREATE TYPE ledger.txn_kind AS ENUM ('posted', 'pending', 'post_pending', 'void_pending');

CREATE TABLE ledger.txn_codes (
  code             text                   PRIMARY KEY,
  description      text                   NOT NULL,
  allowed_services text[]                 NOT NULL,
  allowed_kinds    ledger.txn_kind[]      NOT NULL,
  allowed_classes  ledger.account_class[] NOT NULL
);
INSERT INTO ledger.txn_codes VALUES
 ('transfer',       'Transfer between customers of the bank, with optional fee', '{payments}', '{posted}',                            '{customer,income}'),
 ('payment_out',    'Payment to another bank over the rail (ISO 20022 pacs.008)', '{payments}', '{pending,post_pending,void_pending}', '{customer,settlement,income}'),
 ('payment_in',     'Payment received from another bank',                          '{payments}', '{posted}',                            '{customer,settlement}'),
 ('payment_return', 'Return of a settled payment (pacs.004); reverses it',         '{payments}', '{posted}',                            '{customer,settlement,income}'),
 ('card_auth',      'Card authorisation (hold), capture or release',               '{payments}', '{pending,post_pending,void_pending}', '{customer,settlement}'),
 ('card_refund',    'Merchant refund of a card purchase',                          '{payments}', '{posted}',                            '{customer,settlement}'),
 ('chargeback',     'Chargeback credit to the customer, or its reversal',          '{payments}', '{posted}',                            '{customer,suspense,settlement}'),
 ('profit_accrual', 'Profit paid on a deposit product',                            '{product}',  '{posted}',                            '{customer,expense}'),
 ('hold_expiry',    'Release of an expired hold by the ledger itself',             '{ledger}',   '{void_pending}',                      '{customer,settlement,income,suspense,expense,capital}');

-- ---------------------------------------------------------------------------
-- Transactions and entries (R1, R2, R5, R8, R10, R11, R18, R19, R23)
-- ---------------------------------------------------------------------------
CREATE TABLE ledger.transactions (
  id                uuid            PRIMARY KEY,          -- UUIDv7, generated by the service
  kind              ledger.txn_kind NOT NULL,
  code              text            NOT NULL REFERENCES ledger.txn_codes (code),
  idempotency_key   text            NOT NULL CHECK (length(idempotency_key) BETWEEN 1 AND 200),
  request_hash      bytea           NOT NULL,             -- same key + different request = error
  pending_id        uuid            REFERENCES ledger.transactions (id),
  expires_at        timestamptz,                          -- pending only
  reverses_id       uuid            UNIQUE REFERENCES ledger.transactions (id),
  description       text            CHECK (length(description) <= 140),   -- statement line
  external_ref      text            CHECK (length(external_ref) <= 64),   -- pacs.008 end-to-end id, card auth id
  counterparty_ref  text,                                 -- masked IBAN or an id, never a name (R19)
  -- Set by the database, never by the caller (R10, R11):
  effective_date    date            NOT NULL,             -- the open business day
  posted_at         timestamptz     NOT NULL,
  created_xid       xid8            NOT NULL,
  initiated_service text            NOT NULL,
  initiated_actor   text            NOT NULL,

  CONSTRAINT idempotency_per_service UNIQUE (initiated_service, idempotency_key),
  CONSTRAINT counterparty_ref_is_masked
    CHECK (counterparty_ref IS NULL
           OR counterparty_ref ~ '^AE[0-9]{2}\*{4,}[0-9]{4}$'
           OR counterparty_ref ~ '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$'),
  CHECK ((kind IN ('post_pending', 'void_pending')) = (pending_id IS NOT NULL)),
  CHECK (expires_at IS NULL OR kind = 'pending'),
  CHECK (reverses_id IS NULL OR kind = 'posted')
);
CREATE UNIQUE INDEX one_resolution_per_pending
  ON ledger.transactions (pending_id) WHERE pending_id IS NOT NULL;
CREATE INDEX transactions_external_ref ON ledger.transactions (external_ref) WHERE external_ref IS NOT NULL;
CREATE INDEX transactions_effective_date ON ledger.transactions (effective_date);
CREATE INDEX transactions_open_holds ON ledger.transactions (expires_at)
  WHERE kind = 'pending' AND expires_at IS NOT NULL;

CREATE TYPE ledger.entry_side AS ENUM ('debit', 'credit');

-- Partition-ready (R23): the key includes effective_date, so entries can be
-- range-partitioned by month later without changing the key. Nothing
-- references entries, so no foreign key needs the date.
CREATE TABLE ledger.entries (
  id              bigint            GENERATED ALWAYS AS IDENTITY,
  effective_date  date              NOT NULL,      -- copied from the transaction
  transaction_id  uuid              NOT NULL REFERENCES ledger.transactions (id),
  account_id      uuid              NOT NULL,
  currency        char(3)           NOT NULL,
  side            ledger.entry_side NOT NULL,
  amount          bigint            NOT NULL CHECK (amount > 0),   -- minor units (fils)
  account_version bigint,                          -- NULL for hot accounts
  PRIMARY KEY (id, effective_date),
  FOREIGN KEY (account_id, currency) REFERENCES ledger.accounts (id, currency)
);
CREATE INDEX entries_account ON ledger.entries (account_id, id);
CREATE INDEX entries_txn     ON ledger.entries (transaction_id);

-- ---------------------------------------------------------------------------
-- Hot accounts (R7, ADR-006): queue of balance changes, deleted once applied.
-- ---------------------------------------------------------------------------
CREATE TABLE ledger.balance_deltas (
  id              bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  account_id      uuid   NOT NULL REFERENCES ledger.accounts (id),
  debits_pending  bigint NOT NULL DEFAULT 0,   -- may be negative (a release)
  debits_posted   bigint NOT NULL DEFAULT 0,
  credits_pending bigint NOT NULL DEFAULT 0,
  credits_posted  bigint NOT NULL DEFAULT 0
);
CREATE INDEX balance_deltas_account ON ledger.balance_deltas (account_id);

-- ---------------------------------------------------------------------------
-- Outbox (R20, ADR-003): one publisher at a time; published rows may be reaped.
-- Payloads carry ids only (R19).
-- ---------------------------------------------------------------------------
CREATE TABLE ledger.outbox (
  id           bigint      GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  event_id     uuid        NOT NULL UNIQUE,
  topic        text        NOT NULL,
  aggregate_id uuid        NOT NULL,
  event_type   text        NOT NULL,
  payload      jsonb       NOT NULL,
  headers      jsonb       NOT NULL DEFAULT '{}',   -- traceparent, schema version
  created_at   timestamptz NOT NULL DEFAULT now(),
  published_at timestamptz
);
CREATE INDEX outbox_unpublished ON ledger.outbox (id) WHERE published_at IS NULL;

-- +goose StatementBegin
CREATE FUNCTION ledger.outbox_before_delete() RETURNS trigger
LANGUAGE plpgsql SET search_path = pg_catalog, ledger AS $$
BEGIN
  IF OLD.published_at IS NULL THEN
    RAISE EXCEPTION USING ERRCODE = 'ML016',
      MESSAGE = format('outbox event %s has not been published', OLD.event_id);
  END IF;
  RETURN OLD;
END $$;
-- +goose StatementEnd
CREATE TRIGGER outbox_before_delete BEFORE DELETE ON ledger.outbox
  FOR EACH ROW EXECUTE FUNCTION ledger.outbox_before_delete();

-- ---------------------------------------------------------------------------
-- Balance maintenance (R3, R7). The only code that changes balance counters.
-- ---------------------------------------------------------------------------
-- +goose StatementBegin
CREATE FUNCTION ledger.apply_to_account(p_account uuid, p_side ledger.entry_side,
                                        p_amount bigint, p_pending boolean)
RETURNS bigint LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, ledger AS $$
DECLARE
  v_hot     boolean;
  v_version bigint;
BEGIN
  SELECT is_hot INTO v_hot FROM ledger.accounts WHERE id = p_account;
  IF v_hot THEN
    INSERT INTO ledger.balance_deltas (account_id, debits_pending, debits_posted,
                                       credits_pending, credits_posted)
    VALUES (p_account,
            CASE WHEN p_side = 'debit'  AND p_pending     THEN p_amount ELSE 0 END,
            CASE WHEN p_side = 'debit'  AND NOT p_pending THEN p_amount ELSE 0 END,
            CASE WHEN p_side = 'credit' AND p_pending     THEN p_amount ELSE 0 END,
            CASE WHEN p_side = 'credit' AND NOT p_pending THEN p_amount ELSE 0 END);
    RETURN NULL;
  END IF;

  UPDATE ledger.accounts SET
    debits_pending  = debits_pending  + CASE WHEN p_side = 'debit'  AND p_pending     THEN p_amount ELSE 0 END,
    debits_posted   = debits_posted   + CASE WHEN p_side = 'debit'  AND NOT p_pending THEN p_amount ELSE 0 END,
    credits_pending = credits_pending + CASE WHEN p_side = 'credit' AND p_pending     THEN p_amount ELSE 0 END,
    credits_posted  = credits_posted  + CASE WHEN p_side = 'credit' AND NOT p_pending THEN p_amount ELSE 0 END,
    version = version + 1
  WHERE id = p_account
  RETURNING version INTO v_version;
  RETURN v_version;
END $$;
-- +goose StatementEnd

-- R9: called by the service before any insert. Locks every non-hot account
-- the transaction will touch, in id order, including the accounts of the
-- hold being settled or voided, so the release cannot take locks out of order.
-- +goose StatementBegin
CREATE FUNCTION ledger.lock_accounts(p_ids uuid[], p_pending uuid DEFAULT NULL) RETURNS void
LANGUAGE sql SECURITY DEFINER SET search_path = pg_catalog, ledger AS $$
  SELECT 1 FROM ledger.accounts
  WHERE NOT is_hot
    AND (id = ANY (p_ids)
         OR id IN (SELECT account_id FROM ledger.entries WHERE transaction_id = p_pending))
  ORDER BY id FOR UPDATE;
$$;
-- +goose StatementEnd

-- ---------------------------------------------------------------------------
-- Insert-time rules for transactions (R5, R10, R11, R12, R15)
-- ---------------------------------------------------------------------------
-- +goose StatementBegin
CREATE FUNCTION ledger.txn_before_insert() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, ledger AS $$
DECLARE
  v_id     record;
  v_code   ledger.txn_codes;
  v_day    date;
  v_target ledger.transactions;
BEGIN
  SELECT * INTO v_id FROM ledger.current_identity();

  SELECT * INTO v_code FROM ledger.txn_codes WHERE code = NEW.code;
  IF NOT (v_id.service = ANY (v_code.allowed_services)) THEN
    RAISE EXCEPTION USING ERRCODE = 'ML010',
      MESSAGE = format('service %s may not post code %s', v_id.service, NEW.code);
  END IF;
  IF NOT (NEW.kind = ANY (v_code.allowed_kinds)) THEN
    RAISE EXCEPTION USING ERRCODE = 'ML010',
      MESSAGE = format('code %s does not allow kind %s', NEW.code, NEW.kind);
  END IF;

  -- R15: shared lock held to commit; a day close waits for us.
  PERFORM pg_advisory_xact_lock_shared(7243001);
  SELECT business_date INTO v_day FROM ledger.business_days WHERE status = 'open';
  IF v_day IS NULL THEN
    RAISE EXCEPTION USING ERRCODE = 'ML012', MESSAGE = 'no open business day';
  END IF;

  -- R10, R11: whatever the caller sent, these come from the database.
  NEW.effective_date    := v_day;
  NEW.posted_at         := now();
  NEW.created_xid       := pg_current_xact_id();
  NEW.initiated_service := v_id.service;
  NEW.initiated_actor   := v_id.actor;

  IF NEW.pending_id IS NOT NULL THEN
    SELECT * INTO v_target FROM ledger.transactions WHERE id = NEW.pending_id;
    IF v_target.kind IS DISTINCT FROM 'pending' THEN
      RAISE EXCEPTION USING ERRCODE = 'ML004',
        MESSAGE = format('transaction %s is not a pending transfer', NEW.pending_id);
    END IF;
    IF NEW.kind = 'post_pending' AND v_target.expires_at IS NOT NULL
       AND v_target.expires_at <= ledger.clock_now() THEN
      RAISE EXCEPTION USING ERRCODE = 'ML005',
        MESSAGE = format('pending transfer %s has expired', NEW.pending_id);
    END IF;
  END IF;

  IF NEW.reverses_id IS NOT NULL THEN
    SELECT * INTO v_target FROM ledger.transactions WHERE id = NEW.reverses_id;
    IF v_target.kind IS NULL OR v_target.kind NOT IN ('posted', 'post_pending') THEN
      RAISE EXCEPTION USING ERRCODE = 'ML006',
        MESSAGE = format('only posted money can be reversed; %s is %s', NEW.reverses_id, v_target.kind);
    END IF;
  END IF;
  RETURN NEW;
END $$;
-- +goose StatementEnd

-- Settling or voiding a hold first releases everything it held (R5).
-- +goose StatementBegin
CREATE FUNCTION ledger.txn_release_pending() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, ledger AS $$
DECLARE
  e ledger.entries;
BEGIN
  FOR e IN SELECT * FROM ledger.entries WHERE transaction_id = NEW.pending_id ORDER BY account_id LOOP
    PERFORM ledger.apply_to_account(e.account_id, e.side, -e.amount, true);
  END LOOP;
  RETURN NULL;
END $$;
-- +goose StatementEnd

-- ---------------------------------------------------------------------------
-- Insert-time rules for entries (R1, R6, R12, R13)
-- Status rules, by what the entry does to the account:
--   outflow = debit on a credit-normal account, or credit on a debit-normal one
--   active         everything allowed
--   debit_blocked  outflows refused, except settling an existing hold or a reversal
--   frozen         outflows refused, all kinds; inflows accepted
--   closed         every entry refused
-- Releasing a hold (void or the release part of a post) never writes an
-- entry, so it is always allowed: the money is not leaving.
-- ---------------------------------------------------------------------------
-- +goose StatementBegin
CREATE FUNCTION ledger.entry_before_insert() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, ledger AS $$
DECLARE
  v_txn     ledger.transactions;
  v_classes ledger.account_class[];
  v_acc     record;
  v_outflow boolean;
BEGIN
  SELECT * INTO v_txn FROM ledger.transactions WHERE id = NEW.transaction_id;
  IF v_txn.created_xid <> pg_current_xact_id() THEN
    RAISE EXCEPTION USING ERRCODE = 'ML007',
      MESSAGE = format('entries can only be added in the transaction that created %s', NEW.transaction_id);
  END IF;
  IF v_txn.kind = 'void_pending' THEN
    RAISE EXCEPTION USING ERRCODE = 'ML008', MESSAGE = 'a void has no entries';
  END IF;
  NEW.effective_date := v_txn.effective_date;

  -- Lock the account row (non-hot) so a status change cannot slip in between
  -- this check and commit. is_hot never changes at runtime.
  SELECT is_hot INTO v_acc FROM ledger.accounts WHERE id = NEW.account_id;
  IF v_acc.is_hot THEN
    SELECT type, account_class, status, true AS is_hot INTO v_acc
    FROM ledger.accounts WHERE id = NEW.account_id;
  ELSE
    SELECT type, account_class, status, false AS is_hot INTO v_acc
    FROM ledger.accounts WHERE id = NEW.account_id FOR UPDATE;
  END IF;

  SELECT allowed_classes INTO v_classes FROM ledger.txn_codes WHERE code = v_txn.code;
  IF v_acc.account_class IS NOT NULL AND NOT (v_acc.account_class = ANY (v_classes)) THEN
    RAISE EXCEPTION USING ERRCODE = 'ML011',
      MESSAGE = format('code %s may not touch %s accounts', v_txn.code, v_acc.account_class);
  END IF;

  v_outflow := (NEW.side = 'debit')  <> (v_acc.type IN ('asset', 'expense'));
  IF v_acc.status = 'closed'
     OR (v_acc.status = 'frozen' AND v_outflow)
     OR (v_acc.status = 'debit_blocked' AND v_outflow
         AND v_txn.kind <> 'post_pending' AND v_txn.reverses_id IS NULL) THEN
    RAISE EXCEPTION USING ERRCODE = 'ML009',
      MESSAGE = format('account %s is %s', NEW.account_id, v_acc.status);
  END IF;

  NEW.account_version := ledger.apply_to_account(NEW.account_id, NEW.side, NEW.amount,
                                                 v_txn.kind = 'pending');
  RETURN NEW;
END $$;
-- +goose StatementEnd

-- At commit: the transaction is complete and balanced (R1, R5).
-- +goose StatementBegin
CREATE FUNCTION ledger.txn_check_balanced() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, ledger AS $$
DECLARE
  v_count int;
  v_bad   record;
BEGIN
  IF NEW.kind = 'void_pending' THEN
    RETURN NULL;
  END IF;
  SELECT count(*) INTO v_count FROM ledger.entries WHERE transaction_id = NEW.id;
  IF v_count < 2 THEN
    RAISE EXCEPTION USING ERRCODE = 'ML002',
      MESSAGE = format('transaction %s has %s entries; at least 2 required', NEW.id, v_count);
  END IF;

  SELECT currency INTO v_bad FROM ledger.entries WHERE transaction_id = NEW.id
  GROUP BY currency
  HAVING sum(CASE side WHEN 'debit' THEN amount ELSE -amount END) <> 0
  LIMIT 1;
  IF FOUND THEN
    RAISE EXCEPTION USING ERRCODE = 'ML001',
      MESSAGE = format('transaction %s does not balance in %s', NEW.id, v_bad.currency);
  END IF;

  IF NEW.kind = 'post_pending' THEN
    SELECT p.account_id INTO v_bad
    FROM (SELECT account_id, side, sum(amount) AS amount FROM ledger.entries
          WHERE transaction_id = NEW.id GROUP BY account_id, side) p
    LEFT JOIN (SELECT account_id, side, sum(amount) AS amount FROM ledger.entries
               WHERE transaction_id = NEW.pending_id GROUP BY account_id, side) h
      USING (account_id, side)
    WHERE h.amount IS NULL OR p.amount > h.amount
    LIMIT 1;
    IF FOUND THEN
      RAISE EXCEPTION USING ERRCODE = 'ML003',
        MESSAGE = format('post of %s exceeds the pending amount on account %s', NEW.pending_id, v_bad.account_id);
    END IF;
  END IF;
  RETURN NULL;
END $$;
-- +goose StatementEnd

-- R2: append-only, even for the table owner.
-- +goose StatementBegin
CREATE FUNCTION ledger.reject_change() RETURNS trigger
LANGUAGE plpgsql SET search_path = pg_catalog, ledger AS $$
BEGIN
  RAISE EXCEPTION USING ERRCODE = 'ML014',
    MESSAGE = format('%s is append-only: %s is not allowed', TG_TABLE_NAME, TG_OP);
END $$;
-- +goose StatementEnd

CREATE TRIGGER txn_before_insert BEFORE INSERT ON ledger.transactions
  FOR EACH ROW EXECUTE FUNCTION ledger.txn_before_insert();
CREATE TRIGGER txn_release_pending AFTER INSERT ON ledger.transactions
  FOR EACH ROW WHEN (NEW.pending_id IS NOT NULL) EXECUTE FUNCTION ledger.txn_release_pending();
CREATE CONSTRAINT TRIGGER txn_check_balanced AFTER INSERT ON ledger.transactions
  DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION ledger.txn_check_balanced();
CREATE TRIGGER entry_before_insert BEFORE INSERT ON ledger.entries
  FOR EACH ROW EXECUTE FUNCTION ledger.entry_before_insert();

-- ---------------------------------------------------------------------------
-- Day seals (R16). Written when a business day closes; a closed day can no
-- longer receive postings, so its seal never needs recomputing. Each seal
-- chains to the previous one. The service signs seals with a key held
-- outside the database (OpenBao transit, ADR-007) and stores the signature.
-- ---------------------------------------------------------------------------
CREATE TABLE ledger.day_seals (
  business_date date        PRIMARY KEY REFERENCES ledger.business_days (business_date),
  transactions  int         NOT NULL,
  entries       int         NOT NULL,
  prev_digest   bytea,
  digest        bytea       NOT NULL,
  sealed_at     timestamptz NOT NULL DEFAULT now()
);
CREATE TABLE ledger.seal_signatures (
  business_date date        PRIMARY KEY REFERENCES ledger.day_seals (business_date),
  key_id        text        NOT NULL,
  signature     bytea       NOT NULL,
  signed_at     timestamptz NOT NULL DEFAULT now()
);

-- +goose StatementBegin
CREATE FUNCTION ledger.day_digest(p_day date, p_prev bytea) RETURNS bytea
LANGUAGE sql STABLE SET search_path = pg_catalog, ledger AS $$
  SELECT sha256(coalesce(p_prev, '\x'::bytea) || convert_to(
    p_day::text || '#' ||
    coalesce((SELECT string_agg(format('%s|%s|%s|%s|%s|%s|%s|%s', t.id, t.kind, t.code, t.pending_id,
                                       t.reverses_id, t.external_ref, t.initiated_service, t.initiated_actor),
                                ',' ORDER BY t.id)
              FROM ledger.transactions t WHERE t.effective_date = p_day), '') || '#' ||
    coalesce((SELECT string_agg(format('%s|%s|%s|%s|%s|%s', e.id, e.transaction_id, e.account_id,
                                       e.currency, e.side, e.amount),
                                ',' ORDER BY e.id)
              FROM ledger.entries e WHERE e.effective_date = p_day), ''),
    'UTF8'));
$$;
-- +goose StatementEnd

-- R15: closes the open day and opens the next. Waits for postings in flight.
-- +goose StatementBegin
CREATE FUNCTION ledger.close_business_day() RETURNS date
LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, ledger AS $$
DECLARE
  v_day  date;
  v_prev bytea;
BEGIN
  PERFORM ledger.current_identity();
  PERFORM pg_advisory_xact_lock(7243001);       -- exclusive: waits for postings
  SELECT business_date INTO v_day FROM ledger.business_days WHERE status = 'open' FOR UPDATE;
  IF v_day IS NULL THEN
    RAISE EXCEPTION USING ERRCODE = 'ML012', MESSAGE = 'no open business day';
  END IF;
  SELECT digest INTO v_prev FROM ledger.day_seals ORDER BY business_date DESC LIMIT 1;

  UPDATE ledger.business_days SET status = 'closed', closed_at = now() WHERE business_date = v_day;
  INSERT INTO ledger.day_seals (business_date, transactions, entries, prev_digest, digest)
  SELECT v_day,
         (SELECT count(*) FROM ledger.transactions WHERE effective_date = v_day),
         (SELECT count(*) FROM ledger.entries      WHERE effective_date = v_day),
         v_prev, ledger.day_digest(v_day, v_prev);
  INSERT INTO ledger.business_days (business_date) VALUES (v_day + 1);
  PERFORM ledger.audit('business_day.closed', v_day::text, '{}');
  RETURN v_day;
END $$;
-- +goose StatementEnd

-- ---------------------------------------------------------------------------
-- Account changes with maker-checker (R13, R14)
--   More restrictive status (active -> debit_blocked -> frozen): applied at
--   once. A sanctions match must be frozen without delay.
--   Anything else (lifting, closing, limits): waits for a second person.
--   One exception: the customers service may lift a debit block whose
--   reason is kyc_expired, when the customer renews their KYC.
-- ---------------------------------------------------------------------------
CREATE TABLE ledger.account_change_requests (
  id                  uuid                  PRIMARY KEY,
  account_id          uuid                  NOT NULL REFERENCES ledger.accounts (id),
  new_status          ledger.account_status,
  new_status_reason   ledger.status_reason,
  new_balance_limit   ledger.balance_limit,
  new_overdraft_limit bigint CHECK (new_overdraft_limit >= 0),
  requested_service   text                  NOT NULL,
  requested_by        text                  NOT NULL,
  requested_at        timestamptz           NOT NULL DEFAULT now(),
  applied_at_request  boolean               NOT NULL,
  CHECK ((new_status IS NULL) = (new_status_reason IS NULL)),
  CHECK (num_nonnulls(new_status, new_balance_limit, new_overdraft_limit) > 0)
);
CREATE TABLE ledger.account_change_approvals (
  request_id       uuid        PRIMARY KEY REFERENCES ledger.account_change_requests (id),
  approved_service text        NOT NULL,
  approved_by      text        NOT NULL,
  approved_at      timestamptz NOT NULL DEFAULT now()
);

-- +goose StatementBegin
CREATE FUNCTION ledger.apply_account_change(r ledger.account_change_requests) RETURNS void
LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, ledger AS $$
BEGIN
  PERFORM 1 FROM ledger.accounts WHERE id = r.account_id FOR UPDATE;
  UPDATE ledger.accounts SET
    status          = coalesce(r.new_status, status),
    status_reason   = coalesce(r.new_status_reason, status_reason),
    balance_limit   = coalesce(r.new_balance_limit, balance_limit),
    overdraft_limit = coalesce(r.new_overdraft_limit, overdraft_limit)
  WHERE id = r.account_id;
END $$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE FUNCTION ledger.request_account_change(
  p_account uuid, p_status ledger.account_status DEFAULT NULL,
  p_reason ledger.status_reason DEFAULT NULL, p_balance_limit ledger.balance_limit DEFAULT NULL,
  p_overdraft_limit bigint DEFAULT NULL)
RETURNS uuid LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, ledger AS $$
DECLARE
  v_id    record;
  v_acc   ledger.accounts;
  v_req   ledger.account_change_requests;
  v_rank  constant jsonb := '{"active":0,"debit_blocked":1,"frozen":2}';
  v_now   boolean;
BEGIN
  SELECT * INTO v_id FROM ledger.current_identity();
  SELECT * INTO v_acc FROM ledger.accounts WHERE id = p_account FOR UPDATE;
  IF NOT FOUND THEN
    RAISE EXCEPTION USING ERRCODE = 'ML015', MESSAGE = format('no account %s', p_account);
  END IF;

  v_now := p_balance_limit IS NULL AND p_overdraft_limit IS NULL AND p_status IS NOT NULL AND (
             -- more restrictive, short of closing
             (p_status <> 'closed' AND v_acc.status <> 'closed'
              AND (v_rank ->> p_status::text)::int > (v_rank ->> v_acc.status::text)::int)
             -- KYC renewed: the customers service lifts its own block
          OR (p_status = 'active' AND v_acc.status = 'debit_blocked'
              AND v_acc.status_reason = 'kyc_expired' AND v_id.service = 'customers'));
  v_now := coalesce(v_now, false);

  INSERT INTO ledger.account_change_requests
    (id, account_id, new_status, new_status_reason, new_balance_limit, new_overdraft_limit,
     requested_service, requested_by, applied_at_request)
  VALUES (gen_random_uuid(), p_account, p_status, p_reason, p_balance_limit, p_overdraft_limit,
          v_id.service, v_id.actor, v_now)
  RETURNING * INTO v_req;

  IF v_now THEN
    PERFORM ledger.apply_account_change(v_req);
  END IF;
  PERFORM ledger.audit(CASE WHEN v_now THEN 'account.changed' ELSE 'account.change_requested' END,
                       p_account::text,
                       jsonb_build_object('request', v_req.id, 'status', p_status, 'reason', p_reason,
                                          'balance_limit', p_balance_limit, 'overdraft_limit', p_overdraft_limit));
  RETURN v_req.id;
END $$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE FUNCTION ledger.approve_account_change(p_request uuid) RETURNS void
LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, ledger AS $$
DECLARE
  v_id  record;
  v_req ledger.account_change_requests;
BEGIN
  SELECT * INTO v_id FROM ledger.current_identity();
  SELECT * INTO v_req FROM ledger.account_change_requests WHERE id = p_request;
  IF NOT FOUND OR v_req.applied_at_request THEN
    RAISE EXCEPTION USING ERRCODE = 'ML015',
      MESSAGE = format('request %s does not exist or needs no approval', p_request);
  END IF;
  IF v_id.actor = v_req.requested_by OR v_id.actor LIKE 'system:%' THEN
    RAISE EXCEPTION USING ERRCODE = 'ML013',
      MESSAGE = 'the approver must be a different person from the requester';
  END IF;
  INSERT INTO ledger.account_change_approvals (request_id, approved_service, approved_by)
  VALUES (p_request, v_id.service, v_id.actor);   -- primary key: approved once
  PERFORM ledger.apply_account_change(v_req);
  PERFORM ledger.audit('account.changed', v_req.account_id::text,
                       jsonb_build_object('request', p_request, 'approved', true));
END $$;
-- +goose StatementEnd

-- ---------------------------------------------------------------------------
-- Append-only triggers (R2)
-- ---------------------------------------------------------------------------
-- +goose StatementBegin
DO $$
DECLARE t text;
BEGIN
  FOREACH t IN ARRAY ARRAY['transactions', 'entries', 'audit_log', 'day_seals', 'seal_signatures',
                           'account_change_requests', 'account_change_approvals'] LOOP
    EXECUTE format('CREATE TRIGGER %I BEFORE UPDATE OR DELETE ON ledger.%I
                    FOR EACH ROW EXECUTE FUNCTION ledger.reject_change()', t || '_no_change', t);
    EXECUTE format('CREATE TRIGGER %I BEFORE TRUNCATE ON ledger.%I
                    FOR EACH STATEMENT EXECUTE FUNCTION ledger.reject_change()', t || '_no_truncate', t);
  END LOOP;
END $$;
-- +goose StatementEnd

-- ---------------------------------------------------------------------------
-- Workers run by the ledger service
-- ---------------------------------------------------------------------------
-- R7: apply hot-account deltas. One worker at a time; a second returns 0.
-- +goose StatementBegin
CREATE FUNCTION ledger.apply_balance_deltas(p_batch int DEFAULT 1000)
RETURNS int LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, ledger AS $$
DECLARE
  v_applied int;
BEGIN
  IF NOT pg_try_advisory_xact_lock(7243003) THEN
    RETURN 0;
  END IF;
  WITH claimed AS (
    DELETE FROM ledger.balance_deltas
    WHERE id IN (SELECT id FROM ledger.balance_deltas ORDER BY id LIMIT p_batch)
    RETURNING *
  ), sums AS (
    SELECT account_id, sum(debits_pending) dp, sum(debits_posted) dpo,
           sum(credits_pending) cp, sum(credits_posted) cpo
    FROM claimed GROUP BY account_id
  )
  UPDATE ledger.accounts a SET
    debits_pending  = a.debits_pending  + s.dp,
    debits_posted   = a.debits_posted   + s.dpo,
    credits_pending = a.credits_pending + s.cp,
    credits_posted  = a.credits_posted  + s.cpo,
    version = a.version + 1
  FROM sums s WHERE a.id = s.account_id;
  GET DIAGNOSTICS v_applied = ROW_COUNT;
  RETURN v_applied;
END $$;
-- +goose StatementEnd

-- R5: void holds past their expiry. Safe to run in parallel with captures:
-- whichever resolves a hold first wins (one_resolution_per_pending).
-- +goose StatementBegin
CREATE FUNCTION ledger.expire_holds(p_batch int DEFAULT 100)
RETURNS int LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, ledger AS $$
DECLARE
  v_holds uuid[];
  v_hold  uuid;
  v_n     int := 0;
BEGIN
  PERFORM set_config('mizan.service', 'ledger', true);
  PERFORM set_config('mizan.actor', 'system:hold-expiry', true);
  SELECT array_agg(id) INTO v_holds FROM (
    SELECT t.id FROM ledger.transactions t
    WHERE t.kind = 'pending' AND t.expires_at <= ledger.clock_now()
      AND NOT EXISTS (SELECT 1 FROM ledger.transactions r WHERE r.pending_id = t.id)
    ORDER BY t.expires_at LIMIT p_batch) x;
  IF v_holds IS NULL THEN
    RETURN 0;
  END IF;
  -- R9: lock every account of the whole batch at once, in id order. Locking
  -- hold by hold would take locks out of order across the batch and deadlock
  -- with postings (found by ledger-concurrency-test.sh).
  PERFORM 1 FROM ledger.accounts
  WHERE NOT is_hot
    AND id IN (SELECT account_id FROM ledger.entries WHERE transaction_id = ANY (v_holds))
  ORDER BY id FOR UPDATE;
  FOREACH v_hold IN ARRAY v_holds LOOP
    BEGIN
      INSERT INTO ledger.transactions (id, kind, code, idempotency_key, request_hash, pending_id)
      VALUES (gen_random_uuid(), 'void_pending', 'hold_expiry', 'expire:' || v_hold,
              sha256(convert_to(v_hold::text, 'UTF8')), v_hold);
      v_n := v_n + 1;
    EXCEPTION WHEN unique_violation THEN
      NULL;   -- settled or voided meanwhile
    END;
  END LOOP;
  RETURN v_n;
END $$;
-- +goose StatementEnd

-- ---------------------------------------------------------------------------
-- Reading balances. Exact for hot accounts too: stored + waiting deltas.
-- ---------------------------------------------------------------------------
CREATE VIEW ledger.account_balances AS
WITH totals AS (
  SELECT a.id, a.code, a.type, a.account_class, a.currency, a.status,
         a.debits_pending  + coalesce(sum(d.debits_pending),  0) AS debits_pending,
         a.debits_posted   + coalesce(sum(d.debits_posted),   0) AS debits_posted,
         a.credits_pending + coalesce(sum(d.credits_pending), 0) AS credits_pending,
         a.credits_posted  + coalesce(sum(d.credits_posted),  0) AS credits_posted
  FROM ledger.accounts a LEFT JOIN ledger.balance_deltas d ON d.account_id = a.id
  GROUP BY a.id
)
SELECT t.*,
  CASE WHEN type IN ('asset', 'expense') THEN debits_posted - credits_posted
       ELSE credits_posted - debits_posted END AS posted_balance,
  CASE WHEN type IN ('asset', 'expense') THEN debits_posted - credits_posted - credits_pending
       ELSE credits_posted - debits_posted - debits_pending END AS available_balance
FROM totals t;

-- ---------------------------------------------------------------------------
-- R24: verification, run as the read-only auditor role. One row per problem.
-- The proof harness checks the same facts independently (ADR-008).
-- ---------------------------------------------------------------------------
-- +goose StatementBegin
CREATE FUNCTION ledger.verify_ledger()
RETURNS TABLE (problem text, subject text)
LANGUAGE plpgsql STABLE SET search_path = pg_catalog, ledger AS $$
DECLARE
  s      ledger.day_seals;
  a      ledger.audit_log;
  v_prev bytea;
  v_seen bigint := 0;
BEGIN
  -- 1. Every transaction balances per currency.
  RETURN QUERY
  SELECT 'unbalanced transaction', transaction_id::text || ' ' || currency
  FROM ledger.entries GROUP BY transaction_id, currency
  HAVING sum(CASE side WHEN 'debit' THEN amount ELSE -amount END) <> 0;

  -- 2. Every balance equals what its entries say.
  RETURN QUERY
  SELECT 'balance does not match entries', b.code
  FROM ledger.account_balances b
  LEFT JOIN (
    SELECT e.account_id,
      sum(e.amount) FILTER (WHERE e.side = 'debit'  AND t.kind IN ('posted', 'post_pending')) AS dpo,
      sum(e.amount) FILTER (WHERE e.side = 'credit' AND t.kind IN ('posted', 'post_pending')) AS cpo,
      sum(e.amount) FILTER (WHERE e.side = 'debit'  AND t.kind = 'pending' AND r.id IS NULL) AS dp,
      sum(e.amount) FILTER (WHERE e.side = 'credit' AND t.kind = 'pending' AND r.id IS NULL) AS cp
    FROM ledger.entries e
    JOIN ledger.transactions t ON t.id = e.transaction_id
    LEFT JOIN ledger.transactions r ON r.pending_id = t.id
    GROUP BY e.account_id
  ) x ON x.account_id = b.id
  WHERE b.debits_posted <> coalesce(x.dpo, 0) OR b.credits_posted <> coalesce(x.cpo, 0)
     OR b.debits_pending <> coalesce(x.dp, 0) OR b.credits_pending <> coalesce(x.cp, 0);

  -- 3. Every entry's date matches its transaction's.
  RETURN QUERY
  SELECT 'entry date differs from its transaction', e.id::text
  FROM ledger.entries e JOIN ledger.transactions t ON t.id = e.transaction_id
  WHERE e.effective_date <> t.effective_date;

  -- 4. Every day seal still matches, and the seals form one chain.
  v_prev := NULL;
  FOR s IN SELECT * FROM ledger.day_seals ORDER BY business_date LOOP
    IF s.prev_digest IS DISTINCT FROM v_prev THEN
      problem := 'seal chain broken'; subject := s.business_date::text; RETURN NEXT;
    END IF;
    IF s.digest <> ledger.day_digest(s.business_date, s.prev_digest) THEN
      problem := 'sealed day has changed'; subject := s.business_date::text; RETURN NEXT;
    END IF;
    v_prev := s.digest;
  END LOOP;

  -- 5. The audit log chain is intact.
  v_prev := NULL;
  FOR a IN SELECT * FROM ledger.audit_log ORDER BY seq LOOP
    v_seen := v_seen + 1;
    IF a.seq <> v_seen OR a.prev_hash IS DISTINCT FROM v_prev
       OR a.hash <> ledger.audit_row_hash(a.prev_hash, a) THEN
      problem := 'audit log chain broken'; subject := a.seq::text; RETURN NEXT;
    END IF;
    v_prev := a.hash;
  END LOOP;
END $$;
-- +goose StatementEnd

-- ---------------------------------------------------------------------------
-- Grants (R10, R21). Nothing executes by default.
-- ---------------------------------------------------------------------------
REVOKE EXECUTE ON ALL FUNCTIONS IN SCHEMA ledger FROM PUBLIC;
GRANT USAGE ON SCHEMA ledger TO mizan_ledger_app, mizan_ledger_reader, mizan_ledger_auditor;
GRANT SELECT ON ALL TABLES IN SCHEMA ledger TO mizan_ledger_app, mizan_ledger_reader, mizan_ledger_auditor;

-- Accounts open active with zero balances: status and counters are not grantable.
GRANT INSERT (id, code, type, account_class, currency, customer_id, product_code,
              balance_limit, overdraft_limit, is_hot) ON ledger.accounts TO mizan_ledger_app;
-- Dates, xid and identity are set by the database: not grantable.
GRANT INSERT (id, kind, code, idempotency_key, request_hash, pending_id, expires_at,
              reverses_id, description, external_ref, counterparty_ref)
  ON ledger.transactions TO mizan_ledger_app;
GRANT INSERT (transaction_id, account_id, currency, side, amount) ON ledger.entries TO mizan_ledger_app;
GRANT INSERT (event_id, topic, aggregate_id, event_type, payload, headers) ON ledger.outbox TO mizan_ledger_app;
GRANT UPDATE (published_at), DELETE ON ledger.outbox TO mizan_ledger_app;
GRANT INSERT ON ledger.seal_signatures TO mizan_ledger_app;

GRANT EXECUTE ON FUNCTION
  ledger.clock_now(), ledger.current_identity(),
  ledger.lock_accounts(uuid[], uuid), ledger.audit(text, text, jsonb),
  ledger.request_account_change(uuid, ledger.account_status, ledger.status_reason, ledger.balance_limit, bigint),
  ledger.approve_account_change(uuid), ledger.close_business_day(),
  ledger.apply_balance_deltas(int), ledger.expire_holds(int)
  TO mizan_ledger_app;
GRANT EXECUTE ON FUNCTION ledger.verify_ledger(), ledger.day_digest(date, bytea),
  ledger.audit_row_hash(bytea, ledger.audit_log), ledger.clock_now()
  TO mizan_ledger_auditor;

-- ---------------------------------------------------------------------------
-- Seed: the first business day and the bank's internal accounts.
-- Product-specific accounts (Murabaha deferred profit, charity) arrive with
-- the product engine.
-- ---------------------------------------------------------------------------
INSERT INTO ledger.business_days (business_date)
VALUES ((ledger.clock_now() AT TIME ZONE 'Asia/Dubai')::date);

SELECT set_config('mizan.service', 'migration', true), set_config('mizan.actor', 'system:migration', true);
INSERT INTO ledger.accounts (id, code, type, account_class, currency, is_hot) VALUES
  (gen_random_uuid(), 'settlement:aani:AED',  'asset',     'settlement', 'AED', false),
  (gen_random_uuid(), 'settlement:cards:AED', 'asset',     'settlement', 'AED', false),
  (gen_random_uuid(), 'income:fees:AED',      'revenue',   'income',     'AED', true),
  (gen_random_uuid(), 'expense:profit:AED',   'expense',   'expense',    'AED', false),
  (gen_random_uuid(), 'suspense:AED',         'liability', 'suspense',   'AED', false);


-- R21: who may connect. CONNECT is revoked from PUBLIC when the database is
-- created; the database's name differs between environments.
-- +goose StatementBegin
DO $$
BEGIN
  EXECUTE format('GRANT CONNECT ON DATABASE %I TO mizan_ledger_app, mizan_ledger_reader, mizan_ledger_auditor',
                 current_database());
END $$;
-- +goose StatementEnd

-- goose records the version in public.goose_db_version in this transaction.
RESET search_path;

-- +goose Down
-- Drops every ledger object and the data in it. History is append-only
-- inside the schema, not against dropping the schema: only the owner can do
-- this, and production never runs a Down.
-- +goose StatementBegin
DO $$
BEGIN
  EXECUTE format('REVOKE CONNECT ON DATABASE %I FROM mizan_ledger_app, mizan_ledger_reader, mizan_ledger_auditor',
                 current_database());
END $$;
-- +goose StatementEnd
DROP SCHEMA ledger CASCADE;
