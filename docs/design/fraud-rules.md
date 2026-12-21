# Fraud rules (P3.8)

`internal/fraud` decides, before a payment moves money, whether it goes ahead:
**allow**, **step-up** (extra authentication for this payment), **review**
(hold for a fraud analyst) or **block**. It answers the plan's "24h cap on new
payees, velocity rule, mocked step-up" and adds the other usual pre-payment
signals.

## Fraud is not AML

`internal/aml/rules` (P5.2) and this package look alike on purpose: both are
deterministic, config-driven rules with validated thresholds, reason codes and
evidence without personal data. They differ in when they run:

| | AML rules | Fraud rules |
| --- | --- | --- |
| When | after the event, over a stream | inside the payment request, before the hold |
| Output | alerts for analysts, merged per pattern | one decision per payment |
| State | the engine keeps windows per customer | none; history is read per decision |
| Missing input | the event is dropped or counted invalid | an error, never an Allow |
| Budget | throughput (events/s) | latency (p99 well under 5 ms in process) |

A fraud decision protects the customer now; an AML alert reports to the FIU
later. A payment can pass fraud and still raise an AML alert (structuring
under the reporting threshold is not fraud).

## Interface

```go
type Decider interface {
    Decide(ctx context.Context, p fraud.PaymentContext) (fraud.Decision, error)
}
eng, err := fraud.New(fraud.DefaultConfig(), history) // validates the config
```

