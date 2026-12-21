# PCI scope note (P7.5)

> **No PCI DSS claim.** Mizan is a portfolio project. It handles only
> synthetic test card numbers (prefix `400000`, Luhn-valid) produced by its
> own card network simulator. It has not been assessed against PCI DSS by
> anyone, is not compliant, and must never receive a real card number. This
> note says where the cardholder data environment (CDE) *would* be if the
> design were taken further, so the boundary is explicit, and what the proof
> harness checks today.

## What would be in CDE scope

Anything that stores, processes or transmits a card number (PAN), plus
anything on the same network segment or able to affect its security:

| Component | Why |
|---|---|
| The cards service's network edge (the framed ISO 8583 listener, P7.4) | Field 2 of every 0100, 0220, 0400 and 0200 carries the PAN on the wire. The edge tokenises at once. |
| The token vault (`internal/cards/tokens`): the `card_tokens` table and the tokenizer and detokenizer roles | Stores the PAN as an envelope (AES-256-GCM, data key wrapped by OpenBao transit key `cards-pan`) and a blind index (HMAC under `cards-index`). |
| The detokenize path (`Detokenizer.Detokenize`, its database role, its OpenBao policy `cards-detokenize-policy.hcl`) | The only code that turns a token back into a number. |
| OpenBao transit keys `cards-pan` and `cards-index` and the policies that can use them | Whoever can decrypt with `cards-pan` can read every stored number. |
| The card network simulator (`internal/cardnet`, `cmd/cardnet`) | Holds test PANs in memory and puts them in field 2. In a real system this is the scheme and acquirer side, outside Mizan; here it is test tooling. |
| The hosts, networks, backups and logs of all of the above | A PAN in a backup or a log is still in scope. |

## What would be out of scope (by design)

Everything past the edge sees only the token (`ctk_` plus 128 random bits,
never derived from the number) and the truncated form (first six, last four):
card processing beyond the edge, the ledger, payments, customers, AML,
end of day, statements, Kafka topics, and the console. Keeping them out of
scope depends on segmentation and on the PAN never leaking into them, which
is what the harness scan below looks for. It is evidence for this
repository's test runs only, not a scoping assessment.

## What the proof harness checks (`make prove`, scenario `p7-5-no-pan`)

- The vault gives each test number a fresh `ctk_` token, the same token
  again for the same number, and the number back only through the
  detokenizer. The tokenizer role is refused the envelope column.
- The numbers are loaded into cardnet and authorised through a stub issuer,
  so field 2 crosses the wire.
- Every row of every table of every database in the run's Postgres
  (ledger, customers, payments, eod, the vault, the phase 4 schemas) is
  scanned for the run's numbers (in decimal and as hex bytes) and for any
  Luhn-valid 13 to 19 digit run with the test prefix. The vault's and
  cardnet's logs, cardnet's message records and its control API views are
  scanned the same way.
- Negative control: a number planted in a table and in a log line must be
  found by both scans.

Not scanned: the harness's own standard error, the ledger process's log
file, Postgres's server log, and anything outside the run (there is no
backup in the harness). The card journey through the cards service
(`p7-5-card-journey`) runs before this scan, so the scan covers the cards
database (its vault and its message and authorisation records) too, since
it scans every database in the cluster. The journey also scans the cards
service's own log.

## What a real scope reduction would still need

Network segmentation of the edge and vault, a hardware-backed key store
instead of a demo OpenBao, key custodians and dual control, access logging
and review for every detokenize, PAN discovery across logs and backups,
vulnerability management, penetration testing, and an assessment by a
Qualified Security Assessor. None of this exists here.
