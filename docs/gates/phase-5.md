# Phase 5 gate: AML and the AI agent

**Gate verdict: NOT PASSED.** The AML service, the rules, the synthetic data
generator, the rule evaluation tool, the goAML-style export and the STR
workflow are merged. The agent worker (#156), its evaluation and injection
suite (#163) and the console screens (#151) are in open pull requests. The
plan's demo (alert, agent draft, approval, file) cannot run end to end on
`develop`: there is no agent, and no service publishes payment events
(payments' outbox is PR #182, open). No accuracy figure for any live model
exists. On `develop` no harness scenario covers AML; PR #181 (open) adds two.

Last verified: 2026-12-21, against `develop` at `46225da`. Code and test names
were read on that commit; `make prove` was run on it but has no AML scenario.
Results for open pull requests are as their descriptions report them.

Tasks: P5.1 to P5.7 (issues #42 to #48). Design:
[aml.md](../design/aml.md), [goaml-export.md](../design/goaml-export.md).

## The demo, as the plan states it

A synthetic laundering pattern raises one alert; the agent drafts a report; the
compliance officer approves; a goAML-style file is produced.

On `develop`, everything but the agent's draft is covered by tests: an alert
from a synthetic pattern (`internal/aml/e2e` `TestEndToEnd`, which publishes
the payment events itself), a person drafting the STR, a second officer
approving, and the export (`TestStrLifecycle`). The AML service is not in
compose on `develop`. PR #183 (open) adds it (profile `events`); its smoke
reads one structuring alert with five transfers as evidence, from
`payment.settled` events the smoke publishes itself until PR #182 merges.

## Gate criteria

ADR-008 phase 5 evidence: replayed event streams raise one alert per pattern;
agent precision and recall on a labelled set; an injection pass/fail table.

| Criterion | Status | Evidence |
|---|---|---|
| AML service, consumer, alert store, staff gRPC API (P5.1) | MET on develop (PR #133) | `internal/aml/{store,consumer,engine,service}`, `migrations/aml`, `cmd/aml`; `internal/aml/e2e` `TestEndToEnd`; `internal/aml/engine` `TestWatermark` |
| Backlog is never skipped: evaluation waits on Kafka lag, not timeouts | MET on develop (PR #154) | Issue #144 closed. `internal/aml/engine/engine.go` (`Options.Lag`); `TestWatermark`, `TestEngineMatchesDirectRun` |
| Rules: many small inbound payments, rapid in and out to a new payee, velocity; configurable thresholds (P5.2) | MET on develop (PR #105) for the engine; configuration PARTIAL | `internal/aml/rules`: `TestStructuringOneAlertExtended`, `TestRapidInOut`, `TestVelocity`, `TestReplayIsIdempotent`. Thresholds come from `rules.DefaultConfig()`; per-environment configuration is not built ([aml.md](../design/aml.md), "Not done here") |
| One alert per pattern | MET on develop | `TestStructuringOneAlertExtended`, `TestRapidInOutRoundsAreOneAlert`; `cmd/amleval` `TestRecallAndOneAlertPerInstance` |
| Synthetic data with labels (P5.3) | MET on develop (PR #100) | `internal/aml/amltest`, `cmd/synth`; issue #44 closed |
| Rule precision and recall on the labelled set (P5.5, rules part) | PARTIAL | `cmd/amleval` computes recall, precision and false alerts per rule from `cmd/synth` output (`TestRunPrintsTable`). No result table is published in the repository |
| Agent worker: read-only tools over masked data, structured draft and risk rating (P5.4) | MET in PR #156 (open) | `cmd/amltriage`, `internal/aml/triage` are not on `develop`. The PR text reports a typed allow-listed prompt, strict output validation, a database trigger blocking writes to alerts, and a daily budget |
| Triage evaluation and prompt-injection tests (P5.5) | PARTIAL, in PR #163 (open, stacked on #156) | PR text: scripted models only, on synthetic data (34 true-typology cases, 80 benign look-alikes); an "always close" model fails the evaluation gate. "It is not a measure of any real model." Issue #46 is open |
| Agent accuracy on the labelled set, live model (P5.5) | NOT BUILT | No live model has been run. PR #163 makes a live run opt-in (`TRIAGE_EVAL_LIVE=1`), never in CI |
| STR workflow: draft, second-person approval, export, audited (P5.6 part 2) | MET on develop (PR #145) | `migrations/aml/00002_str_cases.sql`; `internal/aml/store` `TestStrLifecycle` (drafting needs an escalated alert; self-approval, approval by a non-officer and export of a draft refused; a second export is byte-identical), `TestStrSchemaRefuses`, `TestStrNotReportable`; `internal/aml/service` `TestStrOverGRPC` |
| STRs and alerts invisible to customer APIs | MET on develop | `internal/aml/service/authz.go` `AmlPolicy`: alert and STR RPCs allow only `console` and `staffapi` (PR #175); `api` has no row |
| goAML-style export (P5.6 part 1) | MET on develop (PR #127) | `internal/aml/goaml`: `TestGolden`, `TestDeterministic`, `TestHostileNarrative`, `TestRequiredFields`; `testdata/*.golden.xml` |
| Export validated against the UAE FIU schema | NOT BUILT | The goAML XSD is not vendored and nothing was submitted anywhere ([goaml-export.md](../design/goaml-export.md), "Honesty first") |
| Alert and STR screens in the console | MET in PR #151 (open) | Stacked on the console, PR #148 (open); see phase 6 |
| Demo end to end | NOT BUILT | Needs #156 and #151, and payment events (phase 4, issue #38; PR #182, open) |
| Harness scenarios for phase 5 | NOT BUILT on develop; MET in PR #181 (open) | `make prove` on `46225da` has no AML scenario; on `develop` the AML evidence is package and end-to-end tests. PR #181 adds `p5-aml-typologies` (the AML service as `cmd/aml` wires it, real Kafka and Postgres; one planted instance of each of five typologies plus clean look-alikes; each raises exactly one alert, clean traffic none, a redelivery changes nothing) and `p5-str-four-eyes` (drafter's own approval refused, second officer approves, a draft cannot be exported, export byte-stable, customer and job callers refused every alert and STR call; export checked structurally only). Its description reports 23/23 checks for each, controls caught. The harness publishes the payment events itself, and `p5-str-four-eyes`'s control is a constructed observation because the database refuses the drafter's approval. The agent is not covered. Not re-run here |
| README and pages say what is true | MET in PR #115 (open) | The README on `develop` still lists phase 5 as planned |

## Reproduce

On `develop` (Docker needed):

```bash
go test -race ./internal/aml/... ./cmd/aml/... ./cmd/amleval/... ./cmd/synth/...
go run ./cmd/synth --seed 7 --customers 2000 --days 90 --out /tmp/aml-synth
go run ./cmd/amleval --data /tmp/aml-synth
```

The last two commands print per-rule recall, precision and false alerts. Run
them to get numbers; none are recorded here.

## What is simulated

- All data is synthetic. Names are generated.
- Payment events in the end-to-end test, and in PR #181's scenarios, are
  published by the test, because no service writes payment events on
  `develop`. PR #182 (open) has payments publish them, with
  `TestPaymentsToAMLEndToEnd` feeding the real AML consumer.
- The agent (PR #156) calls DeepSeek behind an interface; no live call has
  been made. Sending alert data to an offshore provider would need a
  data-residency review in a real bank (PR #156 says so).
- The goAML-style file follows public descriptions of goAML, not the FIU's own
  schema.

## Known gaps and open decisions

- The agent's provider is DeepSeek, as decided. It needs a data-residency and
  outsourcing review before any real use.
- On `develop` the AML service is not in compose and nothing in the local
  stack feeds it. PR #183 (open) adds it to compose; PR #182 (open) is what
  would feed it from payments.
