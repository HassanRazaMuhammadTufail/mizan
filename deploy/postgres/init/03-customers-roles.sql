-- Cluster-level setup for the customers database, run once by a superuser.
-- Same split as the ledger (02-ledger-roles.sql, migrations/README.md): the
-- roles belong to the cluster and are created here; schema, tables, grants
-- and CONNECT are the goose migrations in migrations/customers/.
--
-- Compose runs this file on the first start (after 01-databases.sql); the
-- customers integration tests run it the same way. Safe to run again.
--
--   mizan_customers_owner    owns the customers database and every object in
--                            it; NOLOGIN
--   mizan_customers_app      the running customers service; NOLOGIN group
--   mizan_customers_reader   read-only reporting, without PII columns; NOLOGIN group
--   mizan_customers_auditor  read-only, runs verify_audit(); NOLOGIN group
--   mizan_customers_publisher  the outbox publisher: reads the outbox and marks
--                            rows published, nothing else (migration 00006);
--                            NOLOGIN group
--   mizan_customers_migrate  the login goose uses. It inherits nothing: every
--                            session starts as mizan_customers_owner (ALTER
--                            ROLE ... SET role).
--   mizan_customers_app_login  the login the customers service connects with
--                            locally (compose): a plain member of
--                            mizan_customers_app, owning nothing, with no SET
--                            ROLE to the owner. Other environments create
--                            their own login as a member of the same group.
--   mizan_customers_publisher_login  the customers outbox publisher's login
--                            (compose): a member of mizan_customers_publisher only.
--
-- Passwords are never set here; they come from .secrets/ for the local stack.

DO $$
DECLARE r text;
BEGIN
  FOREACH r IN ARRAY ARRAY['mizan_customers_owner', 'mizan_customers_app',
                           'mizan_customers_reader', 'mizan_customers_auditor',
                           'mizan_customers_publisher'] LOOP
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = r) THEN
      EXECUTE format('CREATE ROLE %I NOLOGIN', r);
    END IF;
  END LOOP;
  IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'mizan_customers_migrate') THEN
    CREATE ROLE mizan_customers_migrate LOGIN NOINHERIT;
  END IF;
  IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'mizan_customers_app_login') THEN
    CREATE ROLE mizan_customers_app_login LOGIN INHERIT NOSUPERUSER NOCREATEDB NOCREATEROLE;
  END IF;
  IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'mizan_customers_publisher_login') THEN
    CREATE ROLE mizan_customers_publisher_login LOGIN INHERIT NOSUPERUSER NOCREATEDB NOCREATEROLE;
  END IF;
END $$;

GRANT mizan_customers_app TO mizan_customers_app_login WITH INHERIT TRUE, SET FALSE;
GRANT mizan_customers_publisher TO mizan_customers_publisher_login WITH INHERIT TRUE, SET FALSE;

GRANT mizan_customers_owner TO mizan_customers_migrate WITH INHERIT FALSE, SET TRUE;
ALTER ROLE mizan_customers_migrate SET role = 'mizan_customers_owner';

-- The owner creates schema "customers" and goose's version table (in public,
-- which belongs to the database owner since PostgreSQL 15).
ALTER DATABASE customers OWNER TO mizan_customers_owner;
-- CONNECT is checked at login, before the session becomes the owner.
GRANT CONNECT ON DATABASE customers TO mizan_customers_migrate;
GRANT CONNECT ON DATABASE customers TO mizan_customers_app_login;
GRANT CONNECT ON DATABASE customers TO mizan_customers_publisher_login;
