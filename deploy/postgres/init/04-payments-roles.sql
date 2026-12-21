-- Cluster-level setup for the payments database, run once by a superuser.
-- Same split as the ledger (02-ledger-roles.sql, migrations/README.md): the
-- roles belong to the cluster and are created here; schema, tables, grants
-- and CONNECT are the goose migrations in migrations/payments/.
--
-- Compose runs this file on the first start (after 01-databases.sql); the
-- payments integration tests run it the same way. Safe to run again.
--
--   mizan_payments_owner    owns the payments database and every object in
--                            it; NOLOGIN
--   mizan_payments_app      the running payments service; NOLOGIN group
--   mizan_payments_reader   read-only reporting, without PII columns; NOLOGIN group
--   mizan_payments_auditor  read-only, runs verify_audit(); NOLOGIN group
--   mizan_payments_publisher  the outbox publisher: reads the outbox and marks
--                            rows published, nothing else (migration 00006);
--                            NOLOGIN group
--   mizan_payments_migrate  the login goose uses. It inherits nothing: every
--                            session starts as mizan_payments_owner (ALTER
--                            ROLE ... SET role).
--   mizan_payments_app_login  the login the payments service connects with
--                            locally (compose): a plain member of
--                            mizan_payments_app, owning nothing, with no SET
--                            ROLE to the owner. Other environments create
--                            their own login as a member of the same group.
--   mizan_payments_publisher_login  the payments outbox publisher's login
--                            (compose): a member of mizan_payments_publisher only.
--
-- Passwords are never set here; they come from .secrets/ for the local stack.

DO $$
DECLARE r text;
BEGIN
  FOREACH r IN ARRAY ARRAY['mizan_payments_owner', 'mizan_payments_app',
                           'mizan_payments_reader', 'mizan_payments_auditor',
                           'mizan_payments_publisher'] LOOP
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = r) THEN
      EXECUTE format('CREATE ROLE %I NOLOGIN', r);
    END IF;
  END LOOP;
  IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'mizan_payments_migrate') THEN
    CREATE ROLE mizan_payments_migrate LOGIN NOINHERIT;
  END IF;
  IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'mizan_payments_app_login') THEN
    CREATE ROLE mizan_payments_app_login LOGIN INHERIT NOSUPERUSER NOCREATEDB NOCREATEROLE;
  END IF;
  IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'mizan_payments_publisher_login') THEN
    CREATE ROLE mizan_payments_publisher_login LOGIN INHERIT NOSUPERUSER NOCREATEDB NOCREATEROLE;
  END IF;
END $$;

GRANT mizan_payments_app TO mizan_payments_app_login WITH INHERIT TRUE, SET FALSE;
GRANT mizan_payments_publisher TO mizan_payments_publisher_login WITH INHERIT TRUE, SET FALSE;

GRANT mizan_payments_owner TO mizan_payments_migrate WITH INHERIT FALSE, SET TRUE;
ALTER ROLE mizan_payments_migrate SET role = 'mizan_payments_owner';

-- The owner creates schema "payments" and goose's version table (in public,
-- which belongs to the database owner since PostgreSQL 15).
ALTER DATABASE payments OWNER TO mizan_payments_owner;
-- CONNECT is checked at login, before the session becomes the owner.
GRANT CONNECT ON DATABASE payments TO mizan_payments_migrate;
GRANT CONNECT ON DATABASE payments TO mizan_payments_app_login;
GRANT CONNECT ON DATABASE payments TO mizan_payments_publisher_login;
