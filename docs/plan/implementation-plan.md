# Implementation plan: phases 1 to 9

Each phase is a **feature** (a GitHub milestone). Each numbered item is a
**task** (one issue, one branch, one pull request, about half a day to two
days of work). The bullets under a task are its **subtasks** (the issue's
checklist). Size: S is under a day, M is about a day, L is about two days.

## How every task is done

1. Branch `p<phase>/<short-name>` from `develop`.
2. Tests first where the behaviour is clear; code; `make check` green locally.
3. Pull request into `develop` that closes the issue and lists what was run
   with its output.
4. CI green, review of the diff, squash merge into `develop`.
5. The README's status table changes only when something is built **and**
   checked by CI or the proof harness.

**Branches.** `main` holds finished phases only. `develop` collects merged
tasks. At each phase gate, `develop` is merged into `main` by a pull request
you review, and the merge is tagged `phase-<n>`.

**Cost.** Routine work (running CI, tests, the harness, background checks)
goes to a cheaper model. Design, schema and security work stays on the main
model.

**Phase gate.** A phase is done when its demo runs, its proof harness
scenarios pass, a negative control fails as it should, and the README and
both pages ("Mizan platform overview" and "Mizan in plain words", kept
outside this repository) say what is now true. Then you review the phase before the next
one starts.

**Parallel work.** Tasks marked ∥ in the same phase touch different files
and can run at the same time, each in its own worktree. No two agents write
the same files.

**Decisions.** Architecture questions that come up inside a task are written
as a short proposal with a recommendation, and wait for you.

---

## Phase 1: Ledger (13 tasks)

Demo: open accounts, transfer, hold and capture over gRPC with mTLS; `make prove`
prints the invariant report.

1. **Ledger migration from schema v2** (M)
   - Split cluster-level roles from the schema; goose up and down
   - CI applies migrations to an empty database and runs the 94 rule checks against it
   - `docs/design/ledger-schema.sql` becomes a pointer to the migration
2. **Platform: config, database, lifecycle** (M) ∥
   - Config from environment, no default for any secret, fails fast
   - pgx pool with TLS required; helper that opens a transaction and sets `mizan.service` and `mizan.actor`
   - Graceful shutdown, health and readiness endpoints
3. **Local certificates and TLS to Postgres** (S) ∥
   - `make certs`: local CA, one certificate per service and for Postgres
   - Postgres refuses connections without TLS
4. **Ledger contract v1** (M) ∥
   - `proto/mizan/ledger/v1`: open account, post transaction (with idempotency key, code, entries, pending flag), settle, void, balances, entries
   - Error model: every ML0xx rule maps to a gRPC status with a reason
   - `buf lint` and breaking checks active in CI
5. **Ledger repository with sqlc** (M)
   - Queries for every write and read path; integration tests on testcontainers
6. **Ledger gRPC service: accounts and postings** (L)
   - Open account, post, replay returns the first result, balance reads
   - SQLSTATE to gRPC status mapping, tested rule by rule
7. **Holds: create, settle, void, expire** (M)
   - Expiry worker; settle and void race handled
8. **Background workers: hot-account deltas and day close** (M)
   - One worker per job, safe to run twice; metrics for queue depth
9. **Seal signing with OpenBao transit** (M)
   - OpenBao in dev mode in compose; seals signed at close; `verify` checks signatures
10. **mTLS and per-call authorisation** (M)
    - Service identity from the client certificate becomes `mizan.service`
    - Unknown callers refused; authorisation matrix tested
11. **Container image and image scanning** (S)
    - Distroless, non-root, pinned base; Trivy in CI; SBOM
