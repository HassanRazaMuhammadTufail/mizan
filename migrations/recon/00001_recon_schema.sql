-- Mizan reconciliation (task P3.9): reports and breaks.
-- Explained in docs/design/reconciliation.md.
-- Target: PostgreSQL 17.
--
-- Applied by goose AS mizan_recon_owner, never as a superuser. The roles and
-- the recon database are cluster-wide, so
-- deploy/postgres/init/10-recon-roles.sql creates them once, as a superuser.
--
-- Roles. NOLOGIN group roles; each environment creates login roles that are
-- members of exactly one of them.
--   owner    owns every object; migrations run as it
--   app      the reconciler (cmd/recon, eod's reconcile step) and the staff
--            commands that explain or resolve a break
--   auditor  read-only, plus the audit log and verify_audit()
--
-- What is here: one row per version of a business date's report (a re-run
-- that finds the same thing adds nothing), and one row per break found on a
-- date, with its status. No personal data: UETRs, ids, amounts and codes.
--
-- goose runs the whole Up section in one transaction.

-- +goose Up
-- +goose StatementBegin
DO $$
BEGIN
  IF current_user <> 'mizan_recon_owner' THEN
    RAISE EXCEPTION 'recon migrations must run as mizan_recon_owner, not %', current_user;
  END IF;
END $$;
-- +goose StatementEnd

CREATE SCHEMA recon AUTHORIZATION mizan_recon_owner;
REVOKE ALL ON SCHEMA recon FROM PUBLIC;
SET LOCAL search_path = pg_catalog, recon;

-- One row per distinct report of a business date. Version 1 is the first
-- run; a re-run that produces the same bytes (same sha256) writes nothing.
-- The report is stored as the exact bytes that were hashed (text, not
-- jsonb, which would reorder keys).
CREATE TABLE recon.reports (
  business_date date        NOT NULL,
  version       int         NOT NULL CHECK (version >= 1),
  report_sha256 text        NOT NULL CHECK (report_sha256 ~ '^[0-9a-f]{64}$'),
  report        text        NOT NULL CHECK (length(report) <= 16777216),
  summary       text        NOT NULL CHECK (length(summary) <= 2000),
  breaks        int         NOT NULL CHECK (breaks >= 0),
  created_at    timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (business_date, version),
  CHECK (encode(sha256(convert_to(report, 'UTF8')), 'hex') = report_sha256)
);

CREATE TYPE recon.break_type AS ENUM (
  'amount_mismatch',        -- rail, ledger and payment disagree on the amount
  'missing_payment',        -- on the rail's camt.053, no payment with the UETR
  'missing_on_rail',        -- the ledger moved money for a payment, the rail shows nothing that day
  'missing_posting',        -- on the rail and in payments, no ledger posting that day
  'ledger_without_payment'  -- a posting on the settlement account that no rail payment explains
);

-- open      found, nobody has looked yet
-- explained staff gave a reason (timing, known incident); still to resolve
-- resolved  staff closed it with a reason; final
-- cleared   a later run of the same date no longer finds it (system)
CREATE TYPE recon.break_status AS ENUM ('open', 'explained', 'resolved', 'cleared');

CREATE TABLE recon.breaks (
  id            uuid              PRIMARY KEY DEFAULT gen_random_uuid(),
  business_date date              NOT NULL,
  -- type and subject, for example "missing_payment:uetr:<uetr>" or
  -- "ledger_without_payment:txn:<ledger transaction id>"
  break_key     text              NOT NULL CHECK (break_key ~ '^[a-z_]+:(uetr|txn):[0-9a-f-]{36}$'),
  break_type    recon.break_type  NOT NULL,
  uetr          text              CHECK (uetr ~ '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$'),
  payment_id    uuid,
  ledger_txn_id uuid,
  currency      char(3)           NOT NULL CHECK (currency ~ '^[A-Z]{3}$'),
  -- Mizan's net movement that day, + in, - out, minor units.
  rail_net_minor       bigint     NOT NULL,
  ledger_net_minor     bigint     NOT NULL,
  payment_amount_minor bigint,
  first_version int               NOT NULL CHECK (first_version >= 1),
  last_version  int               NOT NULL,
  status        recon.break_status NOT NULL DEFAULT 'open',
  status_reason text              CHECK (length(status_reason) BETWEEN 1 AND 200 AND status_reason !~ '[[:cntrl:]]'),
  status_actor  text              CHECK (status_actor ~ '^(user|system):[A-Za-z0-9_.-]{1,64}$'),
  status_at     timestamptz,
  created_at    timestamptz       NOT NULL DEFAULT now(),
  UNIQUE (business_date, break_key),
  CHECK (last_version >= first_version),
  CHECK (uetr IS NOT NULL OR ledger_txn_id IS NOT NULL),
  CHECK (status = 'open' OR (status_reason IS NOT NULL AND status_actor IS NOT NULL AND status_at IS NOT NULL))
);
CREATE INDEX breaks_unresolved ON recon.breaks (business_date) WHERE status IN ('open', 'explained');

