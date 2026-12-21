# Card tokens (P7.3)

> **Honesty note.** This is a token vault *stand-in* for a demo that only
> ever sees synthetic test card numbers (prefix `400000`, Luhn-valid) from the
> simulated card network. It is not PCI DSS compliant, has not been assessed,
> and Mizan makes no PCI claim. The last section says what a real scope
> reduction would need.

Code: `internal/cards/tokens`. OpenBao policies:
`deploy/openbao/cards-tokenize-policy.hcl`,
`deploy/openbao/cards-detokenize-policy.hcl`. Keys: `cards-pan` and
`cards-index`, created by `deploy/openbao/init.sh`.

## What it does

A card number (PAN) reaches Mizan in one place: field 2 of an ISO 8583-style
message from the card network, at the cards service's network edge (P7.4).
The edge swaps it for a token at once. Holds, captures, refunds,
chargebacks, the ledger and every log see the token, never the number.

| Operation | Side | What it does |
|---|---|---|
| `Tokenize(pan, expiry)` | tokenizer | card issuance: checks Luhn, BIN and expiry, returns the number's token, creating it on first sight |
| `Lookup(pan)` | tokenizer | authorisation: the token of a number issued before, else `ErrNotFound` (decline; never tokenise a stranger) |
| `Masked(token)` | tokenizer, or the store as the app role | first six, last four, length |
| `Detokenize(token)` | detokenizer | the number and expiry, only for a caller that must put a number on the wire |
| `Rewrap(limit)` | detokenizer | after rotating `cards-pan`: move envelopes to the latest key version |
| `Reindex(limit)` | detokenizer | after rotating `cards-index`: recompute blind indexes |

## Decisions

**Opaque random tokens, not format-preserving.** A token is `ctk_` and
128 bits from `crypto/rand` in hex. It is not computed from the number, so
nothing short of the vault maps one to the other. No message carries a token
in field 2 (the network sends the real number, and Mizan never sends one
back), so nothing needs a 16-digit, Luhn-shaped token; a format-preserving one
would only be mistaken for a number by people, log scanners and data-loss
tools. The prefix makes a token recognisable and the format is checked in
Go and by a `CHECK` constraint.

**One token per number, not per issuance.** Mizan is the issuer, so the
number *is* the card: every authorisation, capture, refund and chargeback for
it must land on the same card record, and the edge needs `Lookup(pan)` to
give exactly one answer. A blind index makes that possible without
decrypting anything: `HMAC-SHA256("mizan/blind-index/pan/v1\0" || pan)`
under transit key `cards-index`, stored with its key version and unique per
`(version, mac)`, so even two racing tokenisations of one number produce one
row (tested with eight concurrent calls). Per-issuance tokens (a fresh token
each time, as a merchant-side vault might do) would make the token a
reference to an event rather than to a card and need the index anyway.

**Expiry.** It is sealed with the number on first tokenisation and returned
by `Detokenize`. Presenting a known number with another expiry returns the
existing token and changes nothing: the tokenizer cannot read the envelope to
compare. Checking field 14 against the card's expiry is card processing's
job (P7.4); a reissue with a new expiry would need a detokenizer-side update,
which is not built.

**Envelope encryption, bound to the token.** The number and expiry are
sealed with `internal/platform/envelope`: AES-256-GCM under a fresh data key
from transit `datakey`, wrapped by `cards-pan`, with AAD
`(card_tokens, pan_envelope, <token>)`. An envelope copied to another row, or
altered by one bit, does not open (tested). The `cards-pan` and `cards-index`
keys are separate, as for customers, so neither stands in for the other.

**Truncation only.** The row keeps the first six and last four digits and
the length, for display and support. Nothing else about the number is
stored in clear (a test scans every stored row, as text and hex, for every
number and its middle digits).

**Validation.** 12 to 19 ASCII digits, Luhn, and an accepted BIN (default
`400000` only, so a real number is refused by mistake as well as by
design). Errors are fixed values and never echo the input.

## Who may detokenise

The vault is split into two Go types with different rights, and the rights
are enforced outside Go:

