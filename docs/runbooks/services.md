# Runbook: the local service stack

`make up` runs the whole platform: every service in `compose.yaml`, wired as
production would be (mutual TLS between every pair, one database login per
service, secrets as files, ports on 127.0.0.1 only). `make smoke` drives it
end to end. The ledger has its own runbook (ledger.md); Kafka and the edge
have theirs (kafka.md, edge.md).

| Profile | Services | Started by |
|---|---|---|
| `core` | Postgres, OpenBao, ledger, customers, payments, rail simulator | `make up`, `make up-core` |
| `cards` | cards service, card network simulator (cardnet) | `make up`, `make cards-up` |
| `events` | Kafka, AML service | `make up`, `make kafka-up` (Kafka only) |
| `edge` | Kong, Keycloak, staff API, console | `make up`, `make edge-up` |
| `jobs` | statements, product, eod, recon (one-shot) | `docker compose run`, `make statements`, `make product-run`, `make eod-run`, `make recon-run` |

## Start, check, stop

```bash
make up         # secrets, certs, Postgres + OpenBao, logins, migrations, every service, the jobs' images
make smoke      # end to end, about 30s: see "The smoke test"
make demo-full  # the same, narrated for a reviewer, about a minute: see "The demo"
make down       # stop, keep data; make down V=1 also deletes the volumes
make up-core    # only the core profile (no Kafka, cards or edge), about 0.3 GB
```

