-- Cluster-level setup for the end-of-day orchestrator's run log, run once by
-- a superuser. Same split as the other services (migrations/README.md): the
-- database and roles belong to the cluster and are created here; schema,
-- tables, grants and CONNECT are the goose migrations in migrations/eod/.
--
-- The run log gets its own database (one per service, ADR-007) rather than a
-- table in another service's: the orchestrator is its own service with its
-- own identity ("eod"). 01-databases.sql lists the original five; this file
-- adds "eod" itself so that file stays unchanged. Safe to run again: psql's
-- \gexec creates the database only if it is missing.
--
--   mizan_eod_owner      owns the eod database and every object in it; NOLOGIN
--   mizan_eod_app        the orchestrator and its operator commands; NOLOGIN group
--   mizan_eod_auditor    read-only, runs verify_audit(); NOLOGIN group
--   mizan_eod_migrate    the login goose uses. It inherits nothing: every
--                        session starts as mizan_eod_owner (ALTER ROLE ... SET role).
--   mizan_eod_app_login  the login cmd/eod connects with locally (compose): a
--                        plain member of mizan_eod_app, owning nothing.
--
-- Reading the ledger's business days and accounts is not granted here: until
-- the ledger has the RPCs (docs/design/end-of-day.md), the orchestrator reads
-- them as a login that is a member of mizan_ledger_reader, created per
-- environment like any other ledger login.
--
-- Passwords are never set here; they come from .secrets/ for the local stack.

SELECT 'CREATE DATABASE eod'
WHERE NOT EXISTS (SELECT 1 FROM pg_database WHERE datname = 'eod') \gexec
REVOKE CONNECT ON DATABASE eod FROM PUBLIC;

DO $$
DECLARE r text;
BEGIN
  FOREACH r IN ARRAY ARRAY['mizan_eod_owner', 'mizan_eod_app', 'mizan_eod_auditor'] LOOP
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = r) THEN
      EXECUTE format('CREATE ROLE %I NOLOGIN', r);
    END IF;
  END LOOP;
  IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'mizan_eod_migrate') THEN
    CREATE ROLE mizan_eod_migrate LOGIN NOINHERIT;
  END IF;
  IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'mizan_eod_app_login') THEN
    CREATE ROLE mizan_eod_app_login LOGIN INHERIT NOSUPERUSER NOCREATEDB NOCREATEROLE;
  END IF;
END $$;

GRANT mizan_eod_app TO mizan_eod_app_login WITH INHERIT TRUE, SET FALSE;

GRANT mizan_eod_owner TO mizan_eod_migrate WITH INHERIT FALSE, SET TRUE;
ALTER ROLE mizan_eod_migrate SET role = 'mizan_eod_owner';

ALTER DATABASE eod OWNER TO mizan_eod_owner;
-- CONNECT is checked at login, before the session becomes the owner.
GRANT CONNECT ON DATABASE eod TO mizan_eod_migrate;
GRANT CONNECT ON DATABASE eod TO mizan_eod_app_login;
