# Proof harness: phase 2 and 3 gate scenarios

ADR-008 sets out the harness. This note covers the scenarios that `make prove`
runs after the ledger runs: the evidence for phases 2 and 3 (plan tasks P2.9
and P3.11).

## How they run

`cmd/prove --embedded --gate` (the default) runs the main ledger run and the
negative controls. It then starts the customers and payments services in
process, using their public constructors (`service.New`, `NewGRPCServer`). They
run next to the embedded ledger:

- Each service gets its own database in the same Postgres container. The
  databases are built the way every environment builds them: the
  `deploy/postgres/init` role scripts, goose migrations as the `*_migrate`
  login, and pools that log in as plain members of `*_app` and `*_auditor`.
- Every hop uses mutual TLS with the production policy (`CustomersPolicy`,
  `PaymentsPolicy`, `LedgerPolicy`) and certificate identity. The
  certificates come from the run's throwaway CA: customers, payments, and the
  callers onboarding, console, api and prove.
- The rail simulator (`internal/rail`) runs over mutual TLS and calls the
  payments callback endpoint back. Faults are set with the rail's own rules.
- The customers service gets the published synthetic sanctions and PEP lists
  (copied, so a scenario can add someone and reload), an in-memory key service
  in place of OpenBao transit, and the mock ID check.
- The payments service has a 2-second lease, so a retry after a crash, or a
  recovery pass (`RecoverStale`, the recovery job's entry point), can take a
  payment over quickly. Its ledger client can lose the answer to one
  `CreateHold` after the ledger has made the hold.

The harness reaches the services only through gRPC, the rail's records, and
plain SELECTs as each database's auditor role. Payees have no RPC yet (P3.7),
so the harness saves them through the payments store, as the api service
would.

After each scenario, the harness re-checks I1, I2, I5 and I6 across the whole
ledger as the ledger auditor. It computes them from the entries:

- every transaction, and the whole ledger, nets to zero;
- every account's four counters match its entries, once the hot-account queue
  has drained;
- no hold is resolved twice or settled beyond its amount, and none is still
  open past its expiry plus the worker bound;
- no limited account is past its limit.

`verify_ledger()` also runs, as a second opinion. I3 and I4 are checked
within each scenario.

## Scenarios

| id | checks | negative control |
|---|---|---|
| p2-onboarding | A customer is created pending, with no ledger account. After KYC: verified, active, one account, and that account is the single active `cust:<id>:AED` customer account in the ledger. A KYC retry with the same key opens nothing new. | The onboarded check is run over a customer whose ID check was rejected. It must fail. |
| p2-screening | A clear customer proceeds. A potential match is suspended, with an open case and no account. A PEP is flagged for enhanced due diligence, has no case, and is activated. A funded customer who is listed later is debit-blocked by the rescreen, and the ledger refuses the debit. A system actor cannot confirm the match. A person confirms it, the account is frozen for sanctions, and the ledger refuses the debit. | The clear-outcome check is run over the potential match. It must fail. |
| p2-maker-checker | A console user requests a limit change. Another service cannot approve it, and neither can a system actor. The maker's own approval is refused with SAME_MAKER_AND_CHECKER and changes nothing. A second person approves, and only then is the limit applied. The change is audited. | The self-approval check is run over the second person's approval, which succeeded. It must fail. |
| p2-customer-isolation | Customers are created as `customer:<login subject>` (issue #123). Customer A reading customer B gets NOT_FOUND from GetCustomer, GetKycStatus and GetCustomerLimits; A's subject resolves to A (ResolveCustomerActor) and an actor carrying B's customer id is not B; through payments A paying as or listing B is CUSTOMER_MISMATCH, B's id as the actor is CUSTOMER_NOT_FOUND, and nothing is recorded for B. | The same resolver checks run against a resolver that trusts the actor string as a customer id: it resolves `customer:<B's id>` to B and must be caught. |
| p3-3-transfer-retries | Eight concurrent copies of one internal transfer use one key. There is one fresh answer, every answer is the identical payment, the payment settles, and the ledger has one posting. The same key with a different body is refused. | Four copies are sent, each with a fresh key. The one-posting check must fail. |
| p3-7-rail-timeout | The rail times out (it settles silently), so the payment is UNKNOWN. The hold is kept, and nothing is released or posted. After the lease, recovery resubmits and the ACSC settles the payment once: one hold, one settlement, no void, the debtor charged once, one rail record, and Mizan's position moved once. A client retry is answered as a replay. | The same payment is sent again under a fresh key. The settled-once check must fail. |
| p3-8-rail-duplicate | The rail sends pacs.002 twice. The ACSC is applied once, and the payment is settled once. | None. |
| p3-6-crash-after-hold | The ledger makes the hold, but the payments service never sees the answer and fails UNAVAILABLE. A retry with the same key after the lease finishes the payment with one hold, and it settles once. | The same crash is repeated, then retried under a fresh key. The one-hold check must fail. |

A scenario fails if any of its checks fails, if its control is not caught, or
if it errors. Any scenario failure makes the run fail. A NOT BUILT scenario is
listed in the summary and the JSON report, and is never counted as a pass.

## Not here yet

Reconciliation against camt.053 with planted breaks (P3.9) and the
mTLS-refusal evidence are separate tasks.