| | OpenBao policy | Database role | Can |
|---|---|---|---|
| tokenizer (network edge) | `cards-tokenize`: `datakey/plaintext/cards-pan`, `hmac/cards-index` | `mizan_cards_tokenizer`: select token, index, truncation; insert | create envelopes, look up by index; **cannot open an envelope** (no decrypt; cannot select `pan_envelope`) |
| detokenizer | `cards-detokenize`: `decrypt` and `rewrap` on `cards-pan`, `hmac/cards-index` | `mizan_cards_detokenizer`: select all; update envelope and index columns | detokenise, rewrap, reindex; **cannot create** (no datakey, no insert) |
| rest of the cards service | none | `mizan_cards_app`: select token and truncation only | see masked cards |

Nobody but the schema owner can delete a row. None of the tokens can read,
export, back up, rotate or reconfigure a key, or use the customers or ledger
keys (tested with 403s).

**In P7.4 nothing needs the detokenizer.** In the simulated profile the
network starts every exchange; the issuer's 0110/0210/0410 can echo field 2
from the request it is answering, which the edge still holds in memory, and
chargebacks carry no number. So the edge needs only the tokenizer: number
in, token out. The detokenizer is for the operator's rewrap/reindex job and
for a future issuer-initiated message (e.g. a card status advice). It should
run as its own process with its own OpenBao token and database login, not
inside the cards service; P7.4 should not be given it unless a flow needs a
number on the wire, and then only at the edge.

## Key rotation

- `cards-pan` (envelope key): an operator rotates it with the root token
  (`bao write -f transit/keys/cards-pan/rotate`). Old envelopes still open;
  new ones use the new version. `Rewrap` moves old envelopes over through
  transit `rewrap` (the data key never leaves OpenBao in plaintext; nonce and
  ciphertext unchanged), learning the latest version from transit's answer
  since no vault token may read the key. When no row is below the latest
  version, raise `min_decryption_version` (the test does, then detokenises
  every card).
- `cards-index` (blind index key): after a rotation, `Tokenize` and `Lookup`
  compute the index under the latest version and, if not found, under every
  version still in the table, so a known number is found while `Reindex`
  (which decrypts each number) backfills. Residual: two tokenisations of a
  *new* number racing exactly across the rotation can see different "latest"
  versions and create two rows; the unique constraint cannot catch that. The
  window is one HMAC call long; a real system would pause issuance during the
  rotation.

## Logging

Numbers and expiries travel as `iso8583.PAN` and `iso8583.Expiry`, which
print masked through fmt (every verb), slog and JSON; `Card` and `Masked`
do too. The vault logs the token and the outcome only, never the number, its
index or its envelope, so no log line links a token to a number. Database
errors are reported by SQLSTATE and constraint, since a Postgres message can
quote a row. A test captures every log line of a full run (including refused
and failed calls) and searches it for every number used.

## Schema

`tokens.SQL(schema)` renders the `card_tokens` table, its indexes and its
column-level grants, like `audit.SQL`. The cards database, its roles and its
migration belong to P7.4, which pastes or renders the fragment; the
integration test applies it to a real Postgres as the schema owner and checks
the grants.

## Demo-grade, and what real PCI scope reduction would need

Demo-grade here:

- OpenBao in dev mode, in memory, stands in for an HSM or cloud KMS; a
  restart loses `cards-pan` and every stored number with it.
- The vault is a library and a table in the cards database, not a separate,
  segmented system. Under PCI DSS that keeps the cards service, its database,
  its hosts, OpenBao and the network between them all in scope.
- Card numbers have little entropy (a known BIN, a Luhn digit): anyone who
  can ask OpenBao for `cards-index` HMACs can test about 10^9 guesses per BIN.
  Only the two vault tokens may.
- Go strings cannot be cleared; zeroing of byte buffers is best effort (see
  the envelope package).
- No rate limiting or alerting on detokenisation, no audit row per
  detokenisation, no dual control over the detokenizer's credentials.
- No retention or deletion of tokens for closed cards.

A real scope reduction would need, at least:

- A vault (or the scheme's token service) that is its own segmented
  environment with its own assessment, so the cards service and everything
  past it hold tokens only and can be shown to be out of scope; network
  segmentation tested by a QSA.
- Keys in an HSM, key management procedures (generation, split knowledge
  and dual control, rotation periods, retirement), and no root token in
  routine use.
- The network edge that sees field 2 in its own hardened, minimal component,
  in scope, with no general logging and memory handling reviewed.
- Detokenisation as an audited, rate-limited, alerting service call with
  per-caller authorisation, rather than a library type.
- Card data discovery scans over databases, logs, backups and dumps;
  retention limits; incident response; and an annual assessment.
