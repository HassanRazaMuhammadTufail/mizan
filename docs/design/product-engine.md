# Product engine

Status: P9.2 merged; P9.3 (Wakala true-up, closure) and P9.4 (Murabaha
suspension, early settlement) proposed. Code: `internal/product`, `cmd/product`.
Arithmetic: `internal/money` ([day count and rounding](day-count-and-rounding.md)).

The product engine holds the bank's products as Go code and calls only the
ledger. It is *inspired by* the Thought Machine model, where a product is a
program that reacts to time and events and writes postings. It integrates
nothing from Thought Machine (README, "Not doing").

## Products as code

```go
type Product interface {
    Code() string                                  // "wakala_savings", "murabaha"
    Validate(c Contract) error                     // terms, before anything is posted
    SetUp(ctx, r *Run, c Contract) error           // open accounts, opening postings
    EndOfDay(ctx, r *Run, c Contract) error        // daily hook for r.Date
}
```

- **Account set-up** (`SetUp`) opens the contract's ledger accounts with
  `OpenAccount`, which is idempotent by account code. Codes derive from the
  customer and contract ids, so set-up is also how the engine finds the
  accounts again: it needs no table of account ids.
- **Daily hook** (`EndOfDay`) runs for one business date. It also catches
  up: it reposts everything due in the current period up to the run date,
  and already-posted effects replay.
