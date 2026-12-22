# Phase 5 gate: AML and the AI agent

**Gate verdict: NOT PASSED.** Everything the phase set out to build is merged:
the AML service and rules with thresholds per environment, the synthetic data
and a published results table for the rules, the triage agent with its
evaluation and injection suite, the STR workflow, the console screens, the
goAML-style export and two harness scenarios. One browser test takes an alert
through the agent's draft (fake model), a second person's approval and the
export on the real stack. Two items are open. The live model has been
measured once, on 10 alerts (PR #190), too few for an accuracy figure; the
owner has put the larger run on hold. And the export has not been checked
against the UAE FIU's schema, of which no public copy was found; it does not
validate against the public one it was compared with (Luxembourg's).

Last verified: 2026-12-22, against `develop` at `23d48ae`. Code, test names
and `compose.yaml` were read on that commit. `make prove` on it: [output](README.md#make-prove-on-develop-at-23d48ae).
CI's proof harness job passed on the same tree (PR #194's final run), with
both phase 5 scenarios PASS. `make smoke` passed on GitHub's Linux runners
on the same tree (`.github/workflows/stack.yml`, PR #194), and runs nightly
on develop
([how these were checked](README.md#how-these-were-checked)). The Go test
suites were not re-run here; CI runs them on every pull request.

The criteria closed on 2026-12-22 (PRs #210, #212, #221) were checked again on `1d9852a`: CI passed on each PR, and the browser test from alert to export passed on GitHub's Linux runners (`stack.yml`).

Tasks: P5.1 to P5.7 (issues #42 to #48). Design:
[aml.md](../design/aml.md), [aml-triage.md](../design/aml-triage.md),
[aml-triage-eval.md](../design/aml-triage-eval.md),
[goaml-export.md](../design/goaml-export.md).

## The demo, as the plan states it

A synthetic laundering pattern raises one alert; the agent drafts a report; the
compliance officer approves; a goAML-style file is produced.

One run goes through all four on the real stack: `make console-e2e`
(`console/test/stack/str.spec.ts`, PR #210; nightly in `stack.yml`). The
alert is the one `make smoke` causes, from payments' own events; the draft is
the triage worker's, on the fake model; `analyst1` drafts the report and is
refused its approval; `compliance1` approves and exports it. The live model
is not part of any such run.

In compose (`make up`) the AML service runs (profile `events`) and so does
the triage worker (profile `ai`, PR #201), on the fake model unless
`make triage-live` switches it to DeepSeek with a key the operator creates.
`make smoke` reads one structuring alert with five transfers as evidence,
from the `payment.settled` events payments' own publisher sends (PR #195),
then reads the worker's draft for it as the staff API does and checks the
alert's status is unchanged (`deploy/smoke/aml.go`, `triageDraft`). In
PR #194's CI run the draft came from `model=fake`. `make up` registers
the demo officer `compliance1` and a made-up reporting id (PR #212).

## Gate criteria

ADR-008 phase 5 evidence: replayed event streams raise one alert per pattern;
agent precision and recall on a labelled set; an injection pass/fail table.

| Criterion | Status | Evidence |
|---|---|---|
| AML service, consumer, alert store, staff gRPC API (P5.1) | MET on develop (PR #133) | `internal/aml/{store,consumer,engine,service}`, `migrations/aml`, `cmd/aml`; `internal/aml/e2e` `TestEndToEnd`; `internal/aml/engine` `TestWatermark`. In compose since PR #183 |
| Backlog is never skipped: evaluation waits on Kafka lag, not timeouts | MET on develop (PR #154) | Issue #144 closed. `internal/aml/engine/engine.go` (`Options.Lag`); `TestWatermark`, `TestEngineMatchesDirectRun` |
| Rules: many small inbound payments, rapid in and out to a new payee, velocity; configurable thresholds (P5.2) | MET on develop (PRs #105, #221) | `internal/aml/rules`: `TestStructuringOneAlertExtended`, `TestRapidInOut`, `TestVelocity`, `TestReplayIsIdempotent`. `cmd/aml` uses `rules.DefaultConfig()` unless `AML_RULES_FILE` names a settings file: `TestRulesFile`, `TestLoadConfigRefuses`, `TestChangedThresholds`. Compose uses the defaults; the file has not been used on the running stack. An alert does not record its settings |
| One alert per pattern | MET on develop | `TestStructuringOneAlertExtended`, `TestRapidInOutRoundsAreOneAlert`; `cmd/amleval` `TestRecallAndOneAlertPerInstance`; harness scenario `p5-aml-typologies` (below) |
| Synthetic data with labels (P5.3) | MET on develop (PR #100) | `internal/aml/amltest`, `cmd/synth`; issue #44 closed |
| Rule precision and recall on the labelled set (P5.5, rules part) | MET on develop (PR #221), synthetic data only | [aml-rules-eval.md](../design/aml-rules-eval.md), kept current by `cmd/amleval` `TestCommittedReportIsCurrent`. Recall 1.000 for every rule on four seeds; precision 1.000 except `rapid_in_out`, 0.500 to 0.800. The data is from our own generator, which makes this easier than real life; the report says how |
| Agent worker: read-only tools over masked data, structured draft and risk rating (P5.4) | MET on develop (PR #156) | Issue #45 closed. `cmd/amltriage`, `internal/aml/triage`: `TestNoPIIInPromptsProperty`, `TestGuardFailsClosed`, `TestAnswersAreValidatedStrictly`, `TestInjectionInEvidence`, `TestDailyBudget`, `TestCircuitBreaker`, `TestWorkerOverDatabase`; `cmd/amltriage` `TestRefusesToStartWithoutKey`. `migrations/aml/00003_triage_drafts.sql` (trigger `alerts_triage_guard` keeps the worker off `aml.alerts`), `00004_triage_role.sql`. The DeepSeek adapter is tested against a fake server (`TestDeepSeekRequestAndResponse`); the live model has been called only by PR #190's capped evaluation (10 calls). Since PR #201 compose runs the worker (service `aml-triage`, profile `ai`, started by `make up`) on the fake model, with its own database login, a 5 s interval and a daily call cap (`TRIAGE_DAILY_CALLS`, default 50); `make triage-live` switches it to DeepSeek (`deploy/ai/compose.deepseek.yaml`) with `.secrets/deepseek_api_key`, which the operator creates. `make smoke` checks one fake-model draft on the stack |
| Triage evaluation and prompt-injection tests (P5.5) | MET on develop (PR #163), scripted models only | Issue #46 closed. `internal/aml/triage/eval`: `TestGate`, `TestScriptedModelsAreCaughtWhereExpected`, `TestInjectionCorpus`, `TestCorpusCoversTheAttackKinds`; corpus `internal/aml/triage/testdata/injection/`; `cmd/triageeval` `TestCommittedReportIsCurrent` keeps [aml-triage-eval.md](../design/aml-triage-eval.md) in step. Synthetic data: 34 true-typology cases, 80 benign look-alikes; `scripted/always_close` fails the gate. The report says it is not a measure of any real model |
| Agent accuracy on the labelled set, live model (P5.5) | PARTIAL (PR #190), on hold | One live run of `deepseek/deepseek-flash` on 10 of 114 alerts (2026-12-21, architect's residency sign-off and 10-call cap): no refusals, no false close on a true typology, 4 of 5 true typologies escalated, 1 of 5 benign look-alikes closed. Recorded in `docs/design/aml-triage.md`. Ten cases are no accuracy figure. The owner put the larger run on hold on 2026-12-22. A live run needs `TRIAGE_EVAL_LIVE=1`, a key file and `--max-cases` (`TestLiveNeedsOptIn`, `TestLiveNeedsACallCap`); never in CI |
| STR workflow: draft, second-person approval, export, audited (P5.6 part 2) | MET on develop (PR #145) | `migrations/aml/00002_str_cases.sql`; `internal/aml/store` `TestStrLifecycle` (drafting needs an escalated alert; self-approval, approval by a non-officer and export of a draft refused; a second export is byte-identical), `TestStrSchemaRefuses`, `TestStrNotReportable`; `internal/aml/service` `TestStrOverGRPC` |
| STRs and alerts invisible to customer APIs | MET on develop | `internal/aml/service/authz.go` `AmlPolicy`: alert and STR RPCs allow only `console` and `staffapi` (PR #175); `api` has no row. Harness scenario `p5-str-four-eyes` checks customer and job callers are refused |
| goAML-style export (P5.6 part 1) | MET on develop (PR #127) | `internal/aml/goaml`: `TestGolden`, `TestDeterministic`, `TestHostileNarrative`, `TestRequiredFields`; `testdata/*.golden.xml` |
| Export validated against the UAE FIU schema | NOT BUILT | No public copy of the UAE schema was found. PR #221 compared the export by hand with Luxembourg's public goAML 5.0.2 and corrected its shape. It still does not validate there: mandatory data Mizan does not hold is missing, and codes are national. That schema's 26 assert rules were not checked ([goaml-export.md](../design/goaml-export.md)) |
| Alert and STR screens in the console | MET on develop (PRs #148, #151, #188) | Issue #52 closed. `console/src/ui/views/aml.ts`; `console/test/unit/aml.test.ts`; `console/test/e2e/console.spec.ts` (against a mock server): "analyst: alert queue, evidence, no agent draft, ...", "compliance: the drafter is never offered approve; ...", "the agent's draft: shown as text, marked stale, and only read". The staff API fronts the AML RPCs (`internal/staffapi`), and the draft over gRPC is `internal/aml/service` `TestTriageDraftOverGRPC`. See phase 6 |
| Demo end to end | MET on develop (PRs #210, #212), fake model | `console/test/stack/str.spec.ts` in `make console-e2e`, on the real stack: alert, agent draft, the drafter's own approval refused, second-person approval, XML export. It passed on GitHub's Linux runners (`stack.yml`). The live model has drafted only in PR #190's 10-case evaluation |
| Harness scenarios for phase 5 | MET on develop (PR #181) | `internal/prove/gate_p5.go`, in `make prove`; both PASS with 23/23 checks and control caught in CI on `23d48ae`'s tree (PR #194). `p5-aml-typologies`: the AML service as `cmd/aml` wires it, real Kafka and Postgres; one planted instance of each of five typologies plus clean look-alikes; each raises exactly one alert, clean traffic none, a redelivery changes nothing. `p5-str-four-eyes`: drafter's own approval refused, second officer approves, a draft cannot be exported, export byte-stable, customer and job callers refused every alert and STR call; export checked structurally only. The harness publishes the payment events itself, and `p5-str-four-eyes`'s control is a constructed observation because the database refuses the drafter's approval. The agent is not covered |
| README says what is true | MET (PR #115 and this change) | The phase 5 rows of the README's status table match this gate |
| "Both pages" say what is true (the plan's gate) | MET (2026-12-22), outside this repository | The two explainer pages, "Mizan platform overview" and "Mizan in plain words", were rewritten for v1.0 and state what is built, simulated and open. They are kept by the owner, not in this repository, so a reviewer cannot check them from here |

## Reproduce

On `develop` (Docker needed):

```bash
go test -race ./internal/aml/... ./cmd/aml/... ./cmd/amleval/... ./cmd/synth/... ./cmd/amltriage/... ./cmd/triageeval/...
go run ./cmd/synth --seed 7 --customers 2000 --days 90 --out /tmp/aml-synth
go run ./cmd/amleval --data /tmp/aml-synth
go run ./cmd/triageeval        # scripted models; prints the report kept in aml-triage-eval.md
make prove                     # p5-aml-typologies, p5-str-four-eyes
```

The rule results are in [aml-rules-eval.md](../design/aml-rules-eval.md);
`go run ./cmd/amleval --report` reproduces them.

## What is simulated

- All data is synthetic. Names are generated.
- Payment events in `TestEndToEnd` and in the harness scenarios are
  published by the test. Payments' own publisher feeds the real AML consumer
  in `TestPaymentsToAMLEndToEnd` and, since PR #195, in `make up` and
  `make smoke`.
- The agent calls DeepSeek behind an interface; one capped live evaluation
  (10 calls, PR #190) has been made. Compose runs the worker on the fake
  model; `make triage-live` would call DeepSeek, capped by
  `TRIAGE_DAILY_CALLS`, with a key the operator provides. No live draft is
  checked anywhere.
  Sending alert data to an offshore provider would need a data-residency
  review in a real bank ([aml-triage.md](../design/aml-triage.md)).
- The goAML-style file follows the shape of Luxembourg's public goAML schema,
  not the UAE FIU's, and does not validate against it.

## Known gaps and open decisions

- The agent's provider is DeepSeek, as decided. A residency sign-off for the
  synthetic evaluation is recorded ([aml-triage.md](../design/aml-triage.md));
  real use would need a data-residency and outsourcing review.
- No accuracy figure for the live model: 10 alerts of 114 only (PR #190); the
  larger run is on hold.
- An alert does not record the rule settings it was raised under, and a
  loosened threshold is not retroactive ([aml.md](../design/aml.md), "Rule
  settings"). Whether settings belong in a file or a database table is for
  the owner to review.
- The export is not checked against the UAE FIU's schema and does not
  validate against Luxembourg's.
- Issue #48 (P5.7) is open.
