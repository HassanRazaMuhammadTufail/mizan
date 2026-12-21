# Phase 5 gate: AML and the AI agent

**Gate verdict: NOT PASSED.** The AML service, the rules, the synthetic data
generator, the rule evaluation tool and the goAML-style export are merged. The
agent worker, the STR workflow and the console screens are in open pull
requests (#156, #145, #151). The plan's demo (alert, agent draft, approval,
file) cannot be run end to end on `develop`. No accuracy figure for the agent
exists.

Last verified: 2026-12-21, against `develop` at `5015478`. Read from code, test
names and pull request text; nothing was re-run for this document.

Tasks: P5.1 to P5.7 (issues #42 to #48). Design:
[aml.md](../design/aml.md), [goaml-export.md](../design/goaml-export.md).

## The demo, as the plan states it

A synthetic laundering pattern raises one alert; the agent drafts a report; the
compliance officer approves; a goAML-style file is produced.

## Gate criteria

ADR-008 phase 5 evidence: replayed event streams raise one alert per pattern;
agent precision and recall on a labelled set; an injection pass/fail table.

| Criterion | Status | Evidence |
|---|---|---|
| AML service, consumer, alert store, staff gRPC API (P5.1) | MET on develop (PR #133) | `internal/aml/{store,consumer,engine,service}`, `migrations/aml`, `cmd/aml`; `internal/aml/e2e` `TestEndToEnd`, `TestWatermark` |
| Rules: many small inbound payments, rapid in and out to a new payee, velocity; configurable thresholds (P5.2) | MET on develop (PR #105) for the engine; configuration PARTIAL | `internal/aml/rules`: `TestStructuringOneAlertExtended`, `TestRapidInOut`, `TestVelocity`, `TestReplayIsIdempotent`. Thresholds come from `rules.DefaultConfig()`; per-environment configuration is not built ([aml.md](../design/aml.md), "Not done here") |
| One alert per pattern | MET on develop | `TestStructuringOneAlertExtended`, `TestRapidInOutRoundsAreOneAlert`, `TestPatternInstanceSplitsAfterSilence`; `cmd/amleval` `TestRecallAndOneAlertPerInstance` |
| Synthetic data with labels (P5.3) | MET on develop (PR #100) | `internal/aml/amltest`, `cmd/synth` |
| Rule precision and recall on the labelled set (P5.5, rules part) | PARTIAL | `cmd/amleval` computes recall, precision and false alerts per rule from `cmd/synth` output. No result table is published in the repository |
| Agent worker: read-only tools over masked data, structured draft and risk rating (P5.4) | MET in PR #156 (open) | `cmd/amltriage`, `internal/aml/triage`; the PR text reports a typed allow-listed prompt, strict output validation with 14 refusal codes, a database trigger blocking writes to alerts, and a daily budget |
| Prompt-injection tests (P5.5) | PARTIAL, in PR #156 (open) | PR text: about 35 refusal cases; 5 "obeying" answers refused; a PII property test over 200 random alerts. These test the validators with fixed answers. They are not a measurement of a live model |
| Agent accuracy on the labelled set (P5.5) | NOT BUILT | No such measurement exists. The PR says no live DeepSeek call was made |
| STR workflow: draft, second-person approval, export, invisible to customer APIs (P5.6 part 2) | MET in PR #145 (open) | PR text: database-enforced state machine, drafter cannot approve, audited, byte-identical re-export |
| goAML-style export (P5.6 part 1) | MET on develop (PR #127) | `internal/aml/goaml`: `TestGolden`, `TestDeterministic`, `TestHostileNarrative`; `internal/aml/goaml/testdata/*.golden.xml` |
| Export validated against the UAE FIU schema | NOT BUILT | The goAML XSD is not vendored and nothing was submitted anywhere ([goaml-export.md](../design/goaml-export.md), "Honesty first") |
| Alert and STR screens in the console | PARTIAL, PR #151 (open) | PR text; see phase 6 |
| Demo end to end | NOT BUILT | Needs #156, #145 and #151, and payments events (phase 4, issue #38) |
| Harness scenarios for phase 5 | NOT BUILT | No `make prove` scenario covers AML. The AML evidence is package and end-to-end tests |
| README and pages say what is true | NOT BUILT | The README still lists phase 5 as planned |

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
- Payment events in the end-to-end test are published by the test, because no
  service writes payment events yet.
- The agent calls DeepSeek behind an interface (PR #156); no live call has
  been made, and its adapter was tested only against a local test server.
  Sending alert data to an offshore provider would need a data-residency review
  in a real bank (PR #156 says so).
- The goAML-style file follows public descriptions of goAML, not the FIU's own
  schema.

## Known gaps and open decisions

- #144 (issue, open): an AML end-to-end test marked movements late under
  `-race` with `GOMAXPROCS=2`. PR #154 (open) changes the engine to hold
  evaluation on Kafka lag instead of timeouts, so a backlog is never skipped.
- The agent's provider is DeepSeek, as decided. It needs a data-residency and
  outsourcing review before any real use.
- The rule that no customer-facing API can see an STR or an alert is enforced
  by the AML caller policy; the STR-specific tests are in PR #145 (open).
