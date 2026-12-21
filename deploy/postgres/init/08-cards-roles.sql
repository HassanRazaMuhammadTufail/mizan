-- Cluster-level setup for the cards database, run once by a superuser.
-- Same split as the ledger and payments (migrations/README.md): the roles
-- belong to the cluster and are created here; schema, tables, grants and
-- CONNECT are the goose migrations in migrations/cards/.
--
-- Compose runs this file on the first start (after 01-databases.sql); the
-- cards integration tests run it the same way. Safe to run again. It is run
-- by psql (the image's init runner, and the tests), and uses psql's \gexec
-- to create the database only if 01-databases.sql has not.
--
--   mizan_cards_owner        owns the cards database and every object in it; NOLOGIN
--   mizan_cards_app          the running cards service's own tables; NOLOGIN group
--   mizan_cards_tokenizer    the card vault's tokenising side (Lookup at the
--                            network edge, Tokenize at issuance); NOLOGIN group.
--                            Can insert envelopes, never read one.
--   mizan_cards_detokenizer  the card vault's detokenising side (operator
--                            rewrap/reindex job); NOLOGIN group. The cards
--                            service is never given it.
--   mizan_cards_publisher    the outbox publisher: reads the outbox and marks
--                            rows published, nothing else (migration 00002)
--   mizan_cards_auditor      read-only: the outbox and its sequences
--   mizan_cards_migrate      the login goose uses. It inherits nothing: every
--                            session starts as mizan_cards_owner.
--   mizan_cards_app_login    the login the cards service connects with locally
--                            (compose): a plain member of mizan_cards_app and
--                            mizan_cards_tokenizer, owning nothing, with no SET
--                            ROLE to the owner.
--   mizan_cards_detokenizer_login  the login of the operator's rewrap/reindex
--                            job: a member of mizan_cards_detokenizer only.
--   mizan_cards_publisher_login  the cards outbox publisher's login (compose):
--                            a member of mizan_cards_publisher only.
--
-- Passwords are never set here; they come from .secrets/ for the local stack.

SELECT 'CREATE DATABASE cards'
WHERE NOT EXISTS (SELECT 1 FROM pg_database WHERE datname = 'cards')\gexec
REVOKE CONNECT ON DATABASE cards FROM PUBLIC;

DO $$
DECLARE r text;
BEGIN
  FOREACH r IN ARRAY ARRAY['mizan_cards_owner', 'mizan_cards_app',
                           'mizan_cards_tokenizer', 'mizan_cards_detokenizer',
                           'mizan_cards_publisher', 'mizan_cards_auditor'] LOOP
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = r) THEN
      EXECUTE format('CREATE ROLE %I NOLOGIN', r);
    END IF;
  END LOOP;
  IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'mizan_cards_migrate') THEN
    CREATE ROLE mizan_cards_migrate LOGIN NOINHERIT;
  END IF;
  FOREACH r IN ARRAY ARRAY['mizan_cards_app_login', 'mizan_cards_detokenizer_login',
                           'mizan_cards_publisher_login'] LOOP
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = r) THEN
      EXECUTE format('CREATE ROLE %I LOGIN INHERIT NOSUPERUSER NOCREATEDB NOCREATEROLE', r);
    END IF;
  END LOOP;
END $$;

GRANT mizan_cards_app TO mizan_cards_app_login WITH INHERIT TRUE, SET FALSE;
GRANT mizan_cards_tokenizer TO mizan_cards_app_login WITH INHERIT TRUE, SET FALSE;
GRANT mizan_cards_detokenizer TO mizan_cards_detokenizer_login WITH INHERIT TRUE, SET FALSE;
GRANT mizan_cards_publisher TO mizan_cards_publisher_login WITH INHERIT TRUE, SET FALSE;

GRANT mizan_cards_owner TO mizan_cards_migrate WITH INHERIT FALSE, SET TRUE;
ALTER ROLE mizan_cards_migrate SET role = 'mizan_cards_owner';

-- The owner creates schema "cards" and goose's version table (in public,
-- which belongs to the database owner since PostgreSQL 15).
ALTER DATABASE cards OWNER TO mizan_cards_owner;
-- CONNECT is checked at login, before the session becomes the owner.
GRANT CONNECT ON DATABASE cards TO mizan_cards_migrate;
GRANT CONNECT ON DATABASE cards TO mizan_cards_app_login;
GRANT CONNECT ON DATABASE cards TO mizan_cards_detokenizer_login;
GRANT CONNECT ON DATABASE cards TO mizan_cards_publisher_login;
