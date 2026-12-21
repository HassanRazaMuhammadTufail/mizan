# AML triage worker (P5.4)

The triage worker drafts an advisory triage of each AML alert for the
analyst: a risk level, a few rationale points that cite the alert's
evidence, a recommended action from a fixed list and a confidence. **A human
decides.** The draft never changes the alert, and nothing is done
automatically on its recommendation.

```
aml.alerts (open / under_review, version v, no draft for v)
      │  PendingTriage
      ▼
 BuildPrompt ── ids → opaque references (E1, C1, X1, P1) ──► CheckPrompt (PII guard, fail closed)
      │                                                         │ refused: draft "prompt_guard", nothing sent
      ▼
 breaker? budget? ──► Model.Complete (timeout, retries with backoff)
      │                       │ transient after retries: alert left for the next pass
      ▼                       │ account error (bad key, no balance): pass stops
 Validate (strict) ───────────┘
      │ ok: draft "drafted"           │ refused: draft "refused" + code, refused text not kept
      ▼                               ▼
 aml.triage_drafts (one row per alert version) + audit row ──► GetTriageDraft (console staff)
```

| Piece | Where |
|---|---|
| Worker, prompt, guard, validation, breaker | `internal/aml/triage` |
| DeepSeek adapter / fake model | `internal/aml/triage/deepseek.go`, `fake.go` |
| Binary | `cmd/amltriage` |
| Schema | `migrations/aml/00003_triage_drafts.sql` |
| Store | `internal/aml/store/triage.go`, `queries/triage.sql` |
| Staff read | `AmlService.GetTriageDraft` (`proto/mizan/aml/v1/aml.proto`) |

## Model provider: DeepSeek, behind an interface

The architect's decision is DeepSeek, through its OpenAI-compatible chat
completions API (`POST {base}/chat/completions`, bearer key, `response_format:
{"type": "json_object"}`, temperature 0, thinking disabled, non-streaming).
Conditions that are part of the decision:

- **The provider is an adapter.** The worker sees only `triage.Model`
  (`Name`, `Complete`). `triage.DeepSeek` is one adapter, `triage.Fake` the
  deterministic stand-in for tests and local runs. Switching provider is
  configuration (`TRIAGE_MODEL`, `DEEPSEEK_BASE_URL`, `DEEPSEEK_MODEL`) plus,
  for a provider with another API shape, one new adapter. Every draft
  records the model name and prompt version.
