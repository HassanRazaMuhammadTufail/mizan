# Runbook: the ledger service in the local stack

How to run the ledger locally in Docker Compose, try it, watch it and tear it
down. Everything here is for a developer laptop. OpenBao runs in dev mode and
the certificates are throwaway, so none of it is a deployment guide.

## What runs

| Container  | What                                              | Host port (127.0.0.1 only) |
|------------|---------------------------------------------------|----------------------------|
| `postgres` | Postgres 17, TLS only, one database per service   | 5432                       |
| `openbao`  | OpenBao dev server with transit keys (seal signing) | 8200                     |
| `ledger`   | the ledger: gRPC over mutual TLS, health, metrics | 9090 (gRPC), 8080 (HTTP)   |

The ledger image is built from the repository `Dockerfile` (distroless, user
65532, no shell). In compose it also runs with a read-only root filesystem, no
Linux capabilities and `no-new-privileges`. It has no secret in its
environment or image: the database DSN (with the password of
`mizan_ledger_app_login`) is `.secrets/ledger_database_url`, mounted as a
compose secret and read through `DATABASE_URL_FILE`; the OpenBao token is
`.secrets/openbao_ledger_token` through `OPENBAO_TOKEN_FILE`; the certificate,
key and CA are read-only mounts from `.certs/`. It connects to Postgres with
`sslmode=verify-full`.

## Prerequisites

- Docker with Compose v2 (tested with Docker 27 and Compose 2.30).
- `make`, `openssl` and `curl` on the host. No Go is needed on the host: goose,
  buf and the build all run in pinned containers.
- Network access for the first run (image pulls, Go modules, the buf
  dependency for the contract).
- Free host ports 5432, 8200, 9090 and 8080. Override the ledger's with
  `LEDGER_GRPC_PORT` and `LEDGER_HTTP_PORT` (for example
  `LEDGER_HTTP_PORT=18080 make up`; use the same value for later `make`
  calls and `curl`).
- On Linux, the files in `.secrets/` and `.certs/` are owned by you with mode
  0600, and the ledger runs as uid 65532, so it cannot read them. Docker
  Desktop on macOS does not have this problem. On Linux, `chmod 644` the
  files the ledger mounts (`.certs/ledger.key`, `.secrets/ledger_database_url`,
  `.secrets/openbao_ledger_token`) for the local run only.

If other Compose projects run on the machine, set `COMPOSE_PROJECT_NAME`
(for example `export COMPOSE_PROJECT_NAME=mizan-dev`) so that container and
volume names do not collide. Every command below then acts on that project
only.

## Start from zero

```bash
make secrets certs up
```

`make up` already depends on `secrets` and `certs`; they are listed so that you
see what is created. In order, it:

