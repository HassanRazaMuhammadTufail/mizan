# Phase 3 gate: Payments and rail

**Gate verdict: NOT PASSED.** Internal transfers, the outbound saga, the ISO
20022 package and the rail simulator are merged and tested. Inbound payments,
payees, fraud rules, reconciliation, the mTLS matrix and the gate scenarios are
in open pull requests. The fraud rules are a package only and are not called by
the payments service.

Last verified: 2026-12-21, against `develop` at `5015478`. Read from code, test
names and pull request text; the harness was not re-run for this document.

Tasks: P3.1 to P3.11 (issues #25 to #35). Design:
[payments.md](../design/payments.md).

## The demo, as the plan states it

An internal transfer and an outbound payment through the simulated rail that
times out, answers twice and returns money, with reconciliation clean.

## Gate criteria

ADR-008 phase 3 evidence: a model-based saga test, failpoint crashes, contract
checks, mTLS refusal of an unknown caller, scenarios 6 to 8, and reconciliation
finding planted breaks.

| Criterion | Status | Evidence |
|---|---|---|
| Payments migration and idempotency table (P3.1) | MET on develop (PR #102) | `migrations/payments/00001_payments_schema.sql` |
| ISO 20022 package: pacs.008, pacs.002, pacs.004, camt.053, golden files (P3.2) | MET on develop (PR #93) | `internal/iso20022`: `TestGolden`, `TestRoundTripStructs`, `testdata/*.golden.xml` |
| Golden files validated against the official XSDs | NOT BUILT | Issue #92 (open). On develop `TestXSDValidation` is a skipped test that says the files are not validated. PR #139 (open) makes it run `xmllint` when the XSDs are present; it skips, and never passes, when they are absent. Nothing has been validated against the official schemas. |
| Simulated rail: instant settlement, delay, fail, duplicate, drop, camt.053 (P3.3) | MET on develop (PR #96) | `internal/rail`: `TestFaultModes`, `TestSettlementDeliveryAndStatements`, `TestDuplicateUETRIsIdempotent`, `TestReturns` |
| Internal transfers: free, idempotent, KYC and limit checks (P3.4) | MET on develop (PR #114) | `TestInternalTransfers`: "8 concurrent identical requests: one ledger transaction", "KYC not verified, or suspended: refused...", "crash after the ledger posted: the retry finishes with one posting" |
| Outbound saga: hold, send, settle or void; unknown keeps the hold; recovery after restart (P3.5) | MET on develop (PRs #129, #143) | `TestOutboundPayments`: "timeout: unknown, hold kept through hold expiry, a later ACSC settles", "duplicate pacs.002: applied once", "out of order...", "crash after the ledger hold, before recording it: one hold" |
| Duplicate pacs.002 test is stable | PARTIAL | Issue #150: it failed once in CI. PR #155 (open) changes the check to count settlements and adds a concurrent test |
| Inbound payments and returns (P3.6) | MET in PR #134 (open) | PR text: credit once after 8 concurrent redeliveries; unknown IBAN returned AC01; sanctions match returned RR04; potential match held in suspense; pacs.004 return credits once |
| Payees and screening (P3.7) | MET in PR #134 (open) | Same PR: `AddPayee`, `ListPayees`, `DeletePayee`, screened on add, mod-97 check, cooling-off period |
| Fraud rules: 24h new-payee cap, velocity, step-up (P3.8) | PARTIAL, PR #147 (open) | Package `internal/fraud` only. It is not called by the payments service. Step-up is a decision outcome; no step-up flow exists |
| Reconciliation against camt.053, breaks listed (P3.9) | MET in PR #142 (open), not wired | `internal/recon`, `cmd/recon`; PR text reports a clean day and each planted break kind found. Wiring into eod, compose and ledger policy is issue #141; PR #153 (open) does the ledger and eod part |
| mTLS across payments, customers and ledger (P3.10) | MET in PR #152 (open) | `internal/mtlsmatrix`: 3 servers by 15 callers, 600 cells; transport refusals (no certificate, other CA, expired, TLS 1.2, plaintext) per the PR text |
| Harness scenarios (P3.11): p3-3 retries, p3-6 crash after hold, p3-7 rail timeout, p3-8 rail duplicate | MET in PR #140 (open) | `internal/prove/gate_p3.go` on `p2/gate-scenarios`; PR text reports PASS, with a control caught for p3-3, p3-6 and p3-7. p3-8 has no control |
| Model-based saga test | NOT BUILT | No such test exists. The saga is covered by the example-based tests above and by the failpoint-style crash subtests |
| Pacs.008 debtor must be the customer (FATF R.16) | NOT BUILT | Issue #128 (open) |
| README and pages say what is true | NOT BUILT | The README still lists phase 3 as planned |

## Reproduce

On `develop` (Docker needed):

```bash
go test -race ./internal/iso20022/... ./internal/rail/... ./internal/payments/...
go test -race -run 'TestInternalTransfers|TestOutboundPayments' ./internal/payments/service/
```

From PR #140's branch `p2/gate-scenarios`: `make prove` (the scenarios are the
last part of its output). On `develop`, `make prove` does not run them.
From PR #152's branch: `go test -race ./internal/mtlsmatrix/...`. From PR #142's
branch: `go test -race ./internal/recon/... ./cmd/recon/...`.

## What is simulated

- The rail is Mizan's own simulator (`internal/rail`, `cmd/rail`), not a real
  payment scheme. It uses test BICs only (`TestParticipantMustBeTestBIC`).
- The simulator stands in for the UAE instant payment system. Its faults (delay,
  fail, duplicate, drop) are rules set by the harness.
- The ID check and sanctions lists behind payees and inbound screening are the
  phase 2 synthetic ones.
- The harness saves payees through the payments store, because on
  `p2/gate-scenarios` there is no payee RPC (PR #134 adds one).

## Known gaps and open decisions

- Reconciliation, fraud rules, inbound payments and the mTLS matrix are not on
  `develop`. The gate cannot pass before they merge and the scenarios run on
  `develop`.
- #141: reconciliation wiring, rail and payments policies.
- #128: the pacs.008 debtor must be the customer.
- #92: ISO 20022 golden files unchecked against the XSDs.
- #150: duplicate pacs.002 test flake (PR #155).
- ADR-008 also lists a daily-limit race and KYC expiring while a payment
  waits. Neither has a harness scenario.
- No service writes a payment event to an outbox yet (phase 4, issue #38). The
  AML service has nothing to read from payments in the local stack.
