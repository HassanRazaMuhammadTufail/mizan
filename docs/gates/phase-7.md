# Phase 7 gate: Cards

**Gate verdict: NOT PASSED.** The four build tasks (P7.1 to P7.4) and the
gate task's harness scenarios and PCI scope note (P7.5) are merged, and both
phase 7 scenarios are in `make prove`. `make up` now starts the cards service
and cardnet (PR #183), and `make smoke` authorises and captures one card
payment through them. What keeps the gate open: card events are written to
`cards.outbox` and published to Kafka in a test (PR #161), but no service
consumes `cards.events.v1`, the AML service does not subscribe to it, and
compose runs no cards publisher (PARTIAL); the README is in review (PR #115,
open); issue #59 (P7.5) is still open. Nothing here is a PCI DSS claim.

Last verified: 2026-12-21, against `develop` at `4f8592f`. Code and test names
were read on that commit, and `make prove` was run on it: `VERDICT: PASS` ([output](README.md#make-prove-on-develop-at-4f8592f)).
`make up && make smoke` was run on the same tree and printed `smoke run: OK`
and `smoke verify: OK`. Results for open pull requests are as their
descriptions report them.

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
| Harness: card journey through the cards processing engine (P7.5) | MET on develop (PR #157) | `p7-5-card-journey` (`internal/prove/gate_p7.go`), run by `make prove` and by CI's proof harness job. On `4f8592f` it passed 35/35 checks with its control caught (a stub issuer answers the duplicate 0100 with a fresh authorisation code); per-scenario counts on `4f8592f` were not re-read here |
| Harness: no card number in any table or log (P7.5) | MET on develop (PR #157) | `p7-5-no-pan` (`internal/prove/gate_p7.go`), run by `make prove` and by CI. On `4f8592f` it passed 16/16 checks with its control caught (a card number planted in a table and in a log line; both scans find it) |
| PCI scope note (P7.5) | MET on develop (PR #157) | [pci-scope.md](../design/pci-scope.md): opens with "No PCI DSS claim" and says where the cardholder data environment would be |
| Card events reach Kafka and the AML service | PARTIAL on develop (PR #161) | `migrations/cards/00002_outbox.sql`, `proto/mizan/events/v1/card_events.proto`; `cmd/cards` runs the outbox publisher when `OUTBOX_DATABASE_URL` and `KAFKA_BROKERS` are set. `TestCardProcessing`: "every decision has exactly one event, written with it", "the publisher delivers the card events to Kafka" (tokens only). Not done: compose sets neither variable for cards, so on `make up` events wait in `cards.outbox`; the AML service reads only `payments.events.v1` (`KAFKA_TOPICS` in `compose.yaml`, `consumer.DefaultTopic`); no consumer reads `cards.events.v1` ([events.md](../design/events.md)) |
| Cards service in `make up` | MET on develop (PR #183) | `compose.yaml`: `cards` and `cardnet` in the `cards` profile; the `up` target starts both and waits for `cards-ready`. `make smoke` loads a test card into cardnet, authorises (0100) and captures (0220) through cards and the ledger. It issues the card through the cards vault and store directly, as the processing engine does, because there is no issuance API |
| README and pages say what is true | MET in PR #115 (open) | The README on `develop` still introduces its phase list with "Everything below is planned" |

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
- No consumer of `cards.events.v1`; compose does not run the cards publisher.
- No audit row or rate limit on detokenisation; no retention or deletion of
  tokens for closed cards.
- In the `capture_after_expiry` case the harness expires the hold inside one
  transaction that moves the ledger's test clock and puts it back
  ([proof-harness.md](../design/proof-harness.md)).
- Issue #59 (P7.5) is still open although PR #157 has merged.