- **Event hooks** (for example "a deposit arrived", "the customer asked for
  early settlement") are not in v1. Nothing delivers ledger events to the
  engine yet (the ledger's outbox has no consumer); both v1 products are
  fully driven by the calendar. The hook would be
  `OnEvent(ctx, r, c, Event) error` with the same idempotency rule: the key
  names the event id.
- A product's structural parameters are code, versioned with the product:
  `WakalaSavingsV1(rates)` is Actual/365 Fixed, half-even, 30% of an
  excess to the PER and 10% to the IRR; `MurabahaV1()` has 7 days' grace
  before a late charge and suspends profit after 90 days overdue. Rates
  are not code: the Wakala expected rate and pool return are published per
  month in the book (`wakala_months`). Per-contract terms (Murabaha cost,
  profit, instalments, first due date, late charge, settlement date and
  rebate; Wakala closure date) are on the contract.
- The engine runs every contract in the **book** for the date
  (`Engine.RunDay`). v1 reads the book from a JSON file
  (`PRODUCT_BOOK_FILE`) or memory; see "Decisions for review".
- It runs as the one-shot `cmd/product` job, and as end of day's `product`
  step (`cmd/eod`, end-of-day.md), before eod closes the day. In compose,
  eod runs it for every day it closes, over the book `PRODUCT_BOOK` names:
  by default `deploy/product/book.json`, which holds no contracts, so it
  runs and posts nothing. `make smoke` writes a book with one Wakala
  savings contract and checks the profit eod accrues for one day
  (docs/runbooks/services.md, "The smoke test").

## Accounts and posting patterns

All amounts in minor units (fils). The ledger enforces the transaction code
rules: which service may post a code and which account classes it may touch.

### Bank accounts (opened by the engine, one set per currency)

| Code | Type / class | Hot | Use |
|---|---|---|---|
| `expense:profit:wakala:AED` | expense / expense | yes | Wakala expected profit |
| `income:profit:murabaha:AED` | revenue / income | yes | Murabaha profit as released |
| `suspense:charity:AED` | liability / suspense | no | late charges held for charity |
| `settlement:aani:AED` | asset / settlement | no | pays Murabaha suppliers (seeded by the ledger) |

The profit expense and income accounts are touched once per contract per
day, so they are hot ([ADR-006](../adr/006-hot-accounts.md)): no lock on one
row for every contract. The ledger's seeded `expense:profit:AED` is not hot
and is left alone.

### Wakala savings

The customer appoints the bank as agent (wakeel) to invest the deposit for
an expected profit rate. Per contract:

| Code | Type / class | Limit |
|---|---|---|
| `cust:<customer>:wakala:<contract>` | liability / customer | debits within credits |
| `cust:<customer>:wakala:<contract>:profit_payable` | liability / customer | debits within credits |
| `cust:<customer>:wakala:<contract>:per` | liability / customer | debits within credits |
| `cust:<customer>:wakala:<contract>:irr` | liability / customer | debits within credits |

| When | Code | Debit | Credit | Key |
|---|---|---|---|---|
| each day D with a non-zero posting | `profit_accrual` | profit expense | profit payable | `wakala_savings:<contract>:accrual:<D>` |
| month M settled, excess | `profit_accrual` | profit expense (PER + IRR) | PER, IRR | `wakala_savings:<contract>:true_up:<M>` |
| month M settled, shortfall | `profit_accrual` | profit payable (S - D), PER (D) | profit expense (S) | `wakala_savings:<contract>:true_up:<M>` |
| month M settled (or closed) | `profit_accrual` | profit payable | savings | `wakala_savings:<contract>:payout:<M>` |
| closure | `wakala_closure` | PER, IRR | savings | `wakala_savings:<contract>:reserve_release` |
| closure | `wakala_closure` | savings | current account | `wakala_savings:<contract>:closure` |

- Day D accrues on the savings account's **opening balance** of D: the sum
  of its settled entries dated before D. A deposit earns from the next day.
  Those entries are in closed business days, so the input never changes
  after the fact.
- The month's exact accruals run through one `money.AccrualLedger`: each
  day posts `round(cumulative) - already posted`, the sub-fil remainder is
  carried, and the month's postings sum to the month's exact total rounded
  once. The carry restarts each month (the payout period); at most half a
  fil per month is rounded away or added, half-even.
- "Already posted" is not stored: it is recomputed from the ledger's
  history every run. The ledger refuses an idempotency key reused with a
  different amount (`IDEMPOTENCY_KEY_REUSED`), so if history ever changed
  under the engine the run fails loudly instead of posting a correction.
- The payable may not go below zero, so the ledger itself refuses a payout
  bigger than what was accrued. After each run the engine checks the
  payable holds exactly the current month's unpaid accruals (zero after a
  payout); a difference fails the contract with `ErrReconcile`.
- Worked example (the test checks it to the fil, day by day against
  `money.DailyPostings`): AED 10,000.00 deposited on 31 Dec, January
  (31 days), 3.25%: 1,000,000 x 0.0325 x 31 / 365 = 2,760.27 fils, posted as
  31 daily accruals of 89 or 90 fils summing to **2,760 fils = AED 27.60**,
  paid into savings on 31 Jan. A second contract of AED 2,500.00 gets
  690.07 -> **690 fils**.

**Rates published per month (P9.3).** The bank publishes, for each month
of the Wakala pool, the expected profit rate (before the month starts:
`published_on` must be earlier than the first of the month, or the book
is refused) and, once the month's results are known, the pool return
actually earned for depositors. Both are in the book as `wakala_months`:

```json
{"month": "2027-02", "expected_rate": "0.0325", "published_on": "2027-01-20", "pool_return": "0.025"}
```

A published expected rate never changes, and a pool return is declared
once (`MemoryBook.SetWakalaMonth` refuses a change; the ledger would refuse
it later anyway, with `IDEMPOTENCY_KEY_REUSED`). A day with a positive
balance in a month with no published rate fails the contract with
`ErrRates`: no guessed rate. A pool loss (negative return) is not
representable; see "Simplified".

**Month-end true-up.** Daily accrual is at the expected rate, as before.
On the first run on or after month end in which the month's pool return
is declared, the month is settled (`Wakala.TrueUp`):

- E = the month's expected profit (sum of its accruals); A = the actual
  profit, the same daily opening balances at the pool return, exact and
  rounded once, half-even.
- **Excess** (A >= E), X = A - E: PER gets round(X x 30%), IRR gets
  round(X x 10%) (the IRR is cut so the two never exceed X), the rest is
  the bank's agency incentive. The incentive is not posted: the pool's
  earnings are not on this ledger, only what the bank owes depositors, so
  the bank simply never expenses it. The customer gets E.
- **Shortfall** (A < E), S = E - A: the PER makes good D = min(S, PER);
  the customer gets A + D. S - D is reversed out of the payable and the
  expense. The customer never gets less than A, and never less than zero.
- The IRR is never drawn: it exists to absorb capital losses, which are
  not modelled.
- Until the pool return is declared the month's accruals stay in the
  payable and the payout waits (the reconcile expects them there).

The reserve balance a month draws on must not depend on *when* the
true-up is posted, or a rerun on another day would compute another amount
under the same key. So every run recomputes the whole contract from its
first savings entry (`Wakala.Plan`): each month's E and A from the savings
history, each true-up from the PER left by the months before it. Only the
last two months are posted; the reconcile checks the payable, the PER and
the IRR against the recomputed values, so an older month that was never
posted shows up as `ErrReconcile`, and an older month never declared as
`ErrRates`.

**Early closure.** `wakala.close_on` (with `wakala.customer_account_id`)
is the date the customer asked to close. On the first run on or after it
the contract is planned up to the closure date instead of the run date:
accruals for every day up to and including the closure day (opening
balance convention: the money was there that morning), the closure month
paid at the expected rate pro rata with no true-up (its pool return is not
known yet), an ended month still waiting for its pool return also paid at
expected, then both reserves released into savings and the whole savings
balance paid to the current account. Once all four accounts are zero
every later run does nothing. The ledger accounts stay open at zero (the
product service may not close accounts).

**Worked example (P9.3)**, checked to the fil by `TestWakalaTrueUpAndClosure`
(ledger) and `TestWakalaPlanHandWorked` (pure): AED 10,000.00 from 31 Dec.

| Month | Inputs | Expected E | Actual A | True-up | Paid |
|---|---|---|---|---|---|
| Jan | 3.25% expected, pool 4.00% | 2,760 | 1,000,000 x 0.04 x 31/365 = 3,397.26 -> 3,397 | excess 637: PER 191.1 -> 191, IRR 63.7 -> 64, incentive 382 | 2,760 on 31 Jan |
| Feb | 3.25%, pool 2.50% declared 2 Mar; +5,000.00 on 10 Feb, -3,000.00 on 20 Feb | 34,677,280 balance-days x 0.0325/365 = 3,087.70 -> 3,088 | 34,677,280 x 0.025/365 = 2,375.16 -> 2,375 | shortfall 713: PER draws 191, 522 reversed | 2,566 on 2 Mar |
| Mar | 3.00%, closed 15 Mar | (1,202,760 x 2 + 1,205,326 x 13) x 0.03/365 = 1,485.60 -> 1,486 | not used | none | 1,486 on 15 Mar |

February's balance-days: 1,002,760 x 10 + 1,502,760 x 10 + 1,202,760 x 8.
March's first two days exclude February's profit, paid on 2 March. Closure
pays 1,205,326 + 1,486 + IRR 64 = **1,206,876** to the current account.
Profit expense ends at 3,015 + 2,375 + 1,486 = 6,876, exactly what the
customer received (2,760 + 2,566 + 1,486 + 64).

**Simplified.** The pool itself (its assets and earnings) is not on the
ledger; the pool return is an input. The reserves are per contract, not
per pool, so a contract's draws depend on its own history only (and are
deterministic); on closure they are paid to the customer, where industry
practice is that a leaving depositor waives them to the pool (that needs a
pool-level reserve account and a code that touches suspense). There is no
wakala fee separate from the incentive, no waiver of the incentive to lift
a shortfall, and no capital loss.

