-- Cluster-level setup for the aml database, run once by a superuser.
-- Same split as the ledger (02-ledger-roles.sql, migrations/README.md): the
-- roles belong to the cluster and are created here; schema, tables, grants
-- and CONNECT are the goose migrations in migrations/aml/.
--
-- Compose runs this file on the first start (after 01-databases.sql); the
-- aml integration tests run it the same way. Safe to run again.
--
--   mizan_aml_owner      owns the aml database and every object in it; NOLOGIN
--   mizan_aml_app        the running AML service (consumer, rules engine,
--                        staff API); NOLOGIN group
--   mizan_aml_reader     read-only reporting; NOLOGIN group
--   mizan_aml_auditor    read-only, runs verify_audit(); NOLOGIN group
--   mizan_aml_triage     the AML triage worker (cmd/amltriage), least
--                        privilege: reads alerts and their evidence, inserts
--                        drafts, keeps the daily budget; NOLOGIN group
--                        (grants: migrations/aml/00004_triage_role.sql)
--   mizan_aml_migrate    the login goose uses. It inherits nothing: every
--                        session starts as mizan_aml_owner (ALTER ROLE ...
--                        SET role).
--   mizan_aml_app_login  the login the AML service connects with locally
--                        (compose): a plain member of mizan_aml_app, owning
--                        nothing, with no SET ROLE to the owner. Other
--                        environments create their own login as a member of
--                        the same group.
--   mizan_aml_triage_login  the login cmd/amltriage connects with locally
--                        (compose): a plain member of mizan_aml_triage. It is
--                        not a member of mizan_aml_app.
--
-- Passwords are never set here; they come from .secrets/ for the local stack.

DO $$
DECLARE r text;
BEGIN
  FOREACH r IN ARRAY ARRAY['mizan_aml_owner', 'mizan_aml_app',
                           'mizan_aml_reader', 'mizan_aml_auditor', 'mizan_aml_triage'] LOOP
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = r) THEN
      EXECUTE format('CREATE ROLE %I NOLOGIN', r);
    END IF;
  END LOOP;
  IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'mizan_aml_migrate') THEN
    CREATE ROLE mizan_aml_migrate LOGIN NOINHERIT;
  END IF;
  IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'mizan_aml_app_login') THEN
    CREATE ROLE mizan_aml_app_login LOGIN INHERIT NOSUPERUSER NOCREATEDB NOCREATEROLE;
  END IF;
  IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'mizan_aml_triage_login') THEN
    CREATE ROLE mizan_aml_triage_login LOGIN INHERIT NOSUPERUSER NOCREATEDB NOCREATEROLE;
  END IF;
END $$;

GRANT mizan_aml_app TO mizan_aml_app_login WITH INHERIT TRUE, SET FALSE;
GRANT mizan_aml_triage TO mizan_aml_triage_login WITH INHERIT TRUE, SET FALSE;

GRANT mizan_aml_owner TO mizan_aml_migrate WITH INHERIT FALSE, SET TRUE;
ALTER ROLE mizan_aml_migrate SET role = 'mizan_aml_owner';

-- The owner creates schema "aml" and goose's version table (in public,
-- which belongs to the database owner since PostgreSQL 15).
ALTER DATABASE aml OWNER TO mizan_aml_owner;
-- CONNECT is checked at login, before the session becomes the owner.
GRANT CONNECT ON DATABASE aml TO mizan_aml_migrate;
GRANT CONNECT ON DATABASE aml TO mizan_aml_app_login;
GRANT CONNECT ON DATABASE aml TO mizan_aml_triage_login;
