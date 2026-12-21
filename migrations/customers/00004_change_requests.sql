-- Customers schema, fourth migration (task P2.7): maker-checker change
-- requests for sensitive staff changes to a customer, per-customer limit
-- overrides, and lifting a confirmed sanctions freeze. Explained in
-- docs/design/customers.md ("Maker-checker change requests").
-- Target: PostgreSQL 17. Applied by goose as mizan_customers_owner.
--
-- SQLSTATEs raised here (domain customers.mizan, internal/customers/customerserr):
--   MC005  the change request is not in a state that allows this, or is final
--   MC006  the change request has expired
--   MC007  the customer's state does not allow this change
--   MC004  (existing) a screening case change not allowed: here, dismissing a
--          confirmed case without an approved freeze lift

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

CREATE TYPE customers.change_kind AS ENUM
  ('limit_override', 'tier_change', 'freeze_lift', 'edd_clear', 'contact_change');
CREATE TYPE customers.change_state AS ENUM ('pending', 'approved', 'rejected', 'expired');

-- One row per request a person (the maker) makes for a sensitive change to a
-- customer. A different person (the checker) approves or rejects it before it
-- expires. Approval happens only through customers.approve_change(), which
-- applies the change in the same transaction.
--   pending   waiting for a second person; nothing has changed yet
--   approved  applied (final)
--   rejected  refused by a second person (final)
--   expired   nobody decided in time (final)
-- The requested values sit in typed columns, one group per kind. The new
-- mobile and email are personal data: reporting and audit roles cannot select
-- them (grants below) and the audit log records only which fields changed.
CREATE TABLE customers.change_requests (
  id          uuid                   PRIMARY KEY,
  customer_id uuid                   NOT NULL REFERENCES customers.customers (id),
  kind        customers.change_kind  NOT NULL,
  state       customers.change_state NOT NULL DEFAULT 'pending',

  -- limit_override: the limit, and the new amount; no amount removes the
  -- override and the tier's limit applies again.
  limit_kind         customers.limit_kind,
  limit_currency     char(3) CHECK (limit_currency ~ '^[A-Z]{3}$'),
  limit_amount_minor bigint  CHECK (limit_amount_minor >= 0),
  -- tier_change
  new_tier text REFERENCES customers.tiers (code),
  -- freeze_lift: the customer's confirmed screening case, and the ledger's
  -- request to make the account active, made as the maker and approved in the
  -- ledger by the checker.
  case_id          uuid REFERENCES customers.screening_cases (id),
  ledger_change_id uuid,
  -- contact_change (personal data; either or both)
  new_mobile text CHECK (new_mobile ~ '^\+[1-9][0-9]{7,14}$'),
  new_email  text CHECK (length(new_email) <= 254
                         AND new_email ~ '^[^@[:space:][:upper:]]+@[^@[:space:][:upper:]]+\.[a-z]{2,}$'),

  -- Why, as a code (never free text, so no personal data can be written here).
  reason_code text NOT NULL CHECK (reason_code ~ '^[a-z][a-z0-9_]{0,63}$'),

  -- The maker: the calling service and person, from mizan.service and
  -- mizan.actor (insert trigger), never from the request.
  requested_service text        NOT NULL,
  requested_by      text        NOT NULL CONSTRAINT change_requested_by_person
                                CHECK (requested_by ~ '^user:[A-Za-z0-9_.-]{1,64}$'),
  requested_at      timestamptz NOT NULL DEFAULT now(),
  expires_at        timestamptz NOT NULL,

  -- The checker (approved, rejected) or nobody (expired), and when.
  decided_at      timestamptz,
  decided_by      text CHECK (decided_by ~ '^user:[A-Za-z0-9_.-]{1,64}$'),
  decision_reason text CHECK (decision_reason ~ '^[a-z][a-z0-9_]{0,63}$'),

  -- RequestCustomerChange is idempotent per (calling service, key).
  request_idempotency_key text  NOT NULL CHECK (request_idempotency_key ~ '^[A-Za-z0-9_.:-]{1,128}$'),
  request_hash            bytea NOT NULL CHECK (length(request_hash) = 32),

  CONSTRAINT change_idempotency_per_service UNIQUE (requested_service, request_idempotency_key),
  CONSTRAINT change_expiry_window CHECK (expires_at > requested_at AND expires_at <= requested_at + interval '30 days'),
  CONSTRAINT change_decided_iff_not_pending CHECK ((state = 'pending') = (decided_at IS NULL)),
  CONSTRAINT change_person_decides CHECK ((state IN ('approved', 'rejected')) = (decided_by IS NOT NULL)),
  CONSTRAINT change_reason_only_on_rejection CHECK (decision_reason IS NULL OR state = 'rejected'),
  -- Maker-checker: whoever approves or rejects is not the maker.
  CONSTRAINT change_checker_is_second_person CHECK (decided_by IS NULL OR decided_by <> requested_by),
  CONSTRAINT change_ledger_only_for_lift CHECK (ledger_change_id IS NULL OR kind = 'freeze_lift'),
  CONSTRAINT change_shape CHECK (CASE kind
    WHEN 'limit_override' THEN limit_kind IS NOT NULL AND limit_currency IS NOT NULL
                               AND num_nonnulls(new_tier, case_id, new_mobile, new_email) = 0
    WHEN 'tier_change'    THEN new_tier IS NOT NULL
                               AND num_nonnulls(limit_kind, limit_currency, limit_amount_minor, case_id, new_mobile, new_email) = 0
    WHEN 'freeze_lift'    THEN case_id IS NOT NULL
                               AND num_nonnulls(limit_kind, limit_currency, limit_amount_minor, new_tier, new_mobile, new_email) = 0
    WHEN 'edd_clear'      THEN num_nonnulls(limit_kind, limit_currency, limit_amount_minor, new_tier, case_id, new_mobile, new_email) = 0
    WHEN 'contact_change' THEN num_nonnulls(new_mobile, new_email) > 0
                               AND num_nonnulls(limit_kind, limit_currency, limit_amount_minor, new_tier, case_id) = 0
  END)
);
-- One pending request per customer and kind (per limit for overrides), so two
-- makers cannot race conflicting changes past two checkers.
CREATE UNIQUE INDEX change_one_pending ON customers.change_requests
  (customer_id, kind, limit_kind, limit_currency) NULLS NOT DISTINCT
  WHERE state = 'pending';
