-- AML triage drafts, task P5.4 (the agent worker). Explained in
-- docs/design/aml-triage.md. Target: PostgreSQL 17. Applied by goose AS
-- mizan_aml_owner.
--
-- Numbered 00003 because 00002 is the STR workflow (P5.6, branch
-- p5/str-workflow); the two touch different objects and apply in either
-- order on a fresh database.
--
-- The triage worker (cmd/amltriage) reads an alert and its evidence, asks a
-- language model for an advisory draft (risk level, rationale citing
-- evidence ids, a recommended action from a fixed list, confidence),
-- validates the answer strictly and stores it here. A draft is advice for
-- the analyst. It never changes the alert: the worker's actor may not write
-- aml.alerts at all (trigger below), and the alert's review fields stay with
-- staff.
--
-- One row per (alert, alert version): the worker drafts each version of an
-- alert at most once. A refused row records an answer that failed
-- validation (or a prompt that failed the PII guard): it keeps the reason
-- code and the hashes, never the refused text.
--
-- aml.triage_budget counts model calls and tokens per UTC day, so the daily
-- cap holds across restarts and replicas.
--
-- SQLSTATE added (domain aml.mizan, internal/aml/store):
--   MA011  triage: the triage actor may not write alerts, a draft names a
--          version the alert does not have yet, or a budget counter would
--          go backwards

-- +goose Up
-- +goose StatementBegin
DO $$
BEGIN
  IF current_user <> 'mizan_aml_owner' THEN
    RAISE EXCEPTION 'aml migrations must run as mizan_aml_owner, not %', current_user;
  END IF;
END $$;
-- +goose StatementEnd
SET LOCAL search_path = pg_catalog, aml;

CREATE TYPE aml.triage_outcome AS ENUM ('drafted', 'refused');
CREATE TYPE aml.triage_risk AS ENUM ('low', 'medium', 'high');
CREATE TYPE aml.triage_action AS ENUM ('close_false_positive', 'close_low_risk', 'needs_review', 'escalate');

CREATE TABLE aml.triage_drafts (
  id                 bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  alert_id           text COLLATE "C" NOT NULL REFERENCES aml.alerts (id),
  alert_version      integer NOT NULL CHECK (alert_version >= 1),
  outcome            aml.triage_outcome NOT NULL,
  risk_level         aml.triage_risk,
  recommended_action aml.triage_action,
  confidence         numeric(4, 3) CHECK (confidence BETWEEN 0 AND 1),
  -- [{"point": text, "evidence_ids": [movement id, ...]}, ...]: the model's
  -- points, validated, with the evidence references mapped back to ids.
  rationale          jsonb CHECK (rationale IS NULL OR jsonb_typeof(rationale) = 'array'),
  -- The opaque references the prompt used, to the ids they stand for
  -- ({"E1": "<payment>:in", "C1": "<customer id>", ...}). Ids only.
  refs               jsonb NOT NULL DEFAULT '{}' CHECK (jsonb_typeof(refs) = 'object'),
  refusal_code       text CHECK (refusal_code ~ '^[a-z_]{1,40}$'),
  model              text NOT NULL CHECK (model ~ '^[A-Za-z0-9_.:/-]{1,100}$'),
  prompt_version     text NOT NULL CHECK (prompt_version ~ '^[a-z0-9_.-]{1,40}$'),
  prompt_sha256      bytea CHECK (length(prompt_sha256) = 32),
  response_sha256    bytea CHECK (length(response_sha256) = 32),
  latency_ms         integer NOT NULL CHECK (latency_ms >= 0),
  attempts           smallint NOT NULL CHECK (attempts BETWEEN 0 AND 20),
  prompt_tokens      integer NOT NULL CHECK (prompt_tokens >= 0),
  completion_tokens  integer NOT NULL CHECK (completion_tokens >= 0),
  service            text NOT NULL,
  actor              text NOT NULL,
  created_at         timestamptz NOT NULL DEFAULT now(),
  CONSTRAINT triage_drafts_once UNIQUE (alert_id, alert_version),
  CONSTRAINT triage_drafts_drafted CHECK (outcome <> 'drafted' OR (
    risk_level IS NOT NULL AND recommended_action IS NOT NULL AND confidence IS NOT NULL
    AND rationale IS NOT NULL AND prompt_sha256 IS NOT NULL AND response_sha256 IS NOT NULL
    AND refusal_code IS NULL AND attempts >= 1)),
  CONSTRAINT triage_drafts_refused CHECK (outcome <> 'refused' OR (
    refusal_code IS NOT NULL AND risk_level IS NULL AND recommended_action IS NULL
    AND confidence IS NULL AND rationale IS NULL)),
  CONSTRAINT triage_drafts_called CHECK (attempts = 0 OR prompt_sha256 IS NOT NULL)
);
CREATE INDEX triage_drafts_alert ON aml.triage_drafts (alert_id, alert_version DESC);

-- Who wrote it comes from the transaction's identity, and the version must
-- exist: a draft is never ahead of its alert.
-- +goose StatementBegin
CREATE FUNCTION aml.triage_drafts_before_insert() RETURNS trigger
LANGUAGE plpgsql SET search_path = pg_catalog, aml AS $$
DECLARE
  v_version integer;
