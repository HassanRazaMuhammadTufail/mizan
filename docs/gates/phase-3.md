# Phase 3 gate: Payments and rail

**Gate verdict: NOT PASSED.** Internal transfers, the outbound saga, inbound
payments and returns, payees, fraud rules, the originator check, the mTLS
matrix and the reconciler are merged and tested, and the four phase 3 harness
scenarios pass in `make prove` on `develop`. What keeps the gate open:
reconciliation is not run by end of day or in compose (PR #153 open, issue
#141), the ISO 20022 files have been checked against the official XSDs only
on a local machine, the camt.053 files failed that check and their fix is in
PR #180 (open), CI has no schemas (#92), step-up is a mock, there is no
model-based saga test, and the README is in review (#115).

Last verified: 2026-12-21, against `develop` at `46225da`. Code and test names
were read on that commit, and `make prove` was run on it: `VERDICT: PASS`
(output in [README.md](README.md#make-prove-on-develop-at-46225da)). Results
for open pull requests are as their descriptions report them.

Tasks: P3.1 to P3.11 (issues #25 to #35). Design:
[payments.md](../design/payments.md),
[fraud-rules.md](../design/fraud-rules.md),
[reconciliation.md](../design/reconciliation.md), [mtls.md](../design/mtls.md).

## The demo, as the plan states it

An internal transfer and an outbound payment through the simulated rail that
times out, answers twice and returns money, with reconciliation clean.

On `develop`, `make up && make smoke` runs an internal transfer and an outbound
payment settled by the rail (`smoke: OK` on `46225da`). The timeout, the
double answer and the return are shown by `make prove` (p3-7, p3-8) and by
`TestOutboundPayments` and `TestReturnsOfOutboundPayments`. A clean
reconciliation is shown by `TestIntegrationReconciliation`, not by the running
stack, because nothing runs the reconciler there. PR #183 (open) runs `recon`
as a compose job after end of day; its description reports one break, the
expected `ledger_without_payment` from the smoke's direct funding posting.

## Gate criteria

ADR-008 phase 3 evidence: a model-based saga test, failpoint crashes, contract
checks, mTLS refusal of an unknown caller, scenarios 6 to 8, and reconciliation
finding planted breaks.

| Criterion | Status | Evidence |
|---|---|---|
| Payments migration and idempotency table (P3.1) | MET on develop (PR #102) | `migrations/payments/00001_payments_schema.sql` |
| ISO 20022 package: pacs.008, pacs.002, pacs.004, camt.053, golden files (P3.2) | MET on develop (PR #93) | `internal/iso20022`: `TestGolden`, `TestRoundTripStructs`, `testdata/*.golden.xml` |
| Golden files validated against the official XSDs | PARTIAL, local run only; camt.053 fix in PR #180 (open) | Issue #92 (open). `TestXSDValidation` (PR #139) runs `xmllint` only when the XSDs are in `internal/iso20022/testdata/xsd/`; they are not committed, so on `develop` and in CI it skips with "golden file NOT XSD-validated". PR #180 reports a local run with the schemas downloaded from iso20022.org (kept gitignored): the pacs.008.001.08, pacs.002.001.10 and pacs.004.001.09 goldens valid; both camt.053.001.08 goldens invalid on `develop`, because `Ntry` lacks the `BkTxCd` that `ReportEntry10` requires. PR #180 writes `BkTxCd` on every entry and regenerates the goldens; after it all five pass locally. CI still skips |
| Simulated rail: instant settlement, delay, fail, duplicate, drop, camt.053 (P3.3) | MET on develop (PRs #96, #166) | `internal/rail`: `TestFaultModes`, `TestSettlementDeliveryAndStatements`, `TestDuplicateUETRIsIdempotent`, `TestReturns`. PR #166 adds the participant-wide camt.053 and a read-only statement identity. The rail runs in `make up` |
| Internal transfers: free, idempotent, KYC and limit checks (P3.4) | MET on develop (PR #114) | `TestInternalTransfers`: "8 concurrent identical requests: one ledger transaction", "KYC not verified, or suspended: refused...", "crash after the ledger posted: the retry finishes with one posting" |
| Outbound saga: hold, send, settle or void; unknown keeps the hold; recovery after restart (P3.5) | MET on develop (PRs #129, #143) | `TestOutboundPayments`: "timeout: unknown, hold kept through hold expiry, a later ACSC settles", "duplicate pacs.002: applied once", "out of order...", "crash after the ledger hold, before recording it: one hold" |
| Duplicate pacs.002 test is stable | MET on develop (PR #155) | Issue #150 closed. `TestOutboundPayments` counts settlements and adds "the same pacs.002 applied concurrently: settled once" |
| Inbound payments and returns (P3.6) | MET on develop (PR #134) | `TestInboundPayments`: "credited through the rail; delivered again, credited once", "unknown IBAN: returned to the rail with pacs.004 AC01, nothing posted", "sanctions match: returned with RR04, nothing posted", "potential match: held in suspense, customer not credited"; `TestReturnsOfOutboundPayments`: "settled outbound returned: customer credited back once" |
| Payees and screening (P3.7) | MET on develop (PR #134) | `TestPayees`: "add a clear payee: masked, screened, idempotent, paid", "cooling-off: a new payee cannot be paid yet", "potential match: saved pending review, cannot be paid", "another customer's payees are invisible; staff read". The local `compose.yaml` sets `PAYEE_COOLING_OFF` to `0s` so that `make smoke` can pay a new payee; the service default is 1 h |
| Fraud rules: 24h new-payee cap, velocity (P3.8) | MET on develop (PRs #147, #173) | `internal/fraud`: `TestRuleBoundaries`, `TestSyntheticScenarios`, `TestErrorsAreNotDecisions`. Wired into payments before any hold: `TestFraudRulesOnTransfers` ("velocity: the eighth payment in an hour is held for review, nothing posted, replayed", "fail closed: ..."), `TestFraudRulesOnOutboundPayments` ("new-payee 24h cap: past 10,000 AED to new payees is blocked, nothing held or sent") |
| Fraud rules: step-up (P3.8) | PARTIAL | The rules decide when step-up is needed, and payments enforces it. The only second factor is `fraud.MockStepUp`, off by default and enabled with `FRAUD_MOCK_STEP_UP=true` for local runs (`cmd/payments/main.go`). `TestFraudRulesOnTransfers`: "step-up: required, then passed once with the mocked code, replayed, never reused". No real step-up channel exists |
| Reconciliation against camt.053, breaks listed (P3.9) | MET on develop (PRs #142, #166) as a package and `cmd/recon` | `internal/recon` `TestIntegrationReconciliation`: "clean day has no breaks", "each break found exactly once", "re-runs give the same report and write nothing", "staff explain and resolve, audited"; `TestIntegrationParticipantWideStatement` |
| Reconciliation run daily (wired into eod, compose and the ledger policy) | NOT BUILT on develop; PRs #153, #177, #183 (open) | Issue #141 (open). `cmd/eod` says its reconcile step reports NOT BUILT; `cmd/recon` is not in `compose.yaml`. PR #153 adds the ledger's `recon_suspense` code and account, the `recon` ledger policy, and the eod step. PR #177 (#141 item 3) adds `ListPaymentsForReconciliation`, allowed only for `recon`, and makes `cmd/recon` and eod's reconcile step read payments through it instead of payments' database (both refuse `PAYMENTS_DATABASE_URL`); `TestReconciliationFeedOnlyRecon` in the mTLS matrix. PR #183 adds `recon` to compose as a job; there it still reads payments' database, and eod's reconcile step stays off |
| mTLS across payments, customers and ledger (P3.10) | MET on develop (PR #152) | `internal/mtlsmatrix`: `TestMatrix`, `TestTransportRefusals`, `TestDeniedCallWritesNothing`, `TestPolicyCoversEveryRPC`, `TestStaffAPIRows` |
| Pacs.008 debtor is the customer (FATF R.16) | MET on develop (PR #162) | Issue #128 closed. Payments asks customers for the originator (`GetPaymentOriginator`) at the send; `TestOutboundPayments` checks the debtor on the rail's record and "originator refused at the send (customer suspended after the hold): voided, nothing sent" |
| Harness scenarios (P3.11): p3-3 retries, p3-6 crash after hold, p3-7 rail timeout, p3-8 rail duplicate | MET on develop (PR #140) | `make prove` on `46225da`: p3-3 23/23, p3-7 19/19, p3-8 16/16, p3-6 17/17 checks, all PASS; controls caught for p3-3, p3-6 and p3-7. p3-8 has no negative control |
| Model-based saga test | NOT BUILT | No such test exists. The saga is covered by the example-based tests above and by the crash subtests |
| Daily-limit race and KYC expiring while a payment waits (ADR-008) | NOT BUILT | No harness scenario. Limits are tested in "limits apply to outbound payments, and count them" |
| README and pages say what is true | MET in PR #115 (open) | The README on `develop` still lists phase 3 as planned |

## Reproduce

On `develop` (Docker needed):

```bash
go test -race ./internal/iso20022/... ./internal/rail/... ./internal/payments/... \
  ./internal/fraud/... ./internal/recon/... ./internal/mtlsmatrix/...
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
- Step-up is a fixed code (`fraud.MockStepUp`).
- In `make prove` the harness saves payees through the payments store, as the
  api service would (docs/design/proof-harness.md).

## Known gaps and open decisions

- #141: reconciliation wiring (PR #153, stacked on #146).
- #92: the XSDs are not in CI, so CI never validates the golden files. The
  only validation is PR #180's local run; camt.053 on `develop` fails it until
  #180 merges.
- The local `PAYEE_COOLING_OFF=0s` in compose was flagged in PR #160 for the
  owner's decision.
- Payments writes no event to an outbox on `develop` (phase 4, issue #38).
  PR #182 (open, stacked on #179) publishes `payment.settled`. Until it merges
  the AML service has nothing to read from payments in the local stack.
- PR #177 has recon read payments over gRPC; PR #183's compose job still gives
  recon a payments database login. Whichever merges second has to follow the
  other.
- Issue #35 (P3.11) is open.