### Murabaha financing

The bank buys the asset from a supplier, owns it, then sells it to the
customer at cost plus a profit fixed at signing, paid in monthly
instalments. Per contract:

| Code | Type / class | Limit |
|---|---|---|
| `cust:<customer>:murabaha:<contract>:asset` | asset / customer | credits within debits |
| `cust:<customer>:murabaha:<contract>:receivable` | asset / customer | credits within debits |
| `cust:<customer>:murabaha:<contract>:deferred_profit` | liability / customer | debits within credits |

| When | Code | Debit | Credit | Key |
|---|---|---|---|---|
| set-up: purchase | `murabaha_purchase` | asset (cost) | supplier settlement | `murabaha:<c>:purchase` |
| set-up: sale | `murabaha_sale` | receivable (cost + profit) | asset (cost), deferred profit (profit) | `murabaha:<c>:sale` |
| due date of k | `murabaha_profit_release` | deferred profit | profit income | `murabaha:<c>:release:<k>` |
| due date of k, or later when funds arrive | `murabaha_instalment` | customer current account | receivable | `murabaha:<c>:instalment:<k>` |
| instalment k collected after due + grace | `late_payment_charity` | customer current account | charity payable | `murabaha:<c>:late_charge:<k>` |

- Purchase and sale are two postings so the bank's ownership of the asset
  is on the record between them (the condition that makes the sale
  permissible). The asset account returns to zero at the sale.