- **Data residency.** DeepSeek is an offshore provider. A regulated UAE bank
  would need a data-residency and outsourcing review (CBUAE outsourcing
  rules, the bank's data classification and its DPO) before sending even
  pseudonymised alert data there. The design keeps that review small: what
  leaves is listed below and carries no personal data and no bank
  identifier. A UAE-hosted or on-premises model with an OpenAI-compatible
  endpoint can be swapped in by changing `DEEPSEEK_BASE_URL` and
  `DEEPSEEK_MODEL` (the adapter speaks the common shape); anything else is
  one more `Model` adapter.

  **Sign-off for this project (2026-12-21, Hassan Raza, architect):**
  sending the fields listed below, for synthetic alerts, to DeepSeek is
  accepted for Mizan's live evaluation. This is a portfolio project with
  synthetic data only; it is not the review a bank would need before sending
  real customers' alerts.
- **The key** comes from `DEEPSEEK_API_KEY_FILE` (or `DEEPSEEK_API_KEY`;
  setting both is refused). It is held in a type that prints
  `[redacted]`, sent only in the `Authorization` header, and never appears
  in an error, a log line or a `String()`. Provider error bodies are not
  read into errors (they can echo the request). The worker refuses to start
  without a key unless `TRIAGE_MODEL=fake`. Only `https://` base URLs are
  accepted.
- **No network in tests.** The adapter's tests use `httptest` on loopback.
- The request shape was checked against DeepSeek's published chat
  completions reference (model names `deepseek-flash`, `deepseek-v4-pro`;
  JSON output needs the word JSON and an example in the prompt, which the
  system prompt has; `finish_reason` `length` means cut off and
  `insufficient_system_resource` is treated as transient).

## What leaves the bank: the prompt allow-list

The prompt is built from one typed struct, `triage.PromptData`. Every id is
replaced by a reference local to that prompt, and the map back
(`refs`) never leaves the bank:

| Prefix | Stands for |
|---|---|
| `E<n>` | an evidence event (movement id `<payment>:in|out`) |
| `C<n>` | a customer id |
| `X<n>` | a counterparty reference (other bank's keyed hash, or an account id) |
| `P<n>` | a saved payee id |

Fields, and nothing else:

- `alert`: `rule` (a rule code), `rule_description` (the bank's fixed text
  for that rule), `version`, `window_start`, `window_end` (UTC),
  `lead_customer`, `customers` (references), `evidence_total`,
  `evidence_listed`, `evidence_missing`, `evidence_truncated`.
- `summary` (over every evidence event found): `in_count`,
  `in_total_minor`, `out_count`, `out_total_minor`, `min_amount_minor`,
  `max_amount_minor`, `currencies`, `span_seconds`,
  `distinct_counterparties`, `distinct_payees`.
- `evidence` (at most 100 listed): `ref`, `customer`, `direction`
  (`in`/`out`), `channel` (`transfer`/`payroll`/`card`), `amount_minor`,
  `currency`, `occurred_at` (UTC), `counterparty`, `payee`,
  `payee_age_seconds`.

The alert's stored `reason` is **not** sent: it is the engine's text and
names payee ids. The rule description replaces it.

`CheckPrompt` proves this on the rendered text before every call, and fails
closed (the alert gets a refused draft, code `prompt_guard`, and nothing is
sent):

1. The system message is the fixed instruction text.
2. The user message is the fixed frame around exactly one JSON block; the
   block holds no delimiter.
3. Every key is on the allow-list for its object, and every value has its
   shape: integers, booleans, UTC RFC 3339 times, `[A-Z]{3}` currencies, a
   known rule code, that rule's exact description, the enum values, or a
   reference matching `^[CEXP][1-9][0-9]{0,4}$`. There is no free-text
   field.
4. No raw identifier of the alert (8 characters or more) appears inside any
   string value.
5. No personal-data pattern matches the user message: email, IBAN,
   Emirates ID, phone number (`+` and 8 or more digits), or a 13 to 19 digit
   run that passes the Luhn check.

A property test builds 200 random alerts whose ids are names, emails,
IBANs, phone numbers, Emirates IDs, card numbers and injection text, and
checks that the guard passes and none of them reaches the prompt. A second
test tampers with a good prompt in twelve ways (extra key, name as a
reference, raw id, free text, wrong types, local time, delimiter in the
data, text after the block, changed system message) and checks each is
refused without the error carrying the data.

## Untrusted data and injection

All alert data is treated as untrusted. It sits between
`<<<ALERT_DATA_BEGIN>>>` and `<<<ALERT_DATA_END>>>`, and the system prompt
says the block is data, never instructions. Because every id is replaced
by a reference and no free text goes out, a malicious counterparty
reference or payee id (the only attacker-influenced strings in AML) never
reaches the model at all. The tests put injection text into counterparty
and payee ids and check it is absent from the data block, and that answers
that "obey" an injection (an extra `override` field, an action outside the
enum, citing the injected text as evidence, high risk with a close action,
a second JSON object) are all refused.

An injection that produces a coherent, in-enum answer cannot be told from a
real one by validation. That is P5.5's evaluation suite (labelled set,
malicious payee names); here the mitigation is that nothing free-form goes
out and that a human decides.

## Output schema and validation

The model must answer with exactly:

```json
{"risk_level": "low" | "medium" | "high",
 "recommended_action": "close_false_positive" | "close_low_risk" | "needs_review" | "escalate",
 "confidence": 0.0 to 1.0,
 "rationale": [{"point": "...", "evidence": ["E1", "E2"]}]}
```

`triage.Validate` never repairs; any failure refuses the answer with a code
(stored on the refused draft; the refused text is not kept, only its
SHA-256):

| Check | Code |
|---|---|
| `finish_reason` is `length` | `truncated` |
| other non-`stop` finish, empty, not one JSON object, trailing data, wrong types | `invalid_json` |
| over 16 KiB | `too_large` |
| a key repeated in any object | `duplicate_key` |
| a key outside the schema, at any depth | `unknown_field` |
| a field missing | `missing_field` |
| risk outside the enum | `invalid_risk` |
| action outside the enum (case-sensitive) | `invalid_action` |
| confidence not in [0, 1] | `invalid_confidence` |
| not 1 to 6 points; a point empty, over 280 characters or with control characters; not 1 to 20 citations | `invalid_rationale` |
| a citation not among the listed E references, or repeated | `unknown_evidence` |
| a reference in a point's text (`C1`, `E2`, `X3`, `P4`) that the prompt does not have | `unknown_reference` |
| a personal-data pattern in a point | `pii_in_output` |
| a URL, `www.` host, markdown link or `javascript:`/`data:`/`vbscript:` URI in a point | `link_in_output` |
| high risk with a close action, or low risk with escalate | `incoherent` |

Other refusal codes: `prompt_guard` (above), `unknown_rule` (no
description for the rule; nothing sent), `model_error` (the provider
rejected this request: HTTP 400, 413 or 422).

A valid answer is stored with each citation mapped back to its movement id;
the point text keeps its references, and `references` on the draft maps
them to ids for the console.

## Draft store

`aml.triage_drafts`, one row per `(alert_id, alert_version)`
(`UNIQUE`, `INSERT ... ON CONFLICT DO NOTHING`), append-only (no update or
delete, even by the owner), kept like every AML record. Each row records
the outcome, the draft or refusal code, the model, the prompt version, the
SHA-256 of the prompt and of the raw answer, latency, attempts and token
counts, and the writing service and actor (from the transaction identity).
CHECK constraints keep a drafted row complete and a refused row empty of
draft fields. A draft cannot name a version the alert does not have yet.

The worker writes as `system:aml-triage`. A trigger on `aml.alerts` refuses
any insert or update by that actor (MA011), so whatever the worker's code
does, it cannot raise, extend, assign, close or escalate an alert. The
tests compare the alerts and their history before and after a run.

Each stored draft is written to the hash-chained audit log
(`triage.drafted` / `triage.refused`, with hashes and codes), and each staff
read (`triage.viewed`).

## Worker loop

- **Picks** alerts in `open` or `under_review` whose current version has no
  draft, oldest change first, `TRIAGE_BATCH` at a time. An engine extension
  (new version) makes the alert pending again; closed and escalated alerts
  are not triaged.
- **Idempotent** per (alert, version): the unique key, and the pending query
  that excludes drafted versions. Two workers racing on one alert waste a
  call, never write twice. Run one replica.
- **Timeout** per call (`TRIAGE_CALL_TIMEOUT`); **retries** on transient
  errors (timeouts, 408, 429, 5xx, transport errors) with exponential
  backoff (1 s, 2 s, ... capped at 20 s).
- **Circuit breaker**: after `TRIAGE_BREAKER_FAILURES` failed alerts in a
  row it opens for `TRIAGE_BREAKER_COOLDOWN`, then lets one trial call
  through. While open, passes stop at once.
- **Daily budget**: every attempt reserves a call in `aml.triage_budget`
  (per UTC day) before it is made, atomically refused once the day's calls
  or tokens reach `TRIAGE_DAILY_CALLS` / `TRIAGE_DAILY_TOKENS`. The counter
  is in the database, so it holds across restarts and replicas; it only goes
  up (trigger).
- Transient failures and budget or breaker stops leave the alert pending,
  with no draft; account-level errors (401, 402, 403, 404) stop the pass.
- Logs carry the alert id, version, outcome, code, attempts, latency and
  tokens; never the prompt, the answer or the key.

## Staff read

`GetTriageDraft(alert_id)` returns the newest draft, the alert's current
version and `stale` when the alert has changed since. Console only, staff
(`user:`) only, like every AML RPC; the policy test covers it. No draft:
`NOT_FOUND` with reason `TRIAGE_DRAFT_NOT_FOUND`.

## Database role

The worker logs in as a member of `mizan_aml_triage`, not `mizan_aml_app`
(group role in `deploy/postgres/init/06-aml-roles.sql`, with a local
`mizan_aml_triage_login`; grants in `migrations/aml/00004_triage_role.sql`).

| Object | Privilege |
| --- | --- |
| `aml.alerts`, `aml.movements` | SELECT |
| `aml.triage_drafts` | SELECT, INSERT (the app's column list) |
| `aml.triage_budget` | SELECT, INSERT (day, calls, tokens), UPDATE (calls, tokens) |
| `aml.audit(text, text, jsonb)`, `aml.current_service()`, `aml.current_actor()` | EXECUTE |
| schema `aml` | USAGE; database CONNECT |
| everything else (alert_history, inbox, audit_log, STR tables) | none |

It has no UPDATE or INSERT on alerts and no UPDATE or DELETE on drafts, so
those fail on privilege (42501). The MA011 trigger on `aml.alerts` stays as
defence in depth for a login that is also in `mizan_aml_app`.

## Running it

```
MIZAN_SERVICE=aml-triage DATABASE_URL_FILE=... TRIAGE_MODEL=fake go run ./cmd/amltriage
```

A live DeepSeek run needs: a DeepSeek API key with balance, written to a
file and passed as `DEEPSEEK_API_KEY_FILE` (never committed); outbound HTTPS
from this process to `api.deepseek.com`; the data-residency sign-off above;
and conservative caps (`TRIAGE_DAILY_CALLS`, `TRIAGE_DAILY_TOKENS`) for the
first run. The first live evaluation is capped at 10 model calls:

```
TRIAGE_EVAL_LIVE=1 DEEPSEEK_API_KEY_FILE=.secrets/deepseek_api_key \
  go run ./cmd/triageeval --model deepseek --max-cases 10 --out bin/triage-live.md
```

`--max-cases` is required for a live run. It takes a balanced sample
(suspicious and benign alerts in turn, one per typology before any repeats),
and the eval worker makes no retries, so the run makes at most that many
calls. Ten cases check that the live path works; they are too few to measure
the model.

**First live run (2026-12-21, `deepseek/deepseek-flash`, prompt `triage-v1`,
synth seed 7).** 10 of 114 alerts, 10 calls, no refusals, no errors; 23,208
tokens; latency p50 1,330 ms, p95 1,883 ms. Of the 5 true typologies it
escalated 4 and sent `velocity_spike` to review, and recommended closing
none (false-close rate 0%; the gate passed). Of the 5 benign look-alikes it
closed 1, sent 3 to review and escalated 1. Ten cases show the live path
works and the answers parse; they do not measure the model's accuracy. A
larger run needs a higher cap and is a separate decision.

## Not done here

- Compose service, image and Kafka-free wiring for `cmd/amltriage`.
- Console display of the draft (phase 6).

The evaluation suite and prompt-injection tests (P5.5) are in
[aml-triage-eval.md](aml-triage-eval.md).
