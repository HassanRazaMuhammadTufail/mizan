# Phase 8 gate: End of day

**Gate verdict: PASSED on 2026-12-22.** The orchestrator, the statements generator, the
reconciler, its wiring into `cmd/eod` and breaks to suspense are merged, the
crash-and-rerun scenario passes in `make prove`, and the README status is
merged (PR #115). Since PR #203 end of day in compose closes the business
day itself (the `eod` certificate) and runs the product engine: the compose
ledger has no cut-off of its own (`DAY_CLOSE_MANUAL`), and `make smoke` sets
up and funds one Wakala contract and checks the 0.89 AED profit accrual end
of day posts for the day. Since PR #216 the harness also runs outbound
payments in flight across a day close, and signs its seals through a real
OpenBao. Every criterion below is met. The plan ends each gate with the
owner's review of the phase; the owner accepted it on 2026-12-22. Passing
does not remove what is simulated or the known gaps, both listed below.

Phase 8 scenarios last verified: 2026-12-22, on PR #216, merged into
`develop` as `0ac9d9d`. `make prove` with seed 20261220 passed all 16
scenarios, on a laptop and in CI's proof harness job.

Everything else last verified: 2026-12-22, against `develop` at `23d48ae`. Code, test names
and `compose.yaml` were read on that commit. `make prove` on it: [output](README.md#make-prove-on-develop-at-23d48ae).
CI's proof harness job passed on the same tree (PR #194's final run), with
`p8-4-eod-crash-rerun` PASS. `make smoke` passed on GitHub's Linux runners
on the same tree (`.github/workflows/stack.yml`, PR #194): its eod job
reported `complete=true not built=[] blocked=[]` and `profit accrued on
2026-12-23: 0.89 AED ... as expected`. It runs nightly on develop ([how these were checked](README.md#how-these-were-checked)).

Tasks: P8.1 to P8.4 (issues #60 to #63). Design:
[end-of-day.md](../design/end-of-day.md), [statements.md](../design/statements.md).

## The demo, as the plan states it

Run end of day twice after a crash in the middle; nothing is done twice.

On `develop` this runs in `make prove` (`p8-4-eod-crash-rerun`) and in
`TestCrashAfterEachStep`. `make eod-run` and `make smoke` run the shipped
orchestrator as a compose job: the product step runs the engine over the
book, the close step closes the day through the ledger as `eod`, and
reconcile runs; no step reports NOT BUILT. No crash is injected on the
compose stack, and nothing reruns end of day there.

## Gate criteria

ADR-008 phase 8 evidence: a rerun after a crash changes nothing; planted
reconciliation breaks found.

| Criterion | Status | Evidence |
|---|---|---|
| End-of-day orchestrator: cut-off, close the day, expire holds, reconcile, sign the seal; each step restartable (P8.1) | MET on develop (PRs #125, #153, #158, #187, #189) | `internal/eod`: `TestCrashAfterEachStep`, `TestTwoOrchestratorsRace`, `TestFullRun`, `TestLeaseLostStopsTheRun`, `TestWaitsForCutoffWithoutCloser`, `TestInertProductRunsForAClosedDay`, `TestIntegration`. Steps whose work is not configured report `NOT BUILT:` and count as done; since PR #203 compose configures every step, and the smoke's eod reported `not built=[]` on `23d48ae`'s tree in `stack.yml`. `make smoke` fails unless eod completes the day and neither its product nor its reconcile step reported NOT BUILT (`deploy/smoke/verify.go`, `verifyEOD`) |
| Ledger API for close by date, and business day (supports P8.1) | MET on develop (PR #130) | `GetBusinessDay`, `CloseBusinessDay(date)` in `proto/mizan/ledger/v1` |
| Orchestrator calls `CloseBusinessDay` and runs the product engine in `cmd/eod` | MET on develop (PRs #158, #187, #203) | `cmd/eod/main.go`: with `EOD_TLS_CERT_FILE` and `EOD_TLS_KEY_FILE` the close step calls `CloseBusinessDay(date)` as `eod`; with `PRODUCT_BOOK_FILE` the product step runs the Wakala and Murabaha engine. Tests: `TestCloseConfig`, `TestProductConfig`, `TestProductOff`, `TestRPCCloser`, `TestIntegrationEODClosesAndRunsProducts` (`cmd/eod/wiring_integration_test.go`). Since PR #203 `compose.yaml` gives the `eod` job `EOD_TLS_CERT_FILE`, `EOD_TLS_KEY_FILE`, `PRODUCT_BOOK_FILE` and the product certificate, and the ledger runs with `DAY_CLOSE_MANUAL` (default `true` in compose): no cut-off or timer, so a day closes only when eod closes it (`cmd/ledger` `TestConfigManualDayClose`). In that mode, and with `DAY_CLOSE_EVERY`, the ledger lets `CloseBusinessDay` close a day dated after today in Asia/Dubai (`internal/ledger/service` `AllowCloseAhead`, `TestCloseBusinessDayAheadOfTheCalendar`); with a cut-off it still refuses. `make smoke` writes a book with one Wakala contract (`deploy/smoke/wakala.go`), funds it, and `verifyWakala` requires exactly one `profit_accrual` on D of 0.89 AED, computed independently (1,000,000 fils × 0.0325 / 365, half-even). The default book (`deploy/product/book.json`) is empty, so `make demo-full`'s product step posts nothing |
| Reconciliation step (P3.9) | MET on develop (PRs #153, #177, #189) | `cmd/eod` with `RECON_DATABASE_URL` reconciles the closed date and moves its breaks to suspense, reading payments over gRPC as `recon` and refusing `PAYMENTS_DATABASE_URL`: `TestReconConfigAbsent`, `TestReconConfigPresent`, `TestReconConfigRefusesPaymentsDatabase`, `TestIntegrationEODReconcilesToSuspense` (`cmd/eod/recon_integration_test.go`). Compose configures it for the `eod` job; `make smoke` fails if the step reports NOT BUILT, and passed in `stack.yml` on `23d48ae`'s tree. Issue #141 closed |
| Breaks to suspense, resolved by maker-checker (P8.2) | MET on develop (PRs #146, #153) | `migrations/ledger/00005_recon_suspense.sql`; `internal/recon` `TestIntegrationBreaksToSuspense`: "the reconciler proposes each break's difference, once", "self-approval is refused; a rejected proposal posts nothing", "approve posts once; retries and concurrent posts are safe", "resolving a break reverses its posting once", "ageing"; `TestAgeBucket`. Issue #61 closed |
| Monthly statements per customer, from the ledger only (P8.3) | MET on develop (PR #112) | `internal/statements`: `TestIntegrationStatementFromRealLedger` ("closing equals the ledger's balance at month end, from the database"), `TestGenerationFailsLoudly`, `TestVerifyCatchesTampering`, `TestDeterministic` |
| Harness: end of day killed after each step, rerun changes nothing (P8.4) | MET on develop (PR #157) | `p8-4-eod-crash-rerun` (`internal/prove/gate_p8.go`), run by `make prove` and by CI's proof harness job. On `23d48ae`'s tree (CI, PR #194) it passed 26/26 checks with its control caught (a rerun that ignores the run log closes the open day and posts the accrual again under a fresh key) |
| Planted reconciliation breaks found | MET on develop (PR #142), package level; not in the harness | `internal/recon` `TestIntegrationReconciliation`: "clean day has no breaks", "each break found exactly once", "re-runs give the same report and write nothing". On the compose stack `make smoke verify` expects one matched outbound payment and the funding posting as a ledger-without-payment break. In the harness, `p8-midnight` reconciles two days with date skew only; planted breaks have no harness scenario |
| Payments in flight across midnight | MET on develop (PR #216) | `p8-midnight` (`internal/prove/gate_p8_midnight.go`), 63/63 checks, control caught (an end of day that releases the holds still waiting on the rail). Four outbound payments are held on day D with no answer from the rail when end of day closes D. Each hold survives the close and is settled or released exactly once, dated D+1: on the rail's late answer, or by recovery. D's books and seal do not change. Internal transfers racing the close each post once, on D or D+1. The days are moved; the clock does not pass a real midnight |
| Seal signed at day close in the harness | MET on develop (PR #216) | Both phase 8 scenarios sign and verify seals through a real OpenBao container, compose's image, set up by `deploy/openbao`'s own scripts and policy (`internal/prove/gate_p8_env.go`) |
| README says what is true | MET on develop (PRs #115, #203) | The README's phase 8 row matches the code on `23d48ae`: eod runs the product engine, closes the day and reconciles it in compose; `make smoke` checks the accrual |
| "Both pages" say what is true (the plan's gate) | MET (2026-12-22), outside this repository | The two explainer pages, "Mizan platform overview" and "Mizan in plain words", were rewritten for v1.0 and state what is built, simulated and open. They are kept by the owner, not in this repository, so a reviewer cannot check them from here |

## Reproduce

On `develop` (Docker needed):

```bash
go test -race ./internal/eod/... ./cmd/eod/... ./internal/recon/... ./internal/statements/... ./cmd/statements/...
go test -race -run 'TestCrashAfterEachStep|TestTwoOrchestratorsRace' ./internal/eod/
make up && make smoke   # eod (product, close, reconcile), recon and statements as compose jobs
```

Then `make prove` (scenarios `p8-midnight` and `p8-4-eod-crash-rerun`, which
run last because they move the ledger's business date back).

## What is simulated

- The p8-4 scenario moves the ledger's open day back to the third-last day of
  the previous month with an UPDATE as the database superuser, because the
  ledger cannot close a day in the future.
- It passes the ledger close and the product engine into the orchestrator
  through `eod.Config`, in process; it does not run the `cmd/eod` binary.
- It runs one Wakala contract through the product engine. No Murabaha
  schedule is part of the scenario.
- p8-midnight moves the days in the same way, to eight days before the end of
  the previous month, and holds back the rail's answers to choose when they
  arrive.
- OpenBao runs in its dev mode, as in compose.
- The compose ledger has no cut-off (`DAY_CLOSE_MANUAL`, PR #203): end of
  day closes each day when it is run, so local business days run ahead of
  the calendar. A real deployment would set the 24:00 Asia/Dubai cut-off.
- The smoke sets the Wakala contract up with the product engine's code
  in its own process, as a printed stand-in, because the smoke container
  cannot start the product job.
- Reconciliation uses the rail simulator's camt.053, which is generated.

## Known gaps and open decisions

- Not covered by p8-midnight: inbound payments and returns across the close,
  month end with a payment in flight, a real clock midnight, and staff
  approving the suspense items.
- A payment the rail dates D and the ledger D+1 is a break in both days'
  reconciliation, by design ([reconciliation.md](../design/reconciliation.md),
  decision 2). The two proposed suspense amounts cancel; staff clear both.
- In the harness the customers service's PII key and the cards token vault
  still use in-memory stand-ins for OpenBao.
- A step that reports `NOT BUILT` counts as done, by a recorded design
  decision ([end-of-day.md](../design/end-of-day.md), "Decisions for review"),
  and is listed in the run report.
- Suspense postings are approved through `recon suspense`, not the console.
- Statements are written as files. Signing statements is not done ([statements.md](../design/statements.md)); delivery to customers is not built.
