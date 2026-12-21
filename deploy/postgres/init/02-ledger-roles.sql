-- Cluster-level setup for the ledger database, run once by a superuser.
-- Roles belong to the whole Postgres cluster, not to one database, and a
-- migration runs inside one database as the owner role, so the roles are
-- created here and everything else is a goose migration in migrations/ledger/.
--
-- Compose runs this file on the first start (after 01-databases.sql); the
-- schema tests run it the same way. Safe to run again.
--
--   mizan_ledger_owner    owns the ledger database and every ledger object; NOLOGIN
--   mizan_ledger_app      the running ledger service; NOLOGIN group
--   mizan_ledger_reader   read-only reporting; NOLOGIN group
--   mizan_ledger_auditor  read-only, runs verify_ledger(); NOLOGIN group
--   mizan_ledger_publisher the outbox publisher: reads the outbox and marks
--                         rows published, nothing else (migration 00006); NOLOGIN group
--   mizan_ledger_migrate  the login goose uses. It inherits nothing: every
--                         session starts as mizan_ledger_owner (ALTER ROLE ...
--                         SET role), so whatever it creates is owned by the owner.
--
--   mizan_ledger_app_login  the login the ledger service connects with locally
--                         (compose). A plain member of mizan_ledger_app and of
--                         nothing else: it inherits that group's privileges and
--                         owns nothing, has no SET ROLE to the owner, and is
--                         not a superuser, so it can use the ledger's functions
--                         but cannot create or alter tables. Other environments
--                         create their own login as a member of the same group.
--
--   mizan_ledger_publisher_login  the ledger outbox publisher's login (compose):
--                         a member of mizan_ledger_publisher only.
--
-- Service and person logins are created per environment as members of
-- exactly one group role. Passwords are never set here: `make migrate` sets
-- mizan_ledger_migrate's and mizan_ledger_app_login's from .secrets/ for the
-- local stack (`make ledger-login`).

DO $$
DECLARE r text;
BEGIN
  FOREACH r IN ARRAY ARRAY['mizan_ledger_owner', 'mizan_ledger_app',
                           'mizan_ledger_reader', 'mizan_ledger_auditor',
                           'mizan_ledger_publisher'] LOOP
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = r) THEN
      EXECUTE format('CREATE ROLE %I NOLOGIN', r);
    END IF;
  END LOOP;
  IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'mizan_ledger_migrate') THEN
    CREATE ROLE mizan_ledger_migrate LOGIN NOINHERIT;
  END IF;
  IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'mizan_ledger_app_login') THEN
    CREATE ROLE mizan_ledger_app_login LOGIN INHERIT NOSUPERUSER NOCREATEDB NOCREATEROLE;
  END IF;
  IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'mizan_ledger_publisher_login') THEN
    CREATE ROLE mizan_ledger_publisher_login LOGIN INHERIT NOSUPERUSER NOCREATEDB NOCREATEROLE;
  END IF;
END $$;

GRANT mizan_ledger_app TO mizan_ledger_app_login WITH INHERIT TRUE, SET FALSE;
GRANT mizan_ledger_publisher TO mizan_ledger_publisher_login WITH INHERIT TRUE, SET FALSE;

GRANT mizan_ledger_owner TO mizan_ledger_migrate WITH INHERIT FALSE, SET TRUE;
ALTER ROLE mizan_ledger_migrate SET role = 'mizan_ledger_owner';

-- The owner creates schema "ledger" and goose's version table (in public,
-- which belongs to the database owner since PostgreSQL 15).
ALTER DATABASE ledger OWNER TO mizan_ledger_owner;
-- CONNECT is checked at login, before the session becomes the owner.
GRANT CONNECT ON DATABASE ledger TO mizan_ledger_migrate;

-- The app login connects to the ledger database (its schema grants come from
-- the migrations, through mizan_ledger_app).
GRANT CONNECT ON DATABASE ledger TO mizan_ledger_app_login;
GRANT CONNECT ON DATABASE ledger TO mizan_ledger_publisher_login;
