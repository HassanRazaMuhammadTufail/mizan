# AML rules: precision and recall on synthetic data (P5.5)

How often the five AML rules (`internal/aml/rules`) find the patterns they
are meant to find, and how often they raise an alert for something else, with
the default thresholds.

> **These are results on synthetic data from our own generator
> (`cmd/synth`), not a claim about real laundering.** The same project wrote
> the patterns and the rules, and the thresholds were tuned on this
> generator. A recall of 1.000 below means "the rules find the patterns we
> drew", nothing more. No real transaction has been scored.

## How to read the table

- An alert matches a planted instance when a customer and the time windows
  overlap and the rule is the one meant for that pattern. **Recall** is
  instances found over instances planted. **Precision** is instances found
  over alerts raised, so a repeat alert and an alert on anything else both
  lower it.
- Every rule finds every planted instance, once each, on all four seeds.
- **`rapid_in_out` is the weak one: precision 0.500 to 0.800.** Every one of
  its extra alerts is on a customer who is laundering in another planted way:
  a member of a round-amount ring, and once a reactivated dormant account.
  Ring members do pass money on at once to a payee created minutes before, so
  the rule is doing what it says. The table still counts these as false,
  because the ring already has its own alert and an analyst gets several
  alerts for one scheme. Whether a ring member should also raise
  `rapid_in_out` is an open question; the rules were not changed to improve
  the number.
- No alert fell on a legitimate look-alike or on an ordinary customer.

## Why the numbers are this good

The generator draws patterns that sit well past the thresholds, and ordinary
customers who come nowhere near them. From `internal/synth/typologies.go`
and `gen.go`:

| Rule | Threshold | What the generator plants |
|---|---|---|
| structuring | 5 inbound transfers of AED 8,000 to 9,999 in 7 days | 14 to 24 of them, AED 8,800 or more, in 4 to 7 days |
| rapid_in_out | 88% out within 4 hours | 90 to 97% out, 20 minutes to 3 hours later |
| velocity | 30 events in a day | 45 to 90 in half a day |
| round_amount_ring | 3 to 6 accounts, AED 1,000 or more, in 2 days | 4 or 5 accounts, AED 5,000 or more |
| dormant_reactivation | 45 days quiet, 70% out | about 69 days quiet (in a 90-day run), about 90% out |

An ordinary customer's inbound transfers are at most AED 1,500, and a small
business's sales at most AED 2,500. Only the Eid bonus, one per customer,
can land in the structuring band. So precision for structuring says almost
nothing about a bank where many honest customers receive AED 9,000. Data with
patterns near the thresholds, and honest customers above them, would give
lower and more useful numbers; it has not been built.

## Which seeds

