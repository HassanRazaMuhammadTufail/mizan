-- Mizan cards schema, the first cards migration (task P7.4). Explained in
-- docs/design/card-processing.md (authorisations as ledger holds, captures,
-- reversals, refunds, chargebacks, duplicate handling) and
-- docs/design/card-tokens.md (the token vault table).
-- Target: PostgreSQL 17.
--
-- Applied by goose AS mizan_cards_owner, never as a superuser. The roles are
-- cluster-wide, so deploy/postgres/init/08-cards-roles.sql creates them once,
-- as a superuser, and makes mizan_cards_owner the owner of the cards
-- database. migrations/README.md explains the split.
--
-- Roles (NOLOGIN groups; logins are members):
--   owner        owns every object; migrations run as it
--   app          the running cards service: its own tables, card_tokens
--                masked columns only
--   tokenizer    the card vault's tokenising side (card_tokens grants in the
--                rendered fragment below)
--   detokenizer  the card vault's detokenising side
--
-- No card number is stored anywhere in this schema except inside
-- card_tokens.pan_envelope, encrypted. Message rows keep the STAN, RRN,
-- times, amounts and the answer frame Mizan sent; answers never carry
-- field 2.
--
-- goose runs the whole Up section in one transaction.

-- +goose Up
-- Refuse to run as anyone but the owner: objects created by a superuser or a
-- login role would be owned by the wrong role and escape the grants below.
-- +goose StatementBegin
DO $$
BEGIN
  IF current_user <> 'mizan_cards_owner' THEN
    RAISE EXCEPTION 'cards migrations must run as mizan_cards_owner, not %', current_user;
  END IF;
END $$;
-- +goose StatementEnd

CREATE SCHEMA cards AUTHORIZATION mizan_cards_owner;
REVOKE ALL ON SCHEMA cards FROM PUBLIC;
SET LOCAL search_path = pg_catalog, cards;

