# Phase 8 gate: End of day

**Gate verdict: NOT PASSED.** The orchestrator, the statements generator, the
reconciler, its wiring into `cmd/eod` and breaks to suspense are merged, and
the crash-and-rerun scenario is in `make prove`. On `make up`, eod's reconcile
step runs and moves breaks to suspense. What keeps the gate open: `cmd/eod`
can close the day through the ledger and run the product engine, but compose
turns neither on, so on the local stack the ledger closes the day at its own
cut-off and eod's product step reports NOT BUILT (PARTIAL); payments in flight
across midnight have no test (NOT BUILT); the harness signs seals with an
in-memory signer (PARTIAL); the README is in review (PR #115, open); issue #63
(P8.4) is still open.

Last verified: 2026-12-21, against `develop` at `4f8592f`. Code and test names
were read on that commit, and `make prove` was run on it: `VERDICT: PASS` ([output](README.md#make-prove-on-develop-at-4f8592f)).
`make up && make smoke` was run on the same tree and printed `smoke run: OK`
and `smoke verify: OK`; its eod job reported `complete=true not
built=[product]`, and the reconcile step 1 matched item and 1 proposed
suspense posting. Results for open pull requests are as their descriptions
report them.

Tasks: P8.1 to P8.4 (issues #60 to #63). Design:
[end-of-day.md](../design/end-of-day.md), [statements.md](../design/statements.md).

## The demo, as the plan states it

Run end of day twice after a crash in the middle; nothing is done twice.

On `develop` this runs in `make prove` (`p8-4-eod-crash-rerun`) and in
`TestCrashAfterEachStep`. `make eod-run` and `make smoke` run the shipped
orchestrator as a compose job: the close step waits for the ledger's own
cut-off, reconcile runs, and the product step reports NOT BUILT. No crash is
injected on the compose stack.

## Gate criteria

ADR-008 phase 8 evidence: a rerun after a crash changes nothing; planted
reconciliation breaks found.

| Criterion | Status | Evidence |
|---|---|---|
| End-of-day orchestrator: cut-off, close the day, expire holds, reconcile, sign the seal; each step restartable (P8.1) | MET on develop (PRs #125, #153, #158, #187, #189) | `internal/eod`: `TestCrashAfterEachStep`, `TestTwoOrchestratorsRace`, `TestFullRun`, `TestLeaseLostStopsTheRun`, `TestWaitsForCutoffWithoutCloser`, `TestInertProductRunsForAClosedDay`, `TestIntegration`. Steps whose work is not configured report `NOT BUILT:` and count as done; in compose that is `product` only. `make smoke` checks that eod completes the day and that the reconcile step did not report NOT BUILT (`deploy/smoke/verify.go`) |
| Ledger API for close by date, and business day (supports P8.1) | MET on develop (PR #130) | `GetBusinessDay`, `CloseBusinessDay(date)` in `proto/mizan/ledger/v1` |
| Orchestrator calls `CloseBusinessDay` and runs the product engine in `cmd/eod` | PARTIAL on develop (PRs #158, #187) | `cmd/eod/main.go`: with `EOD_TLS_CERT_FILE` and `EOD_TLS_KEY_FILE` the close step calls `CloseBusinessDay(date)` as `eod`; with `PRODUCT_BOOK_FILE` the product step runs the Wakala and Murabaha engine. Tests: `TestCloseConfig`, `TestProductConfig`, `TestProductOff`, `TestRPCCloser`, `TestIntegrationEODClosesAndRunsProducts` (`cmd/eod/wiring_integration_test.go`). Not done: `compose.yaml` sets neither, so on `make up` the ledger closes the day itself and the product step reports `NOT BUILT: products not configured` |
| Reconciliation step (P3.9) | MET on develop (PRs #153, #177, #189) | `cmd/eod` with `RECON_DATABASE_URL` reconciles the closed date and moves its breaks to suspense, reading payments over gRPC as `recon` and refusing `PAYMENTS_DATABASE_URL`: `TestReconConfigAbsent`, `TestReconConfigPresent`, `TestReconConfigRefusesPaymentsDatabase`, `TestIntegrationEODReconcilesToSuspense` (`cmd/eod/recon_integration_test.go`). Compose configures it for the `eod` job; `make smoke` fails if the step reports NOT BUILT. Issue #141 closed |
| Breaks to suspense, resolved by maker-checker (P8.2) | MET on develop (PRs #146, #153) | `migrations/ledger/00005_recon_suspense.sql`; `internal/recon` `TestIntegrationBreaksToSuspense`: "the reconciler proposes each break's difference, once", "self-approval is refused; a rejected proposal posts nothing", "approve posts once; retries and concurrent posts are safe", "resolving a break reverses its posting once", "ageing"; `TestAgeBucket`. Issue #61 closed |
| Monthly statements per customer, from the ledger only (P8.3) | MET on develop (PR #112) | `internal/statements`: `TestIntegrationStatementFromRealLedger` ("closing equals the ledger's balance at month end, from the database"), `TestGenerationFailsLoudly`, `TestVerifyCatchesTampering`, `TestDeterministic` |
| Harness: end of day killed after each step, rerun changes nothing (P8.4) | MET on develop (PR #157) | `p8-4-eod-crash-rerun` (`internal/prove/gate_p8.go`), run by `make prove` and by CI's proof harness job. On `4f8592f` it passed 26/26 checks with its control caught (a rerun that ignores the run log closes the open day and posts the accrual again under a fresh key); per-scenario counts on `4f8592f` were not re-read here |
| Planted reconciliation breaks found | MET on develop (PR #142), package level; not in the harness | `internal/recon` `TestIntegrationReconciliation`: "clean day has no breaks", "each break found exactly once", "re-runs give the same report and write nothing". On the compose stack `make smoke verify` expects one matched outbound payment and the funding posting as a ledger-without-payment break. No harness scenario for reconciliation exists |
| Payments in flight across midnight | NOT BUILT | Listed in ADR-008; no test |
| Seal signed at day close in the harness | PARTIAL | The harness's embedded ledger signs seals with an in-memory HMAC signer in place of OpenBao transit (`internal/prove/gate_p8.go`); the scenario checks each date is closed once and sealed |
| README and pages say what is true | MET in PR #115 (open) | The README on `develop` still introduces its phase list with "Everything below is planned" |

## Reproduce

On `develop` (Docker needed):

```bash
go test -race ./internal/eod/... ./cmd/eod/... ./internal/recon/... ./internal/statements/... ./cmd/statements/...
go test -race -run 'TestCrashAfterEachStep|TestTwoOrchestratorsRace' ./internal/eod/
make up && make smoke   # eod, recon and statements as compose jobs
```

Then `make prove` (scenario `p8-4-eod-crash-rerun`, which runs last because it
moves the ledger's business date back).

## What is simulated

- The p8-4 scenario moves the ledger's open day back to the third-last day of
  the previous month with an UPDATE as the database superuser, because the
  ledger cannot close a day in the future.
- It passes the ledger close and the product engine into the orchestrator
  through `eod.Config`, in process; it does not run the `cmd/eod` binary.
- It runs one Wakala contract through the product engine. No Murabaha
  schedule is part of the scenario.
- The seal signer is in memory, not OpenBao.
- The compose ledger closes its business day on a short demo timer
  (`LEDGER_DAY_CLOSE_EVERY`), so `make smoke` can run end of day.
- Reconciliation uses the rail simulator's camt.053, which is generated.

## Known gaps and open decisions

- Compose does not give eod the `eod` certificate or a product book, so the
  local stack never closes a day through eod or runs the product engine.
- The package comment of `internal/prove/gate_p8.go` still says `cmd/eod`
  does not wire `CloseBusinessDay` or the product engine; since PR #158 it
  does, when configured.
- A step that reports `NOT BUILT` counts as done, by a recorded design
  decision ([end-of-day.md](../design/end-of-day.md), "Decisions for review"),
  and is listed in the run report.
- Suspense postings are approved through `recon suspense`, not the console.
- Statements are written as files. Signing statements is not done ([statements.md](../design/statements.md)); delivery to customers is not built.
- Issue #63 (P8.4) is still open although PR #157 has merged.
