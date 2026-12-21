# Phase 2 gate: Customers

**Gate verdict: NOT PASSED.** Every build task is merged, customer events with
no personal data are merged (PR #167), and all four phase 2 harness scenarios
passed in `make prove` on `4f8592f`, each with its negative control caught.
One gate criterion is not met on `develop`: the README there still lists
phase 2 as planned, and its replacement is in review (PR #115). Issue #24
(P2.9) is open.

Last verified: 2026-12-21, against `develop` at `4f8592f`. Code and test names
were read on that commit, and `make prove` was run on it: `VERDICT: PASS` ([output](README.md#make-prove-on-develop-at-4f8592f)).
`make up && make smoke` was run on `4f8592f`'s code (PR #189's branch, the
same tree) and printed `smoke run: OK` and `smoke verify: OK`. Results for open pull
requests are as their descriptions report them.

Tasks: P2.1 to P2.9 (issues #16 to #24). Plan:
[implementation-plan.md](../plan/implementation-plan.md). Design:
[customers.md](../design/customers.md).

## The demo, as the plan states it

Onboard a customer, pass KYC, get an IBAN and a ledger account; a sanctions
hit freezes the account.

On `develop` this runs in `make up` and `make smoke` (customers is in the
compose `core` profile; `smoke run` onboards four customers through KYC, and
customers opens each one's ledger account), in the Go integration tests, and
as the `make prove` scenarios below. The sanctions freeze is shown by `p2-screening`
and `TestScreening`, not by `make smoke`.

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
| Potential match suspends; confirmed match freezes through the ledger (P2.6) | MET on develop (PR #108) | `TestScreening`: "a potential match suspends; KYC does not reactivate; no account opens", "a confirmed match freezes the customer and the ledger account", "a list change finds a customer who was clean: rescreen blocks their account" |
| Maker-checker for staff actions: lift a freeze, change a limit; same person cannot approve (P2.7) | MET on develop (PR #122) | `TestCustomerChanges`: "a limit override takes a second person...", "lifting a confirmed freeze: two people, in customers and in the ledger" |
| PII protection: masking in logs (P2.8) | MET on develop (PR #160) | `internal/customers/service/pii_integration_test.go` `TestNoPersonalDataInLogs`; `internal/customers/piiguard`; `internal/platform/logging` |
| PII protection: masking in events (P2.8) | MET on develop (PR #167) | Customers writes its events to `customers.events.v1` through the outbox (`internal/customers/store/events.go`). `TestCustomerEvents` (`internal/customers/service/outbox_integration_test.go`) checks every published payload with `piiguard.CheckMessage`: no personal-data field name or value |
| PII protection: every full PII read audited (P2.8) | MET on develop (PR #160) | `TestRevealCustomerPii`: "a person gets the full record, and the read is audited with its reason", "refused without a reason, by a job, by another service, for nobody", "capped per person per day", "the cap holds under concurrency". Issue #23 closed |
| A customer actor may act only on their own record (issue #123) | MET on develop (PR #160) | `TestCustomerActorsActOnlyOnTheirOwnRecord`; issue #123 closed. Onboarding calls must carry a customer actor (PR #171, `TestOnboardingNeedsACustomerActor`) |
| Harness scenarios p2-onboarding, p2-screening, p2-maker-checker | MET on develop (PR #140) | `make prove` on `4f8592f`: 21/21, 31/31 and 17/17 checks, PASS ([output](README.md#make-prove-on-develop-at-4f8592f)) |
| Harness scenario p2-customer-isolation | MET on develop (PRs #140, #160) | `make prove` on `4f8592f`: 17/17 checks, PASS |
| Negative control fails as it should | MET on develop | Each of the four scenarios reported `control caught` on `4f8592f`: a rejected ID check, the potential-match customer, the second person's approval, and a resolver that trusts the actor string as a customer id |
| README and pages say what is true | MET in PR #115 (open) | The README on `develop` still lists phase 2 as planned. PR #115 replaces that with a row-by-row status |

## Reproduce

On `develop` (Docker needed):

```bash
go test -race ./internal/platform/audit/... ./internal/iban/... \
  ./internal/platform/envelope/... ./internal/screening/... ./internal/customers/...
go test -race -run 'TestOnboardingAndKyc|TestScreening|TestCustomerChanges|TestCustomersEndToEnd|TestCustomerActorsActOnlyOnTheirOwnRecord|TestRevealCustomerPii|TestNoPersonalDataInLogs|TestCustomerEvents|TestOnboardingNeedsACustomerActor' \
  ./internal/customers/service/
make prove        # p2-onboarding, p2-screening, p2-maker-checker, p2-customer-isolation
make up && make smoke
```

## What is simulated

- The ID check is `MockIDVerifier`. It looks at no document
  ([customers.md](../design/customers.md), "The ID check is a mock").
- The sanctions list and the PEP list are synthetic files in a UN-like format.
  They are not the UN consolidated list.
- Key management for ID numbers is OpenBao in dev mode in compose and in the
  integration tests. The harness uses an in-memory key service in its place.
- In `make prove` the customers service runs in process, not as the compose
  container.
- No real customer data exists anywhere. Names and Emirates ID numbers in tests
  are generated.

## Known gaps and open decisions

- Issue #24 (P2.9) is open. Issue #23 (P2.8) is closed.
- #169 (open): low-severity hardening from the review of #160 and #162. Items
  3 and 4 are merged (PR #171); the issue is still open.
- Names are stored in plaintext so that screening can match them across the
  base ([customers.md](../design/customers.md)); this is a stated choice, not a
  gap, but a reviewer should confirm it.
- Suppression of a dismissed screening match with a re-review interval is not
  built.