1. `make secrets` creates random secrets in `.secrets/`: the Postgres
   superuser password, the passwords of `mizan_ledger_migrate` and
   `mizan_ledger_app_login`, the three OpenBao tokens, and
   `ledger_database_url` (the app login's DSN, built from its password).
2. `make certs` creates a local CA and one certificate per service in `.certs/`
   (the certificate's CN is the service name the ledger authorises on).
3. starts `postgres` and `openbao` and waits until both are healthy.
4. `make migrate` (which first runs `make ledger-login`): sets the passwords of
   the two ledger logins, then applies the goose migrations as
   `mizan_ledger_owner` over TLS.
5. builds the ledger image and starts the ledger.
6. `make ledger-ready` polls `http://127.0.0.1:8080/readyz` until it answers.

The order matters. The ledger logs in as `mizan_ledger_app_login`, whose
password only exists after `make ledger-login`, and it needs the schema from
`make migrate`; both need Postgres running. Started before that, the ledger
exits with a database login error (see Troubleshooting). That is why `up`
runs the steps itself and the ledger is not simply "up with everything else".
You can still run `make migrate` or `make ledger-login` on their own at any
time (for example after pulling new migrations: `make migrate`, then
`docker compose --profile core restart ledger`).

Why `make migrate` and not a one-shot `migrate` compose service: the goose
run already exists as a pinned, tested Makefile recipe that needs the secret
and the CA, and a compose service would have to duplicate it and ship goose
in an image. The cost is that the ordering lives in the Makefile, so use
`make up` rather than `docker compose up`.

Why no compose healthcheck on the ledger: the image has no shell and the
binary has no health mode of its own. `make ledger-ready` does the check from
the host. `docker compose ps` therefore shows the ledger as `Up` without
`(healthy)`.

Check:

```bash
docker compose --profile core ps
curl -s http://127.0.0.1:8080/healthz; echo
curl -s http://127.0.0.1:8080/readyz; echo
docker compose --profile core logs ledger
```

You should see `mutual TLS`, `day seals are signed`, `workers`,
`service started` and `grpc listening` with `"reflection":false`.

## The demo

```bash
make demo
```

It compiles the contract into `bin/ledger.protoset` (buf, in a container) and
runs `scripts/ledger-demo.sh`. The script calls the ledger with grpcurl from a
pinned image (`fullstorydev/grpcurl:v1.9.3` by digest) that joins the ledger
container's network namespace, so `localhost:9090` is the ledger and matches
its certificate. Each call presents a client certificate from `.certs/`; the
certificate's CN decides who the ledger thinks the caller is, and
`x-mizan-actor: system:demo` names the actor. gRPC reflection stays off.

What it does, and who may do it (the ledger's per-RPC policy,
`internal/ledger/service/authz.go`, and the transaction codes in the schema):

| Step | Caller (certificate) | Why this caller |
|------|----------------------|-----------------|
| open customer accounts A and B | `customers` | customers (and product) may `OpenAccount`; payments may not |
| open the settlement account | `product` | settlement accounts are bank set-up, opened by `product` |
| `payment_in` 1,000.00 AED into A | `payments` | payments owns the payment codes |
| `transfer` 250.00 AED from A to B | `payments` | |
| hold 100.00 AED on A (`card_auth`) | `payments` | only payments (and prove) may hold |
| settle the hold for 60.00 AED | `payments` | the other 40.00 is released |
| `GetAccount` A and B, `ListEntries` A | `payments` | |
| refusal 1: `Post` as `simulators` | `simulators` | a valid certificate, not in the Post row: `PERMISSION_DENIED` |
| refusal 2: call with no client certificate | none | refused at the TLS handshake |

Amounts are minor units (fils): 100000 is 1,000.00 AED. Expected balances:
A has posted 69000 (690.00) after the settle; B has 25000 (250.00). With the
hold open A shows posted 75000, pending 10000, available 65000.

Refusal 1 shows `Code: PermissionDenied` and the message `service simulators
may not call /mizan.ledger.v1.LedgerService/Post`. The `ErrorInfo` detail is
printed as raw base64 because the protoset holds only the ledger contract, not
`google.rpc.ErrorInfo`; the ledger's log has the decoded reason
(`"reason":"RPC_NOT_ALLOWED"`). Refusal 2 ends with `Failed to dial target
host "localhost:9090": context deadline exceeded` after the 5 second connect
timeout: with TLS 1.3 the server rejects the missing certificate after the
client thinks the handshake is done, and grpcurl just times out. The ledger
logs nothing for it, because no RPC reached it.

The demo uses fixed account codes and idempotency keys, so it can be run again:
the second run replays the first (`"replayed": true`) and moves no money.
To start with empty balances, wipe the stack (see "Stopping and wiping").

## Metrics: `/debug/vars`

```bash
curl -s http://127.0.0.1:8080/debug/vars | grep -o '"ledger_workers": {[^}]*}'
```

The worker counters are under `ledger_workers`:

| Key | Meaning |
|-----|---------|
| `hold-expiry.runs`, `.holds_expired`, `.last_success_unix` | the hold-expiry job |
| `balance-deltas.runs`, `.accounts_updated`, `.queue_depth`, `.last_success_unix` | the job that folds hot-account deltas into balances; `queue_depth` should stay near 0 |
| `day-close.runs`, `.days_closed`, `.seals_signed`, `.open_business_date`, `.last_success_unix` | the business-day close and seal signing |

`last_success_unix` stops moving if a job is failing. The same endpoint also
serves the usual Go `memstats`, which is most of the output. It is plain HTTP
on 127.0.0.1 and has no authentication; do not publish port 8080 more widely.

## Day close and seal signing

The local stack sets `DAY_CLOSE_MANUAL=true` (`LEDGER_DAY_CLOSE_MANUAL`, the
default): the ledger never closes a day itself, and a day closes when end of
day closes it (`make eod-run`, or make smoke's eod job), through
`CloseBusinessDay` with the `eod` certificate. With no cut-off the ledger lets
it close an open day dated after today in Asia/Dubai, so business dates run
ahead of the calendar. `LEDGER_DAY_CLOSE_MANUAL=false make up` selects the
real setting, the 24:00 Asia/Dubai cut-off, and adding
`LEDGER_DAY_CLOSE_EVERY=2m` a day that closes itself after two minutes. Watch
for a close:

```bash
docker compose --profile core logs ledger | grep -v 'grpc call'
```

After `make eod-run` (the job's own close; with a cut-off or a timer the line
carries `"job":"day-close"` instead):

```text
"msg":"business day closed","business_date":"2026-12-20","service":"eod","actor":"system:eod"
"msg":"day seal signed","business_date":"2026-12-20","key_id":"ledger-seal:v1"
```

`day seal signed` means OpenBao transit signed the day's digest with the
`ledger-seal` key. If you see `OPENBAO_ADDR not set: day seals are not signed`
at start-up, the OpenBao settings are missing. `day-close.seals_signed` in
`/debug/vars` counts them. Business days close even if signing fails; look for
`WARN` or `ERROR` lines from the `day-close` job then.

Postings during a close can return `DAY_CLOSING` (UNAVAILABLE); retry with the
same idempotency key.

OpenBao is in dev mode and keeps its keys in memory. Restarting the `openbao`
container creates a new `ledger-seal` key, so seals signed before the restart
no longer verify. Restart the ledger after it. Wiping the stack is the clean
fix.

## Verifying the books as the auditor

`verify_ledger()` returns one row per problem: unbalanced transactions,
balances that disagree with entries, entry dates that differ from their
transaction, and day seals that no longer match or no longer chain. Run it as
the read-only auditor role (a NOLOGIN group, so through the superuser's
`SET ROLE` here):

```bash
docker compose --profile core exec -T postgres psql -U postgres -d ledger -X \
  -c "SET ROLE mizan_ledger_auditor; SELECT count(*) AS problems FROM ledger.verify_ledger();" \
  -c "SELECT * FROM ledger.verify_ledger();"
```

`problems` must be 0 and the second query must return no rows. Any row names
the problem and its subject.

## Rotation

Nothing is rotated yet. The secrets and certificates are created once and kept
(`make secrets` and `make certs` never overwrite). Re-running `make
ledger-login` re-applies the passwords currently in `.secrets/`, and
`FORCE=1 make certs` recreates every certificate, but neither is a rotation
procedure: the ledger reads its secrets and certificates at start-up only, and
there is no tested way to rotate the ledger's database password, OpenBao token
or certificates without a restart. Rotation is a later task.

## Stopping and wiping

```bash
make down          # stop and remove containers, keep the database volume
make up            # start again; migrations are already applied
make down V=1      # also delete the Postgres volume: all ledger data is gone
```

After `make down` plus `make up`, the data is still there but OpenBao starts
with new keys (dev mode), so earlier seals no longer verify. For a complete
reset also remove what was generated: `.secrets/` and `.certs/` (git-ignored),
the image (`docker rmi mizan/ledger:dev`), `bin/ledger.protoset`, and, if you
want the tool caches gone, the volumes `mizan-gomod` and `mizan-gocache`. A
new `make secrets` after deleting `.secrets/` makes new passwords, so delete
the Postgres volume too (`make down V=1`) or the old data's logins will not
match.

## Troubleshooting

These are errors seen while writing this runbook.

**The ledger container exits at once (`Exited (1)`, restarting up to five
times); its logs say `ledger: db: ping: failed to connect to
user=mizan_ledger_app_login database=ledger ... failed SASL auth: FATAL:
password authentication failed`.** The ledger started before `make
ledger-login` set the app login's password, for example from `docker compose
up ledger` on a fresh stack. Run `make migrate` (it runs `ledger-login`
first), then `docker compose --profile core up -d ledger` and `make
ledger-ready`. Or just `make up`, which does it in order. The same error
appears if `.secrets/` was recreated while the old Postgres volume was kept
(`make down V=1` clears the volume).

**`scripts/ledger-demo.sh: line N: cert[@]: unbound variable`.** Fixed in the
script; it came from macOS's bash 3.2 treating an empty array as unset under
`set -u`. If you see it, you are running an old copy of the script.

**`Failed to dial target host "localhost:9090": context deadline exceeded`.**
For the call without a client certificate this is the expected refusal. For a
call that should work, the ledger is not listening yet (`make ledger-ready`) or
the client certificate is not signed by the CA the ledger loaded (you ran
`FORCE=1 make certs` without restarting the ledger).

**`"@error": "google.rpc.ErrorInfo is not recognized"`** in a refusal. Harmless:
the protoset has only the ledger contract. The reason is in the ledger log.

**`demo: the ledger is not running (make up)`.** There is no ledger container
in this compose project. Use the same `COMPOSE_PROJECT_NAME` as for `make up`.

**`Code: PermissionDenied ... service X may not call ...`.** The certificate's
service is not in that RPC's row of the policy (`authz.go`). A
`PermissionDenied` with reason `CODE_NOT_ALLOWED` is the second line of
defence: the transaction code is not allowed for the service, kind or account
class.

**`bind: address already in use` on 5432, 8200, 9090 or 8080.** Another process
uses the port. Stop it, or for the ledger set `LEDGER_GRPC_PORT` /
`LEDGER_HTTP_PORT` (the Postgres and OpenBao ports are fixed in `compose.yaml`).
