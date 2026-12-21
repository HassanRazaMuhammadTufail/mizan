-- Mizan AML schema, the first AML migration (task P5.1). Explained in
-- docs/design/aml.md. Decisions: ADR-003 (the inbox applies each event once,
-- in the transaction that records it), ADR-007 (ids and amounts only: no
-- names, no IBANs; AML records are append-only and kept at least five years).
-- Target: PostgreSQL 17.
--
-- Applied by goose AS mizan_aml_owner, never as a superuser. The roles are
-- cluster-wide, so deploy/postgres/init/06-aml-roles.sql creates them once,
-- as a superuser, and makes mizan_aml_owner the owner of the aml database
-- (migrations/README.md explains the split).
--
-- Roles. NOLOGIN group roles; each environment creates login roles that are
-- members of exactly one of them.
--   owner    owns every object; migrations run as it
--   app      the running AML service: its consumer, its rules engine and
--            its staff API
--   reader   read-only reporting (there is no personal data here to hide)
--   auditor  read-only like reader, plus the audit log, the inbox and
--            verify_audit()
--
-- Flow. The inbox consumer turns each payment.settled event into one
-- movement per Mizan side (aml.movements, state 'pending') in the
-- transaction that records the event in the inbox. The engine loop then
-- evaluates pending movements in (occurred_at, id) order up to a watermark,
-- marks them 'evaluated' (or 'late' if one arrives behind the engine), moves
-- aml.engine_cursor and upserts the alerts the rules raised or extended, all
-- in one transaction. The engine's in-memory state is rebuilt on start by
-- replaying the evaluated movements in the same order; nothing else about
-- it is stored.
--
-- SQLSTATEs raised here (domain aml.mizan, internal/aml/store):
--   MA001  alert status change not allowed
--   MA002  alert field change not allowed (engine fields by staff, review
--          fields by the engine, identity fields by anyone, version backwards)
--   MA003  mizan.service or mizan.actor is not set or invalid
--   MA004  append-only (alert history, movements, the engine cursor)
--   MA005  movement change not allowed (only pending -> evaluated or late)
--
-- goose runs the whole Up section in one transaction.

-- +goose Up
-- Refuse to run as anyone but the owner: objects created by a superuser or a
-- login role would be owned by the wrong role and escape the grants below.
-- +goose StatementBegin
DO $$
BEGIN
  IF current_user <> 'mizan_aml_owner' THEN
    RAISE EXCEPTION 'aml migrations must run as mizan_aml_owner, not %', current_user;
  END IF;
END $$;
-- +goose StatementEnd

CREATE SCHEMA aml AUTHORIZATION mizan_aml_owner;
REVOKE ALL ON SCHEMA aml FROM PUBLIC;
SET LOCAL search_path = pg_catalog, aml;

-- ---------------------------------------------------------------------------
-- Identity. The service sets mizan.service (from its mTLS certificate) and
-- mizan.actor (the analyst's verified token, or the service's own system:
-- actor) per transaction, as db.WithIdentity does. History rows record both
-- from the settings, never from the request.
-- ---------------------------------------------------------------------------
-- +goose StatementBegin
CREATE FUNCTION aml.current_service() RETURNS text
LANGUAGE plpgsql STABLE SET search_path = pg_catalog AS $$
DECLARE
  v text := nullif(current_setting('mizan.service', true), '');
BEGIN
  IF v IS NULL OR v !~ '^[a-z][a-z0-9-]{1,30}$' THEN
    RAISE EXCEPTION USING ERRCODE = 'MA003', MESSAGE = 'mizan.service is not set or invalid';
  END IF;
  RETURN v;
END $$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE FUNCTION aml.current_actor() RETURNS text
LANGUAGE plpgsql STABLE SET search_path = pg_catalog AS $$
DECLARE
  v text := nullif(current_setting('mizan.actor', true), '');
BEGIN
  IF v IS NULL OR v !~ '^(user|customer|system):[A-Za-z0-9_.-]{1,64}$' THEN
    RAISE EXCEPTION USING ERRCODE = 'MA003', MESSAGE = 'mizan.actor is not set or invalid';
  END IF;
  RETURN v;
END $$;
-- +goose StatementEnd

-- ---------------------------------------------------------------------------
-- Movements: what the rules see. One row per Mizan side of a settled
-- payment: the debtor's side is 'out', the creditor's 'in'; the id is
-- "<payment_id>:out" or "<payment_id>:in". Ids and amounts only. A side at
-- another bank appears only as counterparty_ref, the opaque reference the
-- producer computes (never an IBAN). Ids are compared byte-wise (COLLATE
-- "C") so the evaluation order is the same on every server.
--
-- Rows are never deleted (AML records are kept at least five years;
-- deletion after retention is design only, ADR-007) and never changed but
-- for their state: pending -> evaluated, or pending -> late when the
-- movement reached the engine after it had evaluated a later one. A late
-- movement is kept, counted and logged, never evaluated: evaluating it would
-- make the engine's history differ from the order it can be replayed in.
-- ---------------------------------------------------------------------------
CREATE TYPE aml.direction AS ENUM ('in', 'out');
CREATE TYPE aml.channel AS ENUM ('transfer', 'payroll', 'card');
CREATE TYPE aml.movement_state AS ENUM ('pending', 'evaluated', 'late');

CREATE TABLE aml.movements (
  id               text COLLATE "C" PRIMARY KEY CHECK (id ~ '^[A-Za-z0-9_.:-]{1,128}:(in|out)$'),
  payment_id       text NOT NULL CHECK (payment_id ~ '^[A-Za-z0-9_.:-]{1,128}$'),
  customer_id      text NOT NULL CHECK (customer_id ~ '^[A-Za-z0-9_.:-]{1,128}$'),
  account_ref      text NOT NULL CHECK (account_ref ~ '^[A-Za-z0-9_.:-]{1,128}$'),
  direction        aml.direction NOT NULL,
  channel          aml.channel NOT NULL,
  amount_minor     bigint NOT NULL CHECK (amount_minor > 0),
  currency         text NOT NULL CHECK (currency ~ '^[A-Z]{3}$'),
  occurred_at      timestamptz NOT NULL,
  counterparty_ref text CHECK (counterparty_ref ~ '^[A-Za-z0-9_.:-]{1,128}$'),
  payee_id         text CHECK (payee_id ~ '^[A-Za-z0-9_.:-]{1,128}$'),
  payee_created_at timestamptz,
  -- Where it came from: the envelope's event id and the Kafka partition
  -- (the watermark is kept per partition).
  source_event_id  uuid NOT NULL,
  kafka_topic      text NOT NULL CHECK (kafka_topic ~ '^[a-zA-Z0-9._-]{1,249}$'),
  kafka_partition  integer NOT NULL CHECK (kafka_partition >= 0),
  state            aml.movement_state NOT NULL DEFAULT 'pending',
  received_at      timestamptz NOT NULL DEFAULT now(),
  evaluated_at     timestamptz,
  CONSTRAINT movements_id_matches CHECK (id = payment_id || ':' || direction::text),
  CONSTRAINT movements_payee_time CHECK (payee_created_at IS NULL OR payee_id IS NOT NULL),
  CONSTRAINT movements_state_time CHECK ((state = 'pending') = (evaluated_at IS NULL))
);
-- The engine reads pending rows in order, and replays evaluated rows in the
-- same order.
CREATE INDEX movements_pending ON aml.movements (occurred_at, id) WHERE state = 'pending';
CREATE INDEX movements_evaluated ON aml.movements (occurred_at, id) WHERE state = 'evaluated';
CREATE INDEX movements_customer ON aml.movements (customer_id, occurred_at);

