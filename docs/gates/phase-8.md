# Phase 8 gate: End of day

**Gate verdict: NOT PASSED.** The orchestrator, the statements generator and
the reconciler are merged, and the crash-and-rerun scenario passes in
`make prove` on `develop`. But the shipped `cmd/eod` does not close the day
through the ledger, does not run the product engine and does not run
reconciliation: those steps wait for the ledger's cut-off or report NOT BUILT.
The scenario passes because the harness wires the close and the product engine
itself. The wiring is in open pull requests: #158 (close and product), #153
(reconciliation), #146 (breaks to suspense), stacked in that order.

Last verified: 2026-12-21, against `develop` at `46225da`. Code and test names
were read on that commit, and `make prove` was run on it: `VERDICT: PASS`
(output in [README.md](README.md#make-prove-on-develop-at-46225da)). Results
for open pull requests are as their descriptions report them.

Tasks: P8.1 to P8.4 (issues #60 to #63). Design:
[end-of-day.md](../design/end-of-day.md), [statements.md](../design/statements.md).

## The demo, as the plan states it

Run end of day twice after a crash in the middle; nothing is done twice.

On `develop` this runs in `make prove` (`p8-4-eod-crash-rerun`) and in
`TestCrashAfterEachStep`. `make eod-run` runs the shipped orchestrator, which
reports the product and reconcile steps as NOT BUILT.

## Gate criteria

ADR-008 phase 8 evidence: a rerun after a crash changes nothing; planted
reconciliation breaks found.

| Criterion | Status | Evidence |
|---|---|---|
| End-of-day orchestrator: cut-off, close the day, expire holds, reconcile, sign the seal; each step restartable (P8.1) | PARTIAL on develop (PR #125) | `internal/eod`: `TestCrashAfterEachStep`, `TestTwoOrchestratorsRace`, `TestFullRun`, `TestLeaseLostStopsTheRun`, `TestWaitsForCutoffWithoutCloser`, `TestIntegration`. Steps whose work is not wired report `NOT BUILT:` and count as done: `product` and `reconcile` in `cmd/eod`, `statements` unless configured |
| Ledger API for close by date, and business day (supports P8.1) | MET on develop (PR #130) | `GetBusinessDay`, `CloseBusinessDay(date)` in `proto/mizan/ledger/v1` |
| Orchestrator calls `CloseBusinessDay` and runs the product engine in `cmd/eod` | NOT BUILT on develop; PR #158 (open) | `cmd/eod/main.go` on `46225da`: the close step waits for the ledger's own cut-off, and "the product engine (P9.2) and reconciliation (P3.9) are not wired in". PR #158 (stacked on #153) calls `CloseBusinessDay(date)` as `system:eod` with its own certificate and runs the Wakala and Murabaha engine |
| Reconciliation step (P3.9) | NOT BUILT on develop; PR #153 (open) | The reconciler and `cmd/recon` are merged (PRs #142, #166), but `cmd/eod` does not call them. PR #153's text: with `RECON_DATABASE_URL` set the step runs; unconfigured, it reports NOT BUILT. PR #177 (open) changes the step to read payments over gRPC (`PAYMENTS_ADDR`, as `recon`) and to refuse `PAYMENTS_DATABASE_URL`. PR #183 (open) runs eod and recon as compose jobs with eod's reconcile step off, recon run after it instead. Issue #141 (open) |
| Breaks to suspense, resolved by maker-checker (P8.2) | MET in PR #146 (open) | PR text: a `recon_suspense` posting proposed by `system:recon`, approved by a different staff user, reversed once when resolved; ageing buckets. Needs ledger migration `00005` from PR #153 (open). Issue #61 (open) |
| Monthly statements per customer, from the ledger only (P8.3) | MET on develop (PR #112) | `internal/statements`: `TestIntegrationStatementFromRealLedger` ("closing equals the ledger's balance at month end, from the database"), `TestGenerationFailsLoudly`, `TestVerifyCatchesTampering`, `TestDeterministic` |
| Harness: end of day killed after each step, rerun changes nothing (P8.4) | MET on develop (PR #157) | `make prove` on `46225da`: `p8-4-eod-crash-rerun` 26/26 checks, PASS; control caught (a rerun that ignores the run log closes the open day and posts the accrual again under a fresh key) |
| Planted reconciliation breaks found | MET on develop (PR #142), package level; not in the harness | `internal/recon` `TestIntegrationReconciliation`: "clean day has no breaks", "each break found exactly once", "re-runs give the same report and write nothing". No harness scenario for reconciliation exists |
| Payments in flight across midnight | NOT BUILT | Listed in ADR-008; no test |
| Seal signed at day close in the harness | PARTIAL | The harness's embedded ledger signs seals with an in-memory HMAC signer in place of OpenBao transit (`internal/prove/gate_p8.go`); the scenario checks each date is closed once and sealed |
| README and pages say what is true | MET in PR #115 (open) | The README on `develop` still lists phase 8 as planned |

## Reproduce

On `develop` (Docker needed):

```bash
go test -race ./internal/eod/... ./cmd/eod/... ./internal/statements/... ./cmd/statements/...
go test -race -run 'TestCrashAfterEachStep|TestTwoOrchestratorsRace' ./internal/eod/
```

Then `make prove` (scenario `p8-4-eod-crash-rerun`, which runs last because it
moves the ledger's business date back).

## What is simulated

- The p8-4 scenario moves the ledger's open day back to the third-last day of
  the previous month with an UPDATE as the database superuser, because the
  ledger cannot close a day in the future.
- It passes the ledger close and the product engine into the orchestrator
  through its own configuration seams, since `cmd/eod` does not wire them.
- It runs one Wakala contract through the product engine. No Murabaha
  schedule is part of the scenario.
- The seal signer is in memory, not OpenBao.
- Reconciliation uses the rail simulator's camt.053, which is generated.

## Known gaps and open decisions

- #61 (P8.2, PR #146) and #141 (reconciliation wiring, PR #153) are open.
- `cmd/eod` wiring (close, product) is PR #158, open.
- The package comment in `cmd/eod/main.go` still says the ledger "has no RPC to
  close a named day"; `CloseBusinessDay(date)` exists since PR #130. PR #158
  changes this file.
- A step that reports `NOT BUILT` counts as done, by a recorded design
  decision ([end-of-day.md](../design/end-of-day.md), "Decisions for review"),
  and is listed in the run report.
- Statements are written as files. Signing statements is not done ([statements.md](../design/statements.md)); delivery to customers is not built.
- Issue #63 (P8.4) is still open although PR #157 has merged.