CREATE INDEX change_requests_pending_expiry ON customers.change_requests (expires_at) WHERE state = 'pending';
CREATE INDEX change_requests_customer ON customers.change_requests (customer_id, requested_at);

-- +goose StatementBegin
CREATE FUNCTION customers.change_requests_before_insert() RETURNS trigger
LANGUAGE plpgsql SET search_path = pg_catalog, customers AS $$
BEGIN
  NEW.requested_service := customers.current_service();
  NEW.requested_by := nullif(current_setting('mizan.actor', true), '');
  NEW.requested_at := now();
  IF NEW.state <> 'pending' OR NEW.decided_at IS NOT NULL OR NEW.decided_by IS NOT NULL
     OR NEW.decision_reason IS NOT NULL OR NEW.ledger_change_id IS NOT NULL THEN
    RAISE EXCEPTION USING ERRCODE = 'MC005', MESSAGE = 'a change request starts pending and undecided';
  END IF;
  IF NEW.kind = 'freeze_lift' AND NOT EXISTS (
       SELECT 1 FROM customers.screening_cases
       WHERE id = NEW.case_id AND customer_id = NEW.customer_id AND state = 'confirmed') THEN
    RAISE EXCEPTION USING ERRCODE = 'MC007', MESSAGE = 'a freeze lift names the customer''s confirmed screening case';
  END IF;
  IF NEW.kind = 'limit_override' AND NOT EXISTS (
       SELECT 1 FROM customers.tier_limits WHERE kind = NEW.limit_kind AND currency = NEW.limit_currency) THEN
    RAISE EXCEPTION USING ERRCODE = 'MC007', MESSAGE = 'no tier has this limit in this currency';
  END IF;
  RETURN NEW;
END $$;
-- +goose StatementEnd
CREATE TRIGGER change_requests_before_insert BEFORE INSERT ON customers.change_requests
  FOR EACH ROW EXECUTE FUNCTION customers.change_requests_before_insert();

-- What a change request may do after insert: leave pending once, by the
-- current actor, before it expires (approve, reject) or after (expire); record
-- the ledger's request while pending. Nothing else changes, even for the owner,
-- and approval only happens inside customers.approve_change().
-- +goose StatementBegin
CREATE FUNCTION customers.change_requests_before_update() RETURNS trigger
LANGUAGE plpgsql SET search_path = pg_catalog, customers AS $$
DECLARE
  v_actor text := nullif(current_setting('mizan.actor', true), '');