-- +goose StatementBegin
CREATE FUNCTION aml.movements_guard() RETURNS trigger
LANGUAGE plpgsql SET search_path = pg_catalog, aml AS $$
BEGIN
  IF TG_OP = 'INSERT' THEN
    IF NEW.state <> 'pending' OR NEW.evaluated_at IS NOT NULL THEN
      RAISE EXCEPTION USING ERRCODE = 'MA005', MESSAGE = 'a movement starts pending';
    END IF;
    NEW.received_at := now();
    RETURN NEW;
  END IF;
  IF TG_OP <> 'UPDATE' THEN
    RAISE EXCEPTION USING ERRCODE = 'MA004', MESSAGE = format('movements are kept: %s is not allowed', TG_OP);
  END IF;
  IF OLD.state <> 'pending' OR NEW.state = 'pending'
     OR (NEW.id, NEW.payment_id, NEW.customer_id, NEW.account_ref, NEW.direction, NEW.channel,
         NEW.amount_minor, NEW.currency, NEW.occurred_at, NEW.counterparty_ref, NEW.payee_id,
         NEW.payee_created_at, NEW.source_event_id, NEW.kafka_topic, NEW.kafka_partition, NEW.received_at)
        IS DISTINCT FROM
        (OLD.id, OLD.payment_id, OLD.customer_id, OLD.account_ref, OLD.direction, OLD.channel,
         OLD.amount_minor, OLD.currency, OLD.occurred_at, OLD.counterparty_ref, OLD.payee_id,
         OLD.payee_created_at, OLD.source_event_id, OLD.kafka_topic, OLD.kafka_partition, OLD.received_at) THEN
    RAISE EXCEPTION USING ERRCODE = 'MA005',
      MESSAGE = format('movement %s: only pending -> evaluated or late is allowed', OLD.id);
  END IF;
  NEW.evaluated_at := now();
  RETURN NEW;
END $$;
-- +goose StatementEnd
CREATE TRIGGER movements_before_insert BEFORE INSERT ON aml.movements
  FOR EACH ROW EXECUTE FUNCTION aml.movements_guard();
CREATE TRIGGER movements_before_change BEFORE UPDATE OR DELETE ON aml.movements
  FOR EACH ROW EXECUTE FUNCTION aml.movements_guard();
CREATE TRIGGER movements_no_truncate BEFORE TRUNCATE ON aml.movements
  FOR EACH STATEMENT EXECUTE FUNCTION aml.movements_guard();

-- ---------------------------------------------------------------------------
-- Watermark. Per consumer group and partition, the latest occurred_at the
-- consumer has stored. Within a partition the producer's events arrive in
-- commit order, so roughly in time; across partitions they do not. The
-- engine evaluates only up to the smallest of these (less a slack), so a
-- partition that is behind holds evaluation back instead of having its
-- movements arrive late. Partitions with no recent data do not hold it, and
-- when nothing at all has arrived for a while everything pending is
-- evaluated (internal/aml/engine).
-- ---------------------------------------------------------------------------
CREATE TABLE aml.partition_progress (
  consumer_group  text NOT NULL CHECK (length(consumer_group) BETWEEN 1 AND 249),
  kafka_topic     text NOT NULL CHECK (kafka_topic ~ '^[a-zA-Z0-9._-]{1,249}$'),
  kafka_partition integer NOT NULL CHECK (kafka_partition >= 0),
  max_occurred_at timestamptz NOT NULL,
  updated_at      timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (consumer_group, kafka_topic, kafka_partition)
);

-- ---------------------------------------------------------------------------
-- Engine cursor: one row. How many movements the engine has evaluated and
-- the last one, in (occurred_at, id) order. An engine whose in-memory count
-- differs from the row (another instance moved it, or the engine's last
-- transaction rolled back after its memory had changed) rebuilds itself by
-- replay before it evaluates anything. The count only grows.
-- ---------------------------------------------------------------------------
CREATE TABLE aml.engine_cursor (
  id               boolean PRIMARY KEY DEFAULT true CHECK (id),
  evaluated        bigint NOT NULL DEFAULT 0 CHECK (evaluated >= 0),
  last_occurred_at timestamptz,
  last_movement_id text COLLATE "C",
  updated_at       timestamptz NOT NULL DEFAULT now(),
  CONSTRAINT engine_cursor_last CHECK ((evaluated = 0) = (last_movement_id IS NULL)
                                       AND (last_movement_id IS NULL) = (last_occurred_at IS NULL))
);
INSERT INTO aml.engine_cursor DEFAULT VALUES;

-- +goose StatementBegin
CREATE FUNCTION aml.engine_cursor_guard() RETURNS trigger
LANGUAGE plpgsql SET search_path = pg_catalog, aml AS $$
BEGIN
  IF TG_OP <> 'UPDATE' THEN
    RAISE EXCEPTION USING ERRCODE = 'MA004', MESSAGE = format('the engine cursor is one row: %s is not allowed', TG_OP);
  END IF;
  IF NEW.evaluated < OLD.evaluated
     OR (NEW.evaluated = OLD.evaluated AND (NEW.last_occurred_at, NEW.last_movement_id)
         IS DISTINCT FROM (OLD.last_occurred_at, OLD.last_movement_id))
     OR (NEW.evaluated > OLD.evaluated AND OLD.last_movement_id IS NOT NULL
         AND (NEW.last_occurred_at, NEW.last_movement_id) <= (OLD.last_occurred_at, OLD.last_movement_id)) THEN
    RAISE EXCEPTION USING ERRCODE = 'MA004', MESSAGE = 'the engine cursor only moves forward';
  END IF;
  NEW.updated_at := now();
  RETURN NEW;
END $$;
-- +goose StatementEnd
CREATE TRIGGER engine_cursor_guard BEFORE UPDATE OR DELETE ON aml.engine_cursor
  FOR EACH ROW EXECUTE FUNCTION aml.engine_cursor_guard();
CREATE TRIGGER engine_cursor_no_truncate BEFORE TRUNCATE ON aml.engine_cursor
  FOR EACH STATEMENT EXECUTE FUNCTION aml.engine_cursor_guard();

