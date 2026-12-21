# Events

What each service publishes to Kafka, and how. The mechanism is the shared
transactional outbox (ADR-003, `internal/platform/outbox`): a service writes
the event with `outbox.Write` **in the same database transaction** as the
change it describes, so the event exists if and only if the change committed.
A publisher (one active per schema, holding an advisory-lock lease) sends
committed rows to Kafka as `mizan.events.v1.Envelope` records keyed by
aggregate id, and marks them published once Kafka has acknowledged them.
Delivery is at least once. Consumers deduplicate on `event_id` and apply an
aggregate's events in `sequence` order (`internal/platform/inbox`).

Payloads carry ids, codes, dates and amounts. They never carry personal data
(ADR-007), card numbers (only vault tokens), or free text such as
descriptions or counterparty references.

Status (P4.3, #38): the ledger, cards, product, customers and payments are
wired.

## Topics

| Topic | Producer (Kafka principal) | Outbox | Events |
|---|---|---|---|
| `ledger.events.v1` | `ledger` | `ledger.outbox` (migration ledger 00006) | ledger and product contract events |
| `cards.events.v1` | `cards` | `cards.outbox` (migration cards 00002) | card events |
| `payments.events.v1` | `payments` | `payments.outbox` (migration payments 00006) | `payment.settled` (contract in `payment_events.proto`) |
| `customers.events.v1` | `customers` | `customers.outbox` (migration customers 00006) | customer, KYC, screening and change events |

`cards.events.v1` is new: `deploy/kafka/init.sh` creates it and grants
`User:cards` Write and IdempotentWrite. No consumer reads it yet. Compose
runs the ledger, customers, payments and cards publishers, each with its
publisher login and its service certificate as the Kafka principal.

## Ledger (`proto/mizan/events/v1/ledger_events.proto`)

Written by `internal/ledger/store`. Every ledger transaction writes exactly
one of the first four, in `Store.Post`'s transaction.

| event_type | aggregate | Payload | When |
|---|---|---|---|
| `transaction.posted` | `transaction` / transaction id | `TransactionPosted` | a posted transaction (transfer, product posting, capture without a hold, reversal) |
| `hold.created` | `hold` / hold id | `HoldCreated` | a pending transaction |
| `hold.settled` | `hold` / hold id | `HoldSettled` | the hold's post_pending |
| `hold.voided` | `hold` / hold id | `HoldVoided` | the hold's void_pending: `REQUESTED` (VoidHold) or `EXPIRED` (`store.ExpireHolds`, the hold-expiry job, in its transaction) |
| `business_day.closed` | `business_day` / `ledger` | `BusinessDayClosed` | `store.CloseBusinessDate` closed the day (RPC or day-close job); one stream, so days arrive in order |

A hold's events share its stream: created is sequence 1, its settlement or
void sequence 2.

The envelope's `producer` is `mizan.service` of the writing transaction: the
service that asked the ledger for the change (`payments`, `cards`,
`product`), or `ledger` for its own jobs. The topic says who owns the event.

## Product (`proto/mizan/events/v1/product_events.proto`)

The product engine keeps no database: the ledger is its only state
(`docs/design/product-engine.md`). Its contract events are therefore written
by the ledger, in the same transaction as the posting, next to that
posting's `transaction.posted`, on `ledger.events.v1`. `cmd/product` runs no
publisher: it has no outbox.

Which posting is a contract event is decided by
`internal/product/contractevents` from the posting's service (`product`),
code and idempotency key (`<product>:<contract>:<part>:<detail>`, whose
format the engine owns); the external reference must name the same contract.
`TestContractEventsKeepInStep` (package `product`) fails if the engine's keys
or codes drift from it.

| event_type | aggregate | Payload | Posting |
|---|---|---|---|
| `contract.accrual_posted` | `contract` / contract id | `ProfitAccrualPosted` (`DAILY`) | Wakala `profit_accrual`, key part `accrual:<date>` |
| `contract.accrual_posted` | | `ProfitAccrualPosted` (`TRUE_UP`) | Wakala `profit_accrual`, `true_up:<month>` |
| `contract.accrual_posted` | | `ProfitAccrualPosted` (`PROFIT_RELEASE`) | Murabaha `murabaha_profit_release`, `release:<n>` or `release:settlement` |
| `contract.profit_distributed` | | `ProfitDistributed` | Wakala `profit_accrual`, `payout:<month>` |

Other product postings (Murabaha purchase, sale, instalments, late charges,
early settlement; Wakala closure) publish only their `transaction.posted`.

## Cards (`proto/mizan/events/v1/card_events.proto`)

Written by `internal/cards/processing` through `store.TxEvents`, in the
transaction that records the decision (`markDone`, or the dispute's finish).
Every event of an authorisation is in its stream, so a consumer sees the
decision before its captures, refunds and chargebacks.

| event_type | aggregate | Payload | When |
|---|---|---|---|
| `card_authorisation.decided` | `card_authorisation` / authorisation id | `AuthorisationDecided` | a 0100 decided (approved, or declined by the ledger or after a system error), or a 0120 stand-in advice applied |
| `card_authorisation.capture_settled` | | `CaptureSettled` | a 0220 applied, from the hold or without one |
| `card_authorisation.refunded` | | `Refunded` | an approved refund (0200, 200000) |
| `card_authorisation.chargeback_posted` | | `ChargebackPosted` | a chargeback notice decided, whatever was credited |

Not published: requests refused before an authorisation existed (unknown
card, bad expiry checks, unsupported processing code), refused refunds, and
reversals (0400). The message rows in `cards.messages` still record them.

## Customers (`proto/mizan/events/v1/customer_events.proto`)

Written by `internal/customers/store`, in the transaction of the change and
next to its audit row, so an event exists if and only if the change
committed. Every event has aggregate `customer` / customer id, so one
customer's changes reach a consumer in order. The producer is `customers`
whoever called: the store sets `mizan.service` to `customers` for the outbox
write and restores the caller's name straight after.

Ids, states and reason codes only: no name, Emirates ID, date of birth,
phone, email or IBAN, and no free text. A consumer that needs more asks the
customers API, under that API's own authorisation (docs/design/customers.md,
"Events carry ids only").

| event_type | Payload | When |
|---|---|---|
| `customer.created` | `CustomerCreated` | `CreateCustomer` committed (status `pending`) |
| `kyc.verified` | `KycVerified` | a KYC record verified (`Decide`), with the tier after it |
| `kyc.rejected` | `KycRejected` | a KYC record rejected, with the reason code |
| `kyc.lapsed` | `KycLapsed` | a verified record passed its expiry (`ExpireKyc`) |
| `customer.status_changed` | `CustomerStatusChanged` | every change of status, `from_status` / `to_status` and `reason_code`: `kyc_verified`, `kyc_expired`, `sanctions_potential_match`, `sanctions_match_confirmed`, `sanctions_case_dismissed`, `sanctions_freeze_lifted`; with `case_id` or `kyc_record_id` when there is one |
| `screening.match_confirmed` | `ScreeningMatchConfirmed` | a person confirmed a sanctions case (once; repeating publishes nothing) |
| `screening.match_dismissed` | `ScreeningMatchDismissed` | a case was dismissed and the customer restored: after the second approval when the ledger needed one, and when a freeze lift restores the customer |
| `change.approved` | `ChangeApproved` | a maker-checker change took effect: its `kind` (`limit_override`, `tier_change`, `freeze_lift`, `edd_clear`, `contact_change`) and ids, never the new values |

A status change comes right after the event that caused it (`kyc.verified`
then `customer.status_changed`). Not published: customer reads, KYC
submissions, screening runs and opened cases (the case's suspension is
published as a status change), change requests, rejections and expiries of
changes, PII reveals, and account links.

## Payments (`proto/mizan/events/v1/payment_events.proto`)

Written by `internal/payments/store` (`events.go`), in the transaction that
moves a payment to `settled`: `TransitionPayment` and `SettleReturn`. The
aggregate is `payment` / the payment id, so each payment is one stream;
it has exactly one event, at sequence 1. A return is a payment of its own
(kind `return`) and has its own event. This is what `internal/aml/consumer`
reads.

| event_type | Payload | When |
|---|---|---|
| `payment.settled` | `PaymentSettled` | an internal transfer settled; an outbound payment settled (ACSC and the hold settled); an inbound payment credited to a customer; a return settled (an outbound payment returned to the payer, or an inbound one sent back) |

Fields, per kind (channel always `TRANSFER`, amount, currency, `settled_at`
= the settling update's commit time, `updated_at`):

| Kind | debtor | creditor | payee |
|---|---|---|---|
| internal | payer's customer, account | receiver's customer (`creditor_customer_id`, new in 00006), account | none |
| outbound | payer's customer, account | `external_ref` of the payee IBAN | `payee_id`, `payee_created_at` |
| inbound | `external_ref` of the sender IBAN | customer, account credited | none |
| return of an outbound | `external_ref` of the original payee IBAN | payer's customer, account credited back | none |
| return of an inbound | customer, account debited | `external_ref` of the original sender IBAN | none |

`external_ref` is `HMAC-SHA256(COUNTERPARTY_REF_KEY, IBAN)` in hex
(`store.CounterpartyRef`): one key for every replica and restart, so equal
references mean the same account, as the proto requires. The IBAN, the
masked IBAN, names, BICs, UETRs, end-to-end ids and remittance text never
enter a payload. A store without the key (`store.WithCounterpartyKey`)
refuses to settle a payment with an account at another bank
(`ErrNoCounterpartyKey`), so an event is never written without its
counterparty; `cmd/payments` requires the key whenever `RAIL_URL` is set.

Not published, because the contract does not model them and AML has no use
for them yet: created, approved, held, sent, unknown, rejected, voided and
returned (the original payment's move to `returned`; the return's own
settlement is published), and an inbound payment held in suspense (money
not yet a customer's). They stay in `payments.payment_events`, the
payment's history. Publishing them needs new payload messages in
`payment_events.proto` first.

## Running the publisher

`cmd/ledger`, `cmd/cards`, `cmd/customers` and `cmd/payments` run the
publisher next to the service, in every replica; one leads.

| Variable | |
|---|---|
| `OUTBOX_DATABASE_URL(_FILE)` | DSN of a login in `mizan_<schema>_publisher` (`mizan_ledger_publisher_login`, `mizan_cards_publisher_login`, `mizan_customers_publisher_login`, `mizan_payments_publisher_login` locally), `sslmode=verify-full` |
| `KAFKA_BROKERS` | seed brokers |
| `KAFKA_SERVER_NAME` | the broker certificate's name, default `kafka` |

Both or neither. With neither, publishing is off: the service logs a warning
at start-up, every event still commits to the outbox, and nothing is
dropped; a publisher started later sends the backlog in order. The publisher
connects to Kafka with the service's own certificate (mutual TLS 1.3), the
principal the topic ACLs name, and uses the idempotent producer with acks
from all in-sync replicas (`outbox.Publisher`).

## Adding a producer

The ledger, cards, customers and payments followed these steps.

1. Migration `migrations/<svc>/<next>`: paste `outbox.SQL("<svc>")` between
   the `-- BEGIN/END outbox.SQL(...)` markers; a test calls
   `outbox.CheckBlock` on it.
2. `deploy/postgres/init/0N-<svc>-roles.sql`: add `mizan_<svc>_publisher`
   (and `mizan_<svc>_auditor` if missing) and a `_publisher_login`.
3. Store: write the event with `outbox.Write(ctx, tx, "<svc>", ev)` in the
   transaction of the change. The transaction must carry an identity
   (`db.WithIdentity`).
4. `cmd/<svc>`: the same `OUTBOX_DATABASE_URL` / `KAFKA_BROKERS` wiring as
   `cmd/ledger/publisher.go`.
5. Tests: committed change leaves one row, rolled back none; publish to
   Kafka and consume the envelope back.