`PaymentContext` holds the payment (kind, channel, amount, `At`), the customer
(onboarding time, KYC tier, single-payment limit in force, available balance),
the payee (id, `created_at`, `available_at`, first use) and optional session
signals (device first seen, country and previous session's country and time).
Optional parts are pointers or zero values; a rule whose input is missing does
not fire. `History` gives the customer's activity in a window and the last
activity before a time; `MemoryHistory` implements it for tests.

Rules never read the clock: time is `At`, the payment's `created_at`. The same
context, history and config give the same decision, byte for byte (tested 50
times and with history inserted in reverse).

## Rules

Amounts are AED. Windows are half-open: an event counts when
`0 <= At - t < window`, so an event exactly one window old does not count.

| Rule | Code | Fires when | Outcome | Default |
| --- | --- | --- | --- | --- |
| `new_payee_cap` | `FRAUD_NEW_PAYEE_CAP` | the payee is younger than Age, and this payment plus every earlier outbound payment to any payee younger than Age exceeds Cap | block | Age 24h, Cap 10,000 |
| `new_payee_amount` | `FRAUD_NEW_PAYEE_AMOUNT` | first payment to a payee younger than Age, amount >= MinAmount | step-up | 7d, 3,000 |
| `cooling_off_first_use` | `FRAUD_COOLING_OFF_FIRST_USE` | first payment to a payee, within Within of its cooling-off ending, amount >= MinAmount | step-up | 15m, 1,000 |
| `velocity` | `FRAUD_VELOCITY` | outbound payments in Window (this one included) >= StepUpCount and their total >= StepUpTotal | step-up | 1h, 5, 3,000 |
| `velocity` | `FRAUD_VELOCITY_HIGH` | outbound payments in Window >= ReviewCount, any total | review | 8 |
| `near_limit_repeat` | `FRAUD_NEAR_LIMIT_REPEAT` | this payment and Count-1 others in Window are each >= Percent% of the single limit | review | 90%, 3, 24h |
| `new_device` | `FRAUD_NEW_DEVICE` | device first seen less than Age ago, amount >= MinAmount | step-up | 24h, 1,000 |
| `geo_jump` | `FRAUD_GEO_JUMP` | country differs from the previous session's, which was less than Within ago, amount >= MinAmount | review | 2h, 500 |
| `dormant_drain` | `FRAUD_DORMANT_DRAIN` | no activity for Quiet before the last Window, the customer is old enough to have been quiet that long, and this payment is >= Percent% of the balance and >= MinAmount | review | 90d, 7d, 70%, 2,000 |

The cap blocks rather than reviews: the customer can pay the rest once the
payee is a day old, and the cap is what bounds the loss of a scam or takeover
while someone notices. The payee's `created_at` is the database's and a
deleted and re-added payee is a new row, so the window cannot be reset
(payments.md, P3.8). Each rule's rationale is on its config type in
`config.go`.

## Precedence

`Block > Review > StepUp > Allow`, applied in this order:

1. each rule that fires gives a reason with the outcome it asks for;
2. `EscalateStepUps` (default 2) or more step-up reasons on one payment raise
   the decision to review (`Escalated`); a new payee paid from a new device is
   not something a second factor alone should clear;
3. a passed step-up (`StepUpPassed`) satisfies the step-up reasons (they stay
   listed, `Satisfied`); it never clears review or block, including an
   escalated review;
4. the decision is the highest remaining outcome.

Reasons are listed in rule order (the table above), so the decision is
stable. `ConfigVersion` fingerprints the thresholds used.

## Errors fail closed

`Decide` returns an error, never an Allow, when the context is invalid
(`ErrInvalidContext`: no customer, no time, non-positive amount, an outbound
payment without its payee), history fails, the context is cancelled, or
history holds more than `MaxHistory` activities in the look-back
(`ErrHistoryTooLarge`, never a silent truncation that could hide a burst).

## Personal data

Decisions carry rule ids, codes and numbers only. The countries are compared,
never written (`country_changed=true`); customer, payee, payment and device ids
are never copied. A test marshals a decision that fires six rules and checks
none of them appears. The package does not log.

## Configuration

`DefaultConfig()` plus `Validate()` (also run by `New`): positive amounts and
windows, `review_count > step_up_count >= 2`, `0 < percent <= 100`,
`quiet > window` for dormancy, escalation 0 (off) or at least 2, and
`max_history` large enough for the velocity and near-limit counts. Each rule
has `Enabled`. `cmd/payments` builds `DefaultConfig()` with
`FRAUD_NEW_PAYEE_CAP` and refuses to start on an invalid config (see
payments.md, "Fraud rules (P3.8)").

## Step-up (mocked)

`StepUpVerifier` issues a challenge for a payment and verifies the answer.
`MockStepUp` binds the challenge to the customer and payment with an HMAC under
a per-process key and accepts only a fixed code (constant-time comparisons). A
real verifier (an OTP or a signed in-app confirmation) replaces it; the mock
must never be wired in production.

## Latency

`BenchmarkDecide` (GOMAXPROCS=2, linux/arm64 in Docker, golang 1.27.5) runs a
payment that fires six rules against a customer with 200 activities in the
last 24h, well above an ordinary day, with an in-memory history:

```
BenchmarkDecide-2  136456  10162 ns/op  5000 p50-ns  59125 p99-ns  17906 B/op  43 allocs/op
```

p50 5 us, p99 59 us in process: about 1% of the 5 ms budget. The history
query is outside this number. It is two indexed reads on
`(customer_id, created_at)` and is payments' to measure; `TestLatencyBudget`
fails if p99 over 2,000 decisions passes 5 ms with the race detector on.

## Synthetic evaluation

`TestSyntheticScenarios` generates 2,000 customers over 60 days per seed, 3%
of them with one planted scenario: an authorised push payment scam (the victim
pays a new payee just after its cooling-off), an account takeover (new device,
often a country jump, new payee), a mule fan-out burst, probing just under the
single limit, and a dormant account emptied. About 30% of each typology is a
**careful** variant built to pass the default thresholds (small amounts spread
over days, waiting a day, 80-89% of the limit, 4 payments over 2 hours, 40-65%
of the balance). Ordinary customers include the awkward legitimate cases: rent
to a new landlord, eager customers paying the moment cooling-off ends, bill-day
bursts, VPN country flips, new phones, travel, businesses paying near their
limit, and dormant customers who come back and move most of their money out.

Two sets: a tuning seed (101) and held-out seeds (202, 303). Payment-level
counts; "intervene" is step-up or worse, "hold" is review or block.

**Held-out, as committed** (259,456 payments, 257 fraudulent):

| | precision | recall | false-positive rate |
| --- | --- | --- | --- |
| intervene (>= step-up) | 0.035 | 0.432 | 1.18% of legitimate payments |
| hold (>= review) | 0.082 | 0.292 | 0.32% |

Scenarios caught (any of their payments held / stepped up): APP scam 19/37 and
24/37, takeover 13/22 and 16/22, dormant drain 9/11 and 9/11, limit probe 5/10
and 5/10, mule burst 5/17 and 7/17.

How to read it honestly:

- **One threshold was changed after a run.** The first run had no velocity
  total; on the tuning seed the velocity rule fired on 69% of legitimate step-ups,
  almost all of them bill-day bursts of small payments.
  `StepUpTotal` (3,000) was added. That run printed the held-out numbers too,
  so the held-out set was seen once before the change: intervene precision
  0.012, recall 0.432, false-positive rate 3.65%; hold unchanged. The change cut
  legitimate step-ups by two thirds on both sets with no lost detection. Nothing
  else was changed after seeing results.
- **The numbers are an upper bound.** The generator and the rules have the
  same author; real fraud adapts and real customers are stranger.
- **Payment-level recall is held down by construction.** The first four
  payments of a mule burst are allowed (the fifth is the first that is a
  burst), and the careful variants were built to evade. Scenario-level catch
  rates are the more useful view.
- **Precision is low because fraud is rare** (0.1% of payments here). Most
  false holds come from legitimate near-limit business payments and VPN
  country flips; most false step-ups from first payments to new payees over
  3,000, which is the intended friction.
- **Step-up does not stop a scam.** In an APP scam the victim is the one who
  passes step-up; only the cap, review and the escalation stop it. Step-up
  stops a takeover, where the fraudster lacks the second factor.

The floors asserted by the test (intervene recall >= 0.35, hold recall >= 0.2,
hold precision >= 0.05, false-positive rates <= 2% and <= 0.5%) sit below
today's numbers; they catch a rule that stops working, they are not targets.

## Wiring into payments (made in #32)

Built as planned below; payments.md, "Fraud rules (P3.8)", is the
reference for what was built. Where it differs from this plan:

- **Step-up binding.** The challenge is bound to the refused payment, the
  API client and idempotency key it was sent with, its amount, currency,
  debtor and creditor or payee; the answer is accepted within 10 minutes,
  from the same API client, and once (a unique column on the decision). An
  answer that does not fit is its own refusal, `FRAUD_STEP_UP_INVALID`.
- **Errors.** As planned, a history failure answers `UNAVAILABLE` and leaves
  the payment for a retry; `ErrInvalidContext` and `ErrHistoryTooLarge`,
  which a retry cannot cure, reject the payment `fraud_check_failed`
  (`INTERNAL FRAUD_CHECK_FAILED`).
- **Decided once.** The first recorded decision is the payment's decision;
  a retry or recovery reads it back instead of deciding again, and the
  database approves no payment without an `allow` (migration 00005).
- **Context.** `CustomerSince` is the debtor ledger account's opening time;
  `KYCTier` is not set (no rule reads it); received internal transfers are
  not counted as activity (the row names no creditor customer).
- **Audit** is a `payments.fraud_decisions` row (not `payment_events`).

The plan as written before the wiring:

1. **Where.** In the decision step of both `CreateInternalTransfer` and the
   outbound saga, after KYC, status, account, payee-screening, cooling-off and
   limit checks pass and before the `payment_approvals` insert (so before any
   ledger hold or post). A retry or recovery that re-runs the decision step
   re-runs fraud with the same `At` (the payment's `created_at`), so it gets the
   same answer unless history changed.
2. **Context.** `PaymentID`, `CustomerID`, kind, channel (`app` for the api
   gateway, `api` for staff tools), `At = payments.created_at`, amount,
   currency; `CustomerSince`, `KYCTier` and the single limit from the
   `GetKycStatus`/`GetCustomerLimits` answers already fetched; `BalanceMinor`
   from the ledger `GetAccount` already fetched; for outbound the payee row
   (`id`, `created_at`, `created_at + PAYEE_COOLING_OFF`, `FirstUse` = no
   earlier payment to it other than `rejected`/`voided`). `Session` stays nil
   until the api gateway forwards device and location (request metadata, not
   stored).
3. **History** over payments' own tables, both reads on the existing
   `(customer_id, created_at)` index:
   - `Since(customer, since, before)`: the customer's payments with
     `since <= created_at < before`, not `rejected` or `voided`, excluding the
     payment being decided; outbound payments and internal debits as
     `Outbound`, with the payee id and the payee's `created_at` joined from
     `payments.payees`; inbound payments and internal credits as money in.
     `LIMIT max_history + 1` so `ErrHistoryTooLarge` is seen, not hidden.
   - `LastBefore(customer, t)`: `max(created_at)` of the same set before `t`
     (internal transfers and payments are all of a customer's money movement
     outside cards; card authorisations join when cards land).
4. **Outcomes**, as new `ErrorReason` values (additive) and reject reasons,
   following the cooling-off pattern (record and reject before any hold):
   - allow: continue;
   - step-up: reject `fraud_step_up_required`, `FAILED_PRECONDITION
     FRAUD_STEP_UP_REQUIRED`, metadata `payment_id` and `challenge_id`
     (from `StepUpVerifier.Challenge`). The client retries with a new
     idempotency key and `step_up {payment_id, challenge_id, response}`;
     payments verifies it, then decides with `StepUpPassed = true`;
   - review: reject `fraud_review`, `FAILED_PRECONDITION FRAUD_REVIEW`, and
     record the case for analysts (see decision 2 below);
   - block: reject `fraud_blocked`, `FAILED_PRECONDITION FRAUD_BLOCKED`,
     metadata `payment_id` only (do not tell the customer which rule);
   - error: a transient dependency failure, answered `UNAVAILABLE` with the
     payment left `created` and the key `in_progress`, so a retry or recovery
     re-runs the decision step. Never allow on error.
5. **Audit.** Store `outcome`, the reason codes, `escalated` and
   `config_version` with the payment (a `payment_events` row or columns on the
   approval: a payments migration). Codes are low-cardinality and safe as a
   metric label; `Detail` goes to the audit row, never to a metric label.
6. **Config.** `cmd/payments` builds `fraud.DefaultConfig()`, overrides from
   environment if wanted, and `fraud.New` refuses an invalid one at start.
   `MockStepUp` only when an explicit local flag is set.

## Decisions for review

1. **Cap blocks** (not review) at 10,000 AED per customer per 24h across all
   new payees, with no per-tier cap. A per-tier cap is a one-field change.
2. **Review is a rejection today.** A real hold-for-review needs a payment
   state (`under_review`, released or rejected by an analyst) and an analyst
   RPC; that is a payments migration and later work. Until then review rejects
   and records, which is safe but makes the customer retry after clearance.
3. **Escalation at two step-ups** and step-up does not clear an escalated
   review. This is what keeps a new device paying a new payee from passing on a
   second factor alone; it also holds some legitimate customers.
4. **Fail closed** on any error, including a history over `MaxHistory`.
5. **Velocity step-up needs a 3,000 AED total** (changed after the tuning run,
   see above). Eight payments in an hour are reviewed whatever the total.
6. **Session signals are optional.** Until the gateway forwards them,
   `new_device` and `geo_jump` do not fire, and the takeover numbers above are
   too high for the deployment.
