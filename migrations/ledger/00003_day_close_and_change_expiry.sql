-- Closing a named business day, and cancelling or expiring account-change
-- requests (issues #126 and #121). Additive to 00001; explained in
-- docs/design/ledger-api.md ("Additions: business day, account list,
-- cancelling changes").
--
-- New error codes:
--   ML018  close of a date after the open day            DAY_NOT_OPEN
--   ML019  close of a date the ledger never opened       BUSINESS_DAY_NOT_FOUND
--   ML020  approving or cancelling a cancelled request   CHANGE_CANCELLED
--   ML021  approving an expired request                  CHANGE_EXPIRED
--   ML022  cancel by a service that did not request it   NOT_REQUESTER
--   ML023  cancelling an approved request                CHANGE_ALREADY_APPROVED

-- +goose Up
-- +goose StatementBegin
DO $$
BEGIN
  IF current_user <> 'mizan_ledger_owner' THEN
    RAISE EXCEPTION 'ledger migrations must run as mizan_ledger_owner, not %', current_user;
  END IF;
END $$;
-- +goose StatementEnd
SET LOCAL search_path = pg_catalog, ledger;

-- ---------------------------------------------------------------------------
-- R15: close a named day. close_business_day() closes whatever day is open,
-- so a caller that decided "D is due" could close D+1 if someone else closed
-- D first. This decides again under the exclusive business-day lock:
--   p_day is the open day          close it, return true
--   p_day is closed                return false (idempotent)
--   p_day is after the open day    ML018: refuse, never close another day
--   p_day was never opened         ML019
-- The day-close worker and the CloseBusinessDay RPC both call it.
-- ---------------------------------------------------------------------------
-- +goose StatementBegin
CREATE FUNCTION ledger.close_business_date(p_day date) RETURNS boolean
LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, ledger AS $$
DECLARE
  v_open   date;
  v_status ledger.day_status;
BEGIN
  PERFORM ledger.current_identity();
  IF p_day IS NULL THEN
    RAISE EXCEPTION USING ERRCODE = 'ML019', MESSAGE = 'business day is required';
  END IF;
  PERFORM pg_advisory_xact_lock(7243001);       -- exclusive: waits for postings and other closers
  SELECT business_date INTO v_open FROM ledger.business_days WHERE status = 'open' FOR UPDATE;
  IF v_open IS NULL THEN
    RAISE EXCEPTION USING ERRCODE = 'ML012', MESSAGE = 'no open business day';
  END IF;
  IF p_day = v_open THEN
    IF ledger.close_business_day() <> p_day THEN
      RAISE EXCEPTION USING ERRCODE = 'ML014', MESSAGE = 'closed a different day than the open one';
    END IF;
    RETURN true;
  END IF;
  IF p_day > v_open THEN
    RAISE EXCEPTION USING ERRCODE = 'ML018',
      MESSAGE = format('business day %s is not open: the open day is %s', p_day, v_open);
  END IF;
  SELECT status INTO v_status FROM ledger.business_days WHERE business_date = p_day;
  IF v_status IS NULL THEN
    RAISE EXCEPTION USING ERRCODE = 'ML019', MESSAGE = format('business day %s was never opened', p_day);
  END IF;
  RETURN false;                                 -- closed already
END $$;
-- +goose StatementEnd

-- ---------------------------------------------------------------------------
-- R13, R14: account-change requests expire, and the requesting service can
-- cancel one. Neither changes a row (the requests are append-only):
--   expired    expires_at has passed (ledger.clock_now()) with no approval
--   cancelled  a row in account_change_cancellations
-- Requests already waiting when this runs expire seven days after it.
-- ---------------------------------------------------------------------------
ALTER TABLE ledger.account_change_requests
  ADD COLUMN expires_at timestamptz NOT NULL DEFAULT (ledger.clock_now() + interval '7 days');

CREATE TABLE ledger.account_change_cancellations (
  request_id        uuid        PRIMARY KEY REFERENCES ledger.account_change_requests (id),
  cancelled_service text        NOT NULL,
  cancelled_by      text        NOT NULL,
  reason            text        NOT NULL CHECK (length(reason) BETWEEN 1 AND 200),
  cancelled_at      timestamptz NOT NULL DEFAULT now()
);
CREATE TRIGGER account_change_cancellations_no_change BEFORE UPDATE OR DELETE ON ledger.account_change_cancellations
  FOR EACH ROW EXECUTE FUNCTION ledger.reject_change();
CREATE TRIGGER account_change_cancellations_no_truncate BEFORE TRUNCATE ON ledger.account_change_cancellations
  FOR EACH STATEMENT EXECUTE FUNCTION ledger.reject_change();

-- An approval is refused once the request is cancelled or expired, however
-- it is inserted. The functions below lock the request row first, so a
-- cancel and an approval racing on one request are serialised.
-- +goose StatementBegin
CREATE FUNCTION ledger.approval_before_insert() RETURNS trigger
LANGUAGE plpgsql SET search_path = pg_catalog, ledger AS $$
DECLARE
  v_req ledger.account_change_requests;
BEGIN
  SELECT * INTO v_req FROM ledger.account_change_requests WHERE id = NEW.request_id;
  IF EXISTS (SELECT 1 FROM ledger.account_change_cancellations WHERE request_id = NEW.request_id) THEN
    RAISE EXCEPTION USING ERRCODE = 'ML020', MESSAGE = format('request %s was cancelled', NEW.request_id);
  END IF;
  -- A second approval is left to the primary key (CHANGE_ALREADY_APPROVED).
  IF v_req.expires_at <= ledger.clock_now()
     AND NOT EXISTS (SELECT 1 FROM ledger.account_change_approvals WHERE request_id = NEW.request_id) THEN
    RAISE EXCEPTION USING ERRCODE = 'ML021', MESSAGE = format('request %s has expired', NEW.request_id);
  END IF;
  RETURN NEW;
END $$;
-- +goose StatementEnd
CREATE TRIGGER approval_before_insert BEFORE INSERT ON ledger.account_change_approvals
  FOR EACH ROW EXECUTE FUNCTION ledger.approval_before_insert();

-- A cancellation is refused for a request that took effect.
-- +goose StatementBegin
CREATE FUNCTION ledger.cancellation_before_insert() RETURNS trigger
LANGUAGE plpgsql SET search_path = pg_catalog, ledger AS $$
BEGIN
  IF EXISTS (SELECT 1 FROM ledger.account_change_approvals WHERE request_id = NEW.request_id) THEN
    RAISE EXCEPTION USING ERRCODE = 'ML023', MESSAGE = format('request %s was already approved', NEW.request_id);
  END IF;
  IF (SELECT applied_at_request FROM ledger.account_change_requests WHERE id = NEW.request_id) THEN
    RAISE EXCEPTION USING ERRCODE = 'ML015',
      MESSAGE = format('request %s does not exist or needs no approval', NEW.request_id);
  END IF;
  RETURN NEW;
END $$;
-- +goose StatementEnd
CREATE TRIGGER cancellation_before_insert BEFORE INSERT ON ledger.account_change_cancellations
  FOR EACH ROW EXECUTE FUNCTION ledger.cancellation_before_insert();

-- approve_account_change, as in 00001, now locking the request first and
-- naming why a dead request cannot be approved.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION ledger.approve_account_change(p_request uuid) RETURNS void
LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, ledger AS $$
DECLARE
  v_id  record;
  v_req ledger.account_change_requests;
BEGIN
  SELECT * INTO v_id FROM ledger.current_identity();
  SELECT * INTO v_req FROM ledger.account_change_requests WHERE id = p_request FOR UPDATE;
  IF NOT FOUND OR v_req.applied_at_request THEN
    RAISE EXCEPTION USING ERRCODE = 'ML015',
      MESSAGE = format('request %s does not exist or needs no approval', p_request);
  END IF;
  -- A dead request is refused before anything else is checked. The trigger
  -- approval_before_insert enforces the same for any insert.
  IF EXISTS (SELECT 1 FROM ledger.account_change_cancellations WHERE request_id = p_request) THEN
    RAISE EXCEPTION USING ERRCODE = 'ML020', MESSAGE = format('request %s was cancelled', p_request);
  END IF;
  IF v_req.expires_at <= ledger.clock_now()
     AND NOT EXISTS (SELECT 1 FROM ledger.account_change_approvals WHERE request_id = p_request) THEN
    RAISE EXCEPTION USING ERRCODE = 'ML021', MESSAGE = format('request %s has expired', p_request);
  END IF;
  IF v_id.actor = v_req.requested_by OR v_id.actor LIKE 'system:%' THEN
    RAISE EXCEPTION USING ERRCODE = 'ML013',
      MESSAGE = 'the approver must be a different person from the requester';
  END IF;
  -- The primary key refuses a second approval.
  INSERT INTO ledger.account_change_approvals (request_id, approved_service, approved_by)
  VALUES (p_request, v_id.service, v_id.actor);
  PERFORM ledger.apply_account_change(v_req);
  PERFORM ledger.audit('account.changed', v_req.account_id::text,
                       jsonb_build_object('request', p_request, 'approved', true));
END $$;
-- +goose StatementEnd

-- Cancels a waiting request. Only the service that filed it may, and any of
-- its actors (a system actor included: customers cancels when its own
-- request is rejected or expires). Cancelling a cancelled request returns
-- false and writes nothing; an expired one can still be cancelled.
-- +goose StatementBegin
CREATE FUNCTION ledger.cancel_account_change(p_request uuid, p_reason text) RETURNS boolean
LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, ledger AS $$
DECLARE
  v_id  record;
  v_req ledger.account_change_requests;
BEGIN
  SELECT * INTO v_id FROM ledger.current_identity();
  SELECT * INTO v_req FROM ledger.account_change_requests WHERE id = p_request FOR UPDATE;
  IF NOT FOUND OR v_req.applied_at_request THEN
    RAISE EXCEPTION USING ERRCODE = 'ML015',
      MESSAGE = format('request %s does not exist or needs no approval', p_request);
  END IF;
  IF v_id.service <> v_req.requested_service THEN
    RAISE EXCEPTION USING ERRCODE = 'ML022',
      MESSAGE = format('only %s, which filed request %s, may cancel it', v_req.requested_service, p_request);
  END IF;
  IF EXISTS (SELECT 1 FROM ledger.account_change_cancellations WHERE request_id = p_request) THEN
    RETURN false;
  END IF;
  INSERT INTO ledger.account_change_cancellations (request_id, cancelled_service, cancelled_by, reason)
  VALUES (p_request, v_id.service, v_id.actor, p_reason);
  PERFORM ledger.audit('account.change_cancelled', v_req.account_id::text,
                       jsonb_build_object('request', p_request));
  RETURN true;
END $$;
-- +goose StatementEnd

REVOKE EXECUTE ON FUNCTION ledger.close_business_date(date), ledger.cancel_account_change(uuid, text),
  ledger.approval_before_insert(), ledger.cancellation_before_insert() FROM PUBLIC;
GRANT EXECUTE ON FUNCTION ledger.close_business_date(date), ledger.cancel_account_change(uuid, text)
  TO mizan_ledger_app;
GRANT SELECT ON ledger.account_change_cancellations
  TO mizan_ledger_app, mizan_ledger_reader, mizan_ledger_auditor;

RESET search_path;

-- +goose Down
SET LOCAL search_path = pg_catalog, ledger;
DROP FUNCTION ledger.cancel_account_change(uuid, text);
DROP FUNCTION ledger.close_business_date(date);
DROP TRIGGER approval_before_insert ON ledger.account_change_approvals;
DROP FUNCTION ledger.approval_before_insert();
DROP TABLE ledger.account_change_cancellations;
DROP FUNCTION ledger.cancellation_before_insert();
ALTER TABLE ledger.account_change_requests DROP COLUMN expires_at;

-- approve_account_change as 00001 defined it.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION ledger.approve_account_change(p_request uuid) RETURNS void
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
RESET search_path;