A second stack beside another one: set `COMPOSE_PROJECT_NAME` (its own
containers, network and volumes), `MIZAN_TAG` (its own image tags, so
another checkout's `make up` does not rebuild yours) and the host ports
(`POSTGRES_PORT`, `OPENBAO_PORT`, `LEDGER_GRPC_PORT`, `LEDGER_HTTP_PORT`,
`CUSTOMERS_HTTP_PORT`, `PAYMENTS_HTTP_PORT`, `RAIL_HTTP_PORT`,
`CARDNET_HTTP_PORT`, `CARDS_HTTP_PORT`, `AML_HTTP_PORT`,
`STAFFAPI_HTTP_PORT`, `KAFKA_PORT`, `KONG_PORT`, `KEYCLOAK_PORT`). Every make
target, `make smoke` included, follows them.

`make up` in order:

1. `make secrets` and `make certs`: passwords, DSN files and OpenBao tokens
   in `.secrets/`, the local CA and one certificate per service in `.certs/`.
2. Postgres and OpenBao, waited on by their healthchecks. OpenBao's
   entrypoint sets up the transit keys and one narrow token each for the
   ledger (ledger-seal), customers (customers-pii) and cards
   (cards-tokenize).
3. `make migrate`: sets each migrate and app login's password from
   `.secrets/` (`ledger-login`, `customers-login`, `payments-login`,
   `eod-login`, `aml-login`, `cards-login`, `recon-login`; eod and recon also
   get their per-environment reader logins), then goose runs every service's
   migrations as that service's owner role over TLS.
4. `make service-env`: ledger account ids the migrations generate, into
   `.secrets/payments.env` (settlement:aani:AED, suspense:AED), `.secrets/cards.env`
   (settlement:cards:AED, suspense:AED) and `.secrets/recon.env`
   (settlement:aani:AED, suspense:recon:AED).
5. ledger, customers, payments, rail, cards and cardnet; `make
   services-ready cards-ready` waits for each `/readyz` (the images have no
   shell, so there is no compose healthcheck).
6. `make kafka-up` (broker, then topics and ACLs), then AML.
7. `make edge-up`: Keycloak, the console, the staff API, Kong.
8. `make jobs-build`: the jobs' images.

## What runs where

| Service | Certificate (CN) | Network | Health on the host | Memory limit | Measured |
|---|---|---|---|---|---|
| ledger | ledger | ledger:9090 (also 127.0.0.1:9090) | 127.0.0.1:8080 | 128m | 10 MiB |
| customers | customers | customers:9090 | 127.0.0.1:8181 | 128m | 10 MiB |
| payments | payments | payments:9090, rail callback payments:8443 | 127.0.0.1:8182 | 128m | 11 MiB |
| rail | simulators | rail:8443, control API on its loopback (8081) | 127.0.0.1:8183 | 64m | 8 MiB |
| cards | cards | ISO 8583 cards:8583, chargebacks cards:8443 | 127.0.0.1:8187 | 128m | 8 MiB |
| cardnet | simulators | the rail's namespace; control API on its loopback (8082) | 127.0.0.1:8184 (published by rail) | 64m | 4 MiB |
| aml | aml | aml:9090; Kafka group aml.alerts | 127.0.0.1:8186 | 128m | 11 MiB |
| aml-triage | — (database only; DeepSeek over HTTPS with `make triage-live`) | none | 127.0.0.1:8189 | 128m | 4 MiB |
| staffapi | staffapi | staffapi:9090 | 127.0.0.1:8185 | 64m | 3 MiB |
| console | — (Kong presents "console") | console:8080 | — | 32m | 4 MiB |
| kong | kong (server) | 127.0.0.1:8443 | — | 384m | 104 MiB |
| keycloak | keycloak (server) | 127.0.0.1:8543 | — | 1g | 495 MiB |
| kafka | kafka | kafka:9092, 127.0.0.1:9093 | — | 1g | 422 MiB |
| postgres | postgres (server) | 127.0.0.1:5432 | — | 512m | 99 MiB |
| openbao | — | 127.0.0.1:8200 | — | 128m | 37 MiB |
| statements, product, eod, recon (`jobs`) | statements, product, statements (+ eod's ledger reader login), recon | — | — | 64m each | — |

Measured with `docker stats --no-stream` after `make smoke`: about 1.25 GiB
for the whole platform, of which Keycloak and Kafka are three quarters.

- **customers** encrypts Emirates ID numbers through OpenBao transit with its
  own token and opens a customer's ledger account when KYC is verified. The
  ID check is a MOCK. Its sanctions and PEP lists are the repository's
  synthetic test lists (`internal/screening/testdata`).
- **payments** checks KYC and limits with customers, runs the fraud rules,
  posts through the ledger, submits pacs.008 to the rail and takes the
  rail's pacs.002 on its callback listener (`simulators` certificate only). An
  inbound pacs.008 arrives there too: payments screens the payer against the
  synthetic UN list, asks customers whose the IBAN is (`ResolveAccount`) and
  credits the account, holds the money in suspense or returns it.
- **rail** has two participants (`deploy/rail/participants.json`): Mizan,
  `MIZNAEA0XXX`, called back at `https://payments:8443/`, and another bank,
  `FKRLAEA0XXX`. Mizan lists `recon` as a read-only statement reader.
- **cards** is the issuer: cardnet sends it 0100/0220/0400/0200 frames, it
  holds, settles and voids through the ledger as `cards` and tokenises card
  numbers through OpenBao with its own `cards-tokenize` token. Card issuance
  has no API yet (`processing.Engine.Issue`).
- **cardnet** shares the rail's network namespace (`network_mode:
  service:rail`): both simulators' control APIs are loopback-only, and this
  way one client (make smoke) reaches both and nothing else can. Restarting
  the rail restarts cardnet.
- **aml** consumes `payments.events.v1` (ACL: read that topic, groups `aml.`
  only), turns `payment.settled` into movements and alerts, and serves its
  alert RPCs to the console and the staff API only.
  Compose leaves `AML_RULES_FILE` unset, so the rules run on their default
  thresholds. To use others: write a settings file
  ([aml.md](../design/aml.md), "Rule settings"), score it with
  `go run ./cmd/amleval --report --rules <file>`, mount it read-only where
  uid 65532 can read it, set `AML_RULES_FILE` to its path and restart aml.
  Check the `aml rules in force` log line: it names the file and every value
  that differs from the defaults. A wrong file stops the start and the error
  names the field. Read "Changing a threshold" there first: a change is not
  retroactive, and one ongoing pattern may get a second alert.
- **Kafka** mounts its `/tmp` tmpfs `exec`: the broker loads its
  compression codecs' native libraries from there, and with Docker's
  default `noexec` every snappy-compressed produce (franz-go's default, so
  the outbox publishers' too) failed with UNKNOWN_SERVER_ERROR.

## Jobs

```bash
make statements ARGS='generate -account <ledger account id> -month 2026-11 -format text'
make product-run RUN_DATE=2026-12-21   # must be the ledger's open business day
make eod-run                           # run -date open -statements-dir /out
make eod-run ARGS='status -date 2026-12-21'
make recon-run ARGS='run -date 2026-12-21'   # a closed business date
make recon-run ARGS='show -date 2026-12-21'
```

- statements refuses a month that is not over yet (wall clock, Asia/Dubai).
- product runs over the book `PRODUCT_BOOK` names, by default
  `deploy/product/book.json`, which holds no contracts. make smoke points it
  at the book it writes, `bin/smoke/book.json`.
- eod reads the ledger's day and holds as `mizan_eod_ledger_reader`. Its
  product step runs the product engine for the day while it is open (the
  `product` certificate, over the same `PRODUCT_BOOK` as the product job;
  with the default book it runs and posts nothing). Its close step then
  closes the day itself (#158) with the `eod` certificate, the only one the
  ledger lets call CloseBusinessDay; the ledger signs the day's seal as it
  closes it. Its reconcile step runs (#141): with the `recon`
  certificate and recon's database, it reads the rail's participant-wide
  camt.053 (no `RAIL_STATEMENT_ACCOUNTS`, so every customer IBAN is covered),
  payments over gRPC and the ledger, then moves the breaks to suspense. The
  ledger account ids come from `.secrets/recon.env` (`make service-env`).
  `make smoke` then runs the recon job for the same day as well; a re-run
  that finds the same thing writes nothing, and its JSON report is what the
  smoke checks.
- recon reads payments over gRPC (`ListPaymentsForReconciliation`, the only
  payments RPC the `recon` caller may use; it holds no payments database
  login), and the ledger and the rail, all with the `recon` certificate.
- The ledger closes a business day only when end of day closes it
  (`LEDGER_DAY_CLOSE_MANUAL=true`, the default: the ledger's
  `DAY_CLOSE_MANUAL`). There is no cut-off and no timer, so nothing races
  eod: the product engine runs for a day that is still open, and eod's close
  is the only one. A fresh stack opens today's date; each end of day opens
  the next date, so business dates run ahead of the calendar as eod closes
  days, which the ledger allows without a cut-off (with a cut-off,
  CloseBusinessDay refuses a date after today in Asia/Dubai). Until you run
  `make eod-run` (or make smoke does), the open day stays open.
  `LEDGER_DAY_CLOSE_MANUAL=false make up` gives the real 24:00 Asia/Dubai
  cut-off, and `LEDGER_DAY_CLOSE_MANUAL=false LEDGER_DAY_CLOSE_EVERY=30s make
  up` a day that closes itself after 30 to 60s (the worker checks every 30s);
  make smoke and make demo-full refuse both, as the ledger would then close
  days under them. Note: when the open day is the last of a month, eod also
  writes that month's statements, which the statements code refuses until
  the month is over by the wall clock, so `make eod-run` fails on such a
  date; make smoke closes month-end days without end of day for that reason.

## The smoke test

`make smoke` runs `deploy/smoke` in the pinned Go container inside the
rail's network namespace (where both simulators' control APIs are, and the
compose names resolve), then the jobs, then `deploy/smoke verify`. Each
call presents the certificate of the service that would make it:

1. onboarding -> customers: four customers through KYC (Alpha, Beta, Gamma,
   Delta), each its own login subject.
2. api -> payments: Alpha saves a payee (AddPayee); payments screens the name.
3. D0, the ledger's open day: the smoke writes a product book
   (`bin/smoke/book.json`) with one Wakala savings contract for Beta and the
   expected rate for the month (0.0325 a year, published five days before
   the month); the product engine's set-up for D0, as `product` (the smoke
   runs the engine's code itself with the product job's certificate, said
   so in the output), opens the contract's savings and profit payable;
   another bank pays Beta 10,000.00 over the rail and Beta transfers it into
   the savings (which have no IBAN), both dated D0; then D0 is closed as `eod` (the smoke
   runs end of day for D only). Neither D0 nor D is ever a month end: such a
   day is closed first, without end of day.
4. D, the next day; the rail's business date is set to D. Another bank pays
   Alpha 1,000.00, Delta 30,000.00 and Gamma 40,000.00 over the rail. The
   smoke plays that bank: it submits each pacs.008 to the rail simulator with
   the `otherbank` certificate, and reads the full IBANs from the customers
   database, because no API gives a customer their own IBAN unmasked yet. For
   each it checks the payment as the customer sees it (SETTLED), one ledger
   credit dated D, and the `payment.settled` event on Kafka (no IBAN or name
   in it). The other bank also pays 123.45 to an IBAN nobody has: the rail
   must show it returned with AC01, payments has it REJECTED, and nothing is
   posted. Then api -> payments: 100.00 outbound to the payee, settled by the
   rail.
5. api -> payments: 250.00 Alpha -> Beta, and five transfers of 9,000.00
   into Beta (three from Gamma, two from Delta).
6. A card for Alpha, issued as `processing.Engine.Issue` does (vault through
   OpenBao with the cards token, then the card row); cardnet -> cards ->
   ledger: authorise 75.00 (a 75.00 hold), capture it (posted).
7. payments' outbox publisher sends the `payment.settled` events of those
   payments to `payments.events.v1`; AML must raise a structuring
   alert on Beta with all five transfers in its evidence (read as staffapi).
8. Balances: Alpha 575.00, Beta 45,250.00, Gamma 13,000.00, Delta 12,000.00,
   nothing pending.
9. D must still be open. Then the jobs: `eod run -date D` with
   `PRODUCT_BOOK=./bin/smoke/book.json` (must be complete, with the product
   and reconcile steps run, not NOT BUILT): its product step accrues D's
   Wakala profit, its close step closes D and the ledger signs the seal;
   `smoke verify` then reads the contract's profit payable through
   ListEntries as `statements` (read-only) and requires exactly one
   `profit_accrual` dated D, a credit of 0.89 AED (10,000.00 x 0.0325 / 365,
   half-even). `recon run -date D` (the outbound and the three inbound
   payments must be matched, the returned one a `returned_pair` with no
   posting, and no break may touch the smoke's money), and the statements job for
   Alpha's account and last month, checked with `statements verify`.

Every run uses new customers, keys and business day, so it can be repeated.
Output and the jobs' reports are in `bin/smoke/`.

## The demo

`make demo-full` (after `make up`) walks through the whole platform in about
a minute, with one line of narration per step and, under it, each call made
(`>`, with the service certificate or person it is made as) and the system's
answer. It is the smoke's code (`deploy/smoke demo` and `demo-finish`, same
container and network namespace), so the two cannot drift apart; any wrong
answer stops it with `demo: FAILED`. `make demo` is still the ledger-only
demo (`scripts/ledger-demo.sh`, docs/runbooks/ledger.md).

1. Onboarding: four customers through screening and KYC. compliance1 reads
   one through the staff API (signed in at Keycloak with password and TOTP,
   through Kong) to show the screening result, which customers shows to
   staff only. A fifth applicant whose name and date of birth match an entry
   of the synthetic UN list is suspended, and compliance1 sees the open
   case (the demo leaves it open). Maker-checker: ops1 requests a lower
   single-payment limit for Alpha, ops1's own approval is refused by the
   staff API's role table, supervisor1 approves, the override applies.
2. A business day D (as in the smoke): another bank pays Alpha, Delta and
   Gamma over the rail (the demo plays the bank, said so in the output) and
   pays an unknown IBAN, which is returned; balances before and after an
   internal transfer, a payee saved and screened, then the
   outbound payment: hold, pacs.008 to the rail simulator, pacs.002 back,
   settled, with balances after.
3. A card issued as the cards service would (no issuance API: said so),
   authorised and captured through cardnet -> cards -> ledger.
4. The five structuring transfers, their `payment.settled` events published by
   payments' outbox publisher, and analyst1 reading the AML alert through Kong
   and the staff API.
5. D is still open; the eod and recon jobs run: eod runs the product engine
   for D (the demo's book is the default, with no contracts, so it posts
   nothing; make smoke shows an accrual), closes D itself, reconciles the
   day and moves breaks to suspense; its report is shown, then recon's
   (a re-run of the same day), where the outbound and inbound payments are
   matched against the rail's camt.053 and the returned one is a returned
   pair.
6. Through Kong on the customer plane, with customer tokens signed by the
   demo identity provider key (`deploy/kong/customer-token.sh`'s, Mizan does
   not build that service) and the mobile app's API key: Alpha reads their
   own record and payments, then Beta's token asks for Alpha's record and
   payments and is refused both times.

The demo container gets, beside the smoke's mounts, the files a client of
the edge holds: `.secrets/customer_idp_rsa.key`, `kong_key_mobile_app`,
`keycloak_edge_check_secret` and the four staff people's Keycloak password
and TOTP files. Staff sign in through the `mizan-edge-check` Keycloak client
(password + TOTP grant), which exists for scripted checks of the local stack
only. Keycloak refuses a TOTP code used twice, so each person signs in once
per run and two runs in the same 30 seconds would fail; a run takes longer
than that. Reports are in `bin/smoke/` (the smoke's directory: a demo run
replaces a smoke run's files).

## In CI

`.github/workflows/stack.yml` runs the real stack nightly (01:23 UTC, on
develop), by hand (Actions, stack, Run workflow, any branch), and on a pull
request only when it changes the workflow, `scripts/ci-stack.sh` or the edge
check: each check builds every image and starts the whole platform, about
6-8 minutes a job on GitHub's runners (PR #194) against about 3.5 for
`ci.yml`. The schedule and the Run button use main's copy of the workflow.
Four jobs, one stack
per runner, side by side: `make up` then `make smoke` and `make kafka-check`
(kafka.md); `make up` then
`make demo-full`; `make up`, customers and payments stopped, `make edge-up`,
`make edge-check` (edge.md); and `make console-e2e`, which brings up and
removes its own stack. On a failure the job uploads an artifact
`stack-<check>` with `bin/smoke/`, every service's log and `docker stats`
(`bin/stack-logs/`) and the browser's screenshots
(`console/test-results/stack/`).

The runner is Linux, where a container running as another uid cannot read
the 0600 files `make secrets certs` writes (the note in ledger.md).
`scripts/ci-stack.sh prepare` generates them on the runner, makes them
world-readable, and sets a default ACL on `.secrets/` and `.certs/` so the
files `make edge-up` renders later are readable too; it refuses to run
outside CI. The secrets live and die with the runner.

## When something lands

Not wired here, because the code is not on develop yet:

- The product engine's outbox publisher: the engine runs in the product
  job and in eod's product step, neither has one, so nothing publishes
  `product.events.v1`.

Tracing is off in `make up`. To see traces in Jaeger, layer
`deploy/obs/compose.obs.yaml` over the stack: [tracing.md](../design/tracing.md),
"Trying it".

## Originator reads (issue #169)

Payments may read any customer's name and IBAN through customers
`GetPaymentOriginator`, one payment at a time, with no cap (customers.md,
"Payment originator", decision 56). Nothing blocks a bulk read; this is how
one is noticed.

**Counters.** customers serves them at `/debug/vars` on its HTTP port
(127.0.0.1:8181 in compose), as the expvar `customers_originator_reads`:

```bash
curl -s http://127.0.0.1:8181/debug/vars | grep -o '"customers_originator_reads": {[^}]*}'
```

`disclosed` counts answers that returned a name and IBAN; `refused` counts
refusals of every cause (frozen, suspended, account not the customer's, a
customer actor naming someone else, …). Both count from the process start,
so take differences. There is no metrics pipeline yet (expvar is the only
metrics surface, tracing.md), so the rule below is run by whatever polls the
endpoint; nothing evaluates it automatically today.

**Alert rule.** Sample `disclosed` every 5 minutes and page compliance and
the on-call engineer when, over the last 60 minutes:

    increase(customers_originator_reads.disclosed) > ORIGINATOR_READS_PER_HOUR_MAX

with `ORIGINATOR_READS_PER_HOUR_MAX` = 3 × the busiest hour of outbound
payments seen in the last 30 days, and at least 100 (the local stack: 100).
One outbound payment costs one disclosed read, plus one per resubmission
while it is `unknown`, so a healthy hour stays well under it. A drop of the
counter to a lower value is a restart, not an alert. Also look, without
paging, when `refused` rises by more than 50 in an hour: a caller probing
ids gets refusals.

**Investigating.** The audit log has one `pii.payment_originator` row per
answer (ids and outcome only). Reads per hour, last 24 hours:

```bash
docker compose --profile core exec -T postgres psql -U postgres -d customers -X -c "
SET ROLE mizan_customers_auditor;
SELECT date_trunc('hour', at) AS hour,
       count(*) FILTER (WHERE details->>'outcome' = 'disclosed') AS disclosed,
       count(*) FILTER (WHERE details->>'outcome' <> 'disclosed') AS refused,
       count(DISTINCT details->>'payment_id') AS payments_named,
       count(DISTINCT subject) AS customers_named
FROM customers.audit_log
WHERE action = 'pii.payment_originator' AND at > now() - interval '24 hours'
GROUP BY 1 ORDER BY 1;"
```

Compare `disclosed` with the outbound payments payments actually sent in
the same hours (a different database, so by eye):

```bash
docker compose --profile core exec -T postgres psql -U postgres -d payments -X -c "
SET ROLE mizan_payments_auditor;
SELECT date_trunc('hour', created_at) AS hour, count(*) AS outbound_sent
FROM payments.payments
WHERE kind = 'outbound' AND state NOT IN ('created', 'rejected')
  AND created_at > now() - interval '24 hours'
GROUP BY 1 ORDER BY 1;"
```

`disclosed` well above `outbound_sent`, many `customers_named` per
`payments_named`, or `payment_id`s that payments does not have as outbound
payments mean something other than the payment flow is reading. The
`service` and `actor` columns of those rows name the caller.

## Account lookups by IBAN

Payments asks customers `ResolveAccount` whose account an IBAN is, once per
attempt to decide an inbound payment, with no cap (customers.md, "Account by
IBAN", decision 57). Whoever holds the payments certificate could try IBANs
one by one; this is how that is noticed. As for originator reads, nothing
evaluates the rule automatically yet.

```bash
curl -s http://127.0.0.1:8181/debug/vars | grep -o '"customers_account_resolutions": {[^}]*}'
```

`resolved` counts IBANs that were a customer's, `not_found` those that were
nobody's. Both count from the process start.

**Alert rule.** Sample every 5 minutes; page compliance and the on-call
engineer when, over the last 60 minutes, either

    increase(customers_account_resolutions.not_found) > 50
    increase(customers_account_resolutions.resolved)  > ACCOUNT_LOOKUPS_PER_HOUR_MAX

with `ACCOUNT_LOOKUPS_PER_HOUR_MAX` = 3 × the busiest hour of inbound
payments seen in the last 30 days, and at least 100 (the local stack: 100).
Someone walking account numbers gets mostly `not_found`; the rail sends one
only when a payer mistyped an IBAN or the account does not exist. An inbound
payment normally costs one lookup; one that recovery has to retry costs one
per attempt.

**Investigating.** One `pii.account_resolved` audit row per answer, ids and
outcome only (an unknown IBAN has subject `unresolved`; which IBAN it was is
not recorded in customers):

```bash
docker compose --profile core exec -T postgres psql -U postgres -d customers -X -c "
SET ROLE mizan_customers_auditor;
SELECT date_trunc('hour', at) AS hour,
       count(*) FILTER (WHERE details->>'outcome' = 'resolved') AS resolved,
       count(*) FILTER (WHERE details->>'outcome' <> 'resolved') AS not_found,
       count(DISTINCT subject) FILTER (WHERE subject <> 'unresolved') AS customers_named
FROM customers.audit_log
WHERE action = 'pii.account_resolved' AND at > now() - interval '24 hours'
GROUP BY 1 ORDER BY 1;"
```

Compare with the inbound payments payments recorded in the same hours:

```bash
docker compose --profile core exec -T postgres psql -U postgres -d payments -X -c "
SET ROLE mizan_payments_auditor;
SELECT date_trunc('hour', created_at) AS hour, state, count(*)
FROM payments.payments
WHERE kind = 'inbound' AND created_at > now() - interval '24 hours'
GROUP BY 1, 2 ORDER BY 1, 2;"
```

Many more lookups than inbound payments means the certificate is used outside
the payments service. There is no revocation list: replace the CA and every
certificate (`make certs FORCE=1` locally, then restart the services), and treat
the customer ids named in the audit rows as disclosed.

## When something fails

- A service exits at start: `docker compose logs <service>`. A failed
  database login usually means its migrations have not run (`make migrate`).
- payments warns "inbound payments are stored, not credited": the log line
  names the missing settings. `RAIL_SUSPENSE_ACCOUNT_ID` comes from `make
  service-env` (an old `.secrets/payments.env` lacks it: `make up` rewrites
  it), the sanctions list from compose. Stored payments are not lost:
  recovery decides them once payments starts with all of them.
- payments, cards or recon say an account id is missing: `make service-env`
  and start them again.
- An outbound payment stays SENT: the rail could not call payments back.
  Check `docker compose logs rail` for `callback failed`.
- make smoke says the rail's business date is after the ledger's: the rail
  only moves forward and was moved by hand; `make down V=1 up`.
- OpenBao is in memory: after its restart, customers created before it can
  no longer be decrypted and cards issued before it no longer tokenise to
  the same token. Restart the stack (`make down V=1 up`).

## The AML triage worker

`make up` starts `aml-triage` (profile `ai`) on the fake model: it drafts an
advisory triage of each new alert within seconds, with no network and no
key, and `make smoke` waits for the draft of its structuring alert and
checks the alert is unchanged. Health: http://127.0.0.1:8189/readyz.

`make triage-live` switches it to DeepSeek (`deploy/ai/compose.deepseek.yaml`):
it needs `.secrets/deepseek_api_key`, a file you create yourself (one line,
mode 600; nothing generates, prints or commits it), and caps the spend at
`TRIAGE_DAILY_CALLS` (default 50 a day) and `TRIAGE_DAILY_TOKENS`. Alert
content leaves the stack for DeepSeek's API (amounts, timings, patterns;
no names or IBANs): the residency sign-off is in
`docs/design/aml-triage.md`. `make triage-fake` goes back.

