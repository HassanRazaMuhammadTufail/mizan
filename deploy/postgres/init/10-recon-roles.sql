-- Cluster-level setup for reconciliation (P3.9), run once by a superuser.
-- Same split as the other services (migrations/README.md): the database and
-- roles belong to the cluster and are created here; schema, tables, grants
-- and CONNECT are the goose migrations in migrations/recon/.
--
-- Reconciliation keeps its own state (reports and breaks with their staff
-- status) in its own database, one per service (ADR-007). 01-databases.sql
-- lists the original five; this file adds "recon" itself so that file stays
-- unchanged. Safe to run again: psql's \gexec creates the database only if
-- it is missing.
--
--   mizan_recon_owner      owns the recon database and every object in it; NOLOGIN
--   mizan_recon_app        the reconciler and its staff commands; NOLOGIN group
--   mizan_recon_auditor    read-only, runs verify_audit(); NOLOGIN group
--   mizan_recon_migrate    the login goose uses. It inherits nothing: every
--                          session starts as mizan_recon_owner.
--   mizan_recon_app_login  the login cmd/recon connects with locally: a plain
--                          member of mizan_recon_app, owning nothing.
--
-- Reading payments is not granted here: reconciliation reads the payments
-- database as a login that is a member of mizan_payments_reader (masked
-- columns only), created per environment like any other payments login.
--
-- Passwords are never set here.

SELECT 'CREATE DATABASE recon'
WHERE NOT EXISTS (SELECT 1 FROM pg_database WHERE datname = 'recon') \gexec
REVOKE CONNECT ON DATABASE recon FROM PUBLIC;

DO $$
DECLARE r text;
BEGIN
  FOREACH r IN ARRAY ARRAY['mizan_recon_owner', 'mizan_recon_app', 'mizan_recon_auditor'] LOOP
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = r) THEN
      EXECUTE format('CREATE ROLE %I NOLOGIN', r);
    END IF;
  END LOOP;
  IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'mizan_recon_migrate') THEN
    CREATE ROLE mizan_recon_migrate LOGIN NOINHERIT;
  END IF;
  IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'mizan_recon_app_login') THEN
    CREATE ROLE mizan_recon_app_login LOGIN INHERIT NOSUPERUSER NOCREATEDB NOCREATEROLE;
  END IF;
END $$;

GRANT mizan_recon_app TO mizan_recon_app_login WITH INHERIT TRUE, SET FALSE;

GRANT mizan_recon_owner TO mizan_recon_migrate WITH INHERIT FALSE, SET TRUE;
ALTER ROLE mizan_recon_migrate SET role = 'mizan_recon_owner';

ALTER DATABASE recon OWNER TO mizan_recon_owner;
-- CONNECT is checked at login, before the session becomes the owner.
GRANT CONNECT ON DATABASE recon TO mizan_recon_migrate;
GRANT CONNECT ON DATABASE recon TO mizan_recon_app_login;