BEGIN
  IF OLD.state <> 'pending' THEN
    RAISE EXCEPTION USING ERRCODE = 'MC005', MESSAGE = format('change request is final (%s)', OLD.state);
  END IF;
  IF (NEW.id, NEW.customer_id, NEW.kind, NEW.limit_kind, NEW.limit_currency, NEW.limit_amount_minor, NEW.new_tier,
      NEW.case_id, NEW.new_mobile, NEW.new_email, NEW.reason_code, NEW.requested_service, NEW.requested_by,
      NEW.requested_at, NEW.expires_at, NEW.request_idempotency_key, NEW.request_hash)
     IS DISTINCT FROM
     (OLD.id, OLD.customer_id, OLD.kind, OLD.limit_kind, OLD.limit_currency, OLD.limit_amount_minor, OLD.new_tier,
      OLD.case_id, OLD.new_mobile, OLD.new_email, OLD.reason_code, OLD.requested_service, OLD.requested_by,
      OLD.requested_at, OLD.expires_at, OLD.request_idempotency_key, OLD.request_hash) THEN
    RAISE EXCEPTION USING ERRCODE = 'MC005', MESSAGE = 'a change request cannot change what was requested, or by whom';
  END IF;
  IF OLD.ledger_change_id IS NOT NULL AND NEW.ledger_change_id IS DISTINCT FROM OLD.ledger_change_id THEN
    RAISE EXCEPTION USING ERRCODE = 'MC005', MESSAGE = 'the ledger request of a change is recorded once';
  END IF;
  CASE NEW.state
    WHEN 'pending' THEN
      NULL;
    WHEN 'approved' THEN
      IF current_user <> 'mizan_customers_owner' THEN
        RAISE EXCEPTION USING ERRCODE = 'MC005', MESSAGE = 'a change is approved only through customers.approve_change()';
      END IF;
    WHEN 'expired' THEN
      IF now() < OLD.expires_at THEN
        RAISE EXCEPTION USING ERRCODE = 'MC005', MESSAGE = 'the change request has not expired';
      END IF;
    ELSE
      NULL;
  END CASE;
  IF NEW.state IN ('approved', 'rejected') THEN
    IF now() >= OLD.expires_at THEN
      RAISE EXCEPTION USING ERRCODE = 'MC006', MESSAGE = 'the change request has expired';
    END IF;
    IF NEW.decided_by IS DISTINCT FROM v_actor THEN
      RAISE EXCEPTION USING ERRCODE = 'MC005', MESSAGE = 'the decider recorded must be the person making the call';
    END IF;
  END IF;
  RETURN NEW;
END $$;
-- +goose StatementEnd
CREATE TRIGGER change_requests_before_update BEFORE UPDATE ON customers.change_requests
  FOR EACH ROW EXECUTE FUNCTION customers.change_requests_before_update();

-- Per-customer limits that replace the tier's. Written only by
-- customers.approve_change(); the app reads them.
CREATE TABLE customers.customer_limit_overrides (
  customer_id  uuid                 NOT NULL REFERENCES customers.customers (id),
  kind         customers.limit_kind NOT NULL,
  currency     char(3)              NOT NULL CHECK (currency ~ '^[A-Z]{3}$'),
  amount_minor bigint               NOT NULL CHECK (amount_minor >= 0),
  -- The approved request that set it.
  request_id   uuid                 NOT NULL REFERENCES customers.change_requests (id),
  set_at       timestamptz          NOT NULL DEFAULT now(),
  PRIMARY KEY (customer_id, kind, currency)
);

-- A screening case closed by an approved freeze lift names the request.
ALTER TABLE customers.screening_cases ADD COLUMN lift_request_id uuid REFERENCES customers.change_requests (id);
ALTER TABLE customers.screening_cases ADD CONSTRAINT case_lift_only_when_dismissed
  CHECK (lift_request_id IS NULL OR state = 'dismissed');
INSERT INTO customers.screening_case_transitions VALUES ('confirmed', 'dismissed');  -- an approved freeze lift

