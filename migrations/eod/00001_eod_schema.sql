-- Mizan end-of-day run log, the first eod migration (task P8.1).
-- Explained in docs/design/end-of-day.md.
-- Target: PostgreSQL 17.
--
-- Applied by goose AS mizan_eod_owner, never as a superuser. The roles and
-- the eod database are cluster-wide, so deploy/postgres/init/07-eod-roles.sql
-- creates them once, as a superuser. migrations/README.md explains the split.
--
-- Roles. NOLOGIN group roles; each environment creates login roles that are
-- members of exactly one of them.
--   owner    owns every object; migrations run as it
--   app      the orchestrator and the operator commands (cmd/eod)
--   auditor  read-only, plus the audit log and verify_audit()
--
-- What is here: one row per business date (the lease) and one row per
-- (business date, step) (its state). The money is not here: every step's
-- effect lives in the service that owns it (ledger keys, statement files),
-- and is idempotent there. This log only says which steps are known to be
-- finished, so a rerun skips them, and records operator overrides.
--
-- goose runs the whole Up section in one transaction.

-- +goose Up
-- +goose StatementBegin
DO $$
BEGIN
  IF current_user <> 'mizan_eod_owner' THEN
    RAISE EXCEPTION 'eod migrations must run as mizan_eod_owner, not %', current_user;
  END IF;
END $$;
-- +goose StatementEnd

CREATE SCHEMA eod AUTHORIZATION mizan_eod_owner;
REVOKE ALL ON SCHEMA eod FROM PUBLIC;
SET LOCAL search_path = pg_catalog, eod;

-- One row per business date. The lease: only the holder may change the
-- date's steps, and it expires so a crashed orchestrator does not block the
-- next one. Times are the database's clock, the same for every orchestrator.
CREATE TABLE eod.runs (
  business_date date        PRIMARY KEY,
  lease_owner   text        CHECK (lease_owner ~ '^[A-Za-z0-9_.:@-]{1,128}$'),
  lease_until   timestamptz,
  created_at    timestamptz NOT NULL DEFAULT now(),
  completed_at  timestamptz,
  CHECK ((lease_owner IS NULL) = (lease_until IS NULL))
);

CREATE TYPE eod.step_state AS ENUM ('pending', 'running', 'done', 'failed');

CREATE TABLE eod.steps (
  business_date date           NOT NULL REFERENCES eod.runs (business_date),
  step          text           NOT NULL CHECK (step ~ '^[a-z][a-z0-9-]{0,31}$'),
  state         eod.step_state NOT NULL DEFAULT 'pending',
  attempts      int            NOT NULL DEFAULT 0 CHECK (attempts >= 0),
  started_at    timestamptz,
  ended_at      timestamptz,
  last_error    text           NOT NULL DEFAULT '' CHECK (length(last_error) <= 2000),
  permanent     boolean        NOT NULL DEFAULT false,  -- the failure needs an operator
  outcome       text           NOT NULL DEFAULT '' CHECK (length(outcome) <= 8000),
  manual        boolean        NOT NULL DEFAULT false,  -- marked done by an operator
  PRIMARY KEY (business_date, step),
  CHECK (state <> 'done' OR ended_at IS NOT NULL),
  CHECK (NOT permanent OR state = 'failed')
);