-- What a break is never changes; its status moves only along these edges,
-- staff (user:) or the reconciler (system:) as the edge says. Resolved is
-- final for status. SQLSTATE MR001.
-- +goose StatementBegin
CREATE FUNCTION recon.breaks_guard() RETURNS trigger
LANGUAGE plpgsql SET search_path = pg_catalog, recon AS $$
DECLARE
  v_staff boolean := NEW.status_actor LIKE 'user:%';
BEGIN
  IF TG_OP = 'INSERT' THEN
    IF NEW.status <> 'open' THEN
      RAISE EXCEPTION USING ERRCODE = 'MR001', MESSAGE = 'a break is inserted open';
    END IF;
    RETURN NEW;
  END IF;
  IF (NEW.id, NEW.business_date, NEW.break_key, NEW.break_type, NEW.uetr, NEW.payment_id, NEW.ledger_txn_id,
      NEW.currency, NEW.rail_net_minor, NEW.ledger_net_minor, NEW.payment_amount_minor, NEW.first_version, NEW.created_at)
     IS DISTINCT FROM
     (OLD.id, OLD.business_date, OLD.break_key, OLD.break_type, OLD.uetr, OLD.payment_id, OLD.ledger_txn_id,
      OLD.currency, OLD.rail_net_minor, OLD.ledger_net_minor, OLD.payment_amount_minor, OLD.first_version, OLD.created_at) THEN
    RAISE EXCEPTION USING ERRCODE = 'MR001', MESSAGE = 'what a break is cannot change';
  END IF;
  IF NEW.last_version < OLD.last_version THEN
    RAISE EXCEPTION USING ERRCODE = 'MR001', MESSAGE = 'last_version cannot go back';
  END IF;
  IF NEW.status = OLD.status THEN
    IF (NEW.status_reason, NEW.status_actor, NEW.status_at) IS DISTINCT FROM (OLD.status_reason, OLD.status_actor, OLD.status_at) THEN
      RAISE EXCEPTION USING ERRCODE = 'MR001', MESSAGE = 'status fields change only with the status';
    END IF;
    RETURN NEW;
  END IF;
  IF NOT ((OLD.status = 'open'      AND NEW.status IN ('explained', 'resolved') AND v_staff)
       OR (OLD.status = 'explained' AND NEW.status IN ('resolved', 'open')      AND v_staff)
       OR (OLD.status IN ('open', 'explained') AND NEW.status = 'cleared' AND NOT v_staff)
       OR (OLD.status = 'cleared'   AND NEW.status = 'open'                     AND NOT v_staff)) THEN
    RAISE EXCEPTION USING ERRCODE = 'MR001',
      MESSAGE = format('break status %s -> %s is not allowed for this actor', OLD.status, NEW.status);
  END IF;
  RETURN NEW;
END $$;
-- +goose StatementEnd
CREATE TRIGGER breaks_guard BEFORE INSERT OR UPDATE ON recon.breaks
  FOR EACH ROW EXECUTE FUNCTION recon.breaks_guard();