-- A confirmed case is dismissed only by the approved freeze lift that names
-- it: the maker recorded as the decider and the checker as the approver.
-- Fires after screening_cases_before_update (triggers run in name order).
-- +goose StatementBegin
CREATE FUNCTION customers.screening_cases_lift_guard() RETURNS trigger
LANGUAGE plpgsql SET search_path = pg_catalog, customers AS $$
BEGIN
  IF OLD.lift_request_id IS NOT NULL AND NEW.lift_request_id IS DISTINCT FROM OLD.lift_request_id THEN
    RAISE EXCEPTION USING ERRCODE = 'MC004', MESSAGE = 'a case''s freeze lift is recorded once';
  END IF;
  IF OLD.state = 'confirmed' AND NEW.state = 'dismissed' AND NOT EXISTS (
       SELECT 1 FROM customers.change_requests r
       WHERE r.id = NEW.lift_request_id AND r.kind = 'freeze_lift' AND r.state = 'approved'
         AND r.case_id = NEW.id AND r.customer_id = NEW.customer_id
         AND r.requested_by = NEW.decided_by AND r.decided_by = NEW.approved_by) THEN
    RAISE EXCEPTION USING ERRCODE = 'MC004',
      MESSAGE = 'a confirmed case is dismissed only by an approved freeze lift';
  END IF;
  RETURN NEW;
END $$;
-- +goose StatementEnd
CREATE TRIGGER screening_cases_lift_guard BEFORE UPDATE ON customers.screening_cases
  FOR EACH ROW EXECUTE FUNCTION customers.screening_cases_lift_guard();

-- The customer columns a staff change touches are guarded too. The app may
-- still raise basic to standard (KYC verification, restoring a customer) and
-- set the enhanced due diligence flag (a PEP hit), but clearing the flag or
-- any other tier change happens only inside customers.approve_change(), which
-- runs as the owner. Mobile and email have no app grant at all. A superuser
-- (operations, tests) is not stopped: it could disable the trigger anyway.
-- An unknown tier is left to the foreign key, which names the problem.
-- +goose StatementBegin
CREATE FUNCTION customers.customers_guard_staff_changes() RETURNS trigger
LANGUAGE plpgsql SET search_path = pg_catalog, customers AS $$
BEGIN
  IF current_user <> 'mizan_customers_owner'
     AND NOT coalesce((SELECT rolsuper FROM pg_catalog.pg_roles WHERE rolname = current_user), false) THEN
    IF OLD.enhanced_due_diligence AND NOT NEW.enhanced_due_diligence THEN
      RAISE EXCEPTION USING ERRCODE = 'MC007',
        MESSAGE = 'enhanced due diligence is cleared only by an approved change request';
    END IF;
    IF NEW.tier IS DISTINCT FROM OLD.tier AND NOT (OLD.tier = 'basic' AND NEW.tier = 'standard')
       AND EXISTS (SELECT 1 FROM customers.tiers WHERE code = NEW.tier) THEN
      RAISE EXCEPTION USING ERRCODE = 'MC007', MESSAGE = 'this tier change needs an approved change request';
    END IF;
  END IF;
  RETURN NEW;
END $$;
-- +goose StatementEnd
CREATE TRIGGER customers_guard_staff_changes BEFORE UPDATE ON customers.customers
  FOR EACH ROW EXECUTE FUNCTION customers.customers_guard_staff_changes();

-- The checker's approval: the current actor (a person, not the maker) approves
-- a pending, unexpired request, and the change is applied in the same
-- transaction. A freeze lift's customer and case are restored by the service
-- in this transaction (screening_cases_lift_guard checks it).
-- +goose StatementBegin
CREATE FUNCTION customers.approve_change(p_request uuid) RETURNS void
LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, customers AS $$
DECLARE
  v_actor  text := nullif(current_setting('mizan.actor', true), '');
  v_req    customers.change_requests;
  v_status customers.customer_status;
  v_tier   text;