-- ---------------------------------------------------------------------------
-- Audit log: operator overrides (mark a step done, rerun a step). The
-- orchestrator's own transitions are the steps table itself.
-- ---------------------------------------------------------------------------
-- BEGIN audit.SQL("eod")
-- Rendered from internal/platform/audit (P2.1, #89) and pasted verbatim.
-- TestMigrationAuditBlockIsCurrent fails if it differs from audit.SQL("eod");
-- a change to the audit package needs a new migration.
-- Shared audit log for schema eod, rendered by audit.SQL (internal/platform/audit).
-- Same design as the ledger's audit_log (migrations/ledger/00001): append-only,
-- hash-chained in commit order under a per-schema advisory lock, written only
-- through eod.audit(), verified by eod.verify_audit().
--
-- Expects the schema to exist, owned by the role running this migration, and
-- the roles mizan_eod_app and mizan_eod_auditor to exist.
-- Advisory lock key 5573939477847816157 is derived from the schema name (audit.LockKey).

CREATE TABLE eod.audit_log (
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
CREATE FUNCTION eod.audit_row_hash(p_prev bytea, p eod.audit_log) RETURNS bytea
LANGUAGE sql IMMUTABLE SET search_path = pg_catalog, eod AS $$
  SELECT sha256(coalesce(p_prev, '\x'::bytea) || convert_to(concat_ws('|',
    p.seq, to_char(p.at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US'),
    p.service, p.actor, p.action, p.subject, p.details::text), 'UTF8'));
$$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE FUNCTION eod.audit_before_insert() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, eod AS $$
DECLARE
  v_last eod.audit_log;
BEGIN
  -- Held to commit, so rows join the chain in commit order. Under READ
  -- COMMITTED the next statement sees every row committed before the lock.
  PERFORM pg_advisory_xact_lock(5573939477847816157);
  SELECT * INTO v_last FROM eod.audit_log ORDER BY seq DESC LIMIT 1;
  NEW.seq       := coalesce(v_last.seq, 0) + 1;
  NEW.at        := now();
  NEW.prev_hash := v_last.hash;
  NEW.hash      := eod.audit_row_hash(NEW.prev_hash, NEW);
  RETURN NEW;
END $$;
-- +goose StatementEnd
CREATE TRIGGER audit_before_insert BEFORE INSERT ON eod.audit_log
  FOR EACH ROW EXECUTE FUNCTION eod.audit_before_insert();

-- Append-only, even for the table owner.
-- +goose StatementBegin
CREATE FUNCTION eod.audit_reject_change() RETURNS trigger
LANGUAGE plpgsql SET search_path = pg_catalog, eod AS $$
BEGIN
  RAISE EXCEPTION USING ERRCODE = 'ML014',
    MESSAGE = format('%s is append-only: %s is not allowed', TG_TABLE_NAME, TG_OP);
END $$;
-- +goose StatementEnd
CREATE TRIGGER audit_log_no_change BEFORE UPDATE OR DELETE ON eod.audit_log
  FOR EACH ROW EXECUTE FUNCTION eod.audit_reject_change();
CREATE TRIGGER audit_log_no_truncate BEFORE TRUNCATE ON eod.audit_log
  FOR EACH STATEMENT EXECUTE FUNCTION eod.audit_reject_change();

-- The service's way in: records the current identity (mizan.service,
-- mizan.actor), as set by db.WithIdentity. Raises if either is missing.
-- +goose StatementBegin
CREATE FUNCTION eod.audit(p_action text, p_subject text, p_details jsonb DEFAULT '{}')
RETURNS void LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, eod AS $$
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
  INSERT INTO eod.audit_log (service, actor, action, subject, details)
  VALUES (v_service, v_actor, p_action, p_subject, coalesce(p_details, '{}'));
END $$;
-- +goose StatementEnd

-- One row per problem. Run as the read-only auditor role.
-- +goose StatementBegin
CREATE FUNCTION eod.verify_audit()
RETURNS TABLE (problem text, subject text)
LANGUAGE plpgsql STABLE SET search_path = pg_catalog, eod AS $$
DECLARE
  a      eod.audit_log;
  v_prev bytea;
  v_seen bigint := 0;
BEGIN
  FOR a IN SELECT * FROM eod.audit_log ORDER BY seq LOOP
    v_seen := v_seen + 1;
    IF a.seq <> v_seen OR a.prev_hash IS DISTINCT FROM v_prev
       OR a.hash <> eod.audit_row_hash(a.prev_hash, a) THEN
      problem := 'audit log chain broken'; subject := a.seq::text; RETURN NEXT;
    END IF;
    v_seen := a.seq;   -- resync, so one gap is one problem, not one per later row
    v_prev := a.hash;
  END LOOP;
END $$;
-- +goose StatementEnd

-- Grants. Nothing executes by default; the app role never gets INSERT.
REVOKE EXECUTE ON FUNCTION eod.audit_row_hash(bytea, eod.audit_log),
  eod.audit_before_insert(), eod.audit_reject_change(),
  eod.audit(text, text, jsonb), eod.verify_audit() FROM PUBLIC;
GRANT USAGE ON SCHEMA eod TO mizan_eod_app, mizan_eod_auditor;
GRANT SELECT ON eod.audit_log TO mizan_eod_app, mizan_eod_auditor;
GRANT EXECUTE ON FUNCTION eod.audit(text, text, jsonb) TO mizan_eod_app;
GRANT EXECUTE ON FUNCTION eod.verify_audit(),
  eod.audit_row_hash(bytea, eod.audit_log) TO mizan_eod_auditor;
-- END audit.SQL("eod")

-- ---------------------------------------------------------------------------
-- Grants. The app reads and writes the run log; it never deletes, so a step
-- once recorded stays recorded. The auditor reads.
-- ---------------------------------------------------------------------------
GRANT SELECT, INSERT, UPDATE ON eod.runs, eod.steps TO mizan_eod_app;
GRANT SELECT ON eod.runs, eod.steps TO mizan_eod_auditor;

-- CONNECT for the group roles; the database name differs per environment.
-- +goose StatementBegin
DO $$
BEGIN
  EXECUTE format('GRANT CONNECT ON DATABASE %I TO mizan_eod_app, mizan_eod_auditor', current_database());
END $$;
-- +goose StatementEnd

RESET search_path;

-- +goose Down
-- Drops every eod object and the data in it. Production never runs a Down.
-- +goose StatementBegin
DO $$
BEGIN
  EXECUTE format('REVOKE CONNECT ON DATABASE %I FROM mizan_eod_app, mizan_eod_auditor', current_database());
END $$;
-- +goose StatementEnd
DROP SCHEMA eod CASCADE;
