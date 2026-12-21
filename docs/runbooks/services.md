# Runbook: the local service stack

`make up` runs Postgres, OpenBao, the ledger, customers, payments and the
instant-payment rail simulator (compose profile `core`). The card network
simulator is profile `sims` (`make sims-up`); statements, the product engine
and the end-of-day orchestrator are one-shot jobs in profile `jobs`. The
ledger has its own runbook (ledger.md); Kafka and the edge have theirs.

## Start, check, stop

```bash
make up         # secrets, certs, Postgres + OpenBao, logins, migrations, services
make smoke      # end to end: customers, internal transfer, outbound over the rail
make down       # stop, keep data; make down V=1 also deletes the volumes
```

`make up` in order:

1. `make secrets` and `make certs`: passwords and DSN files in `.secrets/`,
   the local CA and one certificate per service in `.certs/`.
2. Postgres and OpenBao, waited on by their healthchecks.
3. `make migrate`: sets each migrate and app login's password from
   `.secrets/` (`ledger-login`, `customers-login`, `payments-login`,
   `eod-login`), then goose runs every service's migrations (ledger,
   customers, payments, eod) as that service's owner role over TLS.
4. `make payments-env`: the ledger migration creates `settlement:aani:AED`
   with a generated id; its id goes into `.secrets/payments.env` as
   `RAIL_SETTLEMENT_ACCOUNT_ID` for payments.
5. ledger, customers, payments and rail, then `make services-ready` waits
   for each one's `/readyz` (the images have no shell, so there is no compose
   healthcheck).

## What runs where

| Service | Certificate (CN) | Network | Health on the host | Memory limit |
|---|---|---|---|---|
| ledger | ledger | ledger:9090 (also 127.0.0.1:9090) | 127.0.0.1:8080 | 128m |
| customers | customers | customers:9090 | 127.0.0.1:8181 | 128m |
| payments | payments | payments:9090, rail callback payments:8443 | 127.0.0.1:8182 | 128m |
| rail | simulators | rail:8443 (control API on its own loopback) | 127.0.0.1:8183 | 64m |
| cardnet (`sims`) | simulators | control API on its own loopback | 127.0.0.1:8184 | 64m |
| statements, product, eod (`jobs`) | statements, product, statements | — | — | 64m each |

Postgres is limited to 512m and OpenBao to 128m. Health ports can be moved
with `CUSTOMERS_HTTP_PORT`, `PAYMENTS_HTTP_PORT`, `RAIL_HTTP_PORT` and
`CARDNET_HTTP_PORT`. Measured after `make smoke`: every Go service under
10 MiB, Postgres about 66 MiB, OpenBao about 28 MiB.

- **customers** encrypts Emirates ID numbers through OpenBao transit with its
  own token (`.secrets/openbao_customers_token`, set up by
  `deploy/openbao/init.sh`) and opens a customer's ledger account when KYC
  is verified. The ID check is a MOCK. Its sanctions and PEP lists are the
  repository's synthetic test lists (`internal/screening/testdata`).
- **payments** checks KYC and limits with customers, posts through the
  ledger, submits pacs.008 to the rail and takes the rail's pacs.002 on its
  callback listener, which accepts only the `simulators` certificate.
- **rail** has two participants (`deploy/rail/participants.json`): Mizan,
  `MIZNAEA0XXX`, called back at `https://payments:8443/`, and another bank,
  `FKRLAEA0XXX`. Mizan also lists `recon` as a read-only statement reader: that
  certificate may fetch camt.053 (including the participant-wide statement) and
  nothing else.
- **cardnet** dials an issuer at `cards:8583`. The cards service (phase 7)
  is not built, so cardnet starts and is ready, but a scripted journey cannot
  reach the issuer.

## Jobs

```bash
make statements ARGS='generate -account <ledger account id> -month 2026-11 -format text'
make statements ARGS='generate -account <id> -month 2026-11 -out /out'   # files in bin/statements
make product-run RUN_DATE=2026-12-21   # must be the ledger's open business day
make eod-run                           # run -date open -statements-dir /out
make eod-run ARGS='status -date 2026-12-21'
```

- statements refuses a month that is not over yet.
- product runs over `deploy/product/book.json`, which is empty: it posts
  nothing until contracts are added.
- eod reads the ledger's day and holds as `mizan_eod_ledger_reader`, a login
  in `mizan_ledger_reader` that `make eod-login` creates. It waits for the
  ledger to close the day (every 2 minutes in compose, `LEDGER_DAY_CLOSE_EVERY`)
  and for the seal. Its product and reconcile steps report NOT BUILT.

## The smoke test

`make smoke` runs `deploy/smoke` in the pinned Go container on the compose
network. It presents the certificate of whichever service would make each
call: onboarding creates two customers and submits their KYC, payments funds
the first one's account with a `payment_in`, api makes an internal transfer
of 250.00 AED and an outbound payment of 100.00 AED, and the client polls
the outbound payment until the rail settles it. It then checks the balances:
650.00 and 250.00 AED. There is no AddPayee RPC yet (P3.7), so the smoke
saves and screens the payee through the payments store with the payments app
login, as the api service and screening would. Every run uses new customers,
so it can be repeated.

## When something fails

- A service exits at start: `docker compose logs <service>`. A failed
  database login usually means its migrations have not run (`make migrate`).
- payments says `RAIL_SETTLEMENT_ACCOUNT_ID` is missing: run
  `make payments-env` and start it again.
- An outbound payment stays SENT: the rail could not call payments back.
  Check `docker compose logs rail` for `callback failed`.
