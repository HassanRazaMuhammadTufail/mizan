# Phase gate documents

One document per phase gate for phases 2 to 8. Each says what the phase's demo
is, which gate criteria are met, what is not, how to reproduce the evidence,
and what is simulated. The rule behind them: nothing may claim more than the
code does. Every claim points at merged code, or says it is an open pull
request.

Phase 1's gate is task P1.13 (issue #15, open PR #115). Phase 9's gate is
task P9.5 (issue #68). Neither is covered here.

| Phase | Document | Gate verdict | What stands in the way |
|---|---|---|---|
| 2. Customers | [phase-2.md](phase-2.md) | NOT PASSED | README status in review (#115); issue #24 open |
| 3. Payments and rail | [phase-3.md](phase-3.md) | NOT PASSED | XSD check runs locally only, not in CI (#92); step-up's second factor is a mock; no model-based saga test; no scenario for the daily-limit race or KYC expiring mid-payment; README (#115) |
| 4. Outbox and Kafka | [phase-4.md](phase-4.md) | NOT PASSED | Publishers are wired but compose turns none on (smoke publishes `payment.settled` itself); no `obs` profile or trace viewer, staff API and recon untraced (#40); README (#115) |
| 5. AML and the AI agent | [phase-5.md](phase-5.md) | NOT PASSED | Live model called once, on 10 alerts (#190): no accuracy figure; triage worker not in compose; the plan's demo never run as one; no rule precision/recall table; thresholds not per environment; goAML export not checked against the FIU's XSD; README (#115) |
| 6. Console and Kong | [phase-6.md](phase-6.md) | NOT PASSED | Customers and payments trust Kong's identity headers instead of verifying the token; `make edge-check` and `make console-e2e` not in CI; README (#115) |
| 7. Cards | [phase-7.md](phase-7.md) | NOT PASSED | Card events written but not published in compose, and nothing consumes `cards.events.v1`; README (#115) |
| 8. End of day | [phase-8.md](phase-8.md) | NOT PASSED | eod close and product built but off in compose; payments in flight across midnight not built; harness seals use an in-memory signer; README (#115) |

## Status words

- **MET on develop:** the code and its test are merged, and were found on the
  `develop` commit named below. The PR number is given.
- **MET in PR #n (open):** it exists and its author reports it passing, but it
  is not merged. Treat it as unverified until it merges.
- **PARTIAL:** part of it is built; the row says which part.
- **NOT BUILT:** it does not exist, or the harness reports NOT BUILT. A NOT
  BUILT harness scenario is never counted as a pass.

## How these were checked

Each document has a "Last verified" line with the `develop` commit it was
read against: `4f8592f` on 2026-12-21. Every row marked MET on develop was
checked in the code on that commit (files, test names, subtest names); a merged
pull request's title was not taken as evidence by itself. `make prove` was run
on that commit; its output is below. `make up && make smoke` was run on the
same tree (PR #189's branch before it merged) and printed `smoke run: OK` and
`smoke verify: OK`. The Go test suites, `make edge-check`, `make console-e2e`
and `make demo-full` were not re-run for these documents; CI runs the Go tests
and the console's browser tests against a mock backend on every pull request.

Every pull request these documents cite is merged, except #115 (the README
status for phase 1, in review).

## `make prove` on develop at 4f8592f

Run in a clean worktree at `4f8592f` with `make prove` (seed 20261220, the CI
default). Exit status 0. The per-check breakdowns and the two negative-control
runs' failure examples are cut here; the full report is
`bin/prove-report.json`.

```
Mizan proof harness v1 — embedded, seed 20261220, 1m36.182s
commit: 4f8592fcdb22103eb4a8828fff892684cfe5a677
machine: linux/arm64, 12 CPUs, go1.27.5 (laptop/CI runner, not production)

== run "main" fault=none: PASS (load 3.314s, total 7.008s, 8 workers, 10 accounts)
  I1 PASS  checked=3081 failed=0
  I2 PASS  checked=31 failed=0
  I3 PASS  checked=6392 failed=0
  I4 PASS  checked=304 failed=0
  I5 PASS  checked=1739 failed=0
  I6 PASS  checked=227 failed=0
  ledger self-check verify_ledger() as auditor: 0 problems (second opinion, not the harness's verdict)

negative controls:
  double-count-replays   must fail I2     failed I2,I6        caught
  skip-idempotency       must fail I3     failed I2,I3,I4,I5,I6 caught

== gate scenarios (phases 2 to 8): PASS
  PASS      phase 2 p2-onboarding            checks 21/21  invariants I1,I2,I3,I4,I5,I6  control caught  (51ms)
       control: the onboarded check over a customer whose ID check was rejected
  PASS      phase 2 p2-screening             checks 31/31  invariants I1,I2,I5,I6  control caught  (79ms)
       control: the clear-outcome check over the potential-match customer
  PASS      phase 2 p2-maker-checker         checks 17/17  invariants I1,I2,I5,I6  control caught  (38ms)
       control: the self-approval check over the second person's approval
  PASS      phase 2 p2-customer-isolation    checks 17/17  invariants I1,I2,I5,I6  control caught  (29ms)
       control: a resolver that trusts the actor string as a customer id
  PASS      phase 3 p3-3-transfer-retries    checks 23/23  invariants I1,I2,I3,I4,I5,I6  control caught  (135ms)
       control: the one-posting check over 4 concurrent copies sent each with a fresh key
  PASS      phase 3 p3-7-rail-timeout        checks 19/19  invariants I1,I2,I3,I4,I5,I6  control caught  (3.732s)
       control: the settled-once check after the same payment was resent under a fresh key
  PASS      phase 3 p3-8-rail-duplicate      checks 16/16  invariants I1,I2,I3,I5,I6  no negative control  (785ms)
  PASS      phase 3 p3-6-crash-after-hold    checks 17/17  invariants I1,I2,I3,I5,I6  control caught  (2.761s)
       control: the one-hold check after the same crash, retried under a fresh key
  PASS      phase 4 p4-6-publisher-kill      checks 19/19  invariants I1,I2,I5,I6,I8  control caught  (8.173s)
       control: a consumer without dedupe applies every record of the same topic; the applied-exactly-once check must fail
  PASS      phase 5 p5-aml-typologies        checks 23/23  invariants I1,I2,I5,I6,I8  control caught  (4.582s)
       control: the typology check over the same stream with the structuring rule disabled, and with the rapid in-out outflow event lost (the shipped rules run directly over the feed's movements); it must fail
  PASS      phase 5 p5-str-four-eyes         checks 23/23  invariants I1,I2,I5,I6  control caught  (84ms)
       control: the four-eyes check over a build that lets the drafter approve (the drafter's approval accepted and stored as approver); it must fail
  PASS      phase 6 p6-staff-roles           checks 33/33  invariants I1,I2,I5,I6  control caught  (416ms)
       control: the role-table check over a staff API whose policy lets analysts approve customer changes; it must fail
  PASS      phase 7 p7-5-card-journey        checks 35/35  invariants I1,I2,I3,I5,I6  control caught  (300ms)
       control: a stub issuer answers the duplicate 0100 with a fresh authorisation code; the duplicate-0100 check must fail
  PASS      phase 7 p7-5-no-pan              checks 16/16  invariants I1,I2,I5,I6  control caught  (347ms)
       control: a card number planted in a table (panplant.notes) and in a log line; both scans must find it
  PASS      phase 8 p8-4-eod-crash-rerun     checks 26/26  invariants I1,I2,I5,I6  control caught  (25.061s)
       control: a rerun that ignores the run log and the ledger's status closes whatever day is open (2026-12-01) and posts the accrual again under a fresh key; the once-per-date check must fail

VERDICT: PASS
```

The two negative-control runs fail on purpose (`double-count-replays` fails
I2 and I6; `skip-idempotency` fails I2 to I6), and the verdict requires that.
p3-8 is the only gate scenario without its own negative control.
`p5-str-four-eyes`'s control is a constructed observation, because the
database refuses the drafter's own approval.

## What is simulated, across all phases

- The payment rail and the card network are Mizan's own simulators. No real
  scheme, bank or regulator is connected.
- The ID check, the sanctions and PEP lists, and all customer data are
  synthetic.
- Keys: OpenBao in dev mode, or an in-memory stand-in in the harness. There is
  no HSM.
- The AI agent's provider is DeepSeek behind an interface. One capped live
  evaluation (10 calls, synthetic alerts) has been run (#190); the triage
  worker is not in compose.
- The harness's gate scenarios start the services in process with their
  public constructors, each on its own database, over mutual TLS. They are not
  the compose containers ([proof-harness.md](../design/proof-harness.md)).
- Everything runs on one machine. None of it is a performance, availability or
  compliance claim.