BEGIN
  IF v_actor IS NULL OR v_actor !~ '^user:[A-Za-z0-9_.-]{1,64}$' THEN
    RAISE EXCEPTION USING ERRCODE = 'MC005', MESSAGE = 'a person approves a change';
  END IF;
  SELECT * INTO v_req FROM customers.change_requests WHERE id = p_request FOR UPDATE;
  IF NOT FOUND OR v_req.state <> 'pending' THEN
    RAISE EXCEPTION USING ERRCODE = 'MC005', MESSAGE = 'no pending change request with this id';
  END IF;
  IF now() >= v_req.expires_at THEN
    RAISE EXCEPTION USING ERRCODE = 'MC006', MESSAGE = 'the change request has expired';
  END IF;
  SELECT status, tier INTO v_status, v_tier FROM customers.customers WHERE id = v_req.customer_id FOR UPDATE;
  IF v_status = 'closed' THEN
    RAISE EXCEPTION USING ERRCODE = 'MC007', MESSAGE = 'the customer is closed';
  END IF;

  -- change_checker_is_second_person refuses the maker here.
  UPDATE customers.change_requests SET state = 'approved', decided_at = now(), decided_by = v_actor
  WHERE id = p_request;

  CASE v_req.kind
    WHEN 'limit_override' THEN
      IF v_req.limit_amount_minor IS NULL THEN
        DELETE FROM customers.customer_limit_overrides
        WHERE customer_id = v_req.customer_id AND kind = v_req.limit_kind AND currency = v_req.limit_currency;
      ELSE
        INSERT INTO customers.customer_limit_overrides (customer_id, kind, currency, amount_minor, request_id)
        VALUES (v_req.customer_id, v_req.limit_kind, v_req.limit_currency, v_req.limit_amount_minor, p_request)
        ON CONFLICT (customer_id, kind, currency) DO UPDATE
          SET amount_minor = EXCLUDED.amount_minor, request_id = EXCLUDED.request_id, set_at = now();
      END IF;
    WHEN 'tier_change' THEN
      IF v_status <> 'active' THEN
        RAISE EXCEPTION USING ERRCODE = 'MC007', MESSAGE = 'only an active customer changes tier';
      END IF;
      UPDATE customers.customers SET tier = v_req.new_tier WHERE id = v_req.customer_id;
    WHEN 'edd_clear' THEN
      UPDATE customers.customers SET enhanced_due_diligence = false WHERE id = v_req.customer_id;
    WHEN 'contact_change' THEN
      UPDATE customers.customers
      SET mobile = coalesce(v_req.new_mobile, mobile), email = coalesce(v_req.new_email, email)
      WHERE id = v_req.customer_id;
    WHEN 'freeze_lift' THEN
      NULL;
  END CASE;
END $$;
-- +goose StatementEnd

-- Grants. Nothing executes by default.
REVOKE EXECUTE ON FUNCTION customers.change_requests_before_insert(), customers.change_requests_before_update(),
  customers.screening_cases_lift_guard(), customers.customers_guard_staff_changes(),
  customers.approve_change(uuid) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION customers.approve_change(uuid) TO mizan_customers_app;

GRANT SELECT ON customers.change_requests, customers.customer_limit_overrides TO mizan_customers_app;
GRANT INSERT (id, customer_id, kind, limit_kind, limit_currency, limit_amount_minor, new_tier, case_id,
  new_mobile, new_email, reason_code, expires_at, request_idempotency_key, request_hash)
  ON customers.change_requests TO mizan_customers_app;
-- Reject, expire, record the ledger request. Approval is the function's.
GRANT UPDATE (state, decided_at, decided_by, decision_reason, ledger_change_id)
  ON customers.change_requests TO mizan_customers_app;
GRANT UPDATE (lift_request_id) ON customers.screening_cases TO mizan_customers_app;

-- Reporting and audit: everything but the new contact details and the hash
-- (which covers them).
GRANT SELECT (id, customer_id, kind, state, limit_kind, limit_currency, limit_amount_minor, new_tier, case_id,
  ledger_change_id, reason_code, requested_service, requested_by, requested_at, expires_at, decided_at,
  decided_by, decision_reason, request_idempotency_key)
  ON customers.change_requests TO mizan_customers_reader, mizan_customers_auditor;
GRANT SELECT ON customers.customer_limit_overrides TO mizan_customers_reader, mizan_customers_auditor;
GRANT SELECT (lift_request_id) ON customers.screening_cases TO mizan_customers_reader, mizan_customers_auditor;

RESET search_path;

-- +goose Down
DROP TRIGGER customers_guard_staff_changes ON customers.customers;
DROP TRIGGER screening_cases_lift_guard ON customers.screening_cases;
DELETE FROM customers.screening_case_transitions WHERE from_state = 'confirmed' AND to_state = 'dismissed';
ALTER TABLE customers.screening_cases DROP COLUMN lift_request_id;
DROP TABLE customers.customer_limit_overrides;
DROP TABLE customers.change_requests;
DROP FUNCTION customers.approve_change(uuid);
DROP FUNCTION customers.customers_guard_staff_changes();
DROP FUNCTION customers.screening_cases_lift_guard();
DROP FUNCTION customers.change_requests_before_update();
DROP FUNCTION customers.change_requests_before_insert();
DROP TYPE customers.change_state;
DROP TYPE customers.change_kind;
