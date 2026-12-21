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
| 2. Customers | [phase-2.md](phase-2.md) | NOT PASSED | Scenarios in PR #140; customer isolation (#123); audited PII reads (#23) |
| 3. Payments and rail | [phase-3.md](phase-3.md) | NOT PASSED | Inbound and payees (#134), fraud rules (#147, package only), reconciliation (#142, #153), mTLS matrix (#152), scenarios (#140) |
| 4. Outbox and Kafka | [phase-4.md](phase-4.md) | NOT PASSED | No service wired to an outbox (#38); tracing (#149); scenario in PR #157 |
| 5. AML and the AI agent | [phase-5.md](phase-5.md) | NOT PASSED | Agent (#156), STR workflow (#145); no agent accuracy measurement |
| 6. Console and Kong | [phase-6.md](phase-6.md) | NOT PASSED | Staff API (#137), console (#148, #151), wiring (#136), no browser test (#53) |
| 7. Cards | [phase-7.md](phase-7.md) | NOT PASSED | Harness scenarios and PCI note in PR #157 |
| 8. End of day | [phase-8.md](phase-8.md) | NOT PASSED | Breaks to suspense (#146), reconciliation (#142, #153), `cmd/eod` wiring, scenario in PR #157 |

## Status words

- **MET on develop:** the code and its test are merged. The PR number is given.
- **MET in PR #n (open):** it exists and its author reports it passing, but it
  is not merged. Treat it as unverified until it merges.
- **PARTIAL:** part of it is built; the row says which part.
- **NOT BUILT:** it does not exist, or the harness reports NOT BUILT. A NOT
  BUILT harness scenario is never counted as a pass.

## How these were checked

Each document has a "Last verified" line with a date and the `develop` commit
it was read against. The test names in the tables were checked to exist on that
commit. Results from open pull requests are as their descriptions report them.
The harness and the tests were not re-run to write these documents, so a
reviewer who wants current evidence should run the commands in each document's
"Reproduce" section.

## What `make prove` runs on develop

`make prove` on `develop` runs the phase 1 harness: invariants I1 to I6,
scenarios 1 to 5 and 9, and two negative controls (CI job `prove`). The phase
2 and 3 scenarios are in PR #140 and the phase 4, 7 and 8 scenarios are in
PR #157, which is built on top of #140. Neither is merged.

## What is simulated, across all phases

- The payment rail and the card network are Mizan's own simulators. No real
  scheme, bank or regulator is connected.
- The ID check, the sanctions and PEP lists, and all customer data are
  synthetic.
- Keys: OpenBao in dev mode, or an in-memory stand-in in the harness. There is
  no HSM.
- The AI agent's provider is DeepSeek behind an interface; no live call has
  been made (PR #156).
- Everything runs on one machine. None of it is a performance, availability or
  compliance claim.
