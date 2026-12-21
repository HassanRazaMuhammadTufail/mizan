# Card processing (P7.4)

> **Honesty note.** This processes messages from Mizan's own simulated card
> network (`internal/cardnet`) in a simplified ISO 8583 profile
> (`internal/iso8583`). It is not a certified issuer processor, follows no
> real scheme's rules, and makes no PCI DSS claim (see
> [card-tokens.md](card-tokens.md)).

Code: `internal/cards/processing` (engine, listener, chargeback endpoint),
`internal/cards/store` (sqlc over `migrations/cards`),
`internal/cards/ledgerclient`, `cmd/cards`. Roles:
`deploy/postgres/init/08-cards-roles.sql`.

## Shape

The network is the client. It opens one mutual-TLS 1.3 connection per
frame to the cards service's ISO listener, presenting the `simulators`
certificate; the cards service presents `cards` and serves nobody else. A
request (0100, 0200, 0400) gets one answer frame; after an advice (0120,
0220) the service closes the connection once the advice is processed,
which is how the network keeps its frames in order. Chargebacks are an
mTLS `POST /v1/chargebacks` with `cardnet.ChargebackNotice` JSON (the
profile has no dispute message), again only from `simulators`.

## Message to ledger mapping

Accounts: the customer's ledger account (from the card), `settlement:cards:AED`
(the scheme), `suspense:AED`.

| Message | Mizan does | Ledger | Answer |
|---|---|---|---|
| 0100 authorisation | token lookup (unknown: 14), card status (blocked 05, closed 14), field 14 against the card's expiry and today (54), currency and amount (13), ledger account active and the cardholder's (05) | `CreateHold card_auth` customer -> settlement, amount, `expires_at` now + 8 days | 0110: 00 + field 38, or 51 (insufficient funds) / 05 from the hold's refusal; 96 if the ledger is undecided (hold undone later) |
| 0120 stand-in advice | make the books match the network's decision | we approved, network declined: `VoidHold`; we declined (or never saw the 0100), network approved: `CreateHold`, and if that fails, approved with no hold, flagged | none; connection closed |
| 0220 capture | settle what is captured | `SettleHold card_auth` for the capture; if hold remains, `CreateHold` for the rest (a ledger hold resolves once). No open hold (expired, released, stand-in without funds, raced by a reversal): `Post card_capture` customer -> settlement, and if the ledger refuses that, suspense -> settlement, flagged `capture_unrecovered`. Over the hold: settle the hold, post the excess the same way | none |
| 0220 before its 0100 | kept as `awaiting_auth` | applied (as above) as soon as the 0100 or 0120 is decided | none |
| 0400 reversal | release | `VoidHold`; partial: `VoidHold` then `CreateHold` for the rest; nothing held: nothing | 0410 00; 12 if no such authorisation |
| 0200 refund (200000) | card must match the authorisation; at most captured minus refunded (13) | `Post card_refund` settlement -> customer | 0210 00 / 05 |
| chargeback notice | dispute record; provisional credit of at most captured minus refunded minus already credited | `Post chargeback` suspense -> customer | 202 with the dispute; 404 unknown transaction; 409 id reused with other content; 403 not the network |

Every authorisation keeps flags for operations: `stand_in`,
`stand_in_over_issuer_decision`, `stand_in_without_hold`,
`capture_without_hold`, `capture_unrecovered`, `over_capture`,
`rehold_failed`, `capture_before_authorisation`,
`chargeback_over_refundable`, `answered_system_error`.

## Duplicates and crash safety

**Dedupe key.** A frame is identified by MTI, STAN, RRN, transmission time
and acquirer (`cards.messages`, unique). The network's own rule was STAN +
RRN + time; MTI is added because a 0120 repeats its 0100's three, and the
acquirer because STANs are per acquirer. A repeated frame finds its row: if
done, a request gets the stored answer frame byte for byte (answers never
carry field 2, so storing them stores no number); if pending, it is
finished first.

**One lock per authorisation.** Every message names its authorisation as
the network does, by the 0100's acquirer, STAN and time (the message itself
for 0100/0120, field 90 otherwise; a chargeback by STAN and RRN). A
Postgres advisory lock on that key, held on its own connection for the
whole message, serialises everything about one authorisation across
instances; a dead process's lock dies with its connection.

**Plan, commit, call, commit.** Before any ledger call the message row is
committed with its plan: a list of steps (hold, settle, void, post, undo),
each with its ledger idempotency key `cards:<mti>:<acq>:<stan>:<rrn>:<time>:<n>`
(chargebacks: `cards:chargeback:<id>:1`), its full request, and conditions
(`run only if step 1 failed`). Each step's outcome (done with the ledger's
transaction id, or failed with the ledger's reason) is committed, together
with its effect on the authorisation's hold, before the next step is sent.
So after a crash:

- a step whose outcome was not recorded is resent with the same key and
  request; if the ledger applied it, it answers a replay and writes nothing;
- a failed step is never resent, so a fallback (post from suspense after the
  customer post failed) cannot run alongside a late success;
- pending work is finished by the message's repeat, by the next message
  about the same authorisation (before it is planned), or by the recovery
  sweep (`RECOVERY_INTERVAL`).

When a request's ledger call is undecided and the network is waiting, the
service answers 96 and records it. For a 0100 it adds an undo step: resend
the hold (to learn whether it exists), then void it. For a 0200 the undo
reverses the credit, so a merchant who refunds again cannot credit twice.
For a 0400 the release is simply finished later (it only returns money to
the customer).

Tested: a crash after the ledger settled a capture (recovery replays the
settle, adds the re-hold; three ledger transactions, not four), and an
undecided hold (declined 96, the hold the ledger made is voided).

## Decisions for review

1. **Partial captures re-hold.** The ledger resolves a hold once
   (`one_resolution_per_pending`); a partial settle releases the rest. So a
   capture settles and then holds the remainder again under a new hold,
   with the original expiry. Between the two, another debit could take the
   funds; the re-hold then fails, is flagged `rehold_failed`, and later
   captures post without a hold. A ledger `SettleHold` that keeps the rest
   open would remove the window (a ledger change, not made here).
2. **"Customer active" is the ledger account's status.** The customers
   service freezes and debit-blocks through the ledger, which also refuses
   the hold. No call to customers at authorisation time.
3. **Advices are honoured.** A capture the network has paid is posted even
   with no hold, from suspense if the customer cannot cover it (flagged for
   recovery). A stand-in approval over Mizan's decision is recorded as
   approved, holds if it can, and is flagged.
4. **Provisional credit from suspense.** A chargeback credits the customer
   from `suspense:AED` at once, capped at captured minus refunded minus
   already credited; the rest is recorded and flagged, so the customer is
   never credited twice. Representment and the final resolution are not
   simulated.
5. **Expiry is stored with the token**, not the number, in `cards.cards`:
   the tokenizer cannot open an envelope and field 14 must still be checked.
6. **One login in two groups.** The service logs in as a member of
   `mizan_cards_app` and `mizan_cards_tokenizer`; the detokenizer is a
   separate login for the operator's rewrap/reindex job and is never given
   to the service.
7. **Card issuance has no API yet.** `Engine.Issue` tokenises and records a
   card; tests use it. An operator or onboarding flow is a later task.

## Changes needed outside this task

**Ledger** (additive migration `migrations/ledger/00003_card_codes.sql`; the
integration test applies exactly this as the owner):

```sql
UPDATE ledger.txn_codes SET allowed_services = allowed_services || '{cards}'
 WHERE code IN ('card_auth', 'card_refund', 'chargeback') AND NOT ('cards' = ANY (allowed_services));
INSERT INTO ledger.txn_codes VALUES
 ('card_capture', 'Card capture honoured without an open hold (late, over the hold, after a stand-in)',
  '{cards}', '{posted}', '{customer,settlement,suspense}');
```

with Down deleting `card_capture` and removing `cards` from the three
arrays. **Ledger policy** (`internal/ledger/service/authz.go`): add `cards`
to `GetAccount`, `Post`, `CreateHold`, `SettleHold`, `VoidHold` and
`Reverse` (the test uses `LedgerPolicy()` plus these rows).

**Databases**: `08-cards-roles.sql` creates the `cards` database itself
(psql `\gexec`) if `01-databases.sql` has not; moving `CREATE DATABASE
cards` into 01 (and its `REVOKE CONNECT`) is the tidier option.

**Makefile**: `sqlc-check` should also diff `internal/cards/store/sqlcgen`;
`migrate` should apply `migrations/cards`.

**Compose / certs / OpenBao**: a `cards` service (certificate `cards`,
`ISO_ADDR`, `CHARGEBACK_ADDR`), a `cards-tokenize` token issued by
`deploy/openbao/init.sh`, and cardnet pointed at `cards:8583` and
`https://cards:8443`.

## Not built

Card issuance and status APIs, PIN/EMV/3-D Secure, multi-currency,
incremental authorisations, settlement file reconciliation, chargeback
representment and resolution, an audit log for the cards database (the
payments audit fragment could be rendered here later), and alerting on
flagged authorisations.