-- Reports are never changed or deleted, even by the owner.
-- +goose StatementBegin
CREATE FUNCTION recon.reject_change() RETURNS trigger
LANGUAGE plpgsql SET search_path = pg_catalog, recon AS $$
BEGIN
  RAISE EXCEPTION USING ERRCODE = 'MR002',
    MESSAGE = format('%s is append-only: %s is not allowed', TG_TABLE_NAME, TG_OP);
END $$;
-- +goose StatementEnd
CREATE TRIGGER reports_no_change BEFORE UPDATE OR DELETE ON recon.reports
  FOR EACH ROW EXECUTE FUNCTION recon.reject_change();
CREATE TRIGGER breaks_no_delete BEFORE DELETE ON recon.breaks
  FOR EACH ROW EXECUTE FUNCTION recon.reject_change();
CREATE TRIGGER no_truncate BEFORE TRUNCATE ON recon.reports
  FOR EACH STATEMENT EXECUTE FUNCTION recon.reject_change();
CREATE TRIGGER no_truncate BEFORE TRUNCATE ON recon.breaks
  FOR EACH STATEMENT EXECUTE FUNCTION recon.reject_change();

-- ---------------------------------------------------------------------------
-- Audit log: every break found, every status change (staff or system).
-- ---------------------------------------------------------------------------
-- BEGIN audit.SQL("recon")
-- Rendered from internal/platform/audit (P2.1, #89) and pasted verbatim.
-- TestMigrationAuditBlockIsCurrent fails if it differs from audit.SQL("recon");
-- a change to the audit package needs a new migration.
-- Shared audit log for schema recon, rendered by audit.SQL (internal/platform/audit).
-- Same design as the ledger's audit_log (migrations/ledger/00001): append-only,
-- hash-chained in commit order under a per-schema advisory lock, written only
-- through recon.audit(), verified by recon.verify_audit().
--
-- Expects the schema to exist, owned by the role running this migration, and
-- the roles mizan_recon_app and mizan_recon_auditor to exist.
-- Advisory lock key 5574023921485064059 is derived from the schema name (audit.LockKey).

CREATE TABLE recon.audit_log (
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
CREATE FUNCTION recon.audit_row_hash(p_prev bytea, p recon.audit_log) RETURNS bytea
LANGUAGE sql IMMUTABLE SET search_path = pg_catalog, recon AS $$
  SELECT sha256(coalesce(p_prev, '\x'::bytea) || convert_to(concat_ws('|',
    p.seq, to_char(p.at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US'),
    p.service, p.actor, p.action, p.subject, p.details::text), 'UTF8'));
$$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE FUNCTION recon.audit_before_insert() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, recon AS $$
DECLARE
  v_last recon.audit_log;
BEGIN
  -- Held to commit, so rows join the chain in commit order. Under READ
  -- COMMITTED the next statement sees every row committed before the lock.
  PERFORM pg_advisory_xact_lock(5574023921485064059);
  SELECT * INTO v_last FROM recon.audit_log ORDER BY seq DESC LIMIT 1;
  NEW.seq       := coalesce(v_last.seq, 0) + 1;
  NEW.at        := now();
  NEW.prev_hash := v_last.hash;
  NEW.hash      := recon.audit_row_hash(NEW.prev_hash, NEW);
  RETURN NEW;
END $$;
-- +goose StatementEnd
CREATE TRIGGER audit_before_insert BEFORE INSERT ON recon.audit_log
  FOR EACH ROW EXECUTE FUNCTION recon.audit_before_insert();

-- Append-only, even for the table owner.
-- +goose StatementBegin
CREATE FUNCTION recon.audit_reject_change() RETURNS trigger
LANGUAGE plpgsql SET search_path = pg_catalog, recon AS $$
BEGIN
  RAISE EXCEPTION USING ERRCODE = 'ML014',
    MESSAGE = format('%s is append-only: %s is not allowed', TG_TABLE_NAME, TG_OP);
END $$;
-- +goose StatementEnd
CREATE TRIGGER audit_log_no_change BEFORE UPDATE OR DELETE ON recon.audit_log
  FOR EACH ROW EXECUTE FUNCTION recon.audit_reject_change();
CREATE TRIGGER audit_log_no_truncate BEFORE TRUNCATE ON recon.audit_log
  FOR EACH STATEMENT EXECUTE FUNCTION recon.audit_reject_change();

-- The service's way in: records the current identity (mizan.service,
-- mizan.actor), as set by db.WithIdentity. Raises if either is missing.
-- +goose StatementBegin
CREATE FUNCTION recon.audit(p_action text, p_subject text, p_details jsonb DEFAULT '{}')
RETURNS void LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, recon AS $$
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
  INSERT INTO recon.audit_log (service, actor, action, subject, details)
  VALUES (v_service, v_actor, p_action, p_subject, coalesce(p_details, '{}'));
END $$;
-- +goose StatementEnd

-- One row per problem. Run as the read-only auditor role.
-- +goose StatementBegin
CREATE FUNCTION recon.verify_audit()
RETURNS TABLE (problem text, subject text)
LANGUAGE plpgsql STABLE SET search_path = pg_catalog, recon AS $$
DECLARE
  a      recon.audit_log;
  v_prev bytea;
  v_seen bigint := 0;
BEGIN
  FOR a IN SELECT * FROM recon.audit_log ORDER BY seq LOOP
    v_seen := v_seen + 1;
    IF a.seq <> v_seen OR a.prev_hash IS DISTINCT FROM v_prev
       OR a.hash <> recon.audit_row_hash(a.prev_hash, a) THEN
      problem := 'audit log chain broken'; subject := a.seq::text; RETURN NEXT;
    END IF;
    v_seen := a.seq;   -- resync, so one gap is one problem, not one per later row
    v_prev := a.hash;
  END LOOP;
END $$;
-- +goose StatementEnd

-- Grants. Nothing executes by default; the app role never gets INSERT.
REVOKE EXECUTE ON FUNCTION recon.audit_row_hash(bytea, recon.audit_log),
  recon.audit_before_insert(), recon.audit_reject_change(),
  recon.audit(text, text, jsonb), recon.verify_audit() FROM PUBLIC;
GRANT USAGE ON SCHEMA recon TO mizan_recon_app, mizan_recon_auditor;
GRANT SELECT ON recon.audit_log TO mizan_recon_app, mizan_recon_auditor;
GRANT EXECUTE ON FUNCTION recon.audit(text, text, jsonb) TO mizan_recon_app;
GRANT EXECUTE ON FUNCTION recon.verify_audit(),
  recon.audit_row_hash(bytea, recon.audit_log) TO mizan_recon_auditor;
-- END audit.SQL("recon")

-- ---------------------------------------------------------------------------
-- Grants. The app adds reports and breaks and moves a break's status; it
-- never deletes and never rewrites what a break is. The auditor reads.
-- ---------------------------------------------------------------------------
REVOKE EXECUTE ON FUNCTION recon.breaks_guard(), recon.reject_change() FROM PUBLIC;
GRANT SELECT, INSERT ON recon.reports TO mizan_recon_app;
GRANT SELECT ON recon.breaks TO mizan_recon_app;
GRANT INSERT (business_date, break_key, break_type, uetr, payment_id, ledger_txn_id, currency,
  rail_net_minor, ledger_net_minor, payment_amount_minor, first_version, last_version)
  ON recon.breaks TO mizan_recon_app;
GRANT UPDATE (last_version, status, status_reason, status_actor, status_at) ON recon.breaks TO mizan_recon_app;
GRANT SELECT ON recon.reports, recon.breaks TO mizan_recon_auditor;

-- CONNECT for the group roles; the database name differs per environment.
-- +goose StatementBegin
DO $$
BEGIN
  EXECUTE format('GRANT CONNECT ON DATABASE %I TO mizan_recon_app, mizan_recon_auditor', current_database());
END $$;
-- +goose StatementEnd

RESET search_path;

-- +goose Down
-- Drops every recon object and the data in it. Production never runs a Down.
-- +goose StatementBegin
DO $$
BEGIN
  EXECUTE format('REVOKE CONNECT ON DATABASE %I FROM mizan_recon_app, mizan_recon_auditor', current_database());
END $$;
-- +goose StatementEnd
DROP SCHEMA recon CASCADE;
