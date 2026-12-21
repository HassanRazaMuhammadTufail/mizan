-- The ledger moves onto the shared transactional outbox (P4.3, #38):
-- internal/platform/outbox, ADR-003, docs/design/events.md. Number 00006:
-- 00005 is taken by the recon suspense migration (PR #153).
--
-- 00001 created ledger.outbox in the first ADR-003 shape (JSONB payload, no
-- sequence, the app role allowed to mark and delete rows). Nothing ever wrote
-- to it outside tests, and the shared outbox needs the same name, so this
-- drops it (refusing if it holds any row, published or not) and creates the
-- shared one: protobuf payloads, a gap-free sequence per aggregate,
-- outbox_write() for the app role, and a separate publisher role
-- (mizan_ledger_publisher, deploy/postgres/init/02-ledger-roles.sql) that is
-- the only one allowed to read rows and mark them published.
--
-- New error codes (from the fragment): MO001 outbox row change not allowed,
-- MO002 unpublished outbox row cannot be deleted. ML016 (the old delete
-- guard) is no longer raised.

-- +goose Up
-- +goose StatementBegin
DO $$
BEGIN
  IF current_user <> 'mizan_ledger_owner' THEN
    RAISE EXCEPTION 'ledger migrations must run as mizan_ledger_owner, not %', current_user;
  END IF;
  IF EXISTS (SELECT 1 FROM ledger.outbox) THEN
    RAISE EXCEPTION 'ledger.outbox (00001 shape) holds rows; publish or move them before this migration';
  END IF;
END $$;
-- +goose StatementEnd

DROP TABLE ledger.outbox;               -- its delete trigger goes with it
DROP FUNCTION ledger.outbox_before_delete();

-- BEGIN outbox.SQL("ledger")
-- Rendered from internal/platform/outbox as of commit 650aebe (P4.2) and
-- pasted verbatim. TestMigrationOutboxBlockIsCurrent fails if it differs
-- from outbox.SQL("ledger"); a change to the outbox package needs a new
-- migration.
-- Transactional outbox for schema ledger, rendered by outbox.SQL (internal/platform/outbox).
-- Design: ADR-003. Events are written by ledger.outbox_write() in the
-- same transaction as the change they describe, and published to Kafka by one
-- publisher at a time, which holds session advisory lock 5570733657065466198
-- (outbox.LeaseKey) as its lease.
--
-- Expects the schema to exist, owned by the role running this migration, and
-- the roles mizan_ledger_app, mizan_ledger_publisher and
-- mizan_ledger_auditor to exist.
--
-- SQLSTATEs: ML017 identity missing (as the audit log), MO001 outbox row
-- change not allowed, MO002 unpublished outbox row cannot be deleted.

-- The last sequence handed out per aggregate. Writers of one aggregate
-- serialise on its row (INSERT ... ON CONFLICT DO UPDATE takes the row lock
-- and holds it to commit), so sequences are gap-free: a rolled-back writer
-- rolls its increment back before the next writer can read it. Rows are
-- never deleted, so a sequence survives reaping of the outbox.
CREATE TABLE ledger.outbox_sequence (
  aggregate_type text   NOT NULL,
  aggregate_id   text   NOT NULL,
  last_sequence  bigint NOT NULL CHECK (last_sequence > 0),
  PRIMARY KEY (aggregate_type, aggregate_id)
);

CREATE TABLE ledger.outbox (
  id             bigint      GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  event_id       uuid        NOT NULL UNIQUE,      -- consumers deduplicate on this
  topic          text        NOT NULL CHECK (topic ~ '^[a-zA-Z0-9._-]{1,249}$'),
  aggregate_type text        NOT NULL CHECK (aggregate_type ~ '^[a-z][a-z0-9_]{0,62}$'),
  aggregate_id   text        NOT NULL CHECK (length(aggregate_id) BETWEEN 1 AND 128),  -- the Kafka key
  sequence       bigint      NOT NULL CHECK (sequence > 0),
  event_type     text        NOT NULL CHECK (event_type ~ '^[a-z][a-z0-9_]*\.[a-z][a-z0-9_]*$'),
  schema_version integer     NOT NULL CHECK (schema_version > 0),
  producer       text        NOT NULL,
  occurred_at    timestamptz NOT NULL,
  payload_type   text        NOT NULL CHECK (length(payload_type) BETWEEN 1 AND 300),  -- Any type URL
  payload        bytea       NOT NULL,             -- serialised protobuf, ids only
  traceparent    text        NOT NULL DEFAULT '' CHECK (length(traceparent) <= 64),
  tracestate     text        NOT NULL DEFAULT '' CHECK (length(tracestate) <= 512),
  published_at   timestamptz,
  UNIQUE (aggregate_type, aggregate_id, sequence)
);
-- What the publisher polls, and what lag is measured on.
CREATE INDEX outbox_unpublished ON ledger.outbox (id) WHERE published_at IS NULL;
-- What reaping scans.
CREATE INDEX outbox_published_at ON ledger.outbox (published_at) WHERE published_at IS NOT NULL;

-- Rows are immutable except for published_at, which is set once. An
-- unpublished row can never be deleted, so an event cannot vanish unsent.
-- +goose StatementBegin
CREATE FUNCTION ledger.outbox_guard() RETURNS trigger
LANGUAGE plpgsql SET search_path = pg_catalog, ledger AS $$
BEGIN
  IF TG_OP = 'TRUNCATE' THEN
    RAISE EXCEPTION USING ERRCODE = 'MO002', MESSAGE = 'outbox cannot be truncated';
  ELSIF TG_OP = 'DELETE' THEN
    IF OLD.published_at IS NULL THEN
      RAISE EXCEPTION USING ERRCODE = 'MO002',
        MESSAGE = format('outbox row %s is unpublished and cannot be deleted', OLD.id);
    END IF;
    RETURN OLD;
  END IF;
  IF OLD.published_at IS NOT NULL OR NEW.published_at IS NULL
     OR (NEW.id, NEW.event_id, NEW.topic, NEW.aggregate_type, NEW.aggregate_id, NEW.sequence,
         NEW.event_type, NEW.schema_version, NEW.producer, NEW.occurred_at, NEW.payload_type,
         NEW.payload, NEW.traceparent, NEW.tracestate)
        IS DISTINCT FROM
        (OLD.id, OLD.event_id, OLD.topic, OLD.aggregate_type, OLD.aggregate_id, OLD.sequence,
         OLD.event_type, OLD.schema_version, OLD.producer, OLD.occurred_at, OLD.payload_type,
         OLD.payload, OLD.traceparent, OLD.tracestate) THEN
    RAISE EXCEPTION USING ERRCODE = 'MO001',
      MESSAGE = format('outbox row %s: only setting published_at once is allowed', OLD.id);
  END IF;
  RETURN NEW;
END $$;
-- +goose StatementEnd
CREATE TRIGGER outbox_guard BEFORE UPDATE OR DELETE ON ledger.outbox
  FOR EACH ROW EXECUTE FUNCTION ledger.outbox_guard();
CREATE TRIGGER outbox_no_truncate BEFORE TRUNCATE ON ledger.outbox
  FOR EACH STATEMENT EXECUTE FUNCTION ledger.outbox_guard();

-- The service's way in. Assigns the aggregate's next sequence and records
-- the producer from mizan.service (db.WithIdentity). The counter row lock is
-- taken before the outbox row is inserted and held to commit, so within one
-- aggregate, sequence order = id order = commit order, and every snapshot
-- holds a gap-free prefix 1..n of each aggregate's events. Returns the
-- sequence.
-- +goose StatementBegin
CREATE FUNCTION ledger.outbox_write(
  p_event_id uuid, p_topic text, p_aggregate_type text, p_aggregate_id text,
  p_event_type text, p_schema_version integer, p_payload_type text, p_payload bytea,
  p_traceparent text DEFAULT '', p_tracestate text DEFAULT '')
RETURNS bigint LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, ledger AS $$
DECLARE
  v_service text := nullif(current_setting('mizan.service', true), '');
  v_seq     bigint;
BEGIN
  IF v_service IS NULL OR v_service !~ '^[a-z][a-z0-9-]{1,30}$' THEN
    RAISE EXCEPTION USING ERRCODE = 'ML017', MESSAGE = 'mizan.service is not set or invalid';
  END IF;
  INSERT INTO ledger.outbox_sequence AS s (aggregate_type, aggregate_id, last_sequence)
  VALUES (p_aggregate_type, p_aggregate_id, 1)
  ON CONFLICT (aggregate_type, aggregate_id) DO UPDATE SET last_sequence = s.last_sequence + 1
  RETURNING last_sequence INTO v_seq;
  INSERT INTO ledger.outbox (event_id, topic, aggregate_type, aggregate_id, sequence,
    event_type, schema_version, producer, occurred_at, payload_type, payload, traceparent, tracestate)
  VALUES (p_event_id, p_topic, p_aggregate_type, p_aggregate_id, v_seq,
    p_event_type, p_schema_version, v_service, now(), p_payload_type, p_payload,
    coalesce(p_traceparent, ''), coalesce(p_tracestate, ''));
  RETURN v_seq;
END $$;
-- +goose StatementEnd

-- Deletes published rows older than p_older_than (ADR-003 keeps 7 days).
-- Unpublished rows are never touched. Returns the number deleted.
-- +goose StatementBegin
CREATE FUNCTION ledger.outbox_reap(p_older_than interval)
RETURNS bigint LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, ledger AS $$
DECLARE
  v_n bigint;
BEGIN
  IF p_older_than < interval '1 hour' THEN
    RAISE EXCEPTION USING ERRCODE = 'MO002', MESSAGE = 'outbox_reap: keep published rows at least 1 hour';
  END IF;
  DELETE FROM ledger.outbox WHERE published_at IS NOT NULL AND published_at < now() - p_older_than;
  GET DIAGNOSTICS v_n = ROW_COUNT;
  RETURN v_n;
END $$;
-- +goose StatementEnd

-- Grants. The app role writes only through outbox_write and cannot read the
-- outbox; the publisher reads it and may set published_at and nothing else.
REVOKE EXECUTE ON FUNCTION ledger.outbox_guard(),
  ledger.outbox_write(uuid, text, text, text, text, integer, text, bytea, text, text),
  ledger.outbox_reap(interval) FROM PUBLIC;
GRANT USAGE ON SCHEMA ledger TO mizan_ledger_app, mizan_ledger_publisher, mizan_ledger_auditor;
GRANT EXECUTE ON FUNCTION
  ledger.outbox_write(uuid, text, text, text, text, integer, text, bytea, text, text) TO mizan_ledger_app;
GRANT SELECT ON ledger.outbox TO mizan_ledger_publisher, mizan_ledger_auditor;
GRANT UPDATE (published_at) ON ledger.outbox TO mizan_ledger_publisher;
GRANT EXECUTE ON FUNCTION ledger.outbox_reap(interval) TO mizan_ledger_publisher;
GRANT SELECT ON ledger.outbox_sequence TO mizan_ledger_auditor;
-- END outbox.SQL("ledger")

-- +goose Down
-- Back to the 00001 outbox (empty). Unpublished events are lost: production
-- never runs a Down.
DROP FUNCTION ledger.outbox_write(uuid, text, text, text, text, integer, text, bytea, text, text);
DROP FUNCTION ledger.outbox_reap(interval);
DROP TABLE ledger.outbox;               -- its guard triggers go with it
DROP FUNCTION ledger.outbox_guard();
DROP TABLE ledger.outbox_sequence;
REVOKE USAGE ON SCHEMA ledger FROM mizan_ledger_publisher;

CREATE TABLE ledger.outbox (
  id           bigint      GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  event_id     uuid        NOT NULL UNIQUE,
  topic        text        NOT NULL,
  aggregate_id uuid        NOT NULL,
  event_type   text        NOT NULL,
  payload      jsonb       NOT NULL,
  headers      jsonb       NOT NULL DEFAULT '{}',
  created_at   timestamptz NOT NULL DEFAULT now(),
  published_at timestamptz
);
CREATE INDEX outbox_unpublished ON ledger.outbox (id) WHERE published_at IS NULL;

-- +goose StatementBegin
CREATE FUNCTION ledger.outbox_before_delete() RETURNS trigger
LANGUAGE plpgsql SET search_path = pg_catalog, ledger AS $$
BEGIN
  IF OLD.published_at IS NULL THEN
    RAISE EXCEPTION USING ERRCODE = 'ML016',
      MESSAGE = format('outbox event %s has not been published', OLD.event_id);
  END IF;
  RETURN OLD;
END $$;
-- +goose StatementEnd
CREATE TRIGGER outbox_before_delete BEFORE DELETE ON ledger.outbox
  FOR EACH ROW EXECUTE FUNCTION ledger.outbox_before_delete();
REVOKE EXECUTE ON FUNCTION ledger.outbox_before_delete() FROM PUBLIC;
GRANT SELECT ON ledger.outbox TO mizan_ledger_app, mizan_ledger_reader, mizan_ledger_auditor;
GRANT INSERT (event_id, topic, aggregate_id, event_type, payload, headers) ON ledger.outbox TO mizan_ledger_app;
GRANT UPDATE (published_at), DELETE ON ledger.outbox TO mizan_ledger_app;
