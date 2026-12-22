# Mizan

A core banking platform in Go: double-entry ledger, payments, compliance, AML monitoring.

**Status: in progress.** Started December 2026. This README describes what is built
and what is planned — the distinction is kept honest on purpose.

## Why

Most "fintech demo" repos are a CRUD API over a `balance` column. The interesting
problems in banking are elsewhere: making money movement correct under retries and
partial failure, making every balance reconstructible from an immutable history, and
making suspicious activity visible without drowning analysts in false positives.

Mizan is an attempt at those problems rather than at feature count.

## Design principles

- **Double-entry, always.** Every movement writes a balanced set of entries. Entries
  are immutable. Balances are a cache of the entries, always rebuildable and checked
  against them.
- **Integer minor units.** Amounts are `int64` in the currency's minor unit (fils for
  AED), with currencies and their minor units from ISO 4217. No floats, anywhere, ever.
- **Compliance in the flow, not beside it.** KYC status, limits and sanctions screening
  gate every payment. A sanctions match freezes the account at once. Staff actions
  (lifting a freeze, changing a limit, manual postings, filing a report) need a second
  person: maker-checker.
- **Idempotent by construction.** Every money-moving endpoint takes an idempotency
  key. A replay returns the original result; it does not move money twice.
- **Events leave the database transactionally.** Outbox pattern, not dual writes.
- **Humans approve consequential things.** The AML agent drafts; a person decides.
- **Security from the first commit, not a final phase.** Each phase ships with its own
  controls, checked against a written threat model ([ADR-007](docs/adr/007-security-baseline.md)).
  What a local project cannot prove (a real HSM, penetration testing, certification)
  is stated, not implied.
- **Claims are tested.** The proof harness ([ADR-008](docs/adr/008-proof-harness.md))
  checks invariants from outside the system and must fail when a safeguard is removed.

## Architecture