- Schedule: `money.EffectiveRateSchedule(cost, profit, n, firstDue)`. Each
  instalment is (cost + profit) / n half-even, the difference on the last;
  its profit part is opening cost balance x the solved periodic rate,
  half-even, the last instalment taking what remains. Profit is released on
  each due date whether or not the instalment is paid (recognition follows
  the contract, not the cash).
- Collection runs in instalment order and stops at the first instalment the
  current account cannot pay (`INSUFFICIENT_FUNDS` or `ACCOUNT_NOT_ACTIVE`);
  it is tried again on every later run, so a payment arriving later is
  collected that day.
- Late charge: when an instalment is collected on a date after due date +
  grace, the contract's late charge is collected from the current account
  into the charity payable. The ledger's code `late_payment_charity` may
  touch only customer and suspense accounts, so **the database refuses a
  late charge credited to income**. The charge is collected after the
  instalment itself (instalments come first); if the account cannot pay it,
  it is tried again on later runs.
- After each run the engine checks the asset (0), the receivable (cost +
  profit - collected) and the deferred profit (profit - released) against
  the schedule.

**Non-performing (P9.4, resolves decision 6).** Once the oldest unpaid
instalment is more than `NonPerformingDays` (90 in v1) overdue, the
contract is non-performing: the profit of instalments falling due from
that day on is not released; it stays in deferred profit and is logged as
a memo (`suspended_minor`). Profit already released stays released (no
reversal). Each run first collects, in order, then decides: when the
arrears are paid the contract is performing again and the same run
releases every suspended instalment under its usual key
(`murabaha:<c>:release:<k>`), dated the cure day.