BEGIN
  SELECT version INTO v_version FROM aml.alerts WHERE id = NEW.alert_id;
  IF v_version IS NOT NULL AND NEW.alert_version > v_version THEN
    RAISE EXCEPTION USING ERRCODE = 'MA011',
      MESSAGE = format('triage draft for %s names version %s; the alert is at %s', NEW.alert_id, NEW.alert_version, v_version);
  END IF;
  NEW.service := aml.current_service();
  NEW.actor := aml.current_actor();
  NEW.created_at := now();
  RETURN NEW;
END $$;
-- +goose StatementEnd
CREATE TRIGGER triage_drafts_before_insert BEFORE INSERT ON aml.triage_drafts
  FOR EACH ROW EXECUTE FUNCTION aml.triage_drafts_before_insert();
CREATE TRIGGER triage_drafts_no_change BEFORE UPDATE OR DELETE ON aml.triage_drafts
  FOR EACH ROW EXECUTE FUNCTION aml.reject_change();
CREATE TRIGGER triage_drafts_no_truncate BEFORE TRUNCATE ON aml.triage_drafts
  FOR EACH STATEMENT EXECUTE FUNCTION aml.reject_change();

-- The triage worker writes as system:aml-triage. Whatever its code does, it
-- cannot raise, extend or review an alert: a draft is advice only.
-- +goose StatementBegin
CREATE FUNCTION aml.alerts_triage_guard() RETURNS trigger
LANGUAGE plpgsql SET search_path = pg_catalog, aml AS $$
BEGIN
  IF nullif(current_setting('mizan.actor', true), '') = 'system:aml-triage' THEN
    RAISE EXCEPTION USING ERRCODE = 'MA011', MESSAGE = 'the triage worker may not change alerts';
  END IF;
  RETURN NEW;
END $$;
-- +goose StatementEnd
CREATE TRIGGER alerts_triage_guard BEFORE INSERT OR UPDATE ON aml.alerts
  FOR EACH ROW EXECUTE FUNCTION aml.alerts_triage_guard();

-- Daily usage. Counters only go up.
CREATE TABLE aml.triage_budget (
  day        date PRIMARY KEY,
  calls      integer NOT NULL DEFAULT 0 CHECK (calls >= 0),
  tokens     bigint NOT NULL DEFAULT 0 CHECK (tokens >= 0),
  updated_at timestamptz NOT NULL DEFAULT now()
);

-- +goose StatementBegin
CREATE FUNCTION aml.triage_budget_guard() RETURNS trigger
LANGUAGE plpgsql SET search_path = pg_catalog, aml AS $$
BEGIN
  IF TG_OP = 'DELETE' OR NEW.day <> OLD.day OR NEW.calls < OLD.calls OR NEW.tokens < OLD.tokens THEN
    RAISE EXCEPTION USING ERRCODE = 'MA011', MESSAGE = 'triage budget counters only go up';
  END IF;
  NEW.updated_at := now();
  RETURN NEW;
END $$;
-- +goose StatementEnd
CREATE TRIGGER triage_budget_guard BEFORE UPDATE OR DELETE ON aml.triage_budget
  FOR EACH ROW EXECUTE FUNCTION aml.triage_budget_guard();
CREATE TRIGGER triage_budget_no_truncate BEFORE TRUNCATE ON aml.triage_budget
  FOR EACH STATEMENT EXECUTE FUNCTION aml.reject_change();

-- Grants. The app inserts drafts (never updates them) and keeps the budget.
-- The reader and auditor see drafts: ids, codes, numbers and the model's
-- validated points, which are built from ids and amounts only.
REVOKE EXECUTE ON FUNCTION aml.triage_drafts_before_insert(), aml.alerts_triage_guard(),
  aml.triage_budget_guard() FROM PUBLIC;
GRANT SELECT ON aml.triage_drafts, aml.triage_budget TO mizan_aml_app, mizan_aml_reader, mizan_aml_auditor;
GRANT INSERT (alert_id, alert_version, outcome, risk_level, recommended_action, confidence, rationale, refs,
  refusal_code, model, prompt_version, prompt_sha256, response_sha256, latency_ms, attempts, prompt_tokens,
  completion_tokens) ON aml.triage_drafts TO mizan_aml_app;
GRANT INSERT (day, calls, tokens) ON aml.triage_budget TO mizan_aml_app;
GRANT UPDATE (calls, tokens) ON aml.triage_budget TO mizan_aml_app;

RESET search_path;

-- +goose Down
-- +goose StatementBegin
DO $$
BEGIN
  IF current_user <> 'mizan_aml_owner' THEN
    RAISE EXCEPTION 'aml migrations must run as mizan_aml_owner, not %', current_user;
  END IF;
END $$;
-- +goose StatementEnd
DROP TRIGGER alerts_triage_guard ON aml.alerts;
DROP FUNCTION aml.alerts_triage_guard();
DROP TABLE aml.triage_budget;
DROP FUNCTION aml.triage_budget_guard();
DROP TABLE aml.triage_drafts;
DROP FUNCTION aml.triage_drafts_before_insert();
DROP TYPE aml.triage_action;
DROP TYPE aml.triage_risk;
DROP TYPE aml.triage_outcome;
