# Phase 7 gate: Cards

**Gate verdict: NOT PASSED.** The four build tasks (P7.1 to P7.4) and the
gate task's harness scenarios and PCI scope note (P7.5) are merged, and both
phase 7 scenarios pass in `make prove` on `develop`. What keeps the gate open:
the cards service is not in compose on `develop` (PR #183, open, adds it), so
the card journey cannot run on the local stack; card events are in an open pull request (#161); the README is in
review (#115); issue #59 (P7.5) is still open. Nothing here is a PCI DSS claim.

Last verified: 2026-12-21, against `develop` at `46225da`. Code and test names
were read on that commit, and `make prove` was run on it: `VERDICT: PASS`
(output in [README.md](README.md#make-prove-on-develop-at-46225da)). Results
for open pull requests are as their descriptions report them.

Tasks: P7.1 to P7.5 (issues #55 to #59). Design:
[card-processing.md](../design/card-processing.md),
[card-tokens.md](../design/card-tokens.md), [pci-scope.md](../design/pci-scope.md).

## The demo, as the plan states it

Authorise, capture less than authorised, refund, then a chargeback; the
customer is never credited twice.

On `develop` this runs in `make prove` (`p7-5-card-journey`, with the cards
processing engine in process) and in `TestCardProcessing`. It does not run on
the compose stack: cardnet is in the `sims` profile, but the cards service is
not in `compose.yaml`. PR #183 (open) adds it; its smoke authorises and
captures one card payment through cardnet, cards and the ledger, with no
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
| Harness: card journey through the cards processing engine (P7.5) | MET on develop (PR #157) | `make prove` on `46225da`: `p7-5-card-journey` 35/35 checks, PASS; control caught (a stub issuer answers the duplicate 0100 with a fresh authorisation code) |
| Harness: no card number in any table or log (P7.5) | MET on develop (PR #157) | `make prove` on `46225da`: `p7-5-no-pan` 16/16 checks, PASS; control caught (a card number planted in a table and in a log line; both scans find it) |
| PCI scope note (P7.5) | MET on develop (PR #157) | [pci-scope.md](../design/pci-scope.md): opens with "No PCI DSS claim" and says where the cardholder data environment would be |
| Card events reach Kafka and the AML service | NOT BUILT on develop; PR #161 (open) | No service publishes on `develop` (phase 4). PR #161 adds `cards.events.v1` (tokens only). The AML consumer accepts a card channel on payment events, but nothing produces them, and no test feeds it card events from the cards service |
| Cards service in `make up` | NOT BUILT on develop; PR #183 (open) | `cmd/cards` exists; `compose.yaml` on `develop` has no cards service. cardnet runs with `make sims-up`, and its journeys cannot complete without an issuer. PR #183 adds cards and cardnet in a `cards` profile started by `make up`; its smoke issues a card directly, as the processing engine does, because there is no issuance API |
| README and pages say what is true | MET in PR #115 (open) | The README on `develop` still lists phase 7 as planned |

## Reproduce

On `develop` (Docker needed):

```bash
go test -race ./internal/iso8583/... ./internal/cardnet/... ./internal/cards/...
go test -race -run TestCardProcessing ./internal/cards/processing/
make prove        # p7-5-card-journey, p7-5-no-pan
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

## Known gaps and open decisions

- No PCI DSS compliance is claimed, and none has been assessed. Under PCI DSS
  the cards service, its database, OpenBao and the network between them would
  all be in scope ([card-tokens.md](../design/card-tokens.md)).
- No audit row or rate limit on detokenisation; no retention or deletion of
  tokens for closed cards.
- In the `capture_after_expiry` case the harness expires the hold inside one
  transaction that moves the ledger's test clock and puts it back
  ([proof-harness.md](../design/proof-harness.md)).
- Issue #59 (P7.5) is still open although PR #157 has merged.