Five Go services, two simulators (a UAE payment rail and a card network), and a
TypeScript operations console. This is the target design. What runs today, and what
is still in review or planned, is in [Status](#status).

```
                       clients
                          │
                   ┌──────▼──────┐
                   │    Kong     │  API gateway: client auth (JWT), rate limits, validation
                   └──────┬──────┘
 ┌─────────────┐   ┌──────▼──────┐          ┌──────────────────┐
 │  customers  │◀──│  payments   │─────────▶│  simulators      │  rail: ISO 20022 (pacs.008,
 │    (Go)     │   │  (Go) saga, │◀─────────│  rail + cards    │  pacs.002, pacs.004, camt.053)
 │ KYC, sanc-  │   │  fraud rules│          └──────────────────┘  cards: ISO 8583-style auths
 │ tions, IBAN │   └──────┬──────┘
 └─────────────┘          │ idempotent postings (gRPC, mTLS)
                   ┌──────▼──────┐          ┌──────────────────┐
                   │   ledger    │◀─────────│  product engine  │  Wakala savings profit,
                   │    (Go)     │          │      (Go)        │  Murabaha financing
                   └──────┬──────┘          └──────────────────┘
                          │ transactional outbox (every service)
                   ┌──────▼──────┐
                   │    Kafka    │
                   └──────┬──────┘
                   ┌──────▼──────┐          ┌──────────────────┐
                   │ AML + agent │─────────▶│ operations       │  TypeScript: alerts and
                   │ (Go, worker)│          │ console          │  STRs, approvals
                   └─────────────┘          └──────────────────┘
```

Each service owns its Postgres database (one server locally, one database and role set
per service), keeps an append-only audit log, and talks to the others over gRPC with
mutual TLS or over Kafka events. Mizan models one Islamic digital bank: savings are a
Wakala deposit with an expected profit rate, and financing is Murabaha.

A **proof harness** runs concurrent transfers, retries, and crashes, then checks the
invariants from its own record of what it sent: every transaction sums to zero, every
balance matches its entries, nothing is posted twice, every committed event is
delivered ([ADR-008](docs/adr/008-proof-harness.md)). It runs the ledger and, for the
gate scenarios, the other services in process, not the compose stack.

## Status

Checked against `develop` at `a142070` on 2026-12-22. Status words:
**Built** (merged to `develop`, with tests), **In review** (open pull request),
**Partial** (the row says what is missing), **Planned** (no code yet).

`make prove` on `4f8592f`: `VERDICT: PASS`. The ledger run passes I1 to I6, both
negative controls are caught, and the 15 gate scenarios for phases 2 to 8 pass,
each with its own negative control except `p3-8-rail-duplicate`. CI's proof harness
job gave the same verdict on `23d48ae`'s tree (#194). The scenarios start the services in process;
they are not the compose stack. `make up` runs every service in compose and
`make smoke` drives all of them (see [Running it](#running-it)).

**Phase 1: built and verified**, gate review pending (each row links to where it is, and how it was checked)

| Item | State |
|---|---|
| Ledger schema v2, from 24 written requirements | **Built** as the first migration ([`migrations/ledger`](migrations/ledger)), applied as the owner role, never a superuser; CI runs the rule checks, a 20,000-request concurrency test and up-down-up ([design](docs/design/ledger-schema.md)) |
| Ledger gRPC service | **Built** ([`internal/ledger/service`](internal/ledger/service), [contract](proto/mizan/ledger/v1/ledger.proto), [design](docs/design/ledger-api.md)): accounts, postings, holds (create, settle in full or part, void), reversals, account changes with approval, business day by date; replays return the first answer; every ledger rule maps to a gRPC status and reason, tested rule by rule |
| Ledger workers | **Built**: hold expiry, hot-account balance deltas, business-day close at a Dubai cut-off with seals signed through OpenBao transit; safe to run twice; metrics at `/debug/vars` |
| Service identity and authorisation | **Built**: mTLS (TLS 1.3) between services, identity from the verified client certificate, a per-call allow-list that denies by default, and the database's own per-service transaction-code check behind it. A 600-cell matrix test covers payments, customers and the ledger ([`internal/mtlsmatrix`](internal/mtlsmatrix)) |
| Postgres and secrets | **Built**: TLS-only Postgres with `verify-full`; separate owner, app, reader and auditor roles; secrets in files created locally, never in the repo or in env |
| Container image | **Built**: distroless, non-root, no shell; Trivy scan and a CycloneDX SBOM in CI |
| Proof harness | **Built** ([`internal/prove`](internal/prove), [ADR-008](docs/adr/008-proof-harness.md), [gate scenarios](docs/design/proof-harness.md)): `make prove` drives concurrent load with retries, duplicate races, client aborts, hold expiry races and worker kills, then checks invariants I1 to I6 against its own record of what it sent. It cuts connections after the commit (client to ledger, and ledger to Postgres) and SIGKILLs a separate ledger process mid-transfer. Two deliberately broken runs must fail, and do. It then runs the gate scenarios listed above. Runs in CI on every pull request |
| Phase 1 demo | **Built**: `make up && make demo` opens accounts, transfers, holds and captures over mTLS and shows two refusals ([runbook](docs/runbooks/ledger.md)) |

**Known gaps in phase 1:** OpenBao runs in dev mode, so keys live in memory and a
restart loses them. The `prove` CI job runs on every pull request but is not a
required check: `develop` has no branch protection.

**Phases 2 to 9: built since phase 1, and what is still open.** Phases 2, 4, 6
and 8 passed their gates on 2026-12-22; no other phase has yet. Phase 1's gate is P1.13 (issue #15):
this README, then `develop` merged into `main` (done on 2026-12-22 by #205,
tagged `v1.0`).
The gate documents for phases 2 to 8 are in [docs/gates](docs/gates/README.md),
re-checked against `develop` at `23d48ae`; phases 2, 4, 6 and 8 are **PASSED**,
and each of the others says **NOT PASSED** and lists what stands in the way.

| Phase | Item | State |
|---|---|---|
| 2 | Customers service: KYC states and tiers, limits, IBANs, Emirates ID numbers envelope-encrypted with a blind index, sanctions and PEP screening (synthetic lists), re-screening on a list change, maker-checker for staff changes | **Built** ([`internal/customers`](internal/customers), [design](docs/design/customers.md)); runs in `make up`. Gate scenarios `p2-onboarding`, `p2-screening`, `p2-maker-checker` pass |
| 2 | A customer acts only on their own record; customers maps the login subject to the customer id; onboarding requires a customer actor | **Built** (#160, #171); gate scenario `p2-customer-isolation` passes |
| 2 | PII protection: masked reads, no personal data in logs, every full read audited and capped per person per day; customer events carry ids only | **Built** (#160, #167) |
| 3 | Payments service: internal transfers, the outbound saga to the rail (hold, send, settle or void; an unknown outcome keeps the hold), returns, payees | **Built** ([`internal/payments`](internal/payments), [design](docs/design/payments.md)); runs in `make up`. Gate scenarios `p3-3`, `p3-6`, `p3-7`, `p3-8`, `p3-daily-limit-race` and `p3-kyc-expiry` pass, and a model-based test plays random sequences of payments, faults and crashes (#223). Known risk: a crash right after a send, followed by a refusal, can leave the bank paying for the customer ([#219](https://github.com/HassanRazaMuhammadTufail/mizan/issues/219)) |
| 3 | Inbound payments | **Built** (#134, #217): an inbound pacs.008 is matched to the account by IBAN, screened and credited once; an unknown IBAN is returned (AC01). `make smoke` and `make demo-full` fund accounts this way. Money held in suspense has no release or return path yet |
| 3 | Fraud rules: new-payee cap, velocity, step-up; decided before any hold, fail closed | **Built** (#147, #173), wired into payments. Known limit: step-up has no real second factor; it is a mock, as planned, and off by default ([design](docs/design/fraud-rules.md)) |
| 3 | Outbound pacs.008 names the customer as debtor (FATF R.16); names over 140 characters are truncated in the message only | **Built** (#162, #178) |
| 3 | Rail simulator (ISO 20022) and ISO 20022 messages | **Built** ([`cmd/rail`](cmd/rail), [`internal/iso20022`](internal/iso20022)); the rail runs in `make up`. CI validates the golden files against the official XSDs ([`testdata/xsd`](internal/iso20022/testdata/xsd)) |
| 3 | Reconciliation against the rail's camt.053, payments and the ledger | **Built** ([`internal/recon`](internal/recon), [design](docs/design/reconciliation.md); #142, #166, #177); end of day reconciles the closed day in compose (#189) |
| 4 | Kafka: KRaft, TLS 1.3 with client certificates, per-service topic permissions | **Built**; runs in `make up`, checked by `make kafka-check`, which `.github/workflows/stack.yml` runs ([runbook](docs/runbooks/kafka.md)) |
| 4 | Outbox publisher and inbox consumer (one leader, order per aggregate, dedupe, dead letters, broker outage) | **Built** as packages ([`internal/platform/outbox`](internal/platform/outbox), [`internal/platform/inbox`](internal/platform/inbox)); gate scenario `p4-6-publisher-kill` passes with a test aggregate |
| 4 | Every service publishes through its outbox | **Built** for every service that emits events (#161, #167, #182, #195): the ledger (with product's contract events), customers, payments and cards publish through their outboxes, and compose runs all four publishers. `make smoke` publishes nothing itself: AML alerts on the events payments' publisher sends. Nothing consumes `cards.events.v1`. `make kafka-ui` gives a read-only Kafka UI |
| 4 | Tracing across services | **Built**, off by default: every service and job is wired (#149, #170, #172, #176, #179, #211), and an outbound payment is one trace from payments through the rail to AML. The ISO 8583 card exchange is not traced. `make up` has no trace viewer; an opt-in Jaeger overlay is in [`deploy/obs`](deploy/obs) (#40) |
| 5 | AML service: rules on payment events, one alert per pattern, alert store, synthetic labelled data, rule evaluation | **Built** ([`internal/aml`](internal/aml), [`cmd/amleval`](cmd/amleval), [design](docs/design/aml.md)); runs in `make up`. Gate scenario `p5-aml-typologies` passes. Rule results on our own synthetic data: [table](docs/design/aml-rules-eval.md). Thresholds can be set per environment (`AML_RULES_FILE`, #221) |
| 5 | STR workflow and goAML-style export: draft, second-person approval, audited | **Built** (#127, #145); gate scenario `p5-str-four-eyes` passes. Not checked against the UAE FIU schema (no public copy found); does not validate against Luxembourg's public goAML schema ([findings](docs/design/goaml-export.md)) |
| 5 | AI triage agent (DeepSeek) and its evaluation and prompt-injection suite | **Built** ([`cmd/amltriage`](cmd/amltriage), [`cmd/triageeval`](cmd/triageeval), [design](docs/design/aml-triage.md); #156, #163). One capped live run of 10 model calls (#190): it shows the live path works, not the model's accuracy. Data-residency sign-off recorded in the design. `make up` runs the worker on the fake model (#201) and `make smoke` checks its draft; `make triage-live` switches it to DeepSeek with a key you create |
| 6 | Kong (client auth, rate limits, validation) and Keycloak for staff | **Built**; runs in `make up`, checked by `make edge-check` (73 checks), which `.github/workflows/stack.yml` runs (#194) ([runbook](docs/runbooks/edge.md)). The staff API puts the error reason in `grpc-message`, so Kong needs no Lua for it (#191). Customers and payments verify the customer token themselves as well as Kong, audience required (#202); the ledger takes the actor payments sends |
| 6 | Staff API: re-verifies the staff token, a per-RPC role table, audited; Kong's staff traffic goes through it | **Built** ([`internal/staffapi`](internal/staffapi); #137, #174, #175); runs in `make up`. Gate scenario `p6-staff-roles` passes |
| 6 | Operations console: login, maker-checker, AML alert and STR screens, the triage agent's draft in the case view | **Built** ([`console`](console); #148, #151, #188); runs in `make up`. Browser tests run in CI against a mock server; `make console-e2e` runs maker-checker and a suspicious transaction report, from alert to approval and export, against the real stack (#185, #210), in `.github/workflows/stack.yml` (#194). The compliance officer and reporting entity id in `make up` are demo data (#212) |
| 7 | Cards: ISO 8583-style messages, card network simulator, token vault, authorisations as ledger holds, captures, reversals, refunds, chargebacks | **Built** ([`internal/cards`](internal/cards), [`cmd/cardnet`](cmd/cardnet), [PCI scope note](docs/design/pci-scope.md)); the cards service and cardnet run in `make up`. Gate scenarios `p7-5-card-journey` and `p7-5-no-pan` pass. No card issuance API yet. No PCI DSS claim is made |
| 8 | End-of-day orchestrator and monthly statements | **Partial**: built (#112, #125, #158) and runs as a job (`make eod-run`). In compose it runs the product engine for the open day, closes the day itself (the local ledger has no cut-off of its own) and reconciles it (#189); `make smoke` checks a Wakala accrual it posts. Gate scenarios `p8-4-eod-crash-rerun` and `p8-midnight` (payments in flight across the day close, #216) pass |
| 8 | Reconciliation breaks to suspense, by maker-checker | **Built** (#146; `cmd/recon suspense`) |
| 9 | Product engine: Wakala savings with daily profit accrual, Murabaha financing, day-count and rounding rules | **Built** (#99, #111, #131) as a one-shot job (`make product-run`) and as end of day's product step, which compose runs; the default book has no contracts, and `make smoke` sets up one Wakala contract and checks one day's accrual. `make demo-full` (#184) walks the whole platform; the phase 9 gate has not been reviewed |

**Phases**, each to be finished and shown working before the next. In practice
work on phases 2 to 9 started before phase 1's gate closed; the tables above say
where each part stands.

| Phase | Scope |
|---|---|
| 1. Ledger | gRPC service on the v2 schema; hot accounts; audit log; seal signing; separate database roles; TLS to Postgres; secrets out of the repo; CI security checks; proof harness v1 |
| 2. Customers | KYC status, tiers and limits; sanctions and PEP screening; IBAN validation; Emirates ID numbers envelope-encrypted; personal data only here, masked in logs and events |
| 3. Payments and rail | Saga to the rail over ISO 20022 (pacs.008, pacs.002, pacs.004 returns); payees; KYC, limit and payee screening checks; fraud rules (new-payee cap, velocity, step-up); mTLS from payments to customers and the ledger; daily reconciliation against camt.053 |
| 4. Outbox and Kafka | Every service publishes through its outbox; one publisher at a time; TLS and per-service topic permissions; traces across services |
| 5. AML and the AI agent | Rules on the event stream, one alert per pattern; agent drafts STR/SAR reports for the compliance officer, in a goAML-style format; read-only, measured on a labelled set, tested against prompt injection; synthetic data only |
| 6. Console and Kong | Alerts, report approval, maker-checker approvals; Kong client auth, rate limits, validation, no internal errors leaked |
| 7. Cards | ISO 8583-style authorisations as holds, captures, refunds, chargebacks; PCI DSS scope reduced by holding tokens only |
| 8. End of day | Business date close, expired holds, monthly customer statements, reconciliation breaks to suspense |
| 9. Product engine | Wakala savings with daily profit accrual; Murabaha financing; written day-count and rounding rules |

**Later:** goAML freeze and partial-match reports (FFR, PNMR); device binding and
account-takeover controls; SLOs; a local backup-and-restore drill; hot customer
accounts (e.g. a large merchant); open finance; ClickHouse reporting; Terraform
validated in CI (design only, not applied).

## Decision records

Design reasoning lives in [`docs/adr/`](docs/adr/). These are the point of the
repository as much as the code is. Eight are written. ADR-006 is **accepted**; the
others are still marked **proposed**, although code has since been built against them.

- [ADR-001 — Double-entry ledger with immutable entries](docs/adr/001-double-entry-ledger.md)
- [ADR-002 — Idempotency for money movement](docs/adr/002-idempotency.md)
- [ADR-003 — Outbox pattern over two-phase commit](docs/adr/003-outbox-over-2pc.md)
- [ADR-004 — RTO/RPO, disaster recovery and UAE data residency](docs/adr/004-rto-rpo-data-residency.md)
- [ADR-005 — Why not blockchain](docs/adr/005-why-not-blockchain.md)
- [ADR-006 — Hot accounts: batched balance updates for internal accounts](docs/adr/006-hot-accounts.md)
- [ADR-007 — Security baseline and threat model](docs/adr/007-security-baseline.md)
- [ADR-008 — The proof harness](docs/adr/008-proof-harness.md)

## Not doing

**Blockchain.** See [ADR-005](docs/adr/005-why-not-blockchain.md) for why a
centralised double-entry ledger is the right answer for this problem.

**Thought Machine integration.** Their product is licensed to banks and not
publicly available. The product engine here is *inspired by* that model — account
behaviour such as interest and fees configured as code — and integrates nothing.

## Running it

You need Docker, and Go 1.27.5 or later for the Go targets.

```bash
make up
make smoke
make down V=1
```

`make up` creates local secrets and certificates (git-ignored), then starts the
whole platform, all over mutual TLS and bound to localhost: Postgres (one
database per service), OpenBao, the ledger, customers, payments, the cards
service, the rail and card network simulators, Kafka, the AML service, Kong,
Keycloak, the staff API and the console (about 1.3 GB of memory), and builds
the one-shot jobs. The smoke then drives it end to end in about half a
minute: customers through KYC, internal transfers and an outbound payment
settled by the rail, a card authorised and captured through the card
network, payment events over Kafka raising an AML structuring alert, the
ledger balances, then end of day (which accrues a day's profit on a Wakala
savings contract and closes the day), reconciliation and a statement as
one-shot jobs for the business day it paid in. `make up-core` starts only
the core. The runbook is [`docs/runbooks/services.md`](docs/runbooks/services.md).

```bash
make up
make demo-full
```

A narrated walk through the same platform for a reviewer, in about a
minute: onboarding with sanctions screening (and an applicant who matches
the synthetic list), a maker-checker limit change by two members of staff
signed in through Keycloak and Kong, an internal transfer and an outbound
payment settled by the rail simulator with balances before and after, a
card authorised and captured, a structuring pattern raising an AML alert
that an analyst reads through the staff API, end of day and reconciliation
against the rail's statement, and a customer token refused another
customer's data at the edge. Each step prints the calls it made and the
system's real answers. Where something is not built or not turned on in
compose (payments crediting inbound payments, a card issuance API, payments'
event publisher; and compose loads no sanctions list into payments, so the
payee is written to its store) the demo does that step directly and its
output says so.

```bash
make demo
```

The ledger on its own: opens accounts, moves money, holds and captures over
mTLS, and shows two refusals. The [ledger runbook](docs/runbooks/ledger.md)
covers metrics, the day close and `verify_ledger()`.

```bash
make prove
```

The proof harness: load with faults, the invariant report, the negative
controls, and the gate scenarios.

```bash
make check
```

What CI runs on the Go code: lint (including gosec), tests with the race
detector, govulncheck and a secret scan of the whole history.
`make schema-test` and `make concurrency-test` run the ledger schema's rule
and load tests, each in a throwaway Postgres 17 container. `make help` lists
every target.

What runs where:

| | How it runs |
|---|---|
| ledger, customers, payments, rail simulator | `make up` (or `make up-core`) |
| cards service, card network simulator | `make up` (`make cards-up` on a running core) |
| Kafka, AML service | `make up` (`make kafka-up`), with the ledger, customers, payments and cards outbox publishers (#195); `make kafka-ui` for a read-only view |
| Kong, Keycloak, staff API, console | `make up` (`make edge-up`) |
| statements, product engine, end of day, reconciliation | one-shot jobs: `make statements`, `make product-run`, `make eod-run`, `make recon-run` |
| edge checks (72) | `make edge-check` against the running stack; in CI by `.github/workflows/stack.yml` |
| console in Chromium (Keycloak login, customer lookup, maker-checker, an analyst refused, a compliance officer approving and exporting an STR) | `make console-e2e`: its own stack (project `mizane2e`), removed afterwards; in CI by `.github/workflows/stack.yml` |
| AI triage worker | built ([`cmd/amltriage`](cmd/amltriage)); `make up` runs it on the fake model (no network) and `make smoke` checks its draft; `make triage-live` switches it to DeepSeek with a key you provide; the capped live evaluation is in [`docs/design/aml-triage.md`](docs/design/aml-triage.md) |
| trace viewer (Jaeger) | opt-in overlay, [`deploy/obs/compose.obs.yaml`](deploy/obs/compose.obs.yaml); not started by `make up` |

CI: every pull request and every push to main and develop runs `.github/workflows/ci.yml` (lint,
govulncheck, the race-detector tests in three shards, the secret scan, the
contracts, the ledger schema tests, the image scan and SBOM, the proof
harness, and the console's own tests against its mock server). The real stack
is too slow for every pull request, so `.github/workflows/stack.yml` runs
`make smoke`, `make demo-full`, `make edge-check` and `make console-e2e`, each
on a fresh `make up`, nightly on develop and by hand
([`docs/runbooks/services.md`](docs/runbooks/services.md), "In CI").

## Licence

MIT
