-- Suspicious transaction report (STR) cases, task P5.6 part 2. Explained in
-- docs/design/aml.md ("STR cases") and docs/design/goaml-export.md. Target:
-- PostgreSQL 17. Applied by goose AS mizan_aml_owner.
--
-- An analyst drafts an STR from an escalated alert; a compliance officer who
-- is not the drafter approves or rejects it; an approved STR is exported as
-- a goAML-style file, and each export is recorded with the SHA-256 of the
-- file. The state machine lives in the triggers below, so a direct UPDATE by
-- the app role is held to the same rules as the service:
--
--   (none)   --draft (staff, alert escalated, no live STR)--> drafted
--   drafted  --approve (compliance officer, not the drafter)--> approved
--   drafted  --reject  (compliance officer, not the drafter)--> rejected
--   drafted  --withdraw (the drafter)-->                        withdrawn
--   approved --withdraw (compliance officer)-->                 withdrawn
--   approved --first export (compliance officer)-->             exported
--   exported --export again (compliance officer, same bytes)--> exported
--
-- rejected, withdrawn and exported are final. "Live" means drafted,
-- approved or exported: at most one per alert, and while one exists the
-- alert cannot be closed (MA007). After a rejection or withdrawal the alert,
-- still escalated, may be closed with a reason code or drafted again.
--
-- Who is a compliance officer: aml.compliance_officers, written only by the
-- owner (an operator, through a migration or a runbook), read by the app.
-- Kong passes the service only x-mizan-actor, not the staff member's roles,
-- so the backend cannot see the Keycloak role; this register is the
-- database's own answer (docs/design/aml.md, "Who may approve").
--
-- Every change to a case and every export is written to the hash-chained
-- audit log by the triggers themselves (aml.audit), so no write path skips
-- it. The narrative is the only free text in the AML database: it is never
-- copied into the audit log, history or any log line, and the reader role
-- cannot select it.
--
-- SQLSTATEs added (domain aml.mizan, internal/aml/store):
--   MA006  STR state or field change not allowed
--   MA007  the alert has a live STR (closing it, or a second draft)
--   MA008  separation of duties: the drafter may not approve or reject; only
--          the drafter withdraws a draft
--   MA009  not a compliance officer (or not staff)
--   MA010  an export differs from an earlier export of the same STR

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

-- ---------------------------------------------------------------------------
-- The compliance officer register. Owner-only writes; revoking sets
-- revoked_at (rows are kept: they explain past approvals).
-- ---------------------------------------------------------------------------
CREATE TABLE aml.compliance_officers (
  actor      text PRIMARY KEY CHECK (actor ~ '^user:[A-Za-z0-9_.-]{1,64}$'),
  granted_by text NOT NULL DEFAULT session_user,
  granted_at timestamptz NOT NULL DEFAULT now(),
  revoked_at timestamptz
);

-- +goose StatementBegin
CREATE FUNCTION aml.is_compliance_officer(p_actor text) RETURNS boolean
LANGUAGE sql STABLE SET search_path = pg_catalog, aml AS $$
  SELECT EXISTS (SELECT 1 FROM aml.compliance_officers c WHERE c.actor = p_actor AND c.revoked_at IS NULL);
$$;
-- +goose StatementEnd

-- ---------------------------------------------------------------------------
-- STR cases.
-- ---------------------------------------------------------------------------
CREATE TYPE aml.str_state AS ENUM ('drafted', 'approved', 'rejected', 'withdrawn', 'exported');
CREATE TYPE aml.str_end_reason AS ENUM ('insufficient_evidence', 'not_suspicious', 'needs_rework',
  'duplicate', 'drafted_in_error');

