-- The customers outbox (P4.3, #38): customer and KYC state changes published
-- to customers.events.v1 through internal/platform/outbox (ADR-003,
-- docs/design/events.md). Each event is written in the transaction of the
-- change it describes (internal/customers/store), ids and states only, never
-- personal data (ADR-007).
--
-- Needs the roles mizan_customers_publisher (the only role that reads the
-- outbox and marks rows published) and mizan_customers_auditor (read-only),
-- which deploy/postgres/init/03-customers-roles.sql creates.
--
-- Error codes (from the fragment): ML017 identity missing, MO001 outbox row
-- change not allowed, MO002 unpublished outbox row cannot be deleted.

-- +goose Up
-- +goose StatementBegin
DO $$
BEGIN
  IF current_user <> 'mizan_customers_owner' THEN
    RAISE EXCEPTION 'customers migrations must run as mizan_customers_owner, not %', current_user;
  END IF;
END $$;
-- +goose StatementEnd

-- BEGIN outbox.SQL("customers")
-- Rendered from internal/platform/outbox as of commit 650aebe (P4.2) and
-- pasted verbatim. TestMigrationOutboxBlockIsCurrent fails if it differs
-- from outbox.SQL("customers"); a change to the outbox package needs a new
-- migration.
-- Transactional outbox for schema customers, rendered by outbox.SQL (internal/platform/outbox).
-- Design: ADR-003. Events are written by customers.outbox_write() in the
-- same transaction as the change they describe, and published to Kafka by one
-- publisher at a time, which holds session advisory lock 5570791646984811152
-- (outbox.LeaseKey) as its lease.
--
-- Expects the schema to exist, owned by the role running this migration, and
-- the roles mizan_customers_app, mizan_customers_publisher and
-- mizan_customers_auditor to exist.
--
-- SQLSTATEs: ML017 identity missing (as the audit log), MO001 outbox row
-- change not allowed, MO002 unpublished outbox row cannot be deleted.

-- The last sequence handed out per aggregate. Writers of one aggregate
-- serialise on its row (INSERT ... ON CONFLICT DO UPDATE takes the row lock
-- and holds it to commit), so sequences are gap-free: a rolled-back writer
-- rolls its increment back before the next writer can read it. Rows are
-- never deleted, so a sequence survives reaping of the outbox.
CREATE TABLE customers.outbox_sequence (
  aggregate_type text   NOT NULL,
  aggregate_id   text   NOT NULL,
  last_sequence  bigint NOT NULL CHECK (last_sequence > 0),
  PRIMARY KEY (aggregate_type, aggregate_id)
);

CREATE TABLE customers.outbox (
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
CREATE INDEX outbox_unpublished ON customers.outbox (id) WHERE published_at IS NULL;
-- What reaping scans.
CREATE INDEX outbox_published_at ON customers.outbox (published_at) WHERE published_at IS NOT NULL;

-- Rows are immutable except for published_at, which is set once. An
-- unpublished row can never be deleted, so an event cannot vanish unsent.
-- +goose StatementBegin
CREATE FUNCTION customers.outbox_guard() RETURNS trigger
LANGUAGE plpgsql SET search_path = pg_catalog, customers AS $$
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
CREATE TRIGGER outbox_guard BEFORE UPDATE OR DELETE ON customers.outbox
  FOR EACH ROW EXECUTE FUNCTION customers.outbox_guard();
CREATE TRIGGER outbox_no_truncate BEFORE TRUNCATE ON customers.outbox
  FOR EACH STATEMENT EXECUTE FUNCTION customers.outbox_guard();

-- The service's way in. Assigns the aggregate's next sequence and records
-- the producer from mizan.service (db.WithIdentity). The counter row lock is
-- taken before the outbox row is inserted and held to commit, so within one
-- aggregate, sequence order = id order = commit order, and every snapshot
-- holds a gap-free prefix 1..n of each aggregate's events. Returns the
-- sequence.
-- +goose StatementBegin
CREATE FUNCTION customers.outbox_write(
  p_event_id uuid, p_topic text, p_aggregate_type text, p_aggregate_id text,
  p_event_type text, p_schema_version integer, p_payload_type text, p_payload bytea,
  p_traceparent text DEFAULT '', p_tracestate text DEFAULT '')
RETURNS bigint LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, customers AS $$
DECLARE
  v_service text := nullif(current_setting('mizan.service', true), '');
  v_seq     bigint;
BEGIN
  IF v_service IS NULL OR v_service !~ '^[a-z][a-z0-9-]{1,30}$' THEN
    RAISE EXCEPTION USING ERRCODE = 'ML017', MESSAGE = 'mizan.service is not set or invalid';
  END IF;
  INSERT INTO customers.outbox_sequence AS s (aggregate_type, aggregate_id, last_sequence)
  VALUES (p_aggregate_type, p_aggregate_id, 1)
  ON CONFLICT (aggregate_type, aggregate_id) DO UPDATE SET last_sequence = s.last_sequence + 1
  RETURNING last_sequence INTO v_seq;
  INSERT INTO customers.outbox (event_id, topic, aggregate_type, aggregate_id, sequence,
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
CREATE FUNCTION customers.outbox_reap(p_older_than interval)
RETURNS bigint LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, customers AS $$
DECLARE
  v_n bigint;
BEGIN
  IF p_older_than < interval '1 hour' THEN
    RAISE EXCEPTION USING ERRCODE = 'MO002', MESSAGE = 'outbox_reap: keep published rows at least 1 hour';
  END IF;
  DELETE FROM customers.outbox WHERE published_at IS NOT NULL AND published_at < now() - p_older_than;
  GET DIAGNOSTICS v_n = ROW_COUNT;
  RETURN v_n;
END $$;
-- +goose StatementEnd

-- Grants. The app role writes only through outbox_write and cannot read the
-- outbox; the publisher reads it and may set published_at and nothing else.
REVOKE EXECUTE ON FUNCTION customers.outbox_guard(),
  customers.outbox_write(uuid, text, text, text, text, integer, text, bytea, text, text),
  customers.outbox_reap(interval) FROM PUBLIC;
GRANT USAGE ON SCHEMA customers TO mizan_customers_app, mizan_customers_publisher, mizan_customers_auditor;
GRANT EXECUTE ON FUNCTION
  customers.outbox_write(uuid, text, text, text, text, integer, text, bytea, text, text) TO mizan_customers_app;
GRANT SELECT ON customers.outbox TO mizan_customers_publisher, mizan_customers_auditor;
GRANT UPDATE (published_at) ON customers.outbox TO mizan_customers_publisher;
GRANT EXECUTE ON FUNCTION customers.outbox_reap(interval) TO mizan_customers_publisher;
GRANT SELECT ON customers.outbox_sequence TO mizan_customers_auditor;
-- END outbox.SQL("customers")

-- The publisher connects to the customers database too.
-- +goose StatementBegin
DO $$
BEGIN
  EXECUTE format('GRANT CONNECT ON DATABASE %I TO mizan_customers_publisher, mizan_customers_auditor', current_database());
END $$;
-- +goose StatementEnd

-- +goose Down
-- Drops the outbox and every event in it. Production never runs a Down.
-- +goose StatementBegin
DO $$
BEGIN
  EXECUTE format('REVOKE CONNECT ON DATABASE %I FROM mizan_customers_publisher, mizan_customers_auditor', current_database());
END $$;
-- +goose StatementEnd
DROP FUNCTION customers.outbox_write(uuid, text, text, text, text, integer, text, bytea, text, text);
DROP FUNCTION customers.outbox_reap(interval);
DROP TABLE customers.outbox;                -- its guard triggers go with it
DROP FUNCTION customers.outbox_guard();
DROP TABLE customers.outbox_sequence;
REVOKE USAGE ON SCHEMA customers FROM mizan_customers_publisher, mizan_customers_auditor;
