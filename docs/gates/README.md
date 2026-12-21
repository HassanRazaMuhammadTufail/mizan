# Phase gate documents

One document per phase gate for phases 2 to 8. Each says what the phase's demo
is, which gate criteria are met, what is not, how to reproduce the evidence,
and what is simulated. The rule behind them: nothing may claim more than the
code does. Every claim points at merged code, or says it is an open pull
request.

Phase 1's gate is task P1.13 (issue #15; its README status merged in PR
#115). Phase 9's gate is task P9.5 (issue #68, closed). Neither is covered
here.

| Phase | Document | Gate verdict | What stands in the way |
|---|---|---|---|
| 2. Customers | [phase-2.md](phase-2.md) | NOT PASSED (every criterion in the repository is met) | Only what this repository cannot show: the plan's "both pages", which are not in it, and the owner's phase review. Issue #24 is open |
| 3. Payments and rail | [phase-3.md](phase-3.md) | NOT PASSED | XSD check runs locally only, not in CI (#92); step-up's second factor is a mock; inbound payments are not credited by the shipped binary (no IBAN lookup); no model-based saga test; no scenario for the daily-limit race or KYC expiring mid-payment |
| 4. Outbox and Kafka | [phase-4.md](phase-4.md) | NOT PASSED | Tracing: the staff API, recon, the rail and the triage worker are untraced, and the trace viewer is an opt-in overlay |
| 5. AML and the AI agent | [phase-5.md](phase-5.md) | NOT PASSED | Live model measured on 10 alerts only (#190): no accuracy figure; no single run goes alert, draft, approval, export; no rule precision/recall table; thresholds not per environment; goAML export not checked against the FIU's schema |
| 6. Console and Kong | [phase-6.md](phase-6.md) | NOT PASSED | The demo's first half (a compliance officer approves a report) runs only against the console's mock backend, never on the real stack |
| 7. Cards | [phase-7.md](phase-7.md) | NOT PASSED | Card events reach Kafka on `make up` (#195), but nothing consumes `cards.events.v1` and AML does not read it |
| 8. End of day | [phase-8.md](phase-8.md) | NOT PASSED | No test of payments in flight across midnight; harness seals use an in-memory signer |

## Status words

- **MET on develop:** the code and its test are merged, and were found on the
  `develop` commit named below. The PR number is given.
- **MET in PR #n (open):** it exists and its author reports it passing, but it
  is not merged. Treat it as unverified until it merges.
- **MET on this branch:** true once this change merges: the README row it
  depends on was stale on `develop` and is corrected here.
- **PARTIAL:** part of it is built; the row says which part.
- **NOT BUILT:** it does not exist, or the harness reports NOT BUILT. A NOT
  BUILT harness scenario is never counted as a pass.
- **NOT CHECKED:** this repository cannot show it either way. The plan's
  gate asks that "the README and both pages" say what is true; it does not
  name the pages, and none is in the repository. The owner decides.

## How these were checked

Each document has a "Last verified" line with the `develop` commit it was
read against: `23d48ae` on 2026-12-22 (previously `4f8592f`, 2026-12-21).
Every row marked MET on develop was checked in the code on that commit
(files, test names, subtest names, `compose.yaml`, the Makefile and
`.github/workflows`); a merged pull request's title was not taken as
evidence by itself. Nothing was run locally for this update. What ran, and
where:

- **`make prove`**, locally on `23d48ae`: the output is below.
- **CI's proof harness job** (`.github/workflows/ci.yml`, `make prove
  PROVE_SEED=20261220`) on PR #194's final run, whose head (`13a7a08`) has
  the same tree as `23d48ae`: `VERDICT: PASS`, both negative-control runs
  caught, all 15 gate scenarios PASS. `p2-customer-isolation` now has 19
  checks (17 on `4f8592f`; PR #202 added the token checks).
- **The real stack in CI** (`.github/workflows/stack.yml`, PR #194): `make
  smoke`, `make demo-full`, `make edge-check` and `make console-e2e`, each on
  its own GitHub-hosted Linux runner after a fresh `make up` (console-e2e
  starts its own stack). All four passed on PR #194's final run, on the same
  tree as `23d48ae`, in 6 to 8 minutes each. The smoke printed `smoke run:
  OK`, `complete=true not built=[] blocked=[]`, a 0.89 AED profit accrual
  "as expected" and `smoke verify: OK`; the edge check printed `72 passed, 0
  failed`; the browser test `main staff path` passed. stack.yml runs nightly
  on develop and by hand, and on pull requests that change the workflow,
  `scripts/ci-stack.sh` or `deploy/kong/check.sh`; the schedule and the Run
  button only take effect once stack.yml is on `main`, so until then it has
  run only on PR #194.
- **The Go test suites** and the console's browser tests against its mock
  backend run in `ci.yml` on every pull request; they were not re-run here.

Every pull request these documents cite is merged.

## `make prove` on develop at 23d48ae

PROVE_RESULT_V1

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
  evaluation (10 calls, synthetic alerts) has been run (#190). Compose runs
  the triage worker on the fake model (#201); `make triage-live` switches it
  to DeepSeek with a key the operator creates.
- The local ledger has no cut-off of its own (`DAY_CLOSE_MANUAL`, the compose
  default since #203): end of day closes each day, and may close a day dated
  ahead of the calendar. With a cut-off configured it may not.
- The harness's gate scenarios start the services in process with their
  public constructors, each on its own database, over mutual TLS. They are not
  the compose containers ([proof-harness.md](../design/proof-harness.md)).
- Everything runs on one machine. None of it is a performance, availability or
  compliance claim.