CREATE TABLE aml.strs (
  id           uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  alert_id     text COLLATE "C" NOT NULL REFERENCES aml.alerts (id),
  -- The report indicator, e.g. STRUCTURING (goaml.validIndicator's rule).
  typology     text NOT NULL CHECK (typology ~ '^[A-Z0-9_]{1,20}$'),
  -- The analyst's narrative. Free text: newline and tab are the only
  -- control characters allowed (the goAML builder refuses the others).
  narrative    text NOT NULL CHECK (length(narrative) BETWEEN 1 AND 3000
                 AND narrative !~ '[\x01-\x08\x0b\x0c\x0e-\x1f\x7f]' AND btrim(narrative) <> ''),
  -- Snapshots at draft time, so the export does not move when the engine
  -- later extends the alert: its reason and its evidence (movement ids).
  alert_reason text NOT NULL CHECK (length(alert_reason) BETWEEN 1 AND 500),
  evidence_ids text[] NOT NULL CHECK (cardinality(evidence_ids) BETWEEN 1 AND 10000),
  state        aml.str_state NOT NULL DEFAULT 'drafted',
  drafted_by   text NOT NULL,
  drafted_at   timestamptz NOT NULL DEFAULT now(),
  approved_by  text,
  approved_at  timestamptz,
  decided_by   text,          -- who rejected or withdrew it
  decided_at   timestamptz,
  end_reason   aml.str_end_reason,
  exported_at  timestamptz,   -- the first export
  updated_at   timestamptz NOT NULL DEFAULT now(),
  CONSTRAINT strs_four_eyes CHECK (approved_by IS NULL OR approved_by <> drafted_by),
  CONSTRAINT strs_approved CHECK ((approved_by IS NULL) = (approved_at IS NULL)
    AND (state NOT IN ('approved', 'exported') OR approved_by IS NOT NULL)),
  CONSTRAINT strs_decided CHECK ((state IN ('rejected', 'withdrawn')) = (decided_by IS NOT NULL)
    AND (decided_by IS NULL) = (decided_at IS NULL) AND (decided_by IS NULL) = (end_reason IS NULL)),
  CONSTRAINT strs_exported CHECK ((state = 'exported') = (exported_at IS NOT NULL))
);
CREATE UNIQUE INDEX strs_one_live_per_alert ON aml.strs (alert_id)
  WHERE state IN ('drafted', 'approved', 'exported');
CREATE INDEX strs_newest ON aml.strs (drafted_at DESC, id);

-- Exports: one row per file handed out. The XML itself is not kept (it is
-- rebuilt, byte for byte, from the case and the movements); its hash is.
CREATE TABLE aml.str_exports (
  id          bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  str_id      uuid NOT NULL REFERENCES aml.strs (id),
  xml_sha256  bytea NOT NULL CHECK (length(xml_sha256) = 32),
  xml_bytes   integer NOT NULL CHECK (xml_bytes > 0),
  exported_by text NOT NULL,
  exported_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX str_exports_str ON aml.str_exports (str_id, id);

-- +goose StatementBegin
CREATE FUNCTION aml.strs_before_insert() RETURNS trigger
LANGUAGE plpgsql SET search_path = pg_catalog, aml AS $$
DECLARE
  v_actor  text := aml.current_actor();
  v_status aml.alert_status;
  v_found  integer;
BEGIN
  IF v_actor !~ '^user:' THEN
    RAISE EXCEPTION USING ERRCODE = 'MA009', MESSAGE = 'only staff draft an STR';
  END IF;
  IF NEW.state <> 'drafted' OR (NEW.approved_by, NEW.approved_at, NEW.decided_by, NEW.decided_at,
      NEW.end_reason, NEW.exported_at) IS DISTINCT FROM (NULL, NULL, NULL, NULL, NULL, NULL) THEN
    RAISE EXCEPTION USING ERRCODE = 'MA006', MESSAGE = 'an STR starts drafted';
  END IF;
  -- FOR SHARE: a concurrent close of the alert waits for this draft, and
  -- then sees it (and refuses, MA007).
  SELECT a.status INTO v_status FROM aml.alerts a WHERE a.id = NEW.alert_id FOR SHARE;
  IF v_status IS DISTINCT FROM 'escalated' THEN
    RAISE EXCEPTION USING ERRCODE = 'MA006',
      MESSAGE = format('alert %s is %s: an STR is drafted from an escalated alert', NEW.alert_id, v_status);
  END IF;
  SELECT count(*) INTO v_found FROM aml.movements m WHERE m.id = ANY (NEW.evidence_ids);
  IF v_found <> cardinality(NEW.evidence_ids)
     OR cardinality(NEW.evidence_ids) <> (SELECT count(DISTINCT e) FROM unnest(NEW.evidence_ids) e) THEN
    RAISE EXCEPTION USING ERRCODE = 'MA006', MESSAGE = 'STR evidence must be distinct stored movements';
  END IF;
  NEW.drafted_by := v_actor;
  NEW.drafted_at := now();
  NEW.updated_at := now();
  RETURN NEW;
END $$;
-- +goose StatementEnd
CREATE TRIGGER strs_before_insert BEFORE INSERT ON aml.strs
  FOR EACH ROW EXECUTE FUNCTION aml.strs_before_insert();

-- +goose StatementBegin
CREATE FUNCTION aml.strs_before_update() RETURNS trigger
LANGUAGE plpgsql SET search_path = pg_catalog, aml AS $$
DECLARE
  v_actor text := aml.current_actor();
  v_co    boolean := aml.is_compliance_officer(v_actor);
BEGIN
  IF (NEW.id, NEW.alert_id, NEW.typology, NEW.narrative, NEW.alert_reason, NEW.evidence_ids,
      NEW.drafted_by, NEW.drafted_at) IS DISTINCT FROM
     (OLD.id, OLD.alert_id, OLD.typology, OLD.narrative, OLD.alert_reason, OLD.evidence_ids,
      OLD.drafted_by, OLD.drafted_at) THEN
    RAISE EXCEPTION USING ERRCODE = 'MA006', MESSAGE = format('STR %s: its content never changes', OLD.id);
  END IF;
  -- Who and when are the trigger's, never the caller's.
  NEW.approved_by := OLD.approved_by; NEW.approved_at := OLD.approved_at;
  NEW.decided_by := OLD.decided_by;   NEW.decided_at := OLD.decided_at;
  NEW.exported_at := OLD.exported_at;
  IF OLD.state = 'drafted' AND NEW.state IN ('approved', 'rejected') THEN
    IF v_actor = OLD.drafted_by THEN
      RAISE EXCEPTION USING ERRCODE = 'MA008', MESSAGE = format('STR %s: the drafter may not decide it', OLD.id);
    END IF;
    IF NOT v_co THEN
      RAISE EXCEPTION USING ERRCODE = 'MA009', MESSAGE = format('STR %s: only a compliance officer decides it', OLD.id);
    END IF;
    IF NEW.state = 'approved' THEN
      IF NEW.end_reason IS NOT NULL THEN
        RAISE EXCEPTION USING ERRCODE = 'MA006', MESSAGE = format('STR %s: approval takes no reason', OLD.id);
      END IF;
      NEW.approved_by := v_actor; NEW.approved_at := now();
    ELSE
      NEW.decided_by := v_actor; NEW.decided_at := now();
    END IF;
  ELSIF OLD.state = 'drafted' AND NEW.state = 'withdrawn' THEN
    IF v_actor <> OLD.drafted_by THEN
      RAISE EXCEPTION USING ERRCODE = 'MA008', MESSAGE = format('STR %s: only the drafter withdraws a draft', OLD.id);
    END IF;
    NEW.decided_by := v_actor; NEW.decided_at := now();
  ELSIF OLD.state = 'approved' AND NEW.state = 'withdrawn' THEN
    IF NOT v_co THEN
      RAISE EXCEPTION USING ERRCODE = 'MA009', MESSAGE = format('STR %s: only a compliance officer withdraws an approved STR', OLD.id);
    END IF;
    NEW.decided_by := v_actor; NEW.decided_at := now();
  ELSIF OLD.state = 'approved' AND NEW.state = 'exported' THEN
    IF NOT v_co THEN
      RAISE EXCEPTION USING ERRCODE = 'MA009', MESSAGE = format('STR %s: only a compliance officer exports it', OLD.id);
    END IF;
    IF NOT EXISTS (SELECT 1 FROM aml.str_exports x WHERE x.str_id = OLD.id) THEN
      RAISE EXCEPTION USING ERRCODE = 'MA006', MESSAGE = format('STR %s: exported needs a recorded export', OLD.id);
    END IF;
    NEW.exported_at := now();
  ELSE
    RAISE EXCEPTION USING ERRCODE = 'MA006',
      MESSAGE = format('STR %s is %s: %s is not allowed', OLD.id, OLD.state, NEW.state);
  END IF;
  IF (NEW.state IN ('rejected', 'withdrawn')) <> (NEW.end_reason IS NOT NULL) THEN
    RAISE EXCEPTION USING ERRCODE = 'MA006', MESSAGE = format('STR %s: rejecting or withdrawing takes a reason code', OLD.id);
  END IF;
  NEW.updated_at := now();
  RETURN NEW;
END $$;
-- +goose StatementEnd
CREATE TRIGGER strs_before_update BEFORE UPDATE ON aml.strs
  FOR EACH ROW EXECUTE FUNCTION aml.strs_before_update();

-- Audit: every change, from the trigger, with ids and codes only (never the
-- narrative). aml.audit takes the identity from the transaction.
-- +goose StatementBegin
CREATE FUNCTION aml.strs_after_change() RETURNS trigger
LANGUAGE plpgsql SET search_path = pg_catalog, aml AS $$
BEGIN
  IF TG_OP = 'INSERT' THEN
    PERFORM aml.audit('str.drafted', NEW.id::text, jsonb_build_object('alert_id', NEW.alert_id,
      'typology', NEW.typology, 'evidence', cardinality(NEW.evidence_ids)));
  ELSE
    PERFORM aml.audit('str.' || NEW.state::text, NEW.id::text, jsonb_build_object('alert_id', NEW.alert_id,
      'from', OLD.state::text, 'to', NEW.state::text, 'end_reason', NEW.end_reason::text));
  END IF;
  RETURN NULL;
END $$;
-- +goose StatementEnd
CREATE TRIGGER strs_after_change AFTER INSERT OR UPDATE ON aml.strs
  FOR EACH ROW EXECUTE FUNCTION aml.strs_after_change();

-- +goose StatementBegin
CREATE FUNCTION aml.str_exports_before_insert() RETURNS trigger
LANGUAGE plpgsql SET search_path = pg_catalog, aml AS $$
DECLARE
  v_actor text := aml.current_actor();
  v_state aml.str_state;
  v_first bytea;
BEGIN
  SELECT s.state INTO v_state FROM aml.strs s WHERE s.id = NEW.str_id FOR UPDATE;
  IF v_state IS NULL OR v_state NOT IN ('approved', 'exported') THEN
    RAISE EXCEPTION USING ERRCODE = 'MA006',
      MESSAGE = format('STR %s is %s: only an approved STR is exported', NEW.str_id, v_state);
  END IF;
  IF NOT aml.is_compliance_officer(v_actor) THEN
    RAISE EXCEPTION USING ERRCODE = 'MA009', MESSAGE = format('STR %s: only a compliance officer exports it', NEW.str_id);
  END IF;
  SELECT x.xml_sha256 INTO v_first FROM aml.str_exports x WHERE x.str_id = NEW.str_id ORDER BY x.id LIMIT 1;
  IF v_first IS NOT NULL AND v_first <> NEW.xml_sha256 THEN
    RAISE EXCEPTION USING ERRCODE = 'MA010', MESSAGE = format('STR %s: this export differs from the first', NEW.str_id);
  END IF;
  NEW.exported_by := v_actor;
  NEW.exported_at := now();
  PERFORM aml.audit('str.export_recorded', NEW.str_id::text, jsonb_build_object(
    'sha256', encode(NEW.xml_sha256, 'hex'), 'bytes', NEW.xml_bytes, 'repeat', v_first IS NOT NULL));
  RETURN NEW;
END $$;
-- +goose StatementEnd
CREATE TRIGGER str_exports_before_insert BEFORE INSERT ON aml.str_exports
  FOR EACH ROW EXECUTE FUNCTION aml.str_exports_before_insert();

CREATE TRIGGER strs_no_delete BEFORE DELETE ON aml.strs
  FOR EACH ROW EXECUTE FUNCTION aml.reject_change();
CREATE TRIGGER strs_no_truncate BEFORE TRUNCATE ON aml.strs
  FOR EACH STATEMENT EXECUTE FUNCTION aml.reject_change();
CREATE TRIGGER str_exports_no_change BEFORE UPDATE OR DELETE ON aml.str_exports
  FOR EACH ROW EXECUTE FUNCTION aml.reject_change();
CREATE TRIGGER str_exports_no_truncate BEFORE TRUNCATE ON aml.str_exports
  FOR EACH STATEMENT EXECUTE FUNCTION aml.reject_change();

-- ---------------------------------------------------------------------------
-- Alerts: an escalated alert may now be closed with a reason code, but only
-- while it has no live STR (MA007). Otherwise as in 00001.
-- ---------------------------------------------------------------------------
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION aml.alerts_before_update() RETURNS trigger
LANGUAGE plpgsql SET search_path = pg_catalog, aml AS $$
DECLARE
  v_engine boolean := NEW.version IS DISTINCT FROM OLD.version;
BEGIN
  IF (NEW.id, NEW.rule, NEW.customer_id, NEW.created_at) IS DISTINCT FROM
     (OLD.id, OLD.rule, OLD.customer_id, OLD.created_at) THEN
    RAISE EXCEPTION USING ERRCODE = 'MA002', MESSAGE = format('alert %s: id, rule, lead customer and creation time never change', OLD.id);
  END IF;
  IF v_engine THEN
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
    IF (NEW.customer_ids, NEW.window_start, NEW.window_end, NEW.evidence_ids, NEW.evidence_truncated, NEW.reason)
       IS DISTINCT FROM
       (OLD.customer_ids, OLD.window_start, OLD.window_end, OLD.evidence_ids, OLD.evidence_truncated, OLD.reason) THEN
      RAISE EXCEPTION USING ERRCODE = 'MA002', MESSAGE = format('alert %s: evidence changes only with a new version', OLD.id);
    END IF;
    IF NOT ((OLD.status IN ('open', 'under_review') AND NEW.status IN ('under_review', 'closed_no_action', 'escalated'))
            OR (OLD.status = 'escalated' AND NEW.status = 'closed_no_action')) THEN
      RAISE EXCEPTION USING ERRCODE = 'MA001',
        MESSAGE = format('alert %s is %s: %s is not allowed', OLD.id, OLD.status, NEW.status);
    END IF;
    IF NEW.status <> 'under_review' AND NEW.assigned_to IS DISTINCT FROM OLD.assigned_to THEN
      RAISE EXCEPTION USING ERRCODE = 'MA001', MESSAGE = format('alert %s: assigning puts it under review', OLD.id);
    END IF;
    IF OLD.status = 'escalated' AND EXISTS (SELECT 1 FROM aml.strs s WHERE s.alert_id = OLD.id
                                             AND s.state IN ('drafted', 'approved', 'exported')) THEN
      RAISE EXCEPTION USING ERRCODE = 'MA007', MESSAGE = format('alert %s has a live STR', OLD.id);
    END IF;
  END IF;
  NEW.updated_at := now();
  RETURN NEW;
END $$;
-- +goose StatementEnd

-- ---------------------------------------------------------------------------
-- Grants. The app drafts (content columns only; who and when come from the
-- trigger), moves the state with a reason code, and records exports. It
-- never writes the register, never deletes. The reader sees cases without
-- the narrative; the auditor sees everything.
-- ---------------------------------------------------------------------------
REVOKE EXECUTE ON ALL FUNCTIONS IN SCHEMA aml FROM PUBLIC;
GRANT EXECUTE ON FUNCTION aml.current_service(), aml.current_actor(), aml.is_compliance_officer(text)
  TO mizan_aml_app;
GRANT SELECT ON aml.compliance_officers, aml.strs, aml.str_exports TO mizan_aml_app, mizan_aml_auditor;
GRANT INSERT (alert_id, typology, narrative, alert_reason, evidence_ids) ON aml.strs TO mizan_aml_app;
GRANT UPDATE (state, end_reason) ON aml.strs TO mizan_aml_app;
GRANT INSERT (str_id, xml_sha256, xml_bytes) ON aml.str_exports TO mizan_aml_app;
GRANT SELECT ON aml.compliance_officers, aml.str_exports TO mizan_aml_reader;
GRANT SELECT (id, alert_id, typology, evidence_ids, state, drafted_by, drafted_at, approved_by, approved_at,
  decided_by, decided_at, end_reason, exported_at, updated_at) ON aml.strs TO mizan_aml_reader;

RESET search_path;

-- +goose Down
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION aml.alerts_before_update() RETURNS trigger
LANGUAGE plpgsql SET search_path = pg_catalog, aml AS $$
DECLARE
  v_engine boolean := NEW.version IS DISTINCT FROM OLD.version;
BEGIN
  IF (NEW.id, NEW.rule, NEW.customer_id, NEW.created_at) IS DISTINCT FROM
     (OLD.id, OLD.rule, OLD.customer_id, OLD.created_at) THEN
    RAISE EXCEPTION USING ERRCODE = 'MA002', MESSAGE = format('alert %s: id, rule, lead customer and creation time never change', OLD.id);
  END IF;
  IF v_engine THEN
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
DROP TABLE aml.str_exports;
DROP TABLE aml.strs;
DROP TABLE aml.compliance_officers;
DROP FUNCTION aml.str_exports_before_insert();
DROP FUNCTION aml.strs_after_change();
DROP FUNCTION aml.strs_before_update();
DROP FUNCTION aml.strs_before_insert();
DROP FUNCTION aml.is_compliance_officer(text);
DROP TYPE aml.str_end_reason;
DROP TYPE aml.str_state;
