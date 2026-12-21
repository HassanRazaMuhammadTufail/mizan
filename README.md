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

## Architecture (planned)

Five Go services, one simulator binary (a UAE payment rail and a card network), and a
TypeScript operations console. Only the ledger schema exists so far; see [Status](#status).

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

A **proof harness** runs concurrent transfers, retries, and crashes against the
whole stack, then checks the invariants from its own record of what it sent: every
transaction sums to zero, every balance matches its entries, nothing is posted twice,
every event is delivered ([ADR-008](docs/adr/008-proof-harness.md)).

## Status

**Before code**

| Item | State |
|---|---|
| Decision records (8) | **written**; ADR-006 accepted, the others proposed and under review |
| Ledger schema v2, from 24 written requirements | **approved and built as the first migration** ([`migrations/ledger`](migrations/ledger)), applied as the owner role, never a superuser; CI runs 94 rule checks, a 20,000-request concurrency test and up-down-up on it ([design](docs/design/ledger-schema.md)) |
| Ledger gRPC contract v1, with every ledger rule mapped to a gRPC error | **built** ([proto](proto/mizan/ledger/v1/ledger.proto), [design](docs/design/ledger-api.md)); no service implements it yet |
| Threat model and security baseline | **written** ([ADR-007](docs/adr/007-security-baseline.md)), design |
| Proof harness design | **written** ([ADR-008](docs/adr/008-proof-harness.md)), nothing built |
| Repo foundations: one Go module, CI (golangci-lint with gosec, race-detector tests, govulncheck, gitleaks, the schema tests), actions and images pinned by digest, compose with Postgres, a log masker | **built**; contract and migration folders set up, empty until phase 1 |

**Phases**, each finished and shown working before the next. Everything below is planned.

| Phase | Scope |
|---|---|
| 1. Ledger | gRPC service on the v2 schema; hot accounts; audit log; seal signing; separate database roles; TLS to Postgres; secrets out of the repo; CI security checks; proof harness v1 |
| 2. Customers | KYC status, tiers and limits; sanctions and PEP screening; IBAN validation; Emirates ID numbers envelope-encrypted; personal data only here, masked in logs and events |
| 3. Payments and rail | Saga to the rail over ISO 20022 (pacs.008, pacs.002, pacs.004 returns); payees; KYC, limit and payee screening checks; fraud rules (new-payee cap, velocity, step-up); mTLS and per-call authorisation; daily reconciliation against camt.053 |
| 4. Outbox and Kafka | Every service publishes through its outbox; one publisher at a time; TLS and per-service topic permissions; traces across services |
| 5. AML and the AI agent | Rules on the event stream, one alert per pattern; agent drafts STR/SAR reports for the compliance officer, in a goAML-style format; read-only, measured on a labelled set, tested against prompt injection; synthetic data only |
| 6. Console and Kong | Alerts, report approval, maker-checker approvals; Kong client auth, rate limits, validation, no internal errors leaked |
| 7. Cards | ISO 8583-style authorisations as holds, captures, refunds, chargebacks; PCI DSS scope reduced by holding tokens only |
| 8. End of day | Business date close, expired holds, monthly customer statements, reconciliation breaks to suspense |
| 9. Product engine | Wakala savings with daily profit accrual; Murabaha financing; written day-count and rounding rules |

**Later:** goAML freeze and partial-match reports (FFR, PNMR); re-screening customers
when sanctions lists change; device binding and account-takeover controls; SLOs; a local
backup-and-restore drill; hot customer accounts (e.g. a large merchant); open finance;
ClickHouse reporting; Terraform validated in CI (design only, not applied).

## Decision records

Design reasoning lives in [`docs/adr/`](docs/adr/). These are the point of the
repository as much as the code is. Eight are written. ADR-006 is **accepted**; the
others are **proposed** and under review before code is built against them.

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

You need Go 1.27.5 or later and Docker.

```bash
make check
```

Runs what CI runs on the Go code: lint (including gosec), tests with the race
detector, govulncheck and a secret scan of the whole history.

```bash
make schema-test
```

```bash
make concurrency-test
```

The ledger schema's rule tests and load test, each in a throwaway Postgres 17
container.

```bash
make up
make smoke
make down V=1
```

Starts the whole platform, all over mutual TLS and bound to localhost:
Postgres (one database per service), OpenBao, the ledger, customers,
payments, the cards service, the rail and card network simulators, Kafka,
the AML service, Kong, Keycloak, the staff API and the console (about
1.3 GB of memory). The smoke then drives it end to end in about half a
minute: customers through KYC, internal transfers and an outbound payment
settled by the rail, a card authorised and captured through the card
network, payment events over Kafka raising an AML structuring alert, the
ledger balances, then end of day, reconciliation and a statement as
one-shot jobs for the business day it paid in. `make up-core` starts only
the core. `make help` lists every target; the runbook is
[`docs/runbooks/services.md`](docs/runbooks/services.md).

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
system's real answers. Where something is not built or not wired yet
(payments crediting inbound payments, a card issuance API, payments' event
publisher; and compose loads no sanctions list into payments, so the payee
is written to its store) the demo does that step directly and its output
says so. `make demo` is the older, ledger-only demo.

What runs where:

| | How it runs |
|---|---|
| ledger, customers, payments, rail simulator | `make up` (or `make up-core`) |
| cards service, card network simulator | `make up` (`make cards-up` on a running core) |
| Kafka, AML service | `make up` (`make kafka-up`) |
| Kong, Keycloak, staff API, console | `make up` (`make edge-up`) |
| statements, product engine, end of day, reconciliation | one-shot jobs: `make statements`, `make product-run`, `make eod-run`, `make recon-run` |
| console main path in Chromium (Keycloak login, customer lookup, maker-checker, an analyst refused) | `make console-e2e`: its own stack (project `mizane2e`), removed afterwards |

## Licence

MIT
