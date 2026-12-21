# Phase 8 gate: End of day

**Gate verdict: NOT PASSED.** The orchestrator and the statements generator
are merged. Breaks to suspense (P8.2) is open PR #146, built on the open
reconciliation PR #142. The harness scenario that kills end of day and reruns
it exists in open PR #157. In the shipped `cmd/eod`, the close, product and
reconcile steps are not wired.

Last verified: 2026-12-21, against `develop` at `5015478`. Read from code, test
names and pull request text; PR #157's results are as its description reports
them, not re-run here.

Tasks: P8.1 to P8.4 (issues #60 to #63). Design:
[end-of-day.md](../design/end-of-day.md), [statements.md](../design/statements.md).

## The demo, as the plan states it

Run end of day twice after a crash in the middle; nothing is done twice.

## Gate criteria

ADR-008 phase 8 evidence: a rerun after a crash changes nothing; planted
reconciliation breaks found.

| Criterion | Status | Evidence |
|---|---|---|
| End-of-day orchestrator: cut-off, close the day, expire holds, reconcile, sign the seal; each step restartable (P8.1) | PARTIAL on develop (PR #125) | `internal/eod`: `TestCrashAfterEachStep`, `TestTwoOrchestratorsRace`, `TestFullRun`, `TestLeaseLostStopsTheRun`, `TestIntegration` ("real ledger end of day"). Steps whose work does not exist report `NOT BUILT:` and count as done: `product` and `reconcile` unless wired, `statements` unless configured |
| Ledger API for close by date, and business day (supports P8.1) | MET on develop (PR #130) | `GetBusinessDay`, `CloseBusinessDay(date)` in `proto/mizan/ledger/v1` |
| Orchestrator calls `CloseBusinessDay` and runs the product engine in `cmd/eod` | NOT BUILT | PR #157's text: `cmd/eod` wires neither; its close step waits for the ledger's cut-off and its product step reports NOT BUILT. PR #157's text says a fix was being written on top of PR #153 (open); no pull request for it exists yet |
| Reconciliation step (P3.9) | NOT BUILT on develop; PR #142 and PR #153 (open) | PR #153's text: with `RECON_DATABASE_URL` set the step runs; unconfigured, it reports NOT BUILT |
| Breaks to suspense, resolved by maker-checker (P8.2) | MET in PR #146 (open) | PR text: a `recon_suspense` posting proposed by `system:recon`, approved by a different staff user; enforced in Go, by a CHECK and by a trigger (MR003); reversed once when resolved. Needs ledger migration `00005` from PR #153 |
| Monthly statements per customer, from the ledger only (P8.3) | MET on develop (PR #112) | `internal/statements`: `TestIntegrationStatementFromRealLedger` ("closing equals the ledger's balance at month end, from the database"), `TestGenerationFailsLoudly`, `TestVerifyCatchesTampering`, `TestDeterministic` |
| Harness: end of day killed after each step, rerun changes nothing (P8.4) | MET in PR #157 (open) | `p8-4-eod-crash-rerun` in `internal/prove/gate_p8.go`, branch `p8/gate-scenarios-4-7-8`; PR text reports 26 of 26 checks, with a control caught (a rerun that ignores the run log closes an extra day and double-posts) |
| Planted reconciliation breaks found | MET in PR #142 (open) at package level; not in the harness | PR #142's integration test; no harness scenario for reconciliation exists |
| Payments in flight across midnight | NOT BUILT | Listed in ADR-008; no test |
| Seal signed at day close in the harness | PARTIAL | PR #157's text: the embedded ledger has no seal signer; the scenario uses an in-memory signer inside the harness |
| README and pages say what is true | NOT BUILT | The README still lists phase 8 as planned |

## Reproduce

On `develop` (Docker needed):

```bash
go test -race ./internal/eod/... ./cmd/eod/... ./internal/statements/... ./cmd/statements/...
go test -race -run 'TestCrashAfterEachStep|TestTwoOrchestratorsRace' ./internal/eod/
```

From PR #157's branch: `make prove` (scenario `p8-4-eod-crash-rerun`, which
runs last because it moves the ledger's business date back).

## What is simulated

- The p8-4 scenario moves the ledger's open day back to the third-last day of
  the previous month with an UPDATE as the database superuser, because the
  ledger cannot close a day in the future (PR #157's text).
- It passes the ledger close and the product engine into the orchestrator
  through its own configuration seams, since `cmd/eod` does not wire them.
- It runs one Wakala contract through the product engine. No Murabaha
  schedule is part of the scenario.
- The seal signer is in memory, not OpenBao.
- Reconciliation uses the rail simulator's camt.053, which is generated.

## Known gaps and open decisions

- #61 (P8.2, issue open) and #141 (reconciliation wiring) must land first.
- `cmd/eod` wiring (close, product, reconcile) is not on `develop`.
- A step that reports `NOT BUILT` counts as done, by a recorded design
  decision ([end-of-day.md](../design/end-of-day.md), "Decisions for review"),
  and is listed in the run report.
- Statements are written as files. Signing statements is not done ([statements.md](../design/statements.md)); delivery to customers is not built.
- Issue #63 stays open until #157 merges.