12. **Proof harness v1** (L)
    - `cmd/prove`: its own record of what it sent, concurrent transfers, retries, holds
    - Invariants I1 to I6 from ADR-008 (I1 to I5 in the first draft of this plan; ADR-008's numbering wins), JSON report, negative controls in CI
13. **Phase 1 docs and gate** (S)
    - README status, runbook for the ledger, pages updated

## Phase 2: Customers (9 tasks)

Demo: onboard a customer, pass KYC, get an IBAN and a ledger account; a
sanctions hit freezes the account.

1. **Shared audit log package** (M): hash-chained, append-only table per service, verifier
2. **Customers migration and service skeleton** (M): customers, KYC records, tiers, limits; gRPC contract
3. **IBAN package** (S) ∥: ISO 13616 mod-97 check, UAE format, bank code; generation for new accounts
4. **Envelope encryption of ID numbers** (M) ∥: OpenBao transit data keys, blind index for lookups, key rotation test
5. **Onboarding and KYC states** (L): pending, verified, rejected, expired; mocked ID check; tier and limits; ledger account opened on verification
6. **Sanctions and PEP screening** (L): synthetic list in a UN-like format, name normalisation and fuzzy matching, thresholds; potential match suspends, confirmed match freezes through the ledger
7. **Maker-checker for staff actions** (M): lift a freeze, change a limit; same person cannot approve
8. **PII protection** (S): masking in logs and events, every PII read audited
9. **Harness scenarios, docs and gate** (M)

## Phase 3: Payments and rail (11 tasks)

Demo: internal transfer and an outbound payment through the simulated rail
that times out, answers twice and returns money, with reconciliation clean.

1. **Payments migration and idempotency table** (M): key per client, committed `in_progress` before any call
2. **ISO 20022 package** (L) ∥: pacs.008, pacs.002, pacs.004, camt.053; golden-file tests
3. **Simulator binary: the rail** (L) ∥: instant settlement, faults (delay, fail, duplicate, drop), camt.053 output
4. **Internal transfers** (M): same-bank, free, idempotent, KYC and limit checks
5. **Outbound payment saga** (L): hold, send, settle or void; unknown outcome keeps the hold; recovery after restart
6. **Inbound payments and returns** (M): credit on pacs.008, pacs.004 returns posted once
7. **Payees and screening** (M): add payee, IBAN check, sanctions screening before send
8. **Fraud rules** (M): 24h cap on new payees, velocity rule, mocked step-up
9. **Reconciliation** (M): daily match against camt.053; breaks listed
10. **mTLS across payments, customers and ledger** (S)
11. **Harness scenarios 5 to 10, docs and gate** (M)

## Phase 4: Outbox and Kafka (6 tasks)

Demo: kill the publisher mid-stream; every event still arrives once.

1. **Kafka in compose** (M): KRaft, TLS, one ACL set per service
2. **Outbox publisher** (L): event envelope in protobuf, lease with an advisory lock, ordering per aggregate
3. **Wire every service's outbox** (M)
4. **Consumer helper with dedupe** (M): inbox table, at-least-once made effectively once
5. **OpenTelemetry tracing** (M): across gRPC and Kafka; `obs` profile with a trace viewer
6. **Harness: publisher kill and redelivery, docs and gate** (M)

## Phase 5: AML and the AI agent (7 tasks)

Demo: a synthetic laundering pattern raises one alert; the agent drafts a
report; the compliance officer approves; a goAML-style file is produced.

1. **AML service and alert store** (M): consumer, one alert per pattern
2. **Rules** (M): many small inbound payments, rapid in and out to a new payee, velocity; configurable thresholds
3. **Synthetic data with labels** (M) ∥: generator for normal and suspicious customers
4. **Agent worker** (L): read-only tools over masked data, structured draft and risk rating
5. **Evaluation and prompt-injection tests** (M): accuracy on the labelled set, malicious payee names; numbers published
6. **STR workflow and goAML export** (M): draft, approve by a second person, export; invisible to every customer API
7. **Docs and gate** (S)

## Phase 6: Console and Kong (6 tasks)

Demo: log in as a compliance officer, approve a report; call the public API
through Kong with a client key and a customer token.

1. **Kong, DB-less** (M) ∥: routes, client keys, customer JWT, rate limits, request limits, no internal errors leaked
2. **Keycloak for staff** (M) ∥: roles for analyst, compliance officer, operations, supervisor
3. **Staff API** (M): alerts, cases, approvals, freezes
4. **Console** (L): login, alert queue, case view with the agent's draft, approvals queue
5. **End-to-end smoke test** (S): one browser test of the main path
6. **Docs and gate** (S)

## Phase 7: Cards (5 tasks)

Demo: authorise, capture less than authorised, refund, then a chargeback;
the customer is never credited twice.

1. **ISO 8583-style package** (M) ∥: bitmap, the fields we use, golden tests
2. **Card network in the simulator** (M) ∥: authorisation, reversal, clearing, refund, chargeback
3. **Card tokens** (S): token vault stand-in; no card number stored anywhere
4. **Card processing** (L): authorisation as a hold, partial capture, expiry, refund, chargeback states
5. **Harness scenarios, PCI scope note, docs and gate** (M)

## Phase 8: End of day (4 tasks)

Demo: run end of day twice after a crash in the middle; nothing is done twice.

1. **End-of-day orchestrator** (L): cut-off, close the day, expire holds, reconcile, sign the seal; each step restartable
2. **Breaks to suspense** (M): resolution by maker-checker
3. **Monthly statements** (M): per customer, from the ledger only
4. **Harness: crash and rerun, docs and gate** (M)

## Phase 9: Product engine (5 tasks)

Demo: a month of Wakala profit and a Murabaha schedule, both reconciled to
the ledger to the fils.

1. **Day-count and rounding package** (M) ∥: Actual/365, accrual at higher precision, posting in fils; property tests
2. **Product engine service** (M): products defined in code, calls only the ledger
3. **Wakala savings** (M): daily expected-profit accrual, monthly payout, idempotent per day
4. **Murabaha financing** (L): bank buys the asset, sells it, deferred profit released at the effective rate, instalments, late charge to charity
5. **Final harness run, `make demo`, docs and pages** (M)

---

**Total: 66 tasks.** Phase 1 is the largest because every later phase builds
on its platform pieces.
