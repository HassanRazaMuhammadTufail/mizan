# Phase 2 gate: Customers

**Gate verdict: PASSED on 2026-12-22.** Every criterion below is met.
Every build task is merged, customer events with no personal data are
merged (PR #167), the README status for phase 2 is merged (PR #115), and
all four phase 2 harness scenarios pass, each with its negative control
caught. Customers now verifies the customer token itself (PR #202). The
plan ends each gate with the owner's review of the phase; the owner accepted
it on 2026-12-22. Passing does not remove what is simulated or the known
gaps, both listed below.

Last verified: 2026-12-22, against `develop` at `23d48ae`. Code and test
names were read on that commit. `make prove` on it: [output](README.md#make-prove-on-develop-at-23d48ae).
CI's proof harness job passed on the same tree (PR #194's final run), with
all four phase 2 scenarios PASS. `make smoke` and `make demo-full` passed on
GitHub's Linux runners on the same tree (`.github/workflows/stack.yml`, PR
#194), and run nightly on develop once stack.yml is on `main`
([how these were checked](README.md#how-these-were-checked)).

Tasks: P2.1 to P2.9 (issues #16 to #24). Plan:
[implementation-plan.md](../plan/implementation-plan.md). Design:
[customers.md](../design/customers.md).

## The demo, as the plan states it

Onboard a customer, pass KYC, get an IBAN and a ledger account; a sanctions
hit freezes the account.

On `develop` this runs in `make up` and `make smoke` (customers is in the
compose `core` profile; `smoke run` onboards four customers through KYC, and
customers opens each one's ledger account), in the Go integration tests, and
as the `make prove` scenarios below. `make demo-full` also shows a potential
match suspending a fifth applicant. The confirmed-match freeze is shown by
`p2-screening` and `TestScreening`, not by `make smoke` or `make demo-full`.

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
| A customer actor may act only on their own record (issue #123) | MET on develop (PRs #160, #171, #202) | `TestCustomerActorsActOnlyOnTheirOwnRecord`; issue #123 closed. Onboarding calls must carry a customer actor (PR #171, `TestOnboardingNeedsACustomerActor`). Since PR #202 customers also verifies the customer token itself (`internal/platform/usertoken`, audience required) and refuses a `customer:<sub>` actor from any certificate unless a valid token names that `sub`: `internal/customers/service` `TestCertIdentityVerifiesTheCustomerToken`, `TestMetadataIdentityCustomerToken`; `cmd/customers` `TestConfigCustomerToken` (refuses to start under mutual TLS without issuer, audience and key) |
| Onboarding refusals do not reveal why (#169 item 6) | MET on develop (PR #192) | A customer-actor onboarding refused for a duplicate ID number gets the generic `CANNOT_ONBOARD`: `internal/customers/service` `TestCustomerActorDuplicateNumberIsAGenericRefusal`. Issue #169 closed |
| Harness scenarios p2-onboarding, p2-screening, p2-maker-checker | MET on develop (PR #140) | CI's `make prove` on `23d48ae`'s tree (PR #194): 21/21, 31/31 and 17/17 checks, PASS. Local run: [output](README.md#make-prove-on-develop-at-23d48ae) |
| Harness scenario p2-customer-isolation | MET on develop (PRs #140, #160, #202) | CI's `make prove` on `23d48ae`'s tree: 19/19 checks, PASS (17 on `4f8592f`; PR #202 added the token checks in `internal/prove/gate_p2.go`) |
| Negative control fails as it should | MET on develop | Each of the four scenarios reported `control caught` in CI on `23d48ae`'s tree: a rejected ID check, the potential-match customer, the second person's approval, and a resolver that trusts the actor string as a customer id |
| README says what is true | MET on develop (PR #115) | The README's phase 2 rows ("Built", with the gate scenarios named) match the code on `23d48ae` |
| "Both pages" say what is true (the plan's gate) | MET (2026-12-22), outside this repository | The two explainer pages, "Mizan platform overview" and "Mizan in plain words", were rewritten for v1.0 and state what is built, simulated and open. They are kept by the owner, not in this repository, so a reviewer cannot check them from here |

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

- Issues #23 (P2.8) and #24 (P2.9) are closed.
- #169 (closed): the low-severity hardening from the review of #160 and #162
  is merged (PRs #171, #192, #193). Its residual risk, bulk originator reads,
  is detected, not prevented: customers counts originator reads at
  `/debug/vars` (`internal/customers/service/metrics.go`,
  `TestOriginatorReadMetrics`), and the alert rule is written down
  ([services.md](../runbooks/services.md)), but no pipeline evaluates it
  ([customers.md](../design/customers.md)).
- The ledger takes the actor payments sends on the `payments` certificate's
  authority; it does not see the customer token ([edge.md](../runbooks/edge.md),
  "The customer token, checked twice").
- Names are stored in plaintext so that screening can match them across the
  base ([customers.md](../design/customers.md)); this is a stated choice, not a
  gap, but a reviewer should confirm it.
- Suppression of a dismissed screening match with a re-review interval is not
  built.