- **20261222** was picked for this report, after the thresholds were
  committed (PR #105, 2026-12-21) and before its result was seen. The
  defaults have not changed since, so it cannot have been used for tuning.
- **7, 101 and 202** are stated not to be tuning seeds by PR #105 and by
  `cmd/amleval`'s tests. Which seeds were used for tuning was not recorded,
  so that rests on the author's word.
- A new seed redraws the same patterns from the same ranges. It guards
  against thresholds fitted to one draw, not against patterns the generator
  does not know.

## Reproduce

```bash
go run ./cmd/amleval --report          # the results below: 2,000 customers, 90 days, seeds 7,101,202,20261222

# one seed through files, as a text table
go run ./cmd/synth --seed 7 --customers 2000 --days 90 --out /tmp/aml-synth
go run ./cmd/amleval --data /tmp/aml-synth

# the effect of other thresholds, before a service uses them
go run ./cmd/amleval --report --rules rules.json
```

`cmd/amleval` `TestCommittedReportIsCurrent` generates all four populations at
that size and fails if the results below differ. `TestRunPrintsTable` checks
that the file route and the in-memory route score the same.

## Results

<!-- BEGIN amleval output -->
Rule settings f556879154ed (the defaults). Each population: 2000 customers, 90 days.

### Seed 7

214654 events, 235 labelled instances, 92 alerts.

| Rule | Planted | Found | Recall | Alerts | Precision | Repeat alerts | False: on another planted pattern | False: on a look-alike | False: on ordinary customers |
|---|---|---|---|---|---|---|---|---|---|
| structuring | 20 | 20 | 1.000 | 20 | 1.000 | 0 | 0 | 0 | 0 |
| rapid_in_out | 20 | 20 | 1.000 | 37 | 0.541 | 0 | 17 (round_amount_ring 17) | 0 | 0 |
| velocity | 20 | 20 | 1.000 | 20 | 1.000 | 0 | 0 | 0 | 0 |
| round_amount_ring | 5 | 5 | 1.000 | 5 | 1.000 | 0 | 0 | 0 | 0 |
| dormant_reactivation | 10 | 10 | 1.000 | 10 | 1.000 | 0 | 0 | 0 | 0 |
| overall | 75 | 75 | 1.000 | 92 | 0.815 | 0 | 17 | 0 | 0 |

| Legitimate look-alike | Planted | Flagged | False alerts |
|---|---|---|---|
| hn_business_sales | 40 | 0 | 0 |
| hn_eid_spend | 60 | 0 | 0 |
| hn_payday_new_landlord | 60 | 0 | 0 |

### Seed 101

215140 events, 235 labelled instances, 88 alerts.

| Rule | Planted | Found | Recall | Alerts | Precision | Repeat alerts | False: on another planted pattern | False: on a look-alike | False: on ordinary customers |
|---|---|---|---|---|---|---|---|---|---|
| structuring | 20 | 20 | 1.000 | 20 | 1.000 | 0 | 0 | 0 | 0 |
| rapid_in_out | 20 | 20 | 1.000 | 33 | 0.606 | 0 | 13 (round_amount_ring 13) | 0 | 0 |
| velocity | 20 | 20 | 1.000 | 20 | 1.000 | 0 | 0 | 0 | 0 |
| round_amount_ring | 5 | 5 | 1.000 | 5 | 1.000 | 0 | 0 | 0 | 0 |
| dormant_reactivation | 10 | 10 | 1.000 | 10 | 1.000 | 0 | 0 | 0 | 0 |
| overall | 75 | 75 | 1.000 | 88 | 0.852 | 0 | 13 | 0 | 0 |

| Legitimate look-alike | Planted | Flagged | False alerts |
|---|---|---|---|
| hn_business_sales | 40 | 0 | 0 |
| hn_eid_spend | 60 | 0 | 0 |
| hn_payday_new_landlord | 60 | 0 | 0 |

### Seed 202

216936 events, 235 labelled instances, 95 alerts.

| Rule | Planted | Found | Recall | Alerts | Precision | Repeat alerts | False: on another planted pattern | False: on a look-alike | False: on ordinary customers |
|---|---|---|---|---|---|---|---|---|---|
| structuring | 20 | 20 | 1.000 | 20 | 1.000 | 0 | 0 | 0 | 0 |
| rapid_in_out | 20 | 20 | 1.000 | 40 | 0.500 | 0 | 20 (dormant_reactivation 1, round_amount_ring 19) | 0 | 0 |
| velocity | 20 | 20 | 1.000 | 20 | 1.000 | 0 | 0 | 0 | 0 |
| round_amount_ring | 5 | 5 | 1.000 | 5 | 1.000 | 0 | 0 | 0 | 0 |
| dormant_reactivation | 10 | 10 | 1.000 | 10 | 1.000 | 0 | 0 | 0 | 0 |
| overall | 75 | 75 | 1.000 | 95 | 0.789 | 0 | 20 | 0 | 0 |

| Legitimate look-alike | Planted | Flagged | False alerts |
|---|---|---|---|
| hn_business_sales | 40 | 0 | 0 |
| hn_eid_spend | 60 | 0 | 0 |
| hn_payday_new_landlord | 60 | 0 | 0 |

### Seed 20261222

217290 events, 235 labelled instances, 80 alerts.

| Rule | Planted | Found | Recall | Alerts | Precision | Repeat alerts | False: on another planted pattern | False: on a look-alike | False: on ordinary customers |
|---|---|---|---|---|---|---|---|---|---|
| structuring | 20 | 20 | 1.000 | 20 | 1.000 | 0 | 0 | 0 | 0 |
| rapid_in_out | 20 | 20 | 1.000 | 25 | 0.800 | 0 | 5 (round_amount_ring 5) | 0 | 0 |
| velocity | 20 | 20 | 1.000 | 20 | 1.000 | 0 | 0 | 0 | 0 |
| round_amount_ring | 5 | 5 | 1.000 | 5 | 1.000 | 0 | 0 | 0 | 0 |
| dormant_reactivation | 10 | 10 | 1.000 | 10 | 1.000 | 0 | 0 | 0 | 0 |
| overall | 75 | 75 | 1.000 | 80 | 0.938 | 0 | 5 | 0 | 0 |

| Legitimate look-alike | Planted | Flagged | False alerts |
|---|---|---|---|
| hn_business_sales | 40 | 0 | 0 |
| hn_eid_spend | 60 | 0 | 0 |
| hn_payday_new_landlord | 60 | 0 | 0 |
<!-- END amleval output -->
