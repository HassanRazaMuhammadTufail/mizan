# Phase 7 gate: Cards

**Gate verdict: NOT PASSED.** The four build tasks (P7.1 to P7.4) are merged
and tested. The task that makes this a gate (P7.5: harness scenarios, PCI
scope note) is open PR #157. Nothing here is a PCI DSS claim.

Last verified: 2026-12-21, against `develop` at `5015478`. Read from code, test
names and pull request text. PR #157's results are as its description reports
them, not re-run here.

Tasks: P7.1 to P7.5 (issues #55 to #59). Design:
[card-processing.md](../design/card-processing.md),
[card-tokens.md](../design/card-tokens.md).

## The demo, as the plan states it

Authorise, capture less than authorised, refund, then a chargeback; the
customer is never credited twice.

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
| Harness: card journey through the real cards service (P7.5) | MET in PR #157 (open) | `p7-5-card-journey` in `internal/prove/gate_p7.go`, branch `p8/gate-scenarios-4-7-8`; PR text reports 35 of 35 checks; control caught (a stub issuer answers a duplicate 0100 with a fresh authorisation code) |
| Harness: no card number in any table or log (P7.5) | MET in PR #157 (open) | `p7-5-no-pan`; 16 of 16 checks; control caught (a planted number is found in a table and in a log line) |
| PCI scope note (P7.5) | MET in PR #157 (open) | PR adds `docs/design/pci-scope.md` (not on `develop`). On `develop`, the section "Demo-grade, and what real PCI scope reduction would need" in [card-tokens.md](../design/card-tokens.md) already says the project makes no PCI claim |
| Card events reach Kafka and the AML service | NOT BUILT | No service writes an outbox yet (phase 4). The AML design maps card events to a `card` channel later |
| Cards service in `make up` | NOT BUILT on develop | PR #138 (open) adds cardnet to a `sims` profile; its text does not mention the cards service |
| README and pages say what is true | NOT BUILT | The README still lists phase 7 as planned |

## Reproduce

On `develop` (Docker needed):

```bash
go test -race ./internal/iso8583/... ./internal/cardnet/... ./internal/cards/...
go test -race -run TestCardProcessing ./internal/cards/processing/
```

From PR #157's branch: `make prove` (scenarios `p7-5-card-journey` and
`p7-5-no-pan`).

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
- In PR #157's expiry case, the harness expires the hold inside one superuser
  transaction that moves the test clock and puts it back.
- Issue #59 stays open until #157 merges.