**Early settlement (P9.4).** `murabaha.settle_on` is the date the customer
asked to settle, and `murabaha.settlement_rebate` the share of the
unearned profit the bank waives (ibra'), a decimal fraction set per
contract because it is at the bank's discretion. On the first run on or
after `settle_on` with nothing overdue (date H):

- unearned U = the profit of every instalment due after H (the instalment
  period H falls in counts as earned); rebate R = round_half_even(U x
  share);
- one posting `murabaha_early_settlement`, key `murabaha:<c>:settlement:<H>`:
  debit current account (receivable outstanding - R), debit deferred
  profit (R), credit receivable (outstanding). Atomic, so the rebate is
  never granted without the payment;
- the deferred profit left, U - R, is released to income
  (`murabaha:<c>:release:settlement`). Income ends at profit - R.

If the current account cannot pay, nothing is posted and the next run
tries again (a new H, so a new key). A settled contract's later runs use H
= the date the receivable reached zero, so they recompute and replay the
same settlement.

| Example (`TestMurabahaEarlySettlement`) | fils |
|---|---|
| instalments 1-2 paid, settlement asked 15 Mar, 50% rebate, money short on 15 Mar | |
| unearned: profit of 3-6 = 11,454 + 8,651 + 5,807 + 2,924 | 28,836 |
| rebate 50% | 14,418 |
| outstanding receivable | 840,000 |
| paid by the customer on 16 Mar | 825,582 |
| released at settlement, 28,836 - 14,418 | 14,418 |
| income, 31,164 + 14,418 = 60,000 - 14,418 | 45,582 |

| Example (`TestMurabahaNonPerforming`, 30 days) | |
|---|---|
| instalment 1 paid; 2 (due 28 Feb) unpaid | 2's profit 14,219 released on 28 Feb (performing) |
| non-performing from 31 Mar (28 Feb + 31 days) | 3 (11,454, due 31 Mar) and 4 (8,651, due 30 Apr) suspended: income stays 31,164, deferred 28,836 |
| 10 May: 2, 3, 4 and three late charges paid (660,000) | cured: 20,105 released the same day, charity 30,000 |
| 5 and 6 paid on time | income 60,000, receivable, deferred, asset 0 |

Worked example (the test closes every business day and runs the engine on the set-up date, each due date and the day after, and the payment dates): cost AED 12,000.00, profit
AED 600.00, 6 instalments from 31 Jan 2027 (31 Jan, 28 Feb, 31 Mar, 30 Apr,
31 May, 30 Jun), late charge AED 100.00. Solved periodic rate about
1.412% a month (16,945 / 1,200,000). Effective-rate schedule, fils:

| k | due | instalment | cost part | profit released |
|---|---|---|---|---|
| 1 | 2027-01-31 | 210,000 | 193,055 | 16,945 |
| 2 | 2027-02-28 | 210,000 | 195,781 | 14,219 |
| 3 | 2027-03-31 | 210,000 | 198,546 | 11,454 |
| 4 | 2027-04-30 | 210,000 | 201,349 | 8,651 |
| 5 | 2027-05-31 | 210,000 | 204,193 | 5,807 |
| 6 | 2027-06-30 | 210,000 | 207,076 | 2,924 |
| | | 1,260,000 | 1,200,000 | 60,000 |

The customer pays the first two on time, has no money on
31 March, pays instalment 3 on 10 April (past the 7 days' grace: one late
charge of 10,000 fils to charity) and the rest on time. At the end the
receivable, the deferred profit and the asset are zero, income holds
exactly 60,000 fils and charity 10,000.

### Ledger migration needed

The Wakala postings use `profit_accrual`, which migration 00001 already
grants to `product` on customer and expense accounts. Murabaha needs five
new codes, added by the additive migration
`migrations/ledger/00002_product_codes.sql`:

```sql
INSERT INTO ledger.txn_codes VALUES
 ('murabaha_purchase',       'Bank buys the Murabaha asset from the supplier',               '{product}', '{posted}', '{customer,settlement}'),
 ('murabaha_sale',           'Bank sells the asset to the customer at cost plus profit',     '{product}', '{posted}', '{customer}'),
 ('murabaha_instalment',     'Murabaha instalment collected from the customer',               '{product}', '{posted}', '{customer}'),
 ('murabaha_profit_release', 'Deferred Murabaha profit recognised at the effective rate',    '{product}', '{posted}', '{customer,income}'),
 ('late_payment_charity',    'Late payment charge, held for charity and never bank income',  '{product}', '{posted}', '{customer,suspense}');
```

P9.3 and P9.4 need two more codes. The true-up uses `profit_accrual`
(the reserves are customer accounts); the closure moves customer money
between customer accounts, and the settlement is not an instalment, so
each gets its own code. Proposed additive migration
`migrations/ledger/00004_product_codes_p9.sql` (00003 is taken by the
ledger API additions); the integration tests apply the same INSERT with
`ON CONFLICT DO NOTHING` until it lands:

```sql
-- +goose Up
-- +goose StatementBegin
DO $$
BEGIN
  IF current_user <> 'mizan_ledger_owner' THEN
    RAISE EXCEPTION 'ledger migrations must run as mizan_ledger_owner, not %', current_user;
  END IF;
END $$;
-- +goose StatementEnd

INSERT INTO ledger.txn_codes VALUES
 ('wakala_closure',            'Wakala early closure: reserves to savings, savings to the current account', '{product}', '{posted}', '{customer}'),
 ('murabaha_early_settlement', 'Murabaha early settlement: outstanding less the rebate (ibra'')',           '{product}', '{posted}', '{customer}');

-- +goose Down
DELETE FROM ledger.txn_codes WHERE code IN ('wakala_closure', 'murabaha_early_settlement');
```

No new account class is needed; see "Decisions for review" for why the
existing classes were used.

## Idempotency, restarts and business dates

- **One key per effect.** Every posting's idempotency key is
  `product:contract:what:when` (the date for an accrual, the month for a
  payout, the instalment number for Murabaha). The ledger stores keys per
  service (`UNIQUE (initiated_service, idempotency_key)`), in the same
  database transaction as the posting. So the ledger's key table *is* the
  engine's run log: "accrued day D for contract A" is true exactly when the
  key exists, atomically with the money. A separate run table would be a
  second record that could disagree with the ledger.
- **Rerun.** Running a date again recomputes the same requests from the
  same closed history; every one replays (`replayed = true`) and nothing new
  is written. The tests rerun every day and assert zero new postings.
- **Crash.** A crash at any point (before a post, after the ledger commits
  but before the response arrives, between contracts) leaves some keys
  posted and some not. The rerun replays the first and posts the rest. The
  test kills a run right after the ledger commits one contract's accrual
  and before the second contract is reached; the rerun posts only the
  second contract's accrual, and every key exists exactly once.
- **Catch-up.** A run reposts the previous and current month (Wakala) or
  all instalments due (Murabaha), so a missed day is filled in by the next
  run. A gap longer than the previous month shows up as a reconcile error.
- **Inputs fixed per key.** Every amount is a function of closed ledger
  history and fixed inputs (published rates, contract terms), never of the
  run date, except where the key names the date (`settlement:<H>`).
  Closure and settlement amounts that follow from balances (the savings
  paid out, the deferred profit left) are posted only while non-zero, so a
  rerun after they posted finds zero and posts nothing.
- **Business date.** The ledger dates every posting with its open business
  day; the caller cannot choose. The run for date D must happen while D is
  the open day (after D-1 closed): only then are all entries before D final.
  The engine checks every *new* posting's effective date equals D and stops
  the run with `ErrBusinessDate` if not. It cannot check before posting:
  the ledger has no RPC that returns the open day (see below).
- The engine has no database: its state is the product code, the book, and
  the ledger.

## Decisions for review

1. **Still no product database.** Idempotency lives in the ledger's keys
   (above). The book stays a JSON file, now also carrying the published
   Wakala rates. Moving contracts to the `products` database (created by
   `deploy/postgres/init/01-databases.sql`, no roles or schema yet) would
   add roles, migrations and a write path (who enters a settlement
   request?) without changing any posting; it belongs with the event
   hooks, when a customer action rather than an operator's file edit
   starts closure or settlement. Not done in P9.3/P9.4.
2. **Existing account classes.** The Murabaha asset, receivable and
   deferred profit and the Wakala reserves are `customer` class (they
   carry the customer id and belong to one contract); the charity payable
   is `suspense`. Cleaner classes (`financing`, `payable`, `reserve`) need
   a new enum value in the schema and in `ledger.proto`/convert, which is
   more than an additive migration.
3. **Opening-balance convention** for Wakala (a deposit earns from the next
   day; a withdrawal stops earning the next day; the closure day earns).
4. **Carry restarts each month**, so each month's profit equals that month
   rounded once.
5. **Resolved (P9.3): rates per month, actual vs expected.** Expected rate
   published in advance per month, pool return declared after; month-end
   true-up through per-contract PER and IRR with 30%/10% of an excess
   (product parameters). Review: the shares, per-contract vs pool-level
   reserves (and forfeiture on closure), and paying the closure month at
   expected with no true-up.
6. **Resolved (P9.4): suspension.** Profit is released on due dates while
   performing; after 90 days overdue newly due profit is suspended in
   deferred profit (memo in the log) and caught up on cure. Released
   profit is not reversed. Review: 90 days, cure on full arrears, and
   whether a memo account (rather than a log line) is wanted for reports.
7. **Late charge**: a fixed amount per instalment paid after the grace
   period, collected after the instalment, to charity. No compounding, no
   charge on a charge, no charge while the instalment stays unpaid (it is
   charged when the late payment arrives). Grace: 7 days (product code).
   Unchanged by suspension or settlement.
8. **Wanted from the ledger:** a `GetBusinessDay` RPC so the engine can
   refuse to run for a date that is not open before it posts anything; and
   a balance-as-of read so the engine does not page through an account's
   whole history every day (Wakala now recomputes from the first entry).
9. **Event hooks** are designed, not built (no event delivery yet). Closure
   and settlement are requested by a date in the book.
10. **Scale.** Each run replays the current period's keys per contract (up
    to about 62 posts per Wakala contract, 2n for Murabaha) and Wakala
    recomputes every month since the first deposit. Fine for the demo; a
    contracts table with a "settled up to" mark (and stored reserve
    balances) would cut it.
11. **Early settlement rebate**: unearned = profit of instalments due after
    the settlement date, whole instalments (the current period counts as
    earned); rebate share per contract, at the bank's discretion. A
    day-count pro-rata of the current period would favour the customer
    slightly; not built.
12. **New ledger codes** `wakala_closure` and `murabaha_early_settlement`
    (migration 00004 above) rather than reusing `profit_accrual` and
    `murabaha_instalment`, which the class rules would technically allow.
