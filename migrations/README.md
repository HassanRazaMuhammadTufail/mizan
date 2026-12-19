# Migrations

One folder per service database, applied with
[goose](https://github.com/pressly/goose), for example `migrations/ledger/`.
Each service's migrations run as that service's owner role, never as the
runtime role the service connects with ([ADR-007](../docs/adr/007-security-baseline.md)).

No migrations yet. The ledger's first migration will be the schema in
[`docs/design/ledger-schema.sql`](../docs/design/ledger-schema.sql) once it is
approved, so the design and the running database cannot drift apart.