-- ---------------------------------------------------------------------------
-- Alerts. One row per pattern instance (internal/aml/rules: a rule, the
-- customers and a time window), keyed by the engine's stable alert id. The
-- engine inserts an alert when it raises it and updates its evidence when it
-- extends it (version + 1); staff move its review status. Neither may
-- change the other's fields (MA002), so a late extension never undoes a
-- review and a review never edits evidence.
--
--   open --assign--> under_review --assign--> under_review
--   open | under_review --close (reason)--> closed_no_action
--   open | under_review --escalate--> escalated          (to STR drafting, P5.6)
--   closed_no_action --new evidence (engine)--> open     (reopened)
--
-- escalated is final for staff; the engine still adds evidence to it. The
-- reason is the rule's own text: counts, amounts, durations and ids, never
-- a name. Close reasons are codes; a narrative belongs in the case file.
-- ---------------------------------------------------------------------------
CREATE TYPE aml.alert_status AS ENUM ('open', 'under_review', 'closed_no_action', 'escalated');
CREATE TYPE aml.close_reason AS ENUM ('false_positive', 'explained_by_profile', 'duplicate', 'low_risk');

CREATE TABLE aml.alerts (
  id                 text COLLATE "C" PRIMARY KEY CHECK (length(id) <= 300 AND id ~ '^[a-z_]{1,40}:[A-Za-z0-9_.:-]+$'),
  rule               text NOT NULL CHECK (rule ~ '^[a-z_]{1,40}$'),
  customer_id        text NOT NULL CHECK (customer_id ~ '^[A-Za-z0-9_.:-]{1,128}$'),
  customer_ids       text[] NOT NULL CHECK (cardinality(customer_ids) BETWEEN 1 AND 1000),
  window_start       timestamptz NOT NULL,
  window_end         timestamptz NOT NULL,
  evidence_ids       text[] NOT NULL CHECK (cardinality(evidence_ids) BETWEEN 1 AND 10000),
  evidence_truncated boolean NOT NULL DEFAULT false,
  reason             text NOT NULL CHECK (length(reason) BETWEEN 1 AND 500 AND reason !~ '[[:cntrl:]]'),
  version            integer NOT NULL CHECK (version >= 1),
  status             aml.alert_status NOT NULL DEFAULT 'open',
  assigned_to        text CHECK (assigned_to ~ '^user:[A-Za-z0-9_.-]{1,64}$'),
  close_reason       aml.close_reason,
  created_at         timestamptz NOT NULL DEFAULT now(),
  updated_at         timestamptz NOT NULL DEFAULT now(),
  CONSTRAINT alerts_id_rule CHECK (starts_with(id, rule || ':')),
  CONSTRAINT alerts_lead_is_member CHECK (customer_id = ANY (customer_ids)),
  CONSTRAINT alerts_window CHECK (window_end >= window_start),
  CONSTRAINT alerts_closed_has_reason CHECK ((status = 'closed_no_action') = (close_reason IS NOT NULL)),
  CONSTRAINT alerts_review_has_assignee CHECK (status <> 'under_review' OR assigned_to IS NOT NULL)
);
CREATE INDEX alerts_newest ON aml.alerts (created_at DESC, id DESC);
CREATE INDEX alerts_status ON aml.alerts (status, created_at DESC, id DESC);
CREATE INDEX alerts_customers ON aml.alerts USING gin (customer_ids);

