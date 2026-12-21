# Migrations

One folder per service database, applied with
[goose](https://github.com/pressly/goose) v3.30.2. Each service's migrations
run as that service's owner role, never as a superuser and never as the
runtime role the service connects with
([ADR-007](../docs/adr/007-security-baseline.md)).

| Folder | Database | What is there |
|---|---|---|
| [`ledger/`](ledger/) | `ledger` | `00001_ledger_schema_v2.sql`: the approved ledger schema v2 ([design](../docs/design/ledger-schema.md)); `00002_product_codes.sql`: the five Murabaha transaction codes the product engine posts ([design](../docs/design/product-engine.md)); `00003_day_close_and_change_expiry.sql`; `00004_codes_cards_products_suspense.sql`: the `cards` caller's codes (`card_capture`, `cards` on `card_auth`/`card_refund`/`chargeback`), the Wakala and Murabaha early-closure codes, and `payment_suspense`; `00005`: the `recon_suspense` code and `suspense:recon:AED` account, which let reconciliation move breaks to suspense ([design](../docs/design/reconciliation.md)) |
| [`customers/`](customers/) | `customers` | `00001_customers_schema.sql`: customers, KYC, tiers and limits, accounts and IBANs, its own audit log ([design](../docs/design/customers.md)); roles in [`03-customers-roles.sql`](../deploy/postgres/init/03-customers-roles.sql) |
| [`payments/`](payments/) | `payments` | `00001_payments_schema.sql`: idempotency keys, payments and their state machine, payment events, payees, its own audit log ([design](../docs/design/payments.md)); roles in [`04-payments-roles.sql`](../deploy/postgres/init/04-payments-roles.sql) |

## Two layers: cluster and database

Postgres roles belong to the whole server (cluster), while a migration runs
inside one database. So each service has two pieces:

1. **Bootstrap, once per server, as a superuser.** For the ledger:
   [`deploy/postgres/init/02-ledger-roles.sql`](../deploy/postgres/init/02-ledger-roles.sql).
   It creates the group roles `mizan_ledger_owner`, `mizan_ledger_app`,
   `mizan_ledger_reader` and `mizan_ledger_auditor` (all `NOLOGIN`), makes
   `mizan_ledger_owner` the owner of the `ledger` database, and creates
   `mizan_ledger_migrate`, the login goose uses. That login inherits nothing;
   `ALTER ROLE ... SET role` makes every one of its sessions start as
   `mizan_ledger_owner`, so whatever a migration creates, including goose's
   own `public.goose_db_version`, is owned by the owner. The file is
   idempotent. Compose runs it on the first start of an empty volume; the
   schema tests run it on their throwaway server.
2. **Migrations, as the owner.** Everything inside the database: schema
   `ledger`, types, tables, functions, triggers, grants (including
   `CONNECT` on the database for the app, reader and auditor roles) and the
   seed rows. The first statement refuses to run as anyone but
   `mizan_ledger_owner`.

Nothing in the ledger migration needs a superuser. The rule tests do run as
one, on purpose: they `SET ROLE` to each ledger role to check its rights, and
the tampering checks use `session_replication_role` to bypass the
append-only triggers the way an insider with owner rights could.

Service and staff logins (for example the ledger service's own login) are
created per environment as members of exactly one group role; none exists
yet. The tests create their own (`ledger_svc`, `ledger_audit`).

## Running them

```bash
make up              # local stack; first start runs deploy/postgres/init/
make migrate         # apply ledger migrations over TLS (verify-full, .certs/ca.crt)
make migrate-status
make schema-test     # throwaway Postgres: bootstrap, up, down, up, 94 rule checks
make concurrency-test
```

`make migrate` sets `mizan_ledger_migrate`'s password from
`.secrets/ledger_migrate_password` (created by `make secrets`, git-ignored)
through the container's local socket, then runs goose as that login. Goose is
built with `go run` inside the pinned `golang` image, so no Go toolchain is
needed on the host; the module and build caches live in the Docker volumes
`mizan-gomod` and `mizan-gocache`.

The bootstrap only runs on an empty data volume. A volume created before it
existed needs `make down && docker volume rm mizan_pgdata && make up`.

## Rules

- A migration that is merged is never edited; changes are new migrations.
- Every migration has a `-- +goose Down`. Downs exist for development and
  the round-trip test; production never runs one.
- Function bodies and `DO` blocks are wrapped in
  `-- +goose StatementBegin` / `StatementEnd`.