-- BEGIN tokens.SQL("cards")
-- Rendered from internal/cards/tokens as of commit 032f961 (P7.3, #117) and
-- pasted verbatim. TestMigrationTokensBlockIsCurrent fails if it differs from
-- tokens.SQL("cards"); a change to the tokens package needs a new migration.
-- Card token vault table for schema cards, rendered by tokens.SQL
-- (internal/cards/tokens). The cards migration (P7.4) pastes or renders this
-- fragment; docs/design/card-tokens.md explains it.
--
-- Expects the schema to exist, owned by the role running this migration, and
-- the roles mizan_cards_app, mizan_cards_tokenizer and
-- mizan_cards_detokenizer to exist.
--
-- One row per card number. The number itself is only in pan_envelope,
-- encrypted under a per-row data key wrapped by OpenBao transit key
-- cards-pan and bound to the token (AAD). index_mac is HMAC-SHA256 of the
-- number under transit key cards-index, so the same number finds the same
-- row without decrypting anything.

CREATE TABLE cards.card_tokens (
  token             text        PRIMARY KEY CHECK (token ~ '^ctk_[0-9a-f]{32}$'),
  index_key_version integer     NOT NULL CHECK (index_key_version > 0),
  index_mac         bytea       NOT NULL CHECK (octet_length(index_mac) = 32),
  pan_envelope      bytea       NOT NULL CHECK (octet_length(pan_envelope) BETWEEN 32 AND 2048),
  kek_version       integer     NOT NULL CHECK (kek_version > 0),
  -- Truncated forms for display: the first six and last four digits only.
  pan_first6        text        NOT NULL CHECK (pan_first6 ~ '^[0-9]{6}$'),
  pan_last4         text        NOT NULL CHECK (pan_last4 ~ '^[0-9]{4}$'),
  pan_length        smallint    NOT NULL CHECK (pan_length BETWEEN 12 AND 19),
  created_at        timestamptz NOT NULL DEFAULT now(),
  updated_at        timestamptz NOT NULL DEFAULT now(),
  -- One number, one row, per index key version. Refuses a duplicate even
  -- when two tokenisations of the same number race.
  CONSTRAINT card_tokens_index_unique UNIQUE (index_key_version, index_mac)
);

-- Rewrap and reindex jobs walk the oldest key versions first.
CREATE INDEX card_tokens_kek_version ON cards.card_tokens (kek_version);
CREATE INDEX card_tokens_index_version ON cards.card_tokens (index_key_version);

-- Grants: column level, nothing by default, no DELETE for anyone but the
-- owner.
--   app          the rest of the cards service: masked forms only
--   tokenizer    the network edge: look up by blind index and insert; it can
--                write an envelope but never read one back
--   detokenizer  reads envelopes (detokenise), and updates them for rewrap
--                and the index for reindex
REVOKE ALL ON cards.card_tokens FROM PUBLIC;
GRANT USAGE ON SCHEMA cards TO mizan_cards_app, mizan_cards_tokenizer,
  mizan_cards_detokenizer;
GRANT SELECT (token, pan_first6, pan_last4, pan_length, created_at)
  ON cards.card_tokens TO mizan_cards_app;
GRANT SELECT (token, index_key_version, index_mac, pan_first6, pan_last4, pan_length, created_at)
  ON cards.card_tokens TO mizan_cards_tokenizer;
GRANT INSERT (token, index_key_version, index_mac, pan_envelope, kek_version, pan_first6, pan_last4,
  pan_length) ON cards.card_tokens TO mizan_cards_tokenizer;
GRANT SELECT ON cards.card_tokens TO mizan_cards_detokenizer;
GRANT UPDATE (pan_envelope, kek_version, index_key_version, index_mac, updated_at)
  ON cards.card_tokens TO mizan_cards_detokenizer;
-- END tokens.SQL("cards")

-- ---------------------------------------------------------------------------
-- Cards: which customer and ledger account a card (token) belongs to. The
-- expiry is kept here, next to the token and never next to the number,
-- because the network edge holds only the tokenizer, which cannot open an
-- envelope, and must still check field 14.
-- ---------------------------------------------------------------------------
CREATE TABLE cards.cards (
  token        text        PRIMARY KEY REFERENCES cards.card_tokens (token),
  customer_id  uuid        NOT NULL,
  account_id   uuid        NOT NULL,     -- ledger account; no cross-database FK
  currency     char(3)     NOT NULL CHECK (currency ~ '^[A-Z]{3}$'),
  expiry       char(4)     NOT NULL CHECK (expiry ~ '^[0-9]{2}(0[1-9]|1[0-2])$'),
  status       text        NOT NULL DEFAULT 'active' CHECK (status IN ('active', 'blocked', 'closed')),
  created_at   timestamptz NOT NULL DEFAULT now(),
  updated_at   timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX cards_customer ON cards.cards (customer_id);

-- ---------------------------------------------------------------------------
-- Authorisations: one per 0100 (or per 0120 for a 0100 Mizan never saw),
-- found by the network's key for the 0100 (acquirer, STAN, transmission
-- time: what field 90 of every later message carries) and, for a
-- chargeback, by STAN and RRN. hold_id is the ledger hold currently backing
-- what is still authorised and not captured or released (hold_open_minor);
-- a partial capture or reversal settles or voids it and opens a new hold for
-- the rest, because a ledger hold resolves once.
-- ---------------------------------------------------------------------------
CREATE TABLE cards.authorisations (
  id                 uuid        PRIMARY KEY,
  token              text        NOT NULL REFERENCES cards.cards (token),
  account_id         uuid        NOT NULL,
  acquirer_id        text        NOT NULL CHECK (acquirer_id ~ '^[0-9]{1,11}$'),
  stan               char(6)     NOT NULL CHECK (stan ~ '^[0-9]{6}$'),
  transmission_time  char(10)    NOT NULL CHECK (transmission_time ~ '^[0-9]{10}$'),
  rrn                char(12)    NOT NULL,
  merchant_id        text        NOT NULL CHECK (length(merchant_id) <= 15),
  amount_minor       bigint      NOT NULL CHECK (amount_minor > 0),
  currency           char(3)     NOT NULL CHECK (currency ~ '^[A-Z]{3}$'),
  state              text        NOT NULL CHECK (state IN ('approved', 'declined')),
  response_code      char(2)     NOT NULL,
  auth_code          text        CHECK (auth_code ~ '^[A-Z0-9]{6}$'),
  stand_in           boolean     NOT NULL DEFAULT false,
  hold_id            uuid,
  hold_open_minor    bigint      NOT NULL DEFAULT 0 CHECK (hold_open_minor >= 0),
  expires_at         timestamptz NOT NULL,
  captured_minor     bigint      NOT NULL DEFAULT 0 CHECK (captured_minor >= 0),
  reversed_minor     bigint      NOT NULL DEFAULT 0 CHECK (reversed_minor >= 0),
  refunded_minor     bigint      NOT NULL DEFAULT 0 CHECK (refunded_minor >= 0),
  charged_back_minor bigint      NOT NULL DEFAULT 0 CHECK (charged_back_minor >= 0),
  -- Exceptions for operations: stand-in over the issuer's decision, capture
  -- without a hold, capture Mizan could not recover from the customer, ...
  flags              text[]      NOT NULL DEFAULT '{}',
  created_at         timestamptz NOT NULL DEFAULT now(),
  updated_at         timestamptz NOT NULL DEFAULT now(),
  CONSTRAINT authorisations_network_key UNIQUE (acquirer_id, stan, transmission_time),
  CONSTRAINT authorisations_hold CHECK ((hold_id IS NULL) = (hold_open_minor = 0)),
  CONSTRAINT authorisations_refund_within_capture CHECK (refunded_minor <= captured_minor)
);
CREATE INDEX authorisations_stan_rrn ON cards.authorisations (stan, rrn);
CREATE INDEX authorisations_token ON cards.authorisations (token);

-- ---------------------------------------------------------------------------
-- Messages: every ISO 8583 frame Mizan received, deduplicated by MTI, STAN,
-- RRN, transmission time and acquirer (the network's identity of a frame; MTI
-- because a 0120 repeats its 0100's STAN, RRN and time). A row is written
-- (committed) before any ledger call, with the planned ledger steps and
-- their idempotency keys; each step's outcome is committed before the next
-- is sent. A repeated frame finds its row: if done, it gets the stored
-- answer byte for byte; if a crash left it pending, the remaining steps are
-- resent under the same keys, which the ledger answers as replays.
--   pending        steps not all decided yet
--   awaiting_auth  a capture whose authorisation has not arrived (yet)
--   done           decided; response holds the answer frame, if any
-- ---------------------------------------------------------------------------
CREATE TABLE cards.messages (
  id                 uuid        PRIMARY KEY,
  mti                char(4)     NOT NULL CHECK (mti IN ('0100', '0120', '0200', '0220', '0400')),
  acquirer_id        text        NOT NULL CHECK (acquirer_id ~ '^[0-9]{1,11}$'),
  stan               char(6)     NOT NULL CHECK (stan ~ '^[0-9]{6}$'),
  rrn                char(12)    NOT NULL,
  transmission_time  char(10)    NOT NULL CHECK (transmission_time ~ '^[0-9]{10}$'),
  -- The authorisation this message is about, as the network names it: the
  -- 0100's acquirer, STAN and time (from field 90, or the message itself).
  auth_key           text        NOT NULL CHECK (length(auth_key) <= 40),
  auth_id            uuid        REFERENCES cards.authorisations (id),
  processing_code    char(6)     NOT NULL,
  terminal_id        text        NOT NULL CHECK (length(terminal_id) <= 8),
  amount_minor       bigint      NOT NULL CHECK (amount_minor >= 0),
  currency           char(3)     NOT NULL CHECK (currency ~ '^[0-9]{3}$'),   -- field 49, numeric
  -- What the message counts for on its authorisation once done (amount
  -- captured, released, refunded).
  effect_minor       bigint      NOT NULL DEFAULT 0 CHECK (effect_minor >= 0),
  state              text        NOT NULL CHECK (state IN ('pending', 'awaiting_auth', 'done')),
  steps              jsonb       NOT NULL DEFAULT '[]' CHECK (jsonb_typeof(steps) = 'array'),
  response_code      char(2),
  response           bytea       CHECK (octet_length(response) <= 1024),
  outcome            text        CHECK (length(outcome) <= 200),
  received_at        timestamptz NOT NULL DEFAULT now(),
  done_at            timestamptz,
  CONSTRAINT messages_dedupe UNIQUE (mti, stan, rrn, transmission_time, acquirer_id),
  CONSTRAINT messages_done CHECK ((state = 'done') = (done_at IS NOT NULL))
);
CREATE INDEX messages_auth_key ON cards.messages (auth_key) WHERE state <> 'done';
CREATE INDEX messages_pending ON cards.messages (received_at) WHERE state = 'pending';

-- ---------------------------------------------------------------------------
-- Disputes: one per chargeback notice (chargeback_id is the network's id,
-- so a repeated notice finds its row). The provisional credit is limited to
-- what was captured and neither refunded nor already credited by an earlier
-- dispute, so a chargeback for refunded money credits nothing.
-- ---------------------------------------------------------------------------
CREATE TABLE cards.disputes (
  id              uuid        PRIMARY KEY,
  chargeback_id   text        NOT NULL UNIQUE CHECK (chargeback_id ~ '^[A-Za-z0-9_-]{1,64}$'),
  request_hash    bytea       NOT NULL CHECK (octet_length(request_hash) = 32),
  auth_id         uuid        NOT NULL REFERENCES cards.authorisations (id),
  reason          text        NOT NULL CHECK (length(reason) <= 40),
  amount_minor    bigint      NOT NULL CHECK (amount_minor > 0),
  currency        char(3)     NOT NULL,
  credited_minor  bigint      NOT NULL DEFAULT 0 CHECK (credited_minor >= 0 AND credited_minor <= amount_minor),
  state           text        NOT NULL CHECK (state IN ('pending', 'credited', 'partly_credited', 'not_credited')),
  steps           jsonb       NOT NULL DEFAULT '[]' CHECK (jsonb_typeof(steps) = 'array'),
  received_at     timestamptz NOT NULL DEFAULT now(),
  done_at         timestamptz,
  CONSTRAINT disputes_done CHECK ((state = 'pending') = (done_at IS NULL))
);
CREATE INDEX disputes_auth ON cards.disputes (auth_id);

-- ---------------------------------------------------------------------------
-- Grants. Nothing by default; nobody but the owner deletes.
-- ---------------------------------------------------------------------------
REVOKE ALL ON cards.cards, cards.authorisations, cards.messages, cards.disputes FROM PUBLIC;
GRANT SELECT, INSERT ON cards.cards TO mizan_cards_app;
GRANT UPDATE (status, updated_at) ON cards.cards TO mizan_cards_app;
GRANT SELECT, INSERT ON cards.authorisations TO mizan_cards_app;
GRANT UPDATE (state, response_code, auth_code, stand_in, hold_id, hold_open_minor, captured_minor,
  reversed_minor, refunded_minor, charged_back_minor, flags, updated_at)
  ON cards.authorisations TO mizan_cards_app;
GRANT SELECT, INSERT ON cards.messages TO mizan_cards_app;
GRANT UPDATE (auth_id, effect_minor, state, steps, response_code, response, outcome, done_at)
  ON cards.messages TO mizan_cards_app;
GRANT SELECT, INSERT ON cards.disputes TO mizan_cards_app;
GRANT UPDATE (credited_minor, state, steps, done_at) ON cards.disputes TO mizan_cards_app;

-- CONNECT for the group roles; the database name differs per environment.
-- +goose StatementBegin
DO $$
BEGIN
  EXECUTE format('GRANT CONNECT ON DATABASE %I TO mizan_cards_app, mizan_cards_tokenizer, mizan_cards_detokenizer',
                 current_database());
END $$;
-- +goose StatementEnd

-- goose records the version in public.goose_db_version in this transaction.
RESET search_path;

-- +goose Down
-- Drops every cards object and the data in it. Only the owner can, and
-- production never runs a Down.
-- +goose StatementBegin
DO $$
BEGIN
  EXECUTE format('REVOKE CONNECT ON DATABASE %I FROM mizan_cards_app, mizan_cards_tokenizer, mizan_cards_detokenizer',
                 current_database());
END $$;
-- +goose StatementEnd
DROP SCHEMA cards CASCADE;
