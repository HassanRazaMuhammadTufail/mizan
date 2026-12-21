-- Least-privilege role for the AML triage worker (cmd/amltriage), task P5.4.
-- Explained in docs/design/aml-triage.md. Target: PostgreSQL 17. Applied by
-- goose AS mizan_aml_owner. The role itself (NOLOGIN group
-- mizan_aml_triage) is created by deploy/postgres/init/06-aml-roles.sql.
--
-- The worker used mizan_aml_app, so only the MA011 trigger kept it off
-- alerts. With its own role it has no write privilege on alerts at all; the
-- trigger stays as defence in depth (a login that is also a member of
-- mizan_aml_app would still be stopped by it).
--
--   reads    alerts and movements (the evidence), triage_drafts and
--            triage_budget (what is pending, today's usage)
--   writes   INSERT triage_drafts (the same columns as the app), INSERT and
--            UPDATE (calls, tokens) on triage_budget
--   audit    EXECUTE aml.audit, so each draft is audited; no access to
--            audit_log itself
--   nothing  UPDATE or DELETE on alerts or drafts, alert_history, the
--            inbox, the engine cursor, audit_log. The STR tables
--            (P5.6, 00002) are not granted, and default privileges give
--            nothing to this role.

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

GRANT USAGE ON SCHEMA aml TO mizan_aml_triage;
-- Called by the drafts trigger and by the audit function, as the writing role.
GRANT EXECUTE ON FUNCTION aml.current_service(), aml.current_actor(),
  aml.audit(text, text, jsonb) TO mizan_aml_triage;

GRANT SELECT ON aml.alerts, aml.movements, aml.triage_drafts, aml.triage_budget TO mizan_aml_triage;
GRANT INSERT (alert_id, alert_version, outcome, risk_level, recommended_action, confidence, rationale, refs,
  refusal_code, model, prompt_version, prompt_sha256, response_sha256, latency_ms, attempts, prompt_tokens,
  completion_tokens) ON aml.triage_drafts TO mizan_aml_triage;
GRANT INSERT (day, calls, tokens) ON aml.triage_budget TO mizan_aml_triage;
GRANT UPDATE (calls, tokens) ON aml.triage_budget TO mizan_aml_triage;

-- +goose StatementBegin
DO $$
BEGIN
  EXECUTE format('GRANT CONNECT ON DATABASE %I TO mizan_aml_triage', current_database());
END $$;
-- +goose StatementEnd

RESET search_path;

-- +goose Down
-- +goose StatementBegin
DO $$
BEGIN
  IF current_user <> 'mizan_aml_owner' THEN
    RAISE EXCEPTION 'aml migrations must run as mizan_aml_owner, not %', current_user;
  END IF;
  EXECUTE format('REVOKE CONNECT ON DATABASE %I FROM mizan_aml_triage', current_database());
END $$;
-- +goose StatementEnd
REVOKE ALL ON aml.alerts, aml.movements, aml.triage_drafts, aml.triage_budget FROM mizan_aml_triage;
REVOKE EXECUTE ON FUNCTION aml.current_service(), aml.current_actor(),
  aml.audit(text, text, jsonb) FROM mizan_aml_triage;
REVOKE USAGE ON SCHEMA aml FROM mizan_aml_triage;
