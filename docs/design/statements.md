# Monthly statements

**Status:** proposed · task P8.3 · code: `internal/statements`, `cmd/statements`

A statement is one customer account for one calendar month, built from the
ledger and nothing else, and refused unless it ties out to the ledger's own
balance. This note records what it contains, the two formats, the identity it
calls the ledger as, and what the ledger API does not give it.

## What a statement is

- **The month is a month of business dates**, the ledger's `effective_date`
  (an Asia/Dubai date), not of UTC timestamps. An entry posted at 00:30 on
  1 March in Dubai on the 28 February business day is a February line; one
  posted at 20:00 UTC on 31 January is midnight on 1 February in Dubai and
  appears in February only if the ledger gave it a February business date.
  The posted time is printed in Dubai local time with its offset, for the
  reader, and never decides the month.
- **Opening balance** is every balance-moving entry dated before the month.
  **Lines** are the entries dated in the month, oldest first, each with its
  business date, posted time, transaction id, code, description, external
  reference, a debit or a credit, and the running balance. **Closing
  balance** is the last running balance.
- **Balance-moving entries** are `posted` and `post_pending` ones. A `pending`
  entry is a hold: it is listed apart under "Holds placed" and is in no
  balance, which is how the ledger treats it.
- **Sign** follows the account type: a customer deposit is a liability, so a
  credit raises the balance and a debit lowers it. The statement states the
  account's `normal_side`, so a reader of the JSON does not have to guess.
- **No rounding anywhere.** Amounts are `int64` minor units from the ledger,
  added and subtracted with overflow checks, never divided. The rules in
  `day-count-and-rounding.md` (half-even) govern the accrual that produces a
  profit entry; the statement only prints what was posted.
- **Value date.** The ledger records no value date, only the business date and
  the posted time, so the statement has none. It does not invent one.

## The checks (it fails rather than prints a wrong statement)

For the account, `Generate` reads `GetAccount`, then every entry through
`ListEntries` (paged, newest first), then `GetAccount` again.

1. The posted balance must be the same before and after the read, otherwise the
   ledger moved while we read: `ErrLedgerMoved`, retried up to three times.
2. Sum of every balance-moving entry the ledger lists must equal the ledger's
   posted balance: `ErrBalanceMismatch`. A dropped, altered or flipped entry
   fails here.
3. The closing balance (opening plus the month's movements) must equal the
   ledger's posted balance **less every entry dated after the month**, which is
   the ledger's balance as of month end: `ErrBalanceMismatch`. The ledger has
   no "balance as of a date" call; this is how to get one from the calls it
   has, and it is checked against the database in the integration test.
4. Entries must be in business-date order, in the account's currency, with
   positive amounts and a known kind: `ErrBadLedgerData`.
5. The month must be over in Asia/Dubai (`ErrMonthNotOver`), and the account
   must be a customer account.
6. The finished statement goes through `Verify`: running balances, totals,
   `opening + credits - debits = closing` and the content hash are recomputed.

`Verify` also works offline on a JSON file (`statements verify FILE.json`). It
catches any edit of a figure, a removed line or a changed hash. It cannot catch
an edit to free text (a description), which only the hash covers, and a forger
can re-hash; the hash is a checksum for transport and archive, not a signature.
Signing statements (the way day seals are signed) is not done here.

## Formats

**Machine: JSON**, schema `mizan.statement/1`. Amounts are integer minor units
(`*_minor`) with `currency` and `exponent`, no floats; field order is fixed,
there are no maps, so the encoding is stable. `content_hash` is
`sha256:` plus the SHA-256 of the same JSON with `content_hash` set to `""`.
Adding a field does not change the version; removing, renaming or changing the
meaning of one does. `Decode` refuses unknown fields and other versions.
Amounts as JSON numbers are exact up to 2^53 minor units (90 trillion dirhams),
beyond which a JavaScript reader would lose digits; no account is near that.

**Human: plain text.** Chosen over HTML because the output is what gets
diffed, archived and golden-tested byte for byte, it has no markup to escape
(a description is free text from the payer, up to 140 characters; control
characters are replaced by spaces), it prints on anything, and a bank can
render the same JSON into its own HTML or PDF template later. The text carries
the JSON's hash, so a printed statement can be matched to its data file. PDF is
not produced.

**Deterministic.** No generation time, no random ids, no map iteration, no
locale: the same ledger state gives the same bytes in both formats, whatever
the page size used to read it. The tests assert this, and golden files in
`internal/statements/testdata` pin both formats.

**Privacy.** The ledger holds no names. The statement carries the ledger
account id, the currency, and, only if the caller passes them in, a holder
name and an IBAN, of which only the masked form (`AE07****3456`) is kept; the
full IBAN is never in either output. The ledger account code
(`cust:<customer id>:AED`) and customer id are left out.

## Holds: what the ledger API does not say

`ListEntries` returns entries without the hold they belong to and returns no
entry for a void, so the statement can list holds **placed** in the month but
cannot say which were later settled (they also appear as a `post_pending`
line), voided or expired, or which are still open at month end. It says so in
the text. Hiding a hold entry cannot be detected from balances either, since
holds are in none. To list holds that are still open as of month end, the
ledger would need `pending_id` and the resolution on `ListEntriesResponse.Item`
(or a `GetTransaction` RPC). Not changed here.

## Who calls the ledger

The generator calls `GetAccount` and `ListEntries` as service **`statements`**
(the certificate's name; the actor is `system:statements`). The ledger policy
(`internal/ledger/service/authz.go`) has no such service, and no existing one
is a good fit: `payments`, `product`, `aml` and `prove` may read both, but
`customers` may not list entries, and borrowing another service's identity
puts a read-only job under a name that may also post. **Allow-list change
needed**, two rows plus the table in the doc comment:

```go
ledgerv1.LedgerService_GetAccount_FullMethodName:  {payments, customers, product, aml, statements, prove},
ledgerv1.LedgerService_ListEntries_FullMethodName: {payments, product, aml, statements, prove},
```

with `statements = "statements"` among the constants, and a certificate for
`statements` in `scripts/certs.sh`. The statements job posts nothing, so no
`txn_codes` change. Until then the tests, and a stop-gap deployment, use the
`product` identity. `TestIntegrationStatementFromRealLedger` runs the real
ledger server over mutual TLS with `LedgerPolicy()`.

## Running it

After the month's last business day has closed (P8.1):

```
LEDGER_ADDR=ledger:9090 TLS_CERT_FILE=... TLS_KEY_FILE=... TLS_CA_FILE=... \
  statements generate -account <uuid> -month 2026-02 -iban "AE07 ..." \
  -holder "Name" -out ./statements
statements verify ./statements/2026-02-<uuid>.json
```

The caller (a future statements run per customer) maps customer to accounts
and supplies the IBAN and name; this job takes one account at a time and keeps
no state. Reading is by account id, so a month for all customers is a loop that
can be resumed or repeated safely, and produces the same bytes.

## Decisions for review

1. Add the `statements` service to the ledger policy as above, or approve
   running as `product`.
2. Extend `ListEntries` with the hold id and resolution, if "open holds at
   month end" is wanted on the statement.
3. Sign statements (like day seals) if the hash alone is not enough.
4. "Run after the last day is closed" is a convention here; the ledger API has
   no call that says a business day is closed. The month-over check uses the
   Dubai calendar date only.
