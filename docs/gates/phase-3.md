# Phase 3 gate: Payments and rail

**Gate verdict: every criterion is met; NOT PASSED until the owner accepts
it.** The last items closed on 2026-12-22: payments arriving from other banks
are credited on the running stack (PR #217), CI validates the ISO 20022
golden files against the official schemas (PR #220), and the model-based saga
test and the two race scenarios are merged (PR #223). That work found a
defect that could send a refused payment after its hold was released; it is
fixed (PR #222). A rarer case of the same loss is a risk the owner accepted
(issue #219), and two more gaps are listed below.

Last verified: 2026-12-22, against `develop` at `23d48ae`. Code and test
names were read on that commit. `make prove` on it: [output](README.md#make-prove-on-develop-at-23d48ae).
CI's proof harness job passed on the same tree (PR #194's final run), with
all four phase 3 scenarios PASS. `make smoke` and `make demo-full` passed on
GitHub's Linux runners on the same tree (`.github/workflows/stack.yml`, PR
#194), and run nightly on develop
([how these were checked](README.md#how-these-were-checked)).

The criteria closed on 2026-12-22 (PRs #217, #220, #222, #223) were checked again on `1d9852a`: CI passed on each PR, including the proof harness job, and a local `make prove` on #223's branch passed all 18 scenarios.

Tasks: P3.1 to P3.11 (issues #25 to #35). Design:
[payments.md](../design/payments.md),
[fraud-rules.md](../design/fraud-rules.md),
[reconciliation.md](../design/reconciliation.md), [mtls.md](../design/mtls.md).

## The demo, as the plan states it

An internal transfer and an outbound payment through the simulated rail that
times out, answers twice and returns money, with reconciliation clean.

On `develop`, `make up && make smoke` runs internal transfers and an outbound
payment settled by the rail, then runs the `eod` and `recon` jobs for that
business day; `smoke verify` checks that eod's reconcile step ran and that
recon matched the outbound payment. The timeout, the double answer and the
return are shown by `make prove` (p3-7, p3-8) and by `TestOutboundPayments`
and `TestReturnsOfOutboundPayments`, not by the running stack. Since PR #217
the smoke and the demo fund accounts with real inbound payments through the
rail, and reconciliation in the running stack finds no breaks.

## Gate criteria

ADR-008 phase 3 evidence: a model-based saga test, failpoint crashes, contract
checks, mTLS refusal of an unknown caller, scenarios 6 to 8, and reconciliation
finding planted breaks.

| Criterion | Status | Evidence |
|---|---|---|
| Payments migration and idempotency table (P3.1) | MET on develop (PR #102) | `migrations/payments/00001_payments_schema.sql` |
| ISO 20022 package: pacs.008, pacs.002, pacs.004, camt.053, golden files (P3.2) | MET on develop (PR #93) | `internal/iso20022`: `TestGolden`, `TestRoundTripStructs`, `testdata/*.golden.xml` |
| Golden files validated against the official XSDs | MET on develop (PR #220) | Issue #92 closed. The four schemas are in [`internal/iso20022/testdata/xsd`](../../internal/iso20022/testdata/xsd), unmodified (`TestXSDsAreUnmodified`). `TestXSDValidation` checks all five golden files in CI, where a missing `xmllint` fails; `TestXSDValidationCatches` is the control. It covers the sample messages, not every message the package can build, nor any clearing system's usage rules |
| Simulated rail: instant settlement, delay, fail, duplicate, drop, camt.053 (P3.3) | MET on develop (PRs #96, #166) | `internal/rail`: `TestFaultModes`, `TestSettlementDeliveryAndStatements`, `TestDuplicateUETRIsIdempotent`, `TestReturns`. PR #166 adds the participant-wide camt.053 and a read-only statement identity. The rail runs in `make up` |
| Internal transfers: free, idempotent, KYC and limit checks (P3.4) | MET on develop (PR #114) | `TestInternalTransfers`: "8 concurrent identical requests: one ledger transaction", "KYC not verified, or suspended: refused...", "crash after the ledger posted: the retry finishes with one posting" |
| Outbound saga: hold, send, settle or void; unknown keeps the hold; recovery after restart (P3.5) | MET on develop (PRs #129, #143) | `TestOutboundPayments`: "timeout: unknown, hold kept through hold expiry, a later ACSC settles", "duplicate pacs.002: applied once", "out of order...", "crash after the ledger hold, before recording it: one hold" |
| Duplicate pacs.002 test is stable | MET on develop (PR #155) | Issue #150 closed. `TestOutboundPayments` counts settlements and adds "the same pacs.002 applied concurrently: settled once" |
| Inbound payments and returns (P3.6) | MET on develop (PRs #134, #217) | Customers' `ResolveAccount` maps an IBAN to its account, for payments only, and `cmd/payments` credits inbound payments with it. `make smoke` and `make demo-full` send real ones through the rail, including one to an unknown IBAN that is returned AC01. Tests: `TestInboundPayments`: "credited through the rail; delivered again, credited once", "unknown IBAN: returned to the rail with pacs.004 AC01, nothing posted", "sanctions match: returned with RR04, nothing posted", "potential match: held in suspense, customer not credited"; `TestReturnsOfOutboundPayments`: "settled outbound returned: customer credited back once". Not built: releasing or returning money held in suspense |
| Payees and screening (P3.7) | MET on develop (PR #134) | `TestPayees`: "add a clear payee: masked, screened, idempotent, paid", "cooling-off: a new payee cannot be paid yet", "potential match: saved pending review, cannot be paid", "another customer's payees are invisible; staff read". The local `compose.yaml` sets `PAYEE_COOLING_OFF` to `0s` so that `make smoke` can pay a new payee; the service default is 1 h. Compose loads no sanctions list into payments (`SCREENING_UN_LIST` unset), so on `make up` `AddPayee` answers `SCREENING_NOT_CONFIGURED`; the smoke and the demo write the payee through the payments store with a clear screening, and the demo says so |
| Fraud rules: 24h new-payee cap, velocity (P3.8) | MET on develop (PRs #147, #173) | `internal/fraud`: `TestRuleBoundaries`, `TestSyntheticScenarios`, `TestErrorsAreNotDecisions`. Wired into payments before any hold: `TestFraudRulesOnTransfers` ("velocity: the eighth payment in an hour is held for review, nothing posted, replayed", "fail closed: ..."), `TestFraudRulesOnOutboundPayments` ("new-payee 24h cap: past 10,000 AED to new payees is blocked, nothing held or sent") |
| Fraud rules: step-up (P3.8) | MET on develop as planned, mocked (PRs #147, #173) | The plan asks for a "mocked step-up", and the owner confirmed on 2026-12-22 that it stays one: a known limit, not an open item. The rules decide when step-up is needed, and payments enforces it. The only second factor is `fraud.MockStepUp`, off by default and enabled with `FRAUD_MOCK_STEP_UP=true` for local runs (`cmd/payments/main.go`). `TestFraudRulesOnTransfers`: "step-up: required, then passed once with the mocked code, replayed, never reused". No real step-up channel exists |
| Reconciliation against camt.053, breaks listed (P3.9) | MET on develop (PRs #142, #166) as a package and `cmd/recon` | `internal/recon` `TestIntegrationReconciliation`: "clean day has no breaks", "each break found exactly once", "re-runs give the same report and write nothing", "staff explain and resolve, audited"; `TestIntegrationParticipantWideStatement` |
| Reconciliation run daily (wired into eod, compose and the ledger policy) | MET on develop (PRs #153, #177, #183, #189) | Issue #141 closed. PR #153: the ledger's `recon_suspense` account (`migrations/ledger/00005_recon_suspense.sql`), the `recon` ledger policy, and eod's reconcile step; `TestIntegrationEODReconcilesToSuspense` (`cmd/eod`). PR #177: `ListPaymentsForReconciliation`, allowed only for `recon` (`TestReconciliationFeedOnlyRecon` in the mTLS matrix); `cmd/recon` and eod's reconcile step read payments through it and refuse `PAYMENTS_DATABASE_URL` (`TestReconConfigRefusesPaymentsDatabase`). PR #183: `recon` is a compose job and `make smoke` runs it. PR #189: compose configures eod's reconcile step, reading the rail's participant-wide camt.053; `smoke verify` fails if that step reports NOT BUILT. "Daily" means each time eod runs; nothing schedules eod in the local stack. `make smoke` runs eod and recon for its business day, and it passed on GitHub's Linux runners on `23d48ae`'s tree (`stack.yml`, PR #194; nightly) |
| mTLS across payments, customers and ledger (P3.10) | MET on develop (PR #152) | `internal/mtlsmatrix`: `TestMatrix`, `TestTransportRefusals`, `TestDeniedCallWritesNothing`, `TestPolicyCoversEveryRPC`, `TestStaffAPIRows` |
| Pacs.008 debtor is the customer (FATF R.16) | MET on develop (PRs #162, #178) | Issue #128 closed. Payments asks customers for the originator (`GetPaymentOriginator`) at the send; `TestOutboundPayments` checks the debtor on the rail's record and "originator refused at the send (customer suspended after the hold): voided, nothing sent". PR #178 shortens only the pacs.008 name to 140 characters: "a 180-character legal name: sent shortened, settles", `TestTruncateName` |
| Harness scenarios (P3.11): p3-3 retries, p3-6 crash after hold, p3-7 rail timeout, p3-8 rail duplicate | MET on develop (PR #140) | CI's `make prove` on `23d48ae`'s tree (PR #194): p3-3 23/23, p3-7 19/19, p3-8 16/16, p3-6 17/17 checks, all PASS; controls caught for p3-3, p3-6 and p3-7. p3-8 has no negative control. Local run: [output](README.md#make-prove-on-develop-at-23d48ae) |
| Model-based saga test | MET on develop (PR #223) | `internal/payments/service` `TestSagaModel`: random sequences of payments, rail answers, faults and crashes against the real payments, ledger and customers services with a scripted rail, compared with a small model after every step. Two permanent controls must be caught. It counts the known risk of issue #219 and does not hide it. Left out: fraud rules, inbound payments, the rail simulator ([payments.md](../design/payments.md), "Model-based saga test") |
| Daily-limit race and KYC expiring while a payment waits (ADR-008) | MET on develop (PR #223) | Harness scenarios `p3-daily-limit-race` and `p3-kyc-expiry`, in `make prove`: `p3-daily-limit-race` 20/20 and `p3-kyc-expiry` 35/35 checks, controls caught |
| README says what is true | MET (PR #115 and this change) | The phase 3 rows of the README's status table match this gate |
| "Both pages" say what is true (the plan's gate) | MET (2026-12-22), outside this repository | The two explainer pages, "Mizan platform overview" and "Mizan in plain words", were rewritten for v1.0 and state what is built, simulated and open. They are kept by the owner, not in this repository, so a reviewer cannot check them from here |

## Reproduce

On `develop` (Docker needed):

```bash
go test -race ./internal/iso20022/... ./internal/rail/... ./internal/payments/... \
  ./internal/fraud/... ./internal/recon/... ./internal/mtlsmatrix/... ./cmd/eod/...
go test -race -run 'TestInternalTransfers|TestOutboundPayments|TestInboundPayments|TestPayees|TestFraudRules' \
  ./internal/payments/service/
make prove        # p3-3-transfer-retries, p3-7-rail-timeout, p3-8-rail-duplicate, p3-6-crash-after-hold
make up && make smoke
```

## What is simulated

- The rail is Mizan's own simulator (`internal/rail`, `cmd/rail`), not a real
  payment scheme. It uses test BICs only (`TestParticipantMustBeTestBIC`).
- The simulator stands in for the UAE instant payment system. Its faults (delay,
  fail, duplicate, drop) are rules set by the harness.
- The ID check and sanctions lists behind payees and inbound screening are the
  phase 2 synthetic ones.
- Step-up is a fixed code (`fraud.MockStepUp`), as the plan asks. A real
  second factor (a one-time code or device binding) is a known limit that the
  owner accepted on 2026-12-22; nothing here protects a real customer.
- In `make prove` the harness saves payees through the payments store, as the
  api service would (docs/design/proof-harness.md).

## Known gaps and open decisions

- Accepted risk, issue #219: a crash right after the send, then a refusal
  before the next attempt, voids a payment the rail has. The bank pays and
  the customer is not charged. An incident is logged; nothing prevents it.
- Found by the saga model and not fixed ([payments.md](../design/payments.md),
  "Known gaps"; reproduced in `saga_known_gaps_test.go`): a hold released
  because the payee's screening changed can be reused if the payee is cleared
  again before the retry; and a hundred blocked payments keep recovery from
  every other one.
- Between a KYC expiry and the customers service's next expiry run, a new
  internal transfer still goes through.
- A customer cannot read their own full IBAN through any API.
- The local `PAYEE_COOLING_OFF=0s` in compose was flagged in PR #160 for the
  owner's decision.
- Payments publishes `payment.settled` through its outbox (PR #182, phase 4;
  issue #38 closed); this gate does not depend on it.
- Issue #35 (P3.11) is open.
