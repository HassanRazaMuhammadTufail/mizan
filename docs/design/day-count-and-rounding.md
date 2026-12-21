# Day count and rounding

Status: proposed (P9.1). Code: `internal/money`.

## Rules

1. **Day count: Actual/365 Fixed.** Days are actual calendar days; the year
   is always 365, including leap years (a leap year accrues 366/365 of the
   annual rate). Actual/360 exists (`money.Actual360`) but is not the
   default. 365 is the convention for AED retail deposits and financing, it
   is what a customer can check on a calendar, and Actual/360 would pay or
   charge about 1.4% more than the quoted rate, which needs disclosure.
2. **Periods are `[start, end)`.** Start inclusive, end exclusive. Adjacent
   periods `[a,b)` and `[b,c)` sum exactly to `[a,c)`; no day is counted
   twice or dropped. Only the calendar date counts (the Asia/Dubai date is
   supplied by the caller; time of day is ignored).
3. **Money is `int64` minor units plus an ISO 4217 code.** Exponents: AED 2
   (fils), USD 2, KWD/BHD/OMR/JOD 3, JPY 0. Add, Sub, Neg and Mul are
   overflow-checked and return `ErrOverflow`; they never wrap. No floats.
   Parsing amounts rejects more fractional digits than the currency has
   (no silent rounding of input).
4. **Accrual precision: exact rationals (`math/big.Rat`).** The rate is an
   exact decimal string ("0.0325", up to 12 places, at most 100%). Accrual =
   principal x rate x days / basis, held exactly in minor units. Chosen over
   a fixed 10^-9 scale because there is no truncation error to argue about:
   daily accruals sum exactly to the period accrual, so the no-drift
   property is exact, not approximate. The cost is speed, which does not
   matter at daily batch volumes.
5. **Posting rounding: half-even (banker's).** Ties go to the even fil, so
   rounding bias does not accumulate in one direction. Half-up, down and up
   are available (`RoundingMode`) and tested.
6. **No drift.** `AccrualLedger` rounds the cumulative exact accrual once
   and posts `round(cumulative) - already posted`. The sub-fil remainder is
   carried forward, so the sum of daily postings equals the period total
   rounded once (the "to the fils" guarantee), also when the balance changes
   day to day. Worked example: AED 10,000.00 at 3.25% for 31 days
   Actual/365 = 1,000,000 fils x 0.0325 x 31/365 = 2760.27 fils
   = AED 27.6027 -> AED 27.60 in total however it is split into days.
7. **Allocation: largest remainder.** `Allocate` and `AllocateWeighted`
   split a total so the parts sum exactly, differ by at most one unit, never
   take the opposite sign of the total, and give zero-weight parts zero.
   Ties go to the lower index.
8. **Murabaha schedules.** Both builders produce the same instalment totals:
   (cost + profit) / n rounded half-even, rounding difference on the last
   instalment.
   - `FlatSchedule`: profit also split equally, difference on the last
     (straight-line).
   - `EffectiveRateSchedule`: solves the periodic rate that discounts the
     instalments to the cost (256-bit bisection, deterministic), releases
     each period's profit as opening cost balance x rate (half-even), and
     the last instalment takes the remainder. **This is the method used for
     profit recognition** (deferred profit released at the effective rate).
     The flat split is for customer-facing display if required.
   - Due dates are monthly, keep the day of month and clamp to month end.
9. **Wording.** Wakala: "expected profit rate", never interest. Murabaha:
   "profit" (cost plus an agreed profit fixed at contract). The arithmetic
   is the same; labels in code, APIs and statements follow the
   Islamic-finance terms. The package's `Rate` is documented accordingly.

## Decisions for review

- Half-even versus half-up for posting (half-even chosen; a one-line change
  if Shariah or finance prefer half-up on customer statements).
- Actual/365 Fixed as the only default; confirm no product needs Actual/360.
- Exact rationals instead of a 10^-9 fixed scale.
- Effective-rate recognition uses equal monthly periods, not actual days
  between due dates; a day-count variant is a later refinement.
- Late charge handling (to charity) is out of scope here.
- Rate cap of 100% and 12 decimals; the currency table is a small static set.
