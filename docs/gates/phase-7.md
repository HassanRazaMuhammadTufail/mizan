# Phase 7 gate: Cards

**Gate verdict: NOT PASSED.** The four build tasks (P7.1 to P7.4) and the
gate task's harness scenarios and PCI scope note (P7.5) are merged, both
phase 7 scenarios pass in `make prove`, `make up` starts the cards service
and cardnet (PR #183), `make smoke` authorises and captures one card
payment through them, and the README status is merged (PR #115). Since
PR #195 compose runs the cards outbox publisher, so card events leave
`cards.outbox` for `cards.events.v1` on `make up`. What keeps the gate open:
no service consumes `cards.events.v1`, and the AML service does not
subscribe to it (PARTIAL). Issue #59 (P7.5) is still open. Nothing here is
a PCI DSS claim.

Last verified: 2026-12-22, against `develop` at `23d48ae`. Code, test names
and `compose.yaml` were read on that commit. `make prove` on it: [output](README.md#make-prove-on-develop-at-23d48ae).
CI's proof harness job passed on the same tree (PR #194's final run), with
both phase 7 scenarios PASS. `make smoke` passed on GitHub's Linux runners
on the same tree (`.github/workflows/stack.yml`, PR #194), and runs nightly
on develop once stack.yml is on `main`
([how these were checked](README.md#how-these-were-checked)).

Tasks: P7.1 to P7.5 (issues #55 to #59). Design:
[card-processing.md](../design/card-processing.md),
[card-tokens.md](../design/card-tokens.md), [pci-scope.md](../design/pci-scope.md).

## The demo, as the plan states it

Authorise, capture less than authorised, refund, then a chargeback; the
customer is never credited twice.

On `develop` this runs in `make prove` (`p7-5-card-journey`, with the cards
processing engine in process) and in `TestCardProcessing`. On the compose
stack, `make smoke` (`deploy/smoke/sims.go`) authorises and captures one card
payment through cardnet, cards and the ledger, with no partial capture,
refund or chargeback.

## Gate criteria

ADR-008 phase 7 evidence: partial, multiple and expired captures; refund then
chargeback.

| Criterion | Status | Evidence |
|---|---|---|
| ISO 8583-style package: bitmap, fields used, golden tests (P7.1) | MET on develop (PR #97) | `internal/iso8583`: `TestGolden`, `TestRoundTripSecondaryBitmap`, `TestNeverPrintsPAN` |
| Card network in the simulator: authorisation, reversal, clearing, refund, chargeback (P7.2) | MET on develop (PR #104) | `internal/cardnet`: `TestCardJourney`, `TestDuplicateAuth`, `TestDuplicateCapture`, `TestCaptureBeforeAuth`, `TestReversalRacesCapture`, `TestChargebackAfterRefund`, `TestMutualTLSRefusals` |
| Card tokens: token vault stand-in, no card number stored (P7.3) | MET on develop (PR #117) | `internal/cards/tokens`: `TestVaultAgainstOpenBaoAndPostgres` ("the index and the stored rows do not reveal the number", "no number in the logs"), `TestTokensAreRandomAndNotCardNumbers` |
| Card processing: authorisation as a hold, partial capture, expiry, refund, chargeback (P7.4) | MET on develop (PR #132) | `internal/cards/processing` `TestCardProcessing`: "authorise, two partial captures, reverse the rest, refund, chargeback", "chargeback_after_refund credits nothing twice", "capture_after_expiry is posted without the expired hold", "reversal_races_capture, reversal first" and "capture first", "no card number in any log, row or error" |
| Ledger transaction codes for cards and the cards caller policy | MET on develop (PR #135) | `migrations/ledger/00004_codes_cards_products_suspense.sql` |
| Harness: card journey through the cards processing engine (P7.5) | MET on develop (PR #157) | `p7-5-card-journey` (`internal/prove/gate_p7.go`), run by `make prove` and by CI's proof harness job. On `23d48ae`'s tree (CI, PR #194) it passed 35/35 checks with its control caught (a stub issuer answers the duplicate 0100 with a fresh authorisation code) |
| Harness: no card number in any table or log (P7.5) | MET on develop (PR #157) | `p7-5-no-pan` (`internal/prove/gate_p7.go`), run by `make prove` and by CI. On `23d48ae`'s tree (CI, PR #194) it passed 16/16 checks with its control caught (a card number planted in a table and in a log line; both scans find it) |
| PCI scope note (P7.5) | MET on develop (PR #157) | [pci-scope.md](../design/pci-scope.md): opens with "No PCI DSS claim" and says where the cardholder data environment would be |
| Card events reach Kafka and the AML service | PARTIAL on develop (PRs #161, #195) | `migrations/cards/00002_outbox.sql`, `proto/mizan/events/v1/card_events.proto`; `cmd/cards` runs the outbox publisher when `OUTBOX_DATABASE_URL` and `KAFKA_BROKERS` are set. `TestCardProcessing`: "every decision has exactly one event, written with it", "the publisher delivers the card events to Kafka" (tokens only). Since PR #195 compose sets both for cards (`cards_outbox_database_url`, `kafka:9092`), so on `make up` the publisher sends them to `cards.events.v1`; `make smoke` does not check that they arrive. Not done: the AML service reads only `payments.events.v1` (`KAFKA_TOPICS` in `compose.yaml`, `consumer.DefaultTopic`); no consumer reads `cards.events.v1` ([events.md](../design/events.md)) |
| Cards service in `make up` | MET on develop (PR #183) | `compose.yaml`: `cards` and `cardnet` in the `cards` profile; the `up` target starts both and waits for `cards-ready`. `make smoke` loads a test card into cardnet, authorises (0100) and captures (0220) through cards and the ledger; it passed on GitHub's Linux runners on `23d48ae`'s tree (`stack.yml`, PR #194). It issues the card through the cards vault and store directly, as the processing engine does, because there is no issuance API |
| README says what is true | MET on develop (PR #115) | The README's phase 7 row matches the code on `23d48ae` (cards and cardnet in `make up`, no issuance API, no PCI DSS claim) |
| "Both pages" say what is true (the plan's gate) | MET (2026-12-22), outside this repository | The two explainer pages, "Mizan platform overview" and "Mizan in plain words", were rewritten for v1.0 and state what is built, simulated and open. They are kept by the owner, not in this repository, so a reviewer cannot check them from here |

## Reproduce

On `develop` (Docker needed):

```bash
go test -race ./internal/iso8583/... ./internal/cardnet/... ./internal/cards/...
go test -race -run TestCardProcessing ./internal/cards/processing/
make prove        # p7-5-card-journey, p7-5-no-pan
make up && make smoke   # one card authorisation and capture on the stack
```

## What is simulated

- The card network is Mizan's own simulator (`internal/cardnet`) using a
  simplified ISO 8583 profile. It follows no scheme's rules and is not
  certified. The cards service is not an issuer processor.
- The token vault is a library and a table in the cards database. OpenBao in
  dev mode stands in for an HSM or cloud key service; the harness uses an
  in-memory stand-in.
- Card numbers are generated test numbers that pass the Luhn check.
- Chargebacks arrive as JSON over mutual TLS, because the profile has no
  dispute message.
- Cards are issued in the smoke by writing through the vault and store; there
  is no issuance API.

## Known gaps and open decisions

- No PCI DSS compliance is claimed, and none has been assessed. Under PCI DSS
  the cards service, its database, OpenBao and the network between them would
  all be in scope ([card-tokens.md](../design/card-tokens.md)).
- No consumer of `cards.events.v1`; compose runs the cards publisher (PR
  #195), but AML does not subscribe and the smoke does not check the topic.
- No audit row or rate limit on detokenisation; no retention or deletion of
  tokens for closed cards.
- In the `capture_after_expiry` case the harness expires the hold inside one
  transaction that moves the ledger's test clock and puts it back
  ([proof-harness.md](../design/proof-harness.md)).
- Issue #59 (P7.5) is still open although PR #157 has merged.
