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
| 2. Customers | [phase-2.md](phase-2.md) | **PASSED** (2026-12-22) | Nothing: every criterion is met and the owner accepted the phase |
| 3. Payments and rail | [phase-3.md](phase-3.md) | NOT PASSED | XSD check runs locally only, not in CI (#92); inbound payments are not credited by the shipped binary (no IBAN lookup); no model-based saga test; no scenario for the daily-limit race or KYC expiring mid-payment |
| 4. Outbox and Kafka | [phase-4.md](phase-4.md) | NOT PASSED (every criterion in the repository is met) | Only the owner's phase review. Issue #41 is open |
| 5. AML and the AI agent | [phase-5.md](phase-5.md) | NOT PASSED | Live model measured on 10 alerts only (#190): no accuracy figure; no single run goes alert, draft, approval, export; no rule precision/recall table; thresholds not per environment; goAML export not checked against the FIU's schema |
| 6. Console and Kong | [phase-6.md](phase-6.md) | NOT PASSED (every criterion in the repository is met) | Only the owner's phase review. Issue #54 is open |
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
- **MET, outside this repository:** used only for the plan's "both pages".
  They are two explainer pages the owner keeps, "Mizan platform overview" and
  "Mizan in plain words"; the plan was written without naming them.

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
  `scripts/ci-stack.sh` or `deploy/kong/check.sh`. It has been on `main`,
  which the schedule needs, since `v1.0`.
- **Phases 4 and 6** changed after `23d48ae` (PRs #210 to #213). On PR #211's
  final run all four `stack.yml` jobs passed, the smoke job with
  `make kafka-check` and the browser job with the suspicious transaction
  report test, and so did CI's proof harness job. `make prove` was not re-run
  by hand after `23d48ae`.
- **The Go test suites** and the console's browser tests against its mock
  backend run in `ci.yml` on every pull request; they were not re-run here.

Every pull request these documents cite is merged.

## `make prove` on develop at 23d48ae

Run on the host (`make prove`, Docker on an Apple-silicon laptop):

```
Mizan proof harness v1 — embedded, seed 20261220, 1m34.681s
transport: embedded ledger over gRPC on 127.0.0.1:57609, mutual TLS 1.3 (throwaway CA), LedgerPolicy, CertIdentity; client certs prove (accounts, reads) and payments (money); plus the ledger binary as a separate process on 127.0.0.1:57133 (same database, reached through the harness's Postgres proxy, which terminates TLS for sslmode=verify-full), SIGKILLed and restarted during the run
commit: 23d48aef2ecb5f3ce7bba8fa7ae9bc91e48741f5
machine: linux/arm64, 12 CPUs, go1.27.5 (laptop/CI runner, not production)

== run "main" fault=none: PASS (load 3.469s, total 6.835s, 8 workers, 10 accounts)
2026/12/21 21:42:19 🚫 Container terminated: e8b5da783315
scenarios: client_abort=138 conn_cut=78 duplicate_race=148 fund=59 hold=419 hold.expire=80 hold.expiry_race=36 hold.leave_open=26 hold.settle_full=90 hold.settle_partial=107 hold.void=80 key_reuse_probe=74 retry_after_timeout=140 transfer=444
operations: fund(acked=67) hold(acked=363,rejected=56) settle(acked=180,rejected=15) settle_probe(rejected=48) transfer(acked=767,rejected=181) void(acked=71) void_probe(rejected=76)
faults landed: client_abort.answered_before_fault=110 client_abort.landed_unseen=8 client_abort.not_landed=87 client_abort.refused_on_retry=14 client_abort.sent=239 conn_cut.committed_unseen=99 conn_cut.cut_after_answer=116 conn_cut.landed_unseen=99 conn_cut.not_committed=17 conn_cut.not_landed=2 conn_cut.refused_on_retry=15 conn_cut.sent=116 double_resolution_probe.sent=114 duplicate_race.races=148 duplicate_race.replays_returned=177 expired_settle_probe.sent=10 expiry_race.expiry_won=15 expiry_race.settle_won=16 ledger_kill.calls_in_flight_at_kill=3 ledger_kill.in_flight_ended_rejected=2 ledger_kill.in_flight_redone_after_restart=1 ledger_kill.kills=3 ledger_kill.kills_with_calls_in_flight=2 ledger_kill.max_outage_ms=311 ledger_kill.ops_in_flight_at_kill=3 pg_commit_cut.commits_seen=1274 pg_commit_cut.cut_after_commit_error=0 pg_commit_cut.cut_after_commit_ok=41 pg_commit_cut.cut_no_answer=0 pg_commit_cut.cuts=41 retries.answer_was_replay=121 retries.internal_outcome_unknown=25 retries.unknown_outcome=56 timeout_retry.answered_before_fault=92 timeout_retry.landed_unseen=11 timeout_retry.not_landed=99 timeout_retry.refused_on_retry=14 timeout_retry.sent=236 worker_kill.kills=2 worker_kill.max_downtime_ms=579 worker_kill.mid_tick=0
stalls: calls.slower_than_2s=0 (not an injected fault: a liveness signal)
scenario 4, connection cut after the ledger answered: sent=116 cut_after_answer=116 committed_unseen (ledger side)=99 not_committed=17, retries answered as replay=99
scenario 4, ledger-to-Postgres COMMIT cut: commits=1274 cuts=41 (Postgres had committed 41), INTERNAL answers retried=25
scenario 5, ledger process SIGKILLed: kills=3 with_calls_in_flight=2 calls_in_flight=3 ops_in_flight=3 committed_unseen=0 max_outage_ms=311
refusals: HOLD_NOT_OPEN=139 INSUFFICIENT_FUNDS=283
  I1 PASS  checked=2968 failed=0  [acknowledged_answer_nets_to_zero=1589 run_accounts_net_to_zero=1 transaction_nets_to_zero=1377 whole_ledger_nets_to_zero=1]
  I2 PASS  checked=31 failed=0  [hot_queue_drained=1 ledger_balance_equals_its_entries=10 ledger_balance_equals_oracle=10 stored_counters_equal_oracle=10]
  I3 PASS  checked=6196 failed=0  [acknowledged_as_one_transaction=1448 acknowledged_in_ledger_exactly_once=1448 cut_after_commit_answered_as_replay=99 no_unexplained_transaction=1377 one_fresh_answer_per_op=1448 rejected_not_in_ledger=376]
  I4 PASS  checked=286 failed=0  [different_body_refused=38 replay_identical=212 same_body_replayed=36]
  I5 PASS  checked=1709 failed=0  [expired_hold_released_in_time=104 expiry_release_within_bound=88 ledger_outcome_matches_oracle=363 ledger_resolved_at_most_once=363 max_expiry_lateness_ms=712 refusal_is_hold_not_open=124 resolved_at_most_once=363 resolving_a_closed_hold_refused=124 settled_within_hold=180]
  I6 PASS  checked=235 failed=0  [ledger_final_within_limit=8 oracle_final_within_limit=8 posted_history_within_limit=8 sample_within_limit=211]
  ledger self-check verify_ledger() as auditor: 0 problems (second opinion, not the harness's verdict)

== run "control-double-count-replays" fault=double-count-replays: FAIL (load 968ms, total 5.024s, 8 workers, 10 accounts)
scenarios: client_abort=52 conn_cut=29 duplicate_race=53 fund=19 hold=132 hold.expire=31 hold.expiry_race=11 hold.leave_open=10 hold.settle_full=25 hold.settle_partial=29 hold.void=26 key_reuse_probe=29 retry_after_timeout=43 transfer=143
operations: fund(acked=27) hold(acked=115,rejected=17) settle(acked=53,rejected=4) settle_probe(rejected=20) transfer(acked=267,rejected=53) void(acked=22) void_probe(rejected=28)
faults landed: client_abort.answered_before_fault=38 client_abort.landed_unseen=3 client_abort.not_landed=28 client_abort.refused_on_retry=4 client_abort.sent=77 conn_cut.committed_unseen=32 conn_cut.cut_after_answer=40 conn_cut.landed_unseen=32 conn_cut.not_committed=8 conn_cut.refused_on_retry=8 conn_cut.sent=40 double_resolution_probe.sent=38 duplicate_race.races=53 duplicate_race.replays_returned=64 expired_settle_probe.sent=10 expiry_race.expiry_won=4 expiry_race.settle_won=7 ledger_kill.ops_in_flight_at_kill=0 pg_commit_cut.commits_seen=476 pg_commit_cut.cut_after_commit_error=0 pg_commit_cut.cut_after_commit_ok=11 pg_commit_cut.cut_no_answer=0 pg_commit_cut.cuts=11 retries.answer_was_replay=35 retries.internal_outcome_unknown=5 timeout_retry.answered_before_fault=31 timeout_retry.not_landed=35 timeout_retry.refused_on_retry=4 timeout_retry.sent=74 worker_kill.kills=1 worker_kill.max_downtime_ms=579 worker_kill.mid_tick=0
stalls: calls.slower_than_2s=0 (not an injected fault: a liveness signal)
scenario 4, connection cut after the ledger answered: sent=40 cut_after_answer=40 committed_unseen (ledger side)=32 not_committed=8, retries answered as replay=32
scenario 4, ledger-to-Postgres COMMIT cut: commits=476 cuts=11 (Postgres had committed 11), INTERNAL answers retried=5
refusals: HOLD_NOT_OPEN=52 INSUFFICIENT_FUNDS=88
  I1 PASS  checked=1004 failed=0  [acknowledged_answer_nets_to_zero=540 run_accounts_net_to_zero=1 transaction_nets_to_zero=462 whole_ledger_nets_to_zero=1]
  I2 FAIL  checked=31 failed=20  [hot_queue_drained=1 ledger_balance_equals_its_entries=10 ledger_balance_equals_oracle=10 ledger_balance_equals_oracle.failed=10 stored_counters_equal_oracle=10 stored_counters_equal_oracle.failed=10]
       e.g. ledger_balance_equals_oracle: settlement:pv20261220-control-double-count-replays-a8lw5a:AED: oracle expects posted=1315785 pending=116821, ledger reports posted=1209386 pending=116821
       e.g. stored_counters_equal_oracle: settlement:pv20261220-control-double-count-replays-a8lw5a:AED (hot=false): stored counters say posted=1209386 pending=116821, oracle expects posted=1315785 pending=116821
       e.g. ledger_balance_equals_oracle: income:pv20261220-control-double-count-replays-a8lw5a-fees:AED: oracle expects posted=86600 pending=0, ledger reports posted=63000 pending=0
       ... 17 more in the JSON report
  I3 PASS  checked=2068 failed=0  [acknowledged_as_one_transaction=484 acknowledged_in_ledger_exactly_once=484 cut_after_commit_answered_as_replay=32 no_unexplained_transaction=462 one_fresh_answer_per_op=484 rejected_not_in_ledger=122]
  I4 PASS  checked=107 failed=0  [different_body_refused=15 replay_identical=78 same_body_replayed=14]
  I5 PASS  checked=563 failed=0  [expired_hold_released_in_time=38 expiry_release_within_bound=31 ledger_outcome_matches_oracle=115 ledger_resolved_at_most_once=115 max_expiry_lateness_ms=259 refusal_is_hold_not_open=48 resolved_at_most_once=115 resolving_a_closed_hold_refused=48 settled_within_hold=53]
  I6 PASS  checked=83 failed=0  [ledger_final_within_limit=8 oracle_final_within_limit=8 posted_history_within_limit=8 sample_within_limit=59]
  ledger self-check verify_ledger() as auditor: 0 problems (second opinion, not the harness's verdict)

== run "control-skip-idempotency" fault=skip-idempotency: FAIL (load 994ms, total 33.443s, 8 workers, 10 accounts)
scenarios: client_abort=57 conn_cut=26 duplicate_race=48 fund=17 hold=128 hold.expire=31 hold.expiry_race=11 hold.leave_open=8 hold.settle_full=23 hold.settle_partial=30 hold.void=25 key_reuse_probe=29 retry_after_timeout=41 transfer=154
operations: fund(acked=25) hold(acked=113,rejected=15) settle(acked=52,rejected=6) settle_probe(rejected=20) transfer(acked=269,rejected=57) void(acked=20,rejected=1) void_probe(rejected=26)
faults landed: client_abort.answered_before_fault=36 client_abort.landed_unseen=1 client_abort.not_landed=33 client_abort.refused_on_retry=3 client_abort.sent=80 conn_cut.committed_unseen=30 conn_cut.cut_after_answer=35 conn_cut.not_committed=5 conn_cut.not_landed=24 conn_cut.refused_on_retry=11 conn_cut.sent=35 double_resolution_probe.sent=36 duplicate_race.races=48 duplicate_race.replays_returned=0 expired_settle_probe.sent=10 expiry_race.expiry_won=4 expiry_race.settle_won=6 ledger_kill.ops_in_flight_at_kill=0 pg_commit_cut.commits_seen=459 pg_commit_cut.cut_after_commit_error=0 pg_commit_cut.cut_after_commit_ok=14 pg_commit_cut.cut_no_answer=0 pg_commit_cut.cuts=14 retries.answer_was_replay=1 retries.internal_outcome_unknown=8 timeout_retry.answered_before_fault=36 timeout_retry.not_landed=28 timeout_retry.refused_on_retry=2 timeout_retry.sent=72 worker_kill.kills=1 worker_kill.max_downtime_ms=579 worker_kill.mid_tick=0
stalls: calls.slower_than_2s=0 (not an injected fault: a liveness signal)
scenario 4, connection cut after the ledger answered: sent=35 cut_after_answer=35 committed_unseen (ledger side)=30 not_committed=5, retries answered as replay=0
scenario 4, ledger-to-Postgres COMMIT cut: commits=459 cuts=14 (Postgres had committed 14), INTERNAL answers retried=8
refusals: HOLD_NOT_OPEN=53 INSUFFICIENT_FUNDS=98
  I1 PASS  checked=1066 failed=0  [acknowledged_answer_nets_to_zero=520 run_accounts_net_to_zero=1 transaction_nets_to_zero=544 whole_ledger_nets_to_zero=1]
  I2 FAIL  checked=31 failed=20  [hot_queue_drained=1 ledger_balance_equals_its_entries=10 ledger_balance_equals_oracle=10 ledger_balance_equals_oracle.failed=10 stored_counters_equal_oracle=10 stored_counters_equal_oracle.failed=10]
       e.g. ledger_balance_equals_oracle: settlement:pv20261220-control-skip-idempotency-r64ks3:AED: oracle expects posted=1189493 pending=123855, ledger reports posted=1301546 pending=123855
       e.g. stored_counters_equal_oracle: settlement:pv20261220-control-skip-idempotency-r64ks3:AED (hot=false): stored counters say posted=1301546 pending=123855, oracle expects posted=1189493 pending=123855
       e.g. ledger_balance_equals_oracle: income:pv20261220-control-skip-idempotency-r64ks3-fees:AED: oracle expects posted=64950 pending=0, ledger reports posted=84000 pending=0
       ... 17 more in the JSON report
  I3 FAIL  checked=2130 failed=166  [acknowledged_as_one_transaction=479 acknowledged_as_one_transaction.failed=36 acknowledged_in_ledger_exactly_once=479 acknowledged_in_ledger_exactly_once.failed=65 cut_after_commit_answered_as_replay=24 cut_after_commit_answered_as_replay.failed=24 no_unexplained_transaction=544 one_fresh_answer_per_op=479 one_fresh_answer_per_op.failed=35 rejected_not_in_ledger=125 rejected_not_in_ledger.failed=6]
       e.g. acknowledged_as_one_transaction: op pv20261220-control-skip-idempotency-r64ks3-19 (duplicate_race) was acknowledged as 3 different transactions [01a29a8c-f891-7ea7-82c9-49b22897ccdf 01a29a8c-f891-7ea2-9d03-032db5332941 01a29a8c-f892-7288-88c5-52575aae0dd7]
       e.g. one_fresh_answer_per_op: op pv20261220-control-skip-idempotency-r64ks3-19 (duplicate_race) got 3 answers that were not replays (keys [pv20261220-control-skip-idempotency-r64ks3-19-x1 pv20261220-control-skip-idempotency-r64ks3-19 pv20261220-control-skip-idempotency-r64ks3-19-x2])
       e.g. acknowledged_in_ledger_exactly_once: op pv20261220-control-skip-idempotency-r64ks3-19 (duplicate_race) acknowledged as [01a29a8c-f891-7ea7-82c9-49b22897ccdf 01a29a8c-f891-7ea2-9d03-032db5332941 01a29a8c-f892-7288-88c5-52575aae0dd7], ledger has 3 transactions [01a29a8c-f892-7288-88c5-52575aae0dd7 01a29a8c-f891-7ea2-9d03-032db5332941 01a29a8c-f891-7ea7-82c9-49b22897ccdf]
       ... 17 more in the JSON report
  I4 FAIL  checked=90 failed=58  [different_body_refused=14 different_body_refused.failed=3 replay_identical=61 replay_identical.failed=51 same_body_replayed=15 same_body_replayed.failed=4]
       e.g. replay_identical: op pv20261220-control-skip-idempotency-r64ks3-19 (duplicate_race): answer id:"01a29a8c-f891-7ea2-9d03-032db5332941" kind:TRANSACTION_KIND_POSTED code:"transfer" description:"prove duplicate_race" external_ref:"pv20261220-control-skip-idempotency-r64ks3-19" entries:{account_id:"01a29a8c-f882-72de-b0ac-2a4b2d0a99d0" side:ENTRY_SIDE_DEBIT amount_minor:22717 currency:... differs from the first answer id:"01a29a8c-f891-7ea7-82c9-49b22897ccdf" kind:TRANSACTION_KIND_POSTED code:"transfer" description:"prove duplicate_race" external_ref:"pv20261220-control-skip-idempotency-r64ks3-19" entries:{account_id:"01a29a8c-f882-72de-b0ac-2a4b2d0a99d0" side:ENTRY_SIDE_DEBIT amount_minor:22717 currency:...
       e.g. replay_identical: op pv20261220-control-skip-idempotency-r64ks3-19 (duplicate_race): answer id:"01a29a8c-f892-7288-88c5-52575aae0dd7" kind:TRANSACTION_KIND_POSTED code:"transfer" description:"prove duplicate_race" external_ref:"pv20261220-control-skip-idempotency-r64ks3-19" entries:{account_id:"01a29a8c-f882-72de-b0ac-2a4b2d0a99d0" side:ENTRY_SIDE_DEBIT amount_minor:22717 currency:... differs from the first answer id:"01a29a8c-f891-7ea7-82c9-49b22897ccdf" kind:TRANSACTION_KIND_POSTED code:"transfer" description:"prove duplicate_race" external_ref:"pv20261220-control-skip-idempotency-r64ks3-19" entries:{account_id:"01a29a8c-f882-72de-b0ac-2a4b2d0a99d0" side:ENTRY_SIDE_DEBIT amount_minor:22717 currency:...
       e.g. replay_identical: op pv20261220-control-skip-idempotency-r64ks3-23 (duplicate_race): answer id:"01a29a8c-f895-7c2e-82a2-e166175c7236" kind:TRANSACTION_KIND_POSTED code:"transfer" description:"prove duplicate_race" external_ref:"pv20261220-control-skip-idempotency-r64ks3-23" entries:{account_id:"01a29a8c-f87f-77c6-a89d-17dd1f4e6cde" side:ENTRY_SIDE_DEBIT amount_minor:23242 currency:... differs from the first answer id:"01a29a8c-f895-7c83-b40e-34dde204359d" kind:TRANSACTION_KIND_POSTED code:"transfer" description:"prove duplicate_race" external_ref:"pv20261220-control-skip-idempotency-r64ks3-23" entries:{account_id:"01a29a8c-f87f-77c6-a89d-17dd1f4e6cde" side:ENTRY_SIDE_DEBIT amount_minor:23242 currency:...
       ... 17 more in the JSON report
  I5 FAIL  checked=611 failed=7  [expired_hold_released_in_time=86 expiry_release_within_bound=34 ledger_outcome_matches_oracle=117 ledger_outcome_matches_oracle.failed=7 ledger_resolved_at_most_once=117 max_expiry_lateness_ms=395 refusal_is_hold_not_open=46 resolved_at_most_once=113 resolving_a_closed_hold_refused=46 settled_within_hold=52]
       e.g. ledger_outcome_matches_oracle: hold 01a29a8c-f948-74cc-9d77-6d99628fdbd6 (pv20261220-control-skip-idempotency-r64ks3-142): oracle expects "void_pending/hold_expiry", ledger shows "post_pending"
       e.g. ledger_outcome_matches_oracle: hold 01a29a8c-fa0b-7c07-bdef-9e09faa0fe49 (pv20261220-control-skip-idempotency-r64ks3-193): oracle expects "post_pending", ledger shows "void_pending/hold_expiry"
       e.g. ledger_outcome_matches_oracle: hold 01a29a8c-fa5a-78d3-b5d3-28d44c5f9278 (pv20261220-control-skip-idempotency-r64ks3-277): oracle expects "void_pending/hold_expiry", ledger shows "post_pending"
       ... 4 more in the JSON report
  I6 FAIL  checked=83 failed=1  [ledger_final_within_limit=8 oracle_final_within_limit=8 oracle_final_within_limit.failed=1 posted_history_within_limit=8 sample_within_limit=59]
       e.g. oracle_final_within_limit: cust:pv20261220-control-skip-idempotency-r64ks3-2:AED: oracle final posted=-11775 pending=0, limit -0
  ledger self-check verify_ledger() as auditor: 0 problems (second opinion, not the harness's verdict)

negative controls:
  double-count-replays   must fail I2     failed I2           caught
  skip-idempotency       must fail I3     failed I2,I3,I4,I5,I6 caught

== gate scenarios (phases 2 to 8): PASS
transport: customers and payments in process over gRPC, mutual TLS with CustomersPolicy and PaymentsPolicy and certificate identity; the ledger as in the main run; the rail simulator over mutual TLS (HTTP)
  PASS      phase 2 p2-onboarding            checks 21/21  invariants I1,I2,I3,I4,I5,I6  control caught  (46ms)
       control: the onboarded check over a customer whose ID check was rejected
  PASS      phase 2 p2-screening             checks 31/31  invariants I1,I2,I5,I6  control caught  (76ms)
       control: the clear-outcome check over the potential-match customer
  PASS      phase 2 p2-maker-checker         checks 17/17  invariants I1,I2,I5,I6  control caught  (30ms)
       control: the self-approval check over the second person's approval
  PASS      phase 2 p2-customer-isolation    checks 19/19  invariants I1,I2,I5,I6  control caught  (38ms)
       control: a resolver that trusts the actor string as a customer id
  PASS      phase 3 p3-3-transfer-retries    checks 23/23  invariants I1,I2,I3,I4,I5,I6  control caught  (129ms)
       control: the one-posting check over 4 concurrent copies sent each with a fresh key
  PASS      phase 3 p3-7-rail-timeout        checks 19/19  invariants I1,I2,I3,I4,I5,I6  control caught  (3.74s)
       control: the settled-once check after the same payment was resent under a fresh key
  PASS      phase 3 p3-8-rail-duplicate      checks 16/16  invariants I1,I2,I3,I5,I6  no negative control  (751ms)
  PASS      phase 3 p3-6-crash-after-hold    checks 17/17  invariants I1,I2,I3,I5,I6  control caught  (2.73s)
       control: the one-hold check after the same crash, retried under a fresh key
  PASS      phase 4 p4-6-publisher-kill      checks 19/19  invariants I1,I2,I5,I6,I8  control caught  (8.032s)
       control: a consumer without dedupe applies every record of the same topic; the applied-exactly-once check must fail
  PASS      phase 5 p5-aml-typologies        checks 23/23  invariants I1,I2,I5,I6,I8  control caught  (4.5s)
       control: the typology check over the same stream with the structuring rule disabled, and with the rapid in-out outflow event lost (the shipped rules run directly over the feed's movements); it must fail
  PASS      phase 5 p5-str-four-eyes         checks 23/23  invariants I1,I2,I5,I6  control caught  (39ms)
       control: the four-eyes check over a build that lets the drafter approve (the drafter's approval accepted and stored as approver); it must fail
  PASS      phase 6 p6-staff-roles           checks 33/33  invariants I1,I2,I5,I6  control caught  (450ms)
       control: the role-table check over a staff API whose policy lets analysts approve customer changes; it must fail
  PASS      phase 7 p7-5-card-journey        checks 35/35  invariants I1,I2,I3,I5,I6  control caught  (258ms)
       control: a stub issuer answers the duplicate 0100 with a fresh authorisation code; the duplicate-0100 check must fail
  PASS      phase 7 p7-5-no-pan              checks 16/16  invariants I1,I2,I5,I6  control caught  (323ms)
       control: a card number planted in a table (panplant.notes) and in a log line; both scans must find it
  PASS      phase 8 p8-4-eod-crash-rerun     checks 26/26  invariants I1,I2,I5,I6  control caught  (25.122s)
       control: a rerun that ignores the run log and the ledger's status closes whatever day is open (2026-12-01) and posts the accrual again under a fresh key; the once-per-date check must fail

VERDICT: PASS
report: bin/prove-report.json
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