-- History: one row per change, written by the trigger below and never
-- changed. Who: the identity of the transaction (the analyst for review
-- changes, the engine's system actor for raise and extend).
CREATE TYPE aml.alert_event_kind AS ENUM ('raised', 'extended', 'assigned', 'closed', 'escalated', 'reopened');

CREATE TABLE aml.alert_history (
  id           bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  alert_id     text COLLATE "C" NOT NULL REFERENCES aml.alerts (id),
  kind         aml.alert_event_kind NOT NULL,
  from_status  aml.alert_status,
  to_status    aml.alert_status NOT NULL,
  version      integer NOT NULL,
  assigned_to  text,
  close_reason aml.close_reason,
  service      text NOT NULL,
  actor        text NOT NULL,
  at           timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX alert_history_alert ON aml.alert_history (alert_id, id);

-- +goose StatementBegin
CREATE FUNCTION aml.alerts_before_insert() RETURNS trigger
LANGUAGE plpgsql SET search_path = pg_catalog, aml AS $$
BEGIN
  IF NEW.status <> 'open' OR NEW.assigned_to IS NOT NULL OR NEW.close_reason IS NOT NULL THEN
    RAISE EXCEPTION USING ERRCODE = 'MA001', MESSAGE = 'an alert is raised open and unassigned';
  END IF;
  NEW.created_at := now();
  NEW.updated_at := now();
  RETURN NEW;
END $$;
-- +goose StatementEnd
CREATE TRIGGER alerts_before_insert BEFORE INSERT ON aml.alerts
  FOR EACH ROW EXECUTE FUNCTION aml.alerts_before_insert();

-- +goose StatementBegin
CREATE FUNCTION aml.alerts_before_update() RETURNS trigger
LANGUAGE plpgsql SET search_path = pg_catalog, aml AS $$
DECLARE
  v_engine boolean := NEW.version IS DISTINCT FROM OLD.version;
BEGIN
  IF (NEW.id, NEW.rule, NEW.customer_id, NEW.created_at) IS DISTINCT FROM
     (OLD.id, OLD.rule, OLD.customer_id, OLD.created_at) THEN
    RAISE EXCEPTION USING ERRCODE = 'MA002', MESSAGE = format('alert %s: id, rule, lead customer and creation time never change', OLD.id);
  END IF;
  IF v_engine THEN
    -- The engine extends the alert: evidence only, version forward.
    IF NEW.version < OLD.version THEN
      RAISE EXCEPTION USING ERRCODE = 'MA002', MESSAGE = format('alert %s: version cannot go back', OLD.id);
    END IF;
    IF (NEW.status, NEW.assigned_to, NEW.close_reason) IS DISTINCT FROM
       (OLD.status, OLD.assigned_to, OLD.close_reason) THEN
      RAISE EXCEPTION USING ERRCODE = 'MA002', MESSAGE = format('alert %s: an engine update cannot change the review', OLD.id);
    END IF;
    IF OLD.status = 'closed_no_action' THEN
      NEW.status := 'open';
      NEW.close_reason := NULL;
    END IF;
  ELSE
    -- Staff review the alert: status, assignee and close reason only.
    IF (NEW.customer_ids, NEW.window_start, NEW.window_end, NEW.evidence_ids, NEW.evidence_truncated, NEW.reason)
       IS DISTINCT FROM
       (OLD.customer_ids, OLD.window_start, OLD.window_end, OLD.evidence_ids, OLD.evidence_truncated, OLD.reason) THEN
      RAISE EXCEPTION USING ERRCODE = 'MA002', MESSAGE = format('alert %s: evidence changes only with a new version', OLD.id);
    END IF;
    IF OLD.status NOT IN ('open', 'under_review')
       OR NEW.status NOT IN ('under_review', 'closed_no_action', 'escalated') THEN
      RAISE EXCEPTION USING ERRCODE = 'MA001',
        MESSAGE = format('alert %s is %s: %s is not allowed', OLD.id, OLD.status, NEW.status);
    END IF;
    IF NEW.status <> 'under_review' AND NEW.assigned_to IS DISTINCT FROM OLD.assigned_to THEN
      RAISE EXCEPTION USING ERRCODE = 'MA001', MESSAGE = format('alert %s: assigning puts it under review', OLD.id);
    END IF;
  END IF;
  NEW.updated_at := now();
  RETURN NEW;
END $$;
-- +goose StatementEnd
CREATE TRIGGER alerts_before_update BEFORE UPDATE ON aml.alerts
  FOR EACH ROW EXECUTE FUNCTION aml.alerts_before_update();

-- Writes the history row. SECURITY DEFINER: the app role cannot insert into
-- alert_history itself, so every row comes from a real change.
-- +goose StatementBegin
CREATE FUNCTION aml.alerts_after_change() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, aml AS $$
DECLARE
  v_kind aml.alert_event_kind;
  v_from aml.alert_status;
BEGIN
  IF TG_OP = 'INSERT' THEN
    v_kind := 'raised';
  ELSE
    v_from := OLD.status;
    IF NEW.version <> OLD.version THEN
      v_kind := CASE WHEN OLD.status = 'closed_no_action' THEN 'reopened' ELSE 'extended' END;
    ELSE
      v_kind := CASE NEW.status WHEN 'under_review' THEN 'assigned'
                                WHEN 'closed_no_action' THEN 'closed'
                                ELSE 'escalated' END;
    END IF;
  END IF;
  INSERT INTO aml.alert_history (alert_id, kind, from_status, to_status, version, assigned_to,
                                 close_reason, service, actor)
  VALUES (NEW.id, v_kind, v_from, NEW.status, NEW.version, NEW.assigned_to, NEW.close_reason,
          aml.current_service(), aml.current_actor());
  RETURN NULL;
END $$;
-- +goose StatementEnd
CREATE TRIGGER alerts_after_change AFTER INSERT OR UPDATE ON aml.alerts
  FOR EACH ROW EXECUTE FUNCTION aml.alerts_after_change();

-- Alerts are never deleted; history is append-only.
-- +goose StatementBegin
CREATE FUNCTION aml.reject_change() RETURNS trigger
LANGUAGE plpgsql SET search_path = pg_catalog, aml AS $$
BEGIN
  RAISE EXCEPTION USING ERRCODE = 'MA004',
    MESSAGE = format('%s is append-only: %s is not allowed', TG_TABLE_NAME, TG_OP);
END $$;
-- +goose StatementEnd
CREATE TRIGGER alerts_no_delete BEFORE DELETE ON aml.alerts
  FOR EACH ROW EXECUTE FUNCTION aml.reject_change();
CREATE TRIGGER alerts_no_truncate BEFORE TRUNCATE ON aml.alerts
  FOR EACH STATEMENT EXECUTE FUNCTION aml.reject_change();
CREATE TRIGGER alert_history_no_change BEFORE UPDATE OR DELETE ON aml.alert_history
  FOR EACH ROW EXECUTE FUNCTION aml.reject_change();
CREATE TRIGGER alert_history_no_truncate BEFORE TRUNCATE ON aml.alert_history
  FOR EACH STATEMENT EXECUTE FUNCTION aml.reject_change();

-- ---------------------------------------------------------------------------
-- Inbox (ADR-003): the consumer's record of what it applied, per group and
-- stream. Rendered by internal/platform/inbox.
-- ---------------------------------------------------------------------------
-- BEGIN inbox.SQL("aml")
-- Rendered from internal/platform/inbox as of commit 416bf1b (P4.4, #118) and
-- pasted verbatim. TestMigrationInboxBlockIsCurrent fails if it differs from
-- inbox.SQL("aml"); a change to the inbox package needs a new migration.
-- Consumer inbox for schema aml, rendered by inbox.SQL (internal/platform/inbox).
-- Design: ADR-003. A consumer records each event it applies in the same
-- transaction as the change the event causes, through aml.inbox_apply(),
-- which also keeps a high-water mark per stream, so applying an event and
-- recording it are one atomic unit and a redelivered event is recognised.
--
-- Expects the schema to exist, owned by the role running this migration, and
-- the roles mizan_aml_app and mizan_aml_auditor to exist.
--
-- SQLSTATEs: ML017 identity missing (as the audit log and the outbox), MI001
-- inbox row change not allowed, MI002 invalid inbox call.

-- The last sequence applied per stream and consumer group. A stream is one
-- producer's aggregate (the envelope's producer, aggregate_type and
-- aggregate_id); the group is part of the key because two groups of one
-- service apply the same stream independently. Rows are never deleted and
-- last_sequence only moves forward: one step at a time through inbox_apply,
-- or further through inbox_skip, the operator's way past a lost event.
CREATE TABLE aml.inbox_position (
  consumer_group text        NOT NULL CHECK (length(consumer_group) BETWEEN 1 AND 249),
  producer       text        NOT NULL CHECK (length(producer) BETWEEN 1 AND 63),
  aggregate_type text        NOT NULL CHECK (aggregate_type ~ '^[a-z][a-z0-9_]{0,62}$'),
  aggregate_id   text        NOT NULL CHECK (length(aggregate_id) BETWEEN 1 AND 128),
  last_sequence  bigint      NOT NULL CHECK (last_sequence >= 0),  -- 0: nothing applied yet
  last_event_id  uuid,
  updated_at     timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (consumer_group, producer, aggregate_type, aggregate_id)
);

-- Every event a group applied or dead-lettered, by event id.
CREATE TABLE aml.inbox (
  consumer_group text        NOT NULL,
  event_id       uuid        NOT NULL,
  producer       text        NOT NULL,
  aggregate_type text        NOT NULL,
  aggregate_id   text        NOT NULL,
  sequence       bigint      NOT NULL CHECK (sequence > 0),
  event_type     text        NOT NULL CHECK (length(event_type) BETWEEN 1 AND 200),
  outcome        text        NOT NULL CHECK (outcome IN ('applied', 'dead_lettered')),
  topic          text        NOT NULL CHECK (topic ~ '^[a-zA-Z0-9._-]{1,249}$'),
  kafka_partition integer    NOT NULL CHECK (kafka_partition >= 0),
  kafka_offset   bigint      NOT NULL CHECK (kafka_offset >= 0),
  consumer       text        NOT NULL,             -- mizan.service of the applying transaction
  applied_at     timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (consumer_group, event_id),
  UNIQUE (consumer_group, producer, aggregate_type, aggregate_id, sequence)
);
CREATE INDEX inbox_applied_at ON aml.inbox (applied_at);

-- Records the consumer could not apply: undecodable or invalid envelopes,
-- and events whose handler failed permanently. Never silently dropped: a row
-- stays until an operator resolves it (inbox_resolve_dead_letter).
CREATE TABLE aml.inbox_dead_letter (
  id             bigint      GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  consumer_group text        NOT NULL,
  topic          text        NOT NULL,
  kafka_partition integer    NOT NULL,
  kafka_offset   bigint      NOT NULL,
  record_key     bytea,
  record_value   bytea,                            -- the envelope as received: ids only (ADR-007)
  event_id       uuid,                             -- NULL when the envelope could not be decoded
  producer       text,
  aggregate_type text,
  aggregate_id   text,
  sequence       bigint,
  event_type     text,
  reason         text        NOT NULL CHECK (reason IN ('undecodable', 'invalid', 'handler')),
  error          text        NOT NULL CHECK (length(error) <= 2000),
  consumer       text        NOT NULL,
  received_at    timestamptz NOT NULL DEFAULT now(),
  resolved_at    timestamptz,
  resolution     text        CHECK (length(resolution) <= 2000),
  UNIQUE (consumer_group, topic, kafka_partition, kafka_offset)
);
CREATE INDEX inbox_dead_letter_open ON aml.inbox_dead_letter (id) WHERE resolved_at IS NULL;

-- What an operator did to get a stream past an event that will never come.
CREATE TABLE aml.inbox_skip (
  id             bigint      GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  consumer_group text        NOT NULL,
  producer       text        NOT NULL,
  aggregate_type text        NOT NULL,
  aggregate_id   text        NOT NULL,
  from_sequence  bigint      NOT NULL,
  to_sequence    bigint      NOT NULL CHECK (to_sequence > from_sequence),
  reason         text        NOT NULL CHECK (length(reason) BETWEEN 1 AND 2000),
  skipped_by     text        NOT NULL DEFAULT session_user,
  skipped_at     timestamptz NOT NULL DEFAULT now()
);

-- Guards. Positions move forward only and are never deleted; the inbox is
-- append-only (rows older than 7 days may be reaped, by then Kafka no longer
-- holds the record); dead letters are kept, and only their resolution may
-- be set, once; skips are permanent.
-- +goose StatementBegin
CREATE FUNCTION aml.inbox_guard() RETURNS trigger
LANGUAGE plpgsql SET search_path = pg_catalog, aml AS $$
BEGIN
  IF TG_OP = 'TRUNCATE' THEN
    RAISE EXCEPTION USING ERRCODE = 'MI001', MESSAGE = format('%s cannot be truncated', TG_TABLE_NAME);
  END IF;
  IF TG_TABLE_NAME = 'inbox_position' THEN
    IF TG_OP = 'DELETE' THEN
      RAISE EXCEPTION USING ERRCODE = 'MI001', MESSAGE = 'inbox positions cannot be deleted';
    END IF;
    IF (NEW.consumer_group, NEW.producer, NEW.aggregate_type, NEW.aggregate_id)
       IS DISTINCT FROM (OLD.consumer_group, OLD.producer, OLD.aggregate_type, OLD.aggregate_id)
       OR NEW.last_sequence <= OLD.last_sequence THEN
      RAISE EXCEPTION USING ERRCODE = 'MI001',
        MESSAGE = format('inbox position %s/%s: only moving last_sequence forward is allowed', OLD.aggregate_type, OLD.aggregate_id);
    END IF;
    RETURN NEW;
  ELSIF TG_TABLE_NAME = 'inbox' THEN
    IF TG_OP = 'DELETE' AND OLD.applied_at < now() - interval '7 days' THEN
      RETURN OLD;
    END IF;
    RAISE EXCEPTION USING ERRCODE = 'MI001', MESSAGE = 'inbox rows are immutable (reaping only after 7 days)';
  ELSIF TG_TABLE_NAME = 'inbox_dead_letter' THEN
    IF TG_OP = 'DELETE' THEN
      RAISE EXCEPTION USING ERRCODE = 'MI001', MESSAGE = 'dead letters cannot be deleted';
    END IF;
    IF OLD.resolved_at IS NOT NULL OR NEW.resolved_at IS NULL OR NEW.resolution IS NULL
       OR (NEW.id, NEW.consumer_group, NEW.topic, NEW.kafka_partition, NEW.kafka_offset, NEW.record_key,
           NEW.record_value, NEW.event_id, NEW.producer, NEW.aggregate_type, NEW.aggregate_id, NEW.sequence,
           NEW.event_type, NEW.reason, NEW.error, NEW.consumer, NEW.received_at)
          IS DISTINCT FROM
          (OLD.id, OLD.consumer_group, OLD.topic, OLD.kafka_partition, OLD.kafka_offset, OLD.record_key,
           OLD.record_value, OLD.event_id, OLD.producer, OLD.aggregate_type, OLD.aggregate_id, OLD.sequence,
           OLD.event_type, OLD.reason, OLD.error, OLD.consumer, OLD.received_at) THEN
      RAISE EXCEPTION USING ERRCODE = 'MI001',
        MESSAGE = format('dead letter %s: only resolving it once is allowed', OLD.id);
    END IF;
    RETURN NEW;
  END IF;
  RAISE EXCEPTION USING ERRCODE = 'MI001', MESSAGE = format('%s rows are immutable', TG_TABLE_NAME);
END $$;
-- +goose StatementEnd
CREATE TRIGGER inbox_position_guard BEFORE UPDATE OR DELETE ON aml.inbox_position
  FOR EACH ROW EXECUTE FUNCTION aml.inbox_guard();
CREATE TRIGGER inbox_position_no_truncate BEFORE TRUNCATE ON aml.inbox_position
  FOR EACH STATEMENT EXECUTE FUNCTION aml.inbox_guard();
CREATE TRIGGER inbox_guard BEFORE UPDATE OR DELETE ON aml.inbox
  FOR EACH ROW EXECUTE FUNCTION aml.inbox_guard();
CREATE TRIGGER inbox_no_truncate BEFORE TRUNCATE ON aml.inbox
  FOR EACH STATEMENT EXECUTE FUNCTION aml.inbox_guard();
CREATE TRIGGER inbox_dead_letter_guard BEFORE UPDATE OR DELETE ON aml.inbox_dead_letter
  FOR EACH ROW EXECUTE FUNCTION aml.inbox_guard();
CREATE TRIGGER inbox_dead_letter_no_truncate BEFORE TRUNCATE ON aml.inbox_dead_letter
  FOR EACH STATEMENT EXECUTE FUNCTION aml.inbox_guard();
CREATE TRIGGER inbox_skip_guard BEFORE UPDATE OR DELETE ON aml.inbox_skip
  FOR EACH ROW EXECUTE FUNCTION aml.inbox_guard();
CREATE TRIGGER inbox_skip_no_truncate BEFORE TRUNCATE ON aml.inbox_skip
  FOR EACH STATEMENT EXECUTE FUNCTION aml.inbox_guard();

-- The consumer's way in, called in the transaction that applies the event.
-- Locks the stream's position row (so two consumers of one group that both
-- hold the event, as during a rebalance, serialise here) and decides:
--   sequence <= last applied      'duplicate': nothing written
--   sequence >  last applied + 1  'gap': nothing written; wait for redelivery
--   sequence =  last applied + 1  records the event with p_outcome ('applied'
--                                 or 'dead_lettered') and moves the position
-- o_last_sequence is the position after the call. An event id already
-- recorded at another position of the group is refused (MI002): event ids
-- are unique per event, so that is a producer bug, not a redelivery.
-- +goose StatementBegin
CREATE FUNCTION aml.inbox_apply(
  p_consumer_group text, p_event_id uuid, p_producer text, p_aggregate_type text,
  p_aggregate_id text, p_sequence bigint, p_event_type text, p_topic text,
  p_partition integer, p_offset bigint, p_outcome text,
  OUT o_outcome text, OUT o_last_sequence bigint)
LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, aml AS $$
DECLARE
  v_service text := nullif(current_setting('mizan.service', true), '');
  v_last    bigint;
BEGIN
  IF v_service IS NULL OR v_service !~ '^[a-z][a-z0-9-]{1,30}$' THEN
    RAISE EXCEPTION USING ERRCODE = 'ML017', MESSAGE = 'mizan.service is not set or invalid';
  END IF;
  IF p_outcome IS NULL OR p_outcome NOT IN ('applied', 'dead_lettered') OR p_sequence IS NULL OR p_sequence < 1 THEN
    RAISE EXCEPTION USING ERRCODE = 'MI002', MESSAGE = 'inbox_apply: outcome must be applied or dead_lettered and sequence at least 1';
  END IF;
  INSERT INTO aml.inbox_position (consumer_group, producer, aggregate_type, aggregate_id, last_sequence)
  VALUES (p_consumer_group, p_producer, p_aggregate_type, p_aggregate_id, 0)
  ON CONFLICT DO NOTHING;
  SELECT p.last_sequence INTO v_last FROM aml.inbox_position p
  WHERE p.consumer_group = p_consumer_group AND p.producer = p_producer
    AND p.aggregate_type = p_aggregate_type AND p.aggregate_id = p_aggregate_id
  FOR UPDATE;
  IF p_sequence <= v_last THEN
    o_outcome := 'duplicate';
    o_last_sequence := v_last;
    RETURN;
  END IF;
  IF p_sequence > v_last + 1 THEN
    o_outcome := 'gap';
    o_last_sequence := v_last;
    RETURN;
  END IF;
  IF EXISTS (SELECT 1 FROM aml.inbox i WHERE i.consumer_group = p_consumer_group AND i.event_id = p_event_id) THEN
    RAISE EXCEPTION USING ERRCODE = 'MI002',
      MESSAGE = format('inbox_apply: event %s was already recorded at another stream position', p_event_id);
  END IF;
  INSERT INTO aml.inbox (consumer_group, event_id, producer, aggregate_type, aggregate_id, sequence,
    event_type, outcome, topic, kafka_partition, kafka_offset, consumer)
  VALUES (p_consumer_group, p_event_id, p_producer, p_aggregate_type, p_aggregate_id, p_sequence,
    p_event_type, p_outcome, p_topic, p_partition, p_offset, v_service);
  UPDATE aml.inbox_position p SET last_sequence = p_sequence, last_event_id = p_event_id, updated_at = now()
  WHERE p.consumer_group = p_consumer_group AND p.producer = p_producer
    AND p.aggregate_type = p_aggregate_type AND p.aggregate_id = p_aggregate_id;
  o_outcome := p_outcome;
  o_last_sequence := p_sequence;
END $$;
-- +goose StatementEnd

-- Records a record the consumer could not apply. Idempotent per Kafka
-- position: re-reading the same record after a crash records it once.
-- Returns the dead letter's id, or NULL if that record was already recorded.
-- +goose StatementBegin
CREATE FUNCTION aml.inbox_dead_letter(
  p_consumer_group text, p_topic text, p_partition integer, p_offset bigint,
  p_key bytea, p_value bytea, p_event_id uuid, p_producer text, p_aggregate_type text,
  p_aggregate_id text, p_sequence bigint, p_event_type text, p_reason text, p_error text)
RETURNS bigint LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, aml AS $$
DECLARE
  v_service text := nullif(current_setting('mizan.service', true), '');
  v_id      bigint;
BEGIN
  IF v_service IS NULL OR v_service !~ '^[a-z][a-z0-9-]{1,30}$' THEN
    RAISE EXCEPTION USING ERRCODE = 'ML017', MESSAGE = 'mizan.service is not set or invalid';
  END IF;
  INSERT INTO aml.inbox_dead_letter (consumer_group, topic, kafka_partition, kafka_offset, record_key,
    record_value, event_id, producer, aggregate_type, aggregate_id, sequence, event_type, reason, error, consumer)
  VALUES (p_consumer_group, p_topic, p_partition, p_offset, p_key, p_value, p_event_id, p_producer,
    p_aggregate_type, p_aggregate_id, p_sequence, p_event_type, p_reason, left(p_error, 2000), v_service)
  ON CONFLICT (consumer_group, topic, kafka_partition, kafka_offset) DO NOTHING
  RETURNING id INTO v_id;
  RETURN v_id;
END $$;
-- +goose StatementEnd

-- Operator only (not granted to the app): moves a stream that waits on a
-- gap past events that will never arrive, and records who did it and why.
-- Run it as the schema owner after confirming in the producer's outbox that
-- the missing events do not exist; then restart the group's consumers, which
-- re-read from the held offset and apply what follows.
-- +goose StatementBegin
CREATE FUNCTION aml.inbox_skip(
  p_consumer_group text, p_producer text, p_aggregate_type text, p_aggregate_id text,
  p_to_sequence bigint, p_reason text)
RETURNS bigint LANGUAGE plpgsql SET search_path = pg_catalog, aml AS $$
DECLARE
  v_last bigint;
BEGIN
  INSERT INTO aml.inbox_position (consumer_group, producer, aggregate_type, aggregate_id, last_sequence)
  VALUES (p_consumer_group, p_producer, p_aggregate_type, p_aggregate_id, 0)
  ON CONFLICT DO NOTHING;
  SELECT p.last_sequence INTO v_last FROM aml.inbox_position p
  WHERE p.consumer_group = p_consumer_group AND p.producer = p_producer
    AND p.aggregate_type = p_aggregate_type AND p.aggregate_id = p_aggregate_id
  FOR UPDATE;
  IF p_to_sequence IS NULL OR p_to_sequence <= v_last THEN
    RAISE EXCEPTION USING ERRCODE = 'MI002', MESSAGE = format('inbox_skip: stream is already at %s', v_last);
  END IF;
  INSERT INTO aml.inbox_skip (consumer_group, producer, aggregate_type, aggregate_id, from_sequence, to_sequence, reason)
  VALUES (p_consumer_group, p_producer, p_aggregate_type, p_aggregate_id, v_last, p_to_sequence, p_reason);
  UPDATE aml.inbox_position p SET last_sequence = p_to_sequence, last_event_id = NULL, updated_at = now()
  WHERE p.consumer_group = p_consumer_group AND p.producer = p_producer
    AND p.aggregate_type = p_aggregate_type AND p.aggregate_id = p_aggregate_id;
  RETURN v_last;
END $$;
-- +goose StatementEnd

-- Operator only: marks a dead letter handled (replayed, or judged harmless).
-- +goose StatementBegin
CREATE FUNCTION aml.inbox_resolve_dead_letter(p_id bigint, p_resolution text)
RETURNS void LANGUAGE plpgsql SET search_path = pg_catalog, aml AS $$
BEGIN
  UPDATE aml.inbox_dead_letter SET resolved_at = now(), resolution = p_resolution WHERE id = p_id;
  IF NOT FOUND THEN
    RAISE EXCEPTION USING ERRCODE = 'MI002', MESSAGE = format('dead letter %s does not exist', p_id);
  END IF;
END $$;
-- +goose StatementEnd

-- Deletes inbox rows older than p_older_than, at least 7 days (the topics'
-- retention): positions alone still refuse every redelivery after that.
-- Returns the number deleted.
-- +goose StatementBegin
CREATE FUNCTION aml.inbox_reap(p_older_than interval)
RETURNS bigint LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, aml AS $$
DECLARE
  v_n bigint;
BEGIN
  IF p_older_than < interval '7 days' THEN
    RAISE EXCEPTION USING ERRCODE = 'MI002', MESSAGE = 'inbox_reap: keep inbox rows at least 7 days';
  END IF;
  DELETE FROM aml.inbox WHERE applied_at < now() - p_older_than;
  GET DIAGNOSTICS v_n = ROW_COUNT;
  RETURN v_n;
END $$;
-- +goose StatementEnd

-- Grants. The app role writes only through inbox_apply, inbox_dead_letter
-- and inbox_reap and cannot touch the tables; the auditor reads everything.
-- inbox_skip and inbox_resolve_dead_letter stay with the owner.
REVOKE EXECUTE ON FUNCTION aml.inbox_guard(),
  aml.inbox_apply(text, uuid, text, text, text, bigint, text, text, integer, bigint, text),
  aml.inbox_dead_letter(text, text, integer, bigint, bytea, bytea, uuid, text, text, text, bigint, text, text, text),
  aml.inbox_skip(text, text, text, text, bigint, text),
  aml.inbox_resolve_dead_letter(bigint, text),
  aml.inbox_reap(interval) FROM PUBLIC;
GRANT USAGE ON SCHEMA aml TO mizan_aml_app, mizan_aml_auditor;
GRANT EXECUTE ON FUNCTION
  aml.inbox_apply(text, uuid, text, text, text, bigint, text, text, integer, bigint, text),
  aml.inbox_dead_letter(text, text, integer, bigint, bytea, bytea, uuid, text, text, text, bigint, text, text, text),
  aml.inbox_reap(interval) TO mizan_aml_app;
GRANT SELECT ON aml.inbox_position, aml.inbox, aml.inbox_dead_letter,
  aml.inbox_skip TO mizan_aml_auditor;
-- END inbox.SQL("aml")

-- ---------------------------------------------------------------------------
-- Audit log: staff actions on alerts (assign, close, escalate) and reads of
-- one alert. The engine's raise and extend are in alert_history instead, so
-- evaluation does not take the audit chain lock.
-- ---------------------------------------------------------------------------
-- BEGIN audit.SQL("aml")
-- Rendered from internal/platform/audit as of commit 416bf1b and pasted
-- verbatim. TestMigrationAuditBlockIsCurrent fails if it differs from
-- audit.SQL("aml"); a change to the audit package needs a new migration.
-- Shared audit log for schema aml, rendered by audit.SQL (internal/platform/audit).
-- Same design as the ledger's audit_log (migrations/ledger/00001): append-only,
-- hash-chained in commit order under a per-schema advisory lock, written only
-- through aml.audit(), verified by aml.verify_audit().
--
-- Expects the schema to exist, owned by the role running this migration, and
-- the roles mizan_aml_app and mizan_aml_auditor to exist.
-- Advisory lock key 5573782678761032633 is derived from the schema name (audit.LockKey).

CREATE TABLE aml.audit_log (
  seq       bigint      PRIMARY KEY,           -- assigned under the chain lock
  at        timestamptz NOT NULL DEFAULT now(),
  service   text        NOT NULL,
  actor     text        NOT NULL,
  action    text        NOT NULL CHECK (action ~ '^[a-z_]+\.[a-z_]+$'),
  subject   text        NOT NULL,              -- ids only, never PII
  details   jsonb       NOT NULL DEFAULT '{}',
  prev_hash bytea,
  hash      bytea       NOT NULL
);

-- +goose StatementBegin
CREATE FUNCTION aml.audit_row_hash(p_prev bytea, p aml.audit_log) RETURNS bytea
LANGUAGE sql IMMUTABLE SET search_path = pg_catalog, aml AS $$
  SELECT sha256(coalesce(p_prev, '\x'::bytea) || convert_to(concat_ws('|',
    p.seq, to_char(p.at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US'),
    p.service, p.actor, p.action, p.subject, p.details::text), 'UTF8'));
$$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE FUNCTION aml.audit_before_insert() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, aml AS $$
DECLARE
  v_last aml.audit_log;
BEGIN
  -- Held to commit, so rows join the chain in commit order. Under READ
  -- COMMITTED the next statement sees every row committed before the lock.
  PERFORM pg_advisory_xact_lock(5573782678761032633);
  SELECT * INTO v_last FROM aml.audit_log ORDER BY seq DESC LIMIT 1;
  NEW.seq       := coalesce(v_last.seq, 0) + 1;
  NEW.at        := now();
  NEW.prev_hash := v_last.hash;
  NEW.hash      := aml.audit_row_hash(NEW.prev_hash, NEW);
  RETURN NEW;
END $$;
-- +goose StatementEnd
CREATE TRIGGER audit_before_insert BEFORE INSERT ON aml.audit_log
  FOR EACH ROW EXECUTE FUNCTION aml.audit_before_insert();

-- Append-only, even for the table owner.
-- +goose StatementBegin
CREATE FUNCTION aml.audit_reject_change() RETURNS trigger
LANGUAGE plpgsql SET search_path = pg_catalog, aml AS $$
BEGIN
  RAISE EXCEPTION USING ERRCODE = 'ML014',
    MESSAGE = format('%s is append-only: %s is not allowed', TG_TABLE_NAME, TG_OP);
END $$;
-- +goose StatementEnd
CREATE TRIGGER audit_log_no_change BEFORE UPDATE OR DELETE ON aml.audit_log
  FOR EACH ROW EXECUTE FUNCTION aml.audit_reject_change();
CREATE TRIGGER audit_log_no_truncate BEFORE TRUNCATE ON aml.audit_log
  FOR EACH STATEMENT EXECUTE FUNCTION aml.audit_reject_change();

-- The service's way in: records the current identity (mizan.service,
-- mizan.actor), as set by db.WithIdentity. Raises if either is missing.
-- +goose StatementBegin
CREATE FUNCTION aml.audit(p_action text, p_subject text, p_details jsonb DEFAULT '{}')
RETURNS void LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, aml AS $$
DECLARE
  v_service text := nullif(current_setting('mizan.service', true), '');
  v_actor   text := nullif(current_setting('mizan.actor', true), '');
BEGIN
  IF v_service IS NULL OR v_service !~ '^[a-z][a-z0-9-]{1,30}$' THEN
    RAISE EXCEPTION USING ERRCODE = 'ML017', MESSAGE = 'mizan.service is not set or invalid';
  END IF;
  IF v_actor IS NULL OR v_actor !~ '^(user|customer|system):[A-Za-z0-9_.-]{1,64}$' THEN
    RAISE EXCEPTION USING ERRCODE = 'ML017', MESSAGE = 'mizan.actor is not set or invalid';
  END IF;
  INSERT INTO aml.audit_log (service, actor, action, subject, details)
  VALUES (v_service, v_actor, p_action, p_subject, coalesce(p_details, '{}'));
END $$;
-- +goose StatementEnd

-- One row per problem. Run as the read-only auditor role.
-- +goose StatementBegin
CREATE FUNCTION aml.verify_audit()
RETURNS TABLE (problem text, subject text)
LANGUAGE plpgsql STABLE SET search_path = pg_catalog, aml AS $$
DECLARE
  a      aml.audit_log;
  v_prev bytea;
  v_seen bigint := 0;
BEGIN
  FOR a IN SELECT * FROM aml.audit_log ORDER BY seq LOOP
    v_seen := v_seen + 1;
    IF a.seq <> v_seen OR a.prev_hash IS DISTINCT FROM v_prev
       OR a.hash <> aml.audit_row_hash(a.prev_hash, a) THEN
      problem := 'audit log chain broken'; subject := a.seq::text; RETURN NEXT;
    END IF;
    v_seen := a.seq;   -- resync, so one gap is one problem, not one per later row
    v_prev := a.hash;
  END LOOP;
END $$;
-- +goose StatementEnd

-- Grants. Nothing executes by default; the app role never gets INSERT.
REVOKE EXECUTE ON FUNCTION aml.audit_row_hash(bytea, aml.audit_log),
  aml.audit_before_insert(), aml.audit_reject_change(),
  aml.audit(text, text, jsonb), aml.verify_audit() FROM PUBLIC;
GRANT USAGE ON SCHEMA aml TO mizan_aml_app, mizan_aml_auditor;
GRANT SELECT ON aml.audit_log TO mizan_aml_app, mizan_aml_auditor;
GRANT EXECUTE ON FUNCTION aml.audit(text, text, jsonb) TO mizan_aml_app;
GRANT EXECUTE ON FUNCTION aml.verify_audit(),
  aml.audit_row_hash(bytea, aml.audit_log) TO mizan_aml_auditor;
-- END audit.SQL("aml")

-- ---------------------------------------------------------------------------
-- Grants. Nothing executes by default. The app inserts movements and moves
-- their state only; keeps the watermark and the cursor; inserts alerts and
-- updates their evidence (engine) or review (staff), which the triggers keep
-- apart; and never writes alert_history or the audit log directly, never
-- deletes anything.
-- ---------------------------------------------------------------------------
REVOKE EXECUTE ON ALL FUNCTIONS IN SCHEMA aml FROM PUBLIC;
GRANT USAGE ON SCHEMA aml TO mizan_aml_app, mizan_aml_reader, mizan_aml_auditor;
-- Called by the triggers, which run as the writing role.
GRANT EXECUTE ON FUNCTION aml.current_service(), aml.current_actor() TO mizan_aml_app;

GRANT SELECT ON aml.movements, aml.partition_progress, aml.engine_cursor, aml.alerts, aml.alert_history
  TO mizan_aml_app;
GRANT INSERT (id, payment_id, customer_id, account_ref, direction, channel, amount_minor, currency,
  occurred_at, counterparty_ref, payee_id, payee_created_at, source_event_id, kafka_topic, kafka_partition)
  ON aml.movements TO mizan_aml_app;
GRANT UPDATE (state) ON aml.movements TO mizan_aml_app;
GRANT INSERT (consumer_group, kafka_topic, kafka_partition, max_occurred_at) ON aml.partition_progress TO mizan_aml_app;
GRANT UPDATE (max_occurred_at, updated_at) ON aml.partition_progress TO mizan_aml_app;
GRANT UPDATE (evaluated, last_occurred_at, last_movement_id) ON aml.engine_cursor TO mizan_aml_app;
GRANT INSERT (id, rule, customer_id, customer_ids, window_start, window_end, evidence_ids,
  evidence_truncated, reason, version) ON aml.alerts TO mizan_aml_app;
GRANT UPDATE (customer_ids, window_start, window_end, evidence_ids, evidence_truncated, reason, version,
  status, assigned_to, close_reason) ON aml.alerts TO mizan_aml_app;

-- Reporting and audit: everything here is ids, amounts and codes.
GRANT SELECT ON aml.movements, aml.partition_progress, aml.engine_cursor, aml.alerts, aml.alert_history
  TO mizan_aml_reader, mizan_aml_auditor;

-- CONNECT for the group roles; the database name differs per environment.
-- +goose StatementBegin
DO $$
BEGIN
  EXECUTE format('GRANT CONNECT ON DATABASE %I TO mizan_aml_app, mizan_aml_reader, mizan_aml_auditor',
                 current_database());
END $$;
-- +goose StatementEnd

-- goose records the version in public.goose_db_version in this transaction.
RESET search_path;

-- +goose Down
-- Drops every AML object and the data in it. Only the owner can, and
-- production never runs a Down.
-- +goose StatementBegin
DO $$
BEGIN
  EXECUTE format('REVOKE CONNECT ON DATABASE %I FROM mizan_aml_app, mizan_aml_reader, mizan_aml_auditor',
                 current_database());
END $$;
-- +goose StatementEnd
DROP SCHEMA aml CASCADE;
