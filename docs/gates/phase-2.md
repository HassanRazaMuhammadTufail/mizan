# Phase 2 gate: Customers

**Gate verdict: NOT PASSED.** Most of the phase is merged. Three things keep the
gate open: the gate scenarios are in an open pull request (#140), one scenario
reports NOT BUILT (a customer reading another customer's record, issue #123),
and PII protection (P2.8) is only partly built.

Last verified: 2026-12-21, against `develop` at `5015478`. This was read from
the code, the tests' names and the pull request text. The harness was not
re-run for this document, so PASS lines for #140 are what its description
reports, not something checked again here.

Tasks: P2.1 to P2.9 (issues #16 to #24). Plan:
[implementation-plan.md](../plan/implementation-plan.md). Design:
[customers.md](../design/customers.md).

## The demo, as the plan states it

Onboard a customer, pass KYC, get an IBAN and a ledger account; a sanctions
hit freezes the account.

On `develop` this runs only as Go integration tests (and, once #140 merges, as
`make prove` scenarios). The customers service is not in `make up` on
`develop`; that is open PR #138.

## Gate criteria

The plan's gate: the demo runs, the proof harness scenarios pass, a negative
control fails as it should, and the README and both pages say what is true.
ADR-008 adds the phase 2 evidence: KYC, tier, IBAN and screening table tests
with a published list fixture, and a log search showing no raw ID numbers.

| Criterion | Status | Evidence |
|---|---|---|
| Shared audit log package, hash-chained, with a verifier (P2.1) | MET on develop (PR #89) | `internal/platform/audit`: `TestRecordAndVerify`, `TestTamperDetected`, `TestAppendOnlyEvenForOwner`, `TestConcurrentWritersChainIsGapFree` |
| Customers migration, tiers, limits, gRPC contract (P2.2) | MET on develop (PR #95) | `migrations/customers/00001_customers_schema.sql`, `proto/mizan/customers/v1`, `TestCustomersEndToEnd` |
| IBAN package: mod-97 check, UAE format, generation (P2.3) | MET on develop (PR #83) | `internal/iban`: `TestNewMatchesPublishedExample`, `TestSubstitutionsAndTranspositionsRejected`, `TestNewRoundTrip` |
| Envelope encryption of ID numbers, blind index, key rotation test (P2.4) | MET on develop (PR #90) | `internal/platform/envelope`: `TestEnvelopeAgainstOpenBao`, `TestRotationAndRewrap`, `TestBlindIndex`; customers test "duplicate Emirates ID refused across an index key rotation" |
| Onboarding and KYC states, mocked ID check, tiers, ledger account opened on verification (P2.5) | MET on develop (PR #101) | `TestOnboardingAndKyc`: "verification activates, raises the tier, opens one account with a valid IBAN", "crash after the ledger call: a retry finishes it, still one account", "concurrent retries of one submission open exactly one account" |
| Sanctions and PEP screening: synthetic list, name normalisation, fuzzy matching, thresholds (P2.6) | MET on develop (PRs #91, #108) | `internal/screening` tests with `testdata/un_list.xml` and `testdata/pep.csv`; `TestScreening` |
| Potential match suspends; confirmed match freezes through the ledger (P2.6) | MET on develop (PR #108) | `TestScreening`: "a potential match suspends; KYC does not reactivate; no account opens", "a confirmed match freezes the customer and the ledger account" |
| Maker-checker for staff actions: lift a freeze, change a limit; same person cannot approve (P2.7) | MET on develop (PR #122) | `TestCustomerChanges`: "a limit override takes a second person...", "lifting a confirmed freeze: two people, in customers and in the ledger" |
| PII protection: masking in logs and events (P2.8) | PARTIAL | Masked reads and "no personal data in the logs" subtests exist (`TestCustomersEndToEnd`, `TestOnboardingAndKyc`, `TestScreening`, `TestCustomerChanges`; `internal/customers/service/mask.go`; `internal/platform/logging`). No events carry customer data yet (no service outbox, see phase 4). |
| PII protection: every PII read audited (P2.8) | NOT BUILT | `RevealCustomerPii` returns UNIMPLEMENTED; the test "RevealCustomerPii is UNIMPLEMENTED until P2.8" is in `TestCustomersEndToEnd`. Issue #23 is open. |
| A customer actor may read only their own record | NOT BUILT | Issue #123 (open). Customers does not compare the `customer:<id>` actor with the record asked for. |
| Harness scenarios p2-onboarding, p2-screening, p2-maker-checker | MET in PR #140 (open) | `internal/prove/gate_p2.go` on branch `p2/gate-scenarios`; PR text reports PASS, with a negative control caught for each |
| Harness scenario p2-customer-isolation | NOT BUILT | Same branch. It reports NOT BUILT while #123 is open, and is never counted as a pass |
| Negative control fails as it should | MET in PR #140 (open) for the three scenarios above | `GateControl` in `internal/prove/gate.go`. The phase 1 controls (`double-count-replays`, `skip-idempotency`) are on `develop` |
| README and pages say what is true | NOT BUILT | The README status table still lists phase 2 as planned. Another branch is editing it; this document does not |

## Reproduce

On `develop` (Docker needed for the integration tests):

```bash
go test -race ./internal/platform/audit/... ./internal/iban/... \
  ./internal/platform/envelope/... ./internal/screening/... ./internal/customers/...
go test -race -run 'TestOnboardingAndKyc|TestScreening|TestCustomerChanges|TestCustomersEndToEnd' \
  ./internal/customers/service/
```

On the `p2/gate-scenarios` branch (PR #140, open), `make prove` runs the
ledger run and then `p2-onboarding`, `p2-screening`, `p2-maker-checker` and
`p2-customer-isolation`. On `develop` today, `make prove` runs the phase 1
scenarios only (1 to 5 and 9, invariants I1 to I6, two negative controls).

## What is simulated

- The ID check is `MockIDVerifier`. It looks at no document
  ([customers.md](../design/customers.md), "The ID check is a mock").
- The sanctions list and the PEP list are synthetic files in a UN-like format.
  They are not the UN consolidated list.
- Key management for ID numbers is OpenBao in dev mode in the integration
  tests. The harness uses an in-memory key service in its place.
- No real customer data exists anywhere. Names and Emirates ID numbers in tests
  are generated.

## Known gaps and open decisions

- #123: a customer actor can read another customer's record through the
  onboarding path. Decision recorded: customers alone maps the login subject to
  a customer id.
- #23 (P2.8): audited full PII reads (`RevealCustomerPii`) are not built.
- Names are stored in plaintext so that screening can match them across the
  base ([customers.md](../design/customers.md)); this is a stated choice, not a
  gap, but a reviewer should confirm it.
- Re-screening when lists change exists as a worker and is tested; suppression
  with a re-review interval is not built.
- Customers is not yet in `make up` (PR #138, open).
