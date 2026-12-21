# Phase gate documents

One document per phase gate for phases 2 to 8. Each says what the phase's demo
is, which gate criteria are met, what is not, how to reproduce the evidence,
and what is simulated. The rule behind them: nothing may claim more than the
code does. Every claim points at merged code or an open pull request, and says
which.

Phase 1's gate is task P1.13 (issue #15, open PR #115). Phase 9's gate is
task P9.5 (issue #68). Neither is covered here.

| Phase | Document | Gate verdict | What stands in the way |
|---|---|---|---|
| 2. Customers | [phase-2.md](phase-2.md) | NOT PASSED | Build work and scenarios are on `develop`; README in review (#115); customer events (#167); issues #23 and #24 still open |
| 3. Payments and rail | [phase-3.md](phase-3.md) | NOT PASSED | Reconciliation not run daily (#153, #141; recon reads payments over gRPC in #177); XSDs not in CI, validated locally only, camt.053 fix in #180 (#92); step-up is a mock; no model-based saga test |
| 4. Outbox and Kafka | [phase-4.md](phase-4.md) | NOT PASSED | No service publishes on `develop` (#161, #167, payments #182; issue #38); tracing not wired into services (#170, #172, #176, #179) |
| 5. AML and the AI agent | [phase-5.md](phase-5.md) | NOT PASSED | Agent (#156) and its evaluation (#163); console screens (#151); no live model measured; payment events (#182); harness scenarios (#181) |
| 6. Console and Kong | [phase-6.md](phase-6.md) | NOT PASSED | Console (#148, #151), staff wiring (#174, #136), no browser test (#53); `make edge-check` not in CI; staff API harness scenario (#181) |
| 7. Cards | [phase-7.md](phase-7.md) | NOT PASSED | Scenarios and PCI note are on `develop`; cards service not in compose (#183); card events (#161); issue #59 open |
| 8. End of day | [phase-8.md](phase-8.md) | NOT PASSED | `cmd/eod` close and product (#158), reconciliation (#153), breaks to suspense (#146) |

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
read against: `46225da` on 2026-12-21. Every row marked MET on develop was
checked in the code on that commit (files, test names, subtest names); a merged
pull request's title was not taken as evidence by itself. `make prove` was run
on that commit; its output is below. The Go test suites and `make edge-check`
were not re-run for these documents; CI runs the Go tests on every pull
request. `make up && make smoke` was run on the same commit and printed
`smoke: OK`. Results from open pull requests are as their descriptions report
them.

Since `46225da`, `develop` has moved on: PRs #146, #153, #158 and #161 have
merged (`develop` at `f3bfcbc`). These documents have not been re-checked
against that commit, so they still describe those four as open pull requests.

Open pull requests these documents rely on, none merged (all as their
descriptions report them, none re-run here):

- #181: harness scenarios `p5-aml-typologies`, `p5-str-four-eyes` and
  `p6-staff-roles` (phases 5 and 6).
- #182: payments writes `payment.settled` to an outbox and publishes it to
  `payments.events.v1` (phase 4, P4.3). Stacked on #179 (payments tracing).
- #183: `make up` starts every service in compose and `make smoke` drives all
  of them. It contains #174 through a merge of `develop`.
- #180: the ISO 20022 golden files against the official XSDs, run locally;
  camt.053 fixed (phase 3, #92).
- #177: recon and eod's reconcile step read payments over gRPC instead of
  payments' database (phase 3, #141 item 3).

## `make prove` on develop at 46225da

Run in a clean worktree at `46225da` with `make prove` (seed 20261220, the CI
default). Exit status 0. The per-run fault counts, the per-invariant
breakdowns and the two negative-control runs' failure examples are cut here;
the full report is `bin/prove-report.json`.

```
Mizan proof harness v1 — embedded, seed 20261220, 1m29.46s
commit: 46225daaf37c38ba4b5e448cf5be4d528e007ed4
machine: linux/arm64, 12 CPUs, go1.27.5 (laptop/CI runner, not production)

== run "main" fault=none: PASS (load 2.776s, total 6.856s, 8 workers, 10 accounts)
  I1 PASS  checked=3150 failed=0
  I2 PASS  checked=31 failed=0
  I3 PASS  checked=6518 failed=0
  I4 PASS  checked=287 failed=0
  I5 PASS  checked=1782 failed=0
  I6 PASS  checked=194 failed=0
  ledger self-check verify_ledger() as auditor: 0 problems (second opinion, not the harness's verdict)

negative controls:
  double-count-replays   must fail I2     failed I2,I6        caught
  skip-idempotency       must fail I3     failed I2,I3,I4,I5,I6 caught

== phase 2 and 3 gate scenarios: PASS
transport: customers and payments in process over gRPC, mutual TLS with CustomersPolicy and PaymentsPolicy and certificate identity; the ledger as in the main run; the rail simulator over mutual TLS (HTTP)
  PASS      phase 2 p2-onboarding            checks 21/21  invariants I1,I2,I3,I4,I5,I6  control caught  (48ms)
       control: the onboarded check over a customer whose ID check was rejected
  PASS      phase 2 p2-screening             checks 31/31  invariants I1,I2,I5,I6  control caught  (69ms)
       control: the clear-outcome check over the potential-match customer
  PASS      phase 2 p2-maker-checker         checks 17/17  invariants I1,I2,I5,I6  control caught  (31ms)
       control: the self-approval check over the second person's approval
  PASS      phase 2 p2-customer-isolation    checks 17/17  invariants I1,I2,I5,I6  control caught  (27ms)
       control: a resolver that trusts the actor string as a customer id
  PASS      phase 3 p3-3-transfer-retries    checks 23/23  invariants I1,I2,I3,I4,I5,I6  control caught  (125ms)
       control: the one-posting check over 4 concurrent copies sent each with a fresh key
  PASS      phase 3 p3-7-rail-timeout        checks 19/19  invariants I1,I2,I3,I4,I5,I6  control caught  (3.731s)
       control: the settled-once check after the same payment was resent under a fresh key
  PASS      phase 3 p3-8-rail-duplicate      checks 16/16  invariants I1,I2,I3,I5,I6  no negative control  (771ms)
  PASS      phase 3 p3-6-crash-after-hold    checks 17/17  invariants I1,I2,I3,I5,I6  control caught  (2.691s)
       control: the one-hold check after the same crash, retried under a fresh key
  PASS      phase 4 p4-6-publisher-kill      checks 19/19  invariants I1,I2,I5,I6,I8  control caught  (8s)
       control: a consumer without dedupe applies every record of the same topic; the applied-exactly-once check must fail
  PASS      phase 7 p7-5-card-journey        checks 35/35  invariants I1,I2,I3,I5,I6  control caught  (540ms)
       control: a stub issuer answers the duplicate 0100 with a fresh authorisation code; the duplicate-0100 check must fail
  PASS      phase 7 p7-5-no-pan              checks 16/16  invariants I1,I2,I5,I6  control caught  (467ms)
       control: a card number planted in a table (panplant.notes) and in a log line; both scans must find it
  PASS      phase 8 p8-4-eod-crash-rerun     checks 26/26  invariants I1,I2,I5,I6  control caught  (24.89s)
       control: a rerun that ignores the run log and the ledger's status closes whatever day is open (2026-12-01) and posts the accrual again under a fresh key; the once-per-date check must fail

VERDICT: PASS
```

The two negative-control runs fail on purpose (`double-count-replays` fails
I2 and I6; `skip-idempotency` fails I2 to I6), and the verdict requires that.
p3-8 is the only gate scenario without its own negative control. On
`46225da` phases 5 and 6 have no harness scenario. PR #181 (open) adds three:
its description reports `p5-aml-typologies` 23/23, `p5-str-four-eyes` 23/23
and `p6-staff-roles` 33/33 checks, each control caught, and `VERDICT: PASS`
with all 15 gate scenarios. `p5-str-four-eyes`'s control is a constructed
observation, because the database refuses the drafter's own approval. Those
scenarios were not run for these documents.

## What is simulated, across all phases

- The payment rail and the card network are Mizan's own simulators. No real
  scheme, bank or regulator is connected.
- The ID check, the sanctions and PEP lists, and all customer data are
  synthetic.
- Keys: OpenBao in dev mode, or an in-memory stand-in in the harness. There is
  no HSM.
- The AI agent's provider is DeepSeek behind an interface; no live call has
  been made (PR #156).
- The harness's gate scenarios start the services in process with their
  public constructors, each on its own database, over mutual TLS. They are not
  the compose containers ([proof-harness.md](../design/proof-harness.md)).
- Everything runs on one machine. None of it is a performance, availability or
  compliance claim.
