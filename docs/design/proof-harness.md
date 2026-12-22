# Proof harness: gate scenarios (phases 2 to 8)

ADR-008 sets out the harness. This note covers the scenarios that `make prove`
runs after the ledger runs: the evidence for phases 2 and 3 (plan tasks P2.9
and P3.11), and for phases 4 to 8 (P4.6, phase 5 AML, phase 6 staff API,
P7.5, P8.4; see the last sections).

## How they run

`cmd/prove --embedded --gate` (the default) runs the main ledger run and the
negative controls. It then starts the customers and payments services in
process, using their public constructors (`service.New`, `NewGRPCServer`). They
run next to the embedded ledger:

- Each service gets its own database in the same Postgres container. The
  databases are built the way every environment builds them: the
  `deploy/postgres/init` role scripts, goose migrations as the `*_migrate`
  login, and pools that log in as plain members of `*_app` and `*_auditor`.
- Every hop uses mutual TLS with the production policy (`CustomersPolicy`,
  `PaymentsPolicy`, `LedgerPolicy`) and certificate identity. The
  certificates come from the run's throwaway CA: customers, payments, and the
  callers onboarding, console, api and prove. Customers and payments accept
  a `customer:<sub>` actor from no certificate without a valid token for
  `sub`, so the harness has a throwaway customer identity provider, whose
  key, issuer and audience the services are configured with: every harness
  client of customers and payments attaches a fresh token for the subject
  of each customer actor it sends, as Kong would
  (`usertokentest.KongInterceptor`), and payments forwards it to customers.
- The rail simulator (`internal/rail`) runs over mutual TLS and calls the
  payments callback endpoint back. Faults are set with the rail's own rules.
- The customers service gets the published synthetic sanctions and PEP lists
  (copied, so a scenario can add someone and reload), an in-memory key service
  in place of OpenBao transit, and the mock ID check.
- The payments service has a 2-second lease, so a retry after a crash, or a
  recovery pass (`RecoverStale`, the recovery job's entry point), can take a
  payment over quickly. Its ledger client can lose the answer to one
  `CreateHold` or `PostTransfer` after the ledger has done it.

The harness reaches the services only through gRPC, the rail's records, and
plain SELECTs as each database's auditor role. Payees have no RPC yet (P3.7),
so the harness saves them through the payments store, as the api service
would.

After each scenario, the harness re-checks I1, I2, I5 and I6 across the whole
ledger as the ledger auditor. It computes them from the entries:

- every transaction, and the whole ledger, nets to zero;
- every account's four counters match its entries, once the hot-account queue
  has drained;
- no hold is resolved twice or settled beyond its amount, and none is still
  open past its expiry plus the worker bound;
- no limited account is past its limit.

`verify_ledger()` also runs, as a second opinion. I3 and I4 are checked
within each scenario.

## Scenarios

| id | checks | negative control |
|---|---|---|
| p2-onboarding | A customer is created pending, with no ledger account. After KYC: verified, active, one account, and that account is the single active `cust:<id>:AED` customer account in the ledger. A KYC retry with the same key opens nothing new. | The onboarded check is run over a customer whose ID check was rejected. It must fail. |
| p2-screening | A clear customer proceeds. A potential match is suspended, with an open case and no account. A PEP is flagged for enhanced due diligence, has no case, and is activated. A funded customer who is listed later is debit-blocked by the rescreen, and the ledger refuses the debit. A system actor cannot confirm the match. A person confirms it, the account is frozen for sanctions, and the ledger refuses the debit. | The clear-outcome check is run over the potential match. It must fail. |
| p2-maker-checker | A console user requests a limit change. Another service cannot approve it, and neither can a system actor. The maker's own approval is refused with SAME_MAKER_AND_CHECKER and changes nothing. A second person approves, and only then is the limit applied. The change is audited. | The self-approval check is run over the second person's approval, which succeeded. It must fail. |
| p2-customer-isolation | Customers are created as `customer:<login subject>` (issue #123). Customer A reading customer B gets NOT_FOUND from GetCustomer, GetKycStatus and GetCustomerLimits; A's subject resolves to A (ResolveCustomerActor) and an actor carrying B's customer id is not B; through payments A paying as or listing B is CUSTOMER_MISMATCH, B's id as the actor is CUSTOMER_NOT_FOUND, and nothing is recorded for B. A's actor with B's customer token (customers) or with a forged token (payments) is UNAUTHENTICATED, and so is the prove or payments certificate asserting A's actor without a valid token. | The same resolver checks run against a resolver that trusts the actor string as a customer id: it resolves `customer:<B's id>` to B and must be caught. |
| p3-3-transfer-retries | Eight concurrent copies of one internal transfer use one key. There is one fresh answer, every answer is the identical payment, the payment settles, and the ledger has one posting. The same key with a different body is refused. | Four copies are sent, each with a fresh key. The one-posting check must fail. |
| p3-7-rail-timeout | The rail times out (it settles silently), so the payment is UNKNOWN. The hold is kept, and nothing is released or posted. After the lease, recovery resubmits and the ACSC settles the payment once: one hold, one settlement, no void, the debtor charged once, one rail record, and Mizan's position moved once. A client retry is answered as a replay. | The same payment is sent again under a fresh key. The settled-once check must fail. |
| p3-8-rail-duplicate | The rail sends pacs.002 twice. The ACSC is applied once, and the payment is settled once. | None. |
| p3-6-crash-after-hold | The ledger makes the hold, but the payments service never sees the answer and fails UNAVAILABLE. A retry with the same key after the lease finishes the payment with one hold, and it settles once. | The same crash is repeated, then retried under a fresh key. The one-hold check must fail. |
| p3-daily-limit-race | A payer whose daily limit staff lowered to AED 1,000 (maker-checker) sends 24 payments at once, half internal and half outbound, 90 to 160 each. The accepted total is within the limit, for each Dubai business date if the run crosses midnight. The balance moved by exactly that total. Every other payment is refused LIMIT_EXCEEDED `daily_outflow`, is rejected, and has no hold, no posting and nothing at the rail. Nothing was refused that still fitted. Then the share comes back: 800 waiting for the rail blocks 300 more, and once the rail's RJCT arrives 300 is accepted; so does a payment refused for lack of funds. The velocity fraud rule is off here, since it would stop the burst first. The new day's limit is not tested. | The same race against a payments service that reads the day's total and then approves, without the database's lock. The race's checks must fail. |
| p3-kyc-expiry | A customer's KYC runs out while a payment waits. The harness sets the record's expiry time as the superuser and runs the customers service's expiry job. Outbound, held and not sent, before and after the job: voided, the hold released, nothing at the rail, and a retry gets that answer. Sent: the rail's late ACSC settles it. Unknown, and settled at the rail: three recovery passes are refused the originator, and it keeps its hold, neither voided nor settled; when KYC is renewed recovery settles it once. Internal, posted but not recorded: finished with one posting. Internal, not decided: refused. This is today's behaviour, described in [payments.md](payments.md). | A payments service that remembers the originator instead of asking again before the send. The not-sent check must fail. |

A scenario fails if any of its checks fails, if its control is not caught, or
if it errors. Any scenario failure makes the run fail. A NOT BUILT scenario is
listed in the summary and the JSON report, and is never counted as a pass.

## Phases 4 to 8

These run after the phase 2 and 3 scenarios, in the same embedded
environment, and each also ends with the ledger-wide invariant checks.
Order: p4-6, p5-aml-typologies, p5-str-four-eyes, p6-staff-roles, p7-5,
p8-midnight, p8-4.

| id | what runs | checks | negative control |
|---|---|---|---|
| p4-6-publisher-kill | A Kafka broker (`apache/kafka-native`, the compose version) for this scenario only. No service on develop writes an outbox yet (P4.3), so the producer is a test aggregate: a row whose every change writes one event through `outbox.Write` in the same transaction. Two real `outbox.Publisher`s (one leads), two real `inbox.Consumer`s in one group. The leader's database session, which holds its lease, is terminated every 200 ms while 8 writers write in rounds, until at least three kills have landed and redelivery has happened. | Every committed event is in Kafka at least once (I8). Kafka holds duplicates (the kills caused redelivery). The inbox skipped them and dead-lettered none. Every committed event was applied exactly once, nothing else was applied, and each aggregate's events were applied in sequence order. Each aggregate's version equals its last event's sequence. | A consumer without the inbox applies every record of the same topic. The applied-exactly-once check must fail. |
| p5-aml-typologies | The AML service as `cmd/aml` wires it: its own `aml` database (`06-aml-roles.sql`, then `migrations/aml`, logged in as a member of `mizan_aml_app`), the inbox consumer (`consumer.Handler`) on its own Kafka broker, the rules engine (`rules.DefaultConfig`, waiting on the group's lag), and the AML gRPC service on mutual TLS with `AmlPolicy` and certificate identity. No service on develop publishes `payment.settled` yet (#38), so the harness publishes the events in payments' envelope and key: one planted instance of each rule's typology (structuring: six inbound 9,500 transfers in a day; rapid in and out: 40,000 in, 95% out to a payee an hour old; velocity: forty payments in forty minutes against one a day; a 5,000 ring A to B to C to A; dormant: fifty quiet days, then 10,000 in and 80% out), plus clean traffic with look-alikes (salary then a new landlord, three transfers under the threshold, card spending, a quarter out to a new payee). Then the whole feed again, same event ids. | Every event applied once by the inbox and evaluated; none late; none dead-lettered. Alerts are read over gRPC as staff. Each planted pattern raised exactly one alert, with its rule code, its customers, and evidence only from its own movements; no alert involves a clean customer; nothing else was raised. Redelivery is skipped as duplicates and changes no alert id, version or evidence, and writes no history. | The same check over the shipped rules run directly over the feed's movements, once with the structuring rule disabled and once with the rapid in-out outflow event lost. It must fail for each. |
| p5-str-four-eyes | The AML service from p5-aml-typologies; two compliance officers in `aml.compliance_officers` (written as the superuser, standing in for the owner-only register). The structuring alert is escalated, and officer 1 drafts an STR. | Customer-facing services (`api`, `payments`) get RPC_NOT_ALLOWED and staff connections carrying a customer or a job get STAFF_ONLY on every alert and STR RPC tried. A draft cannot be exported. The drafter's own approval is refused SEPARATION_OF_DUTIES and leaves it drafted; a non-officer is refused NOT_COMPLIANCE_OFFICER; officer 2 approves. The export's digest matches; it is well-formed with every required goAML field in form (structural: the goAML XSD is not vendored); its transactions are exactly the case's evidence, its clients only the alert's customers, and no other customer, account or payment id of the feed is in it. A second export is byte-identical. Stored, as the auditor: approver is not drafter, exported, two exports. | The four-eyes check over a build that lets the drafter approve. The database refuses to store such an approval, so the observation is constructed. It must fail. |
| p6-staff-roles | The staff API (`internal/staffapi`) on mutual TLS with the `staffapi` certificate, verifying RS256 tokens against a key the harness makes (standing in for the Keycloak realm key), in front of the real customers, payments and ledger services, which it calls as `staffapi`. The harness calls it as Kong's identity, `console`. Kong, Keycloak and the console are not in it. | Every RPC with every role (and `default-roles-mizan-staff`): each is let through for exactly the roles of the table in [staff-api.md](staff-api.md), written out separately in the harness, judged from each call's audit line; refused calls are PERMISSION_DENIED; let-through reads are answered by the real backends. A token from another key and a caller that is not Kong are refused. A spoofed `x-mizan-actor` is refused before any backend call and nothing is recorded; without it, customers records the token's subject as the maker. An analyst cannot approve; the maker holding the supervisor role too gets SAME_MAKER_AND_CHECKER from customers; a second person, a supervisor, approves and only then is the limit applied. One audit line for every call made. | A second staff API whose policy lets analysts approve customer changes; the role-table check over it must fail. |
| p7-5-card-journey | The cards service's processing engine (`internal/cards/processing`) in process: its own `cards` database (`08-cards-roles.sql`, then `migrations/cards`, logged in as a member of `mizan_cards_app` and `mizan_cards_tokenizer`), the token vault in that database with an in-memory transit stand-in, the embedded ledger over gRPC as `cards`, the ISO listener and the chargeback endpoint on mutual TLS with the `cards` certificate. cardnet drives it. Each journey gets its own funded customer account and card. (1) Authorise 300.00, capture 100.00 then 50.00, reverse the rest, refund 30.00, charge back 40.00. (2) `duplicate_auth`. (3) `capture_after_expiry`: cardnet's date moves past the authorisation's validity, and the ledger hold is expired as `ledger.expire_holds` would, inside one transaction that moves the test clock and puts it back, so no other session sees the moved clock. (4) `reversal_races_capture`, reversal first and capture first. | The customer's posted, pending and available balances after every step; the cards service's record of each authorisation (captured, reversed, refunded, charged back, hold open, flags); the customer credited exactly once for the refund and once for the chargeback. The duplicate 0100 is answered twice and identically (cardnet's `duplicate_mismatch` is 0, every 0110 for one STAN and RRN carries the same answer) and held once. The late capture is posted once without a hold and flagged `capture_without_hold`. The raced capture settles 40.00 once in either order, nothing left held. Each fault applied; no issuer errors; no card number in the cards service's or cardnet's log. Then the ledger invariants, as after every scenario. | A stub issuer at cardnet's edge answers the duplicate 0100 with a fresh authorisation code. The duplicate-0100 check must fail. |
| p7-5-no-pan | The token vault (`internal/cards/tokens`) in its own schema with its three roles and an in-memory transit stand-in. cardnet authorising the same test numbers through a stub issuer. | One `ctk_` token per number, stable, not derived from it. The detokenizer gets the number back. The tokenizer role cannot read envelopes. Field 2 crossed the wire. No card number in the vault's or cardnet's logs, in cardnet's records or views, or in any row of any table of any database in the cluster. See [pci-scope.md](pci-scope.md). | A number is planted in a table and in a log line. Both scans must find it. |
| p8-midnight | Outbound payments held on business day D and still unanswered when end of day closes D. The payments saga, the rail simulator, the eod orchestrator with its run log and standard plan, `CloseBusinessDay` as `eod`, seals signed through OpenBao, and the reconciler with its suspense step, built as `cmd/eod` builds it and reading the ledger, payments and the rail's camt.053 as `recon`. The product step is not configured (NOT BUILT in the run). D is the ninth-last day of the previous month, as the ledger closes only days already past. The harness decides when things happen: it holds the rail's pacs.002 messages at payments' callback endpoint, and moves the rail's own business date. Payments: *before* settles before the close. *late-acsc* and *late-rjct* are answered by the rail on D, and the answer arrives after the close. *unknown* is settled by the rail on D and never answered. *dropped* is taken by the rail and not processed. *rail-first* is settled by the rail on its D+1 while the ledger's D is still open. Eight customers send 32 internal transfers around the close, eight of them started as it starts. A hold with an expiry is there for comparison. | Before the close: four holds with no answer. After it: the same four holds, open, none with an expiry, their payments unchanged, while the expired hold was voided on D. Then late-acsc settles and late-rjct is voided when their answers arrive, and recovery settles unknown and dropped. Each payment: one hold dated D, one resolution dated D+1 (D for before and rail-first), the debtor's posted and held balances right at the end of D and afterwards, and the ledger moved the money exactly if the rail did. Every racing transfer settled and posted once, on D or D+1. D's trial balance, row counts and digest are the same after D+1's close as at its own, both days balance, their seals cover every row they have, and every signature verifies. Reconciliation reports the skew as below, and nothing else. | An end of day that releases the holds still waiting on the rail, on D+2 (the harness makes the void as `payments`). The rail has settled the payment; its ACSC finds no hold. The per-payment check must fail. |
| p8-4-eod-crash-rerun | The eod orchestrator with its PostgreSQL run log, the standard plan, the ledger's `CloseBusinessDay` RPC as `eod`, the product engine (one Wakala contract) as `product`, the statements generator as `statements`, and the ledger signing seals through OpenBao (below). The ledger cannot close a day after today, so the open day is moved back to the third-last day of the previous month (an UPDATE as the superuser, as in the eod integration test). The contract is set up and funded there, and the harness closes that day. End of day then runs for the last two days of the month. The plan's steps run one at a time in topological order, so "killed after step k" names one moment. For each date, run k dies right after step k's work and before the run log records it, and writes nothing more, not even the lease release. The next run waits for the dead lease and redoes step k. A final run completes. | Each date: every step done, each one run twice. A second orchestrator was refused while the dead one's lease was live. Each date closed exactly once and its seal signed. Every seal's signature verifies through OpenBao (ed25519, key `ledger-seal`). A closed day rewritten in place is found by `verify_ledger()`; one rewritten together with every digest after it passes `verify_ledger()` and fails its signature (both as a superuser past the triggers, in a transaction that is rolled back). The ledger's OpenBao token is refused 403 on eleven other calls, among them reading, exporting, rotating and deleting its key. The open day is the day after the last date. The accrual was posted once per date and on no other date, and no product posting repeats an effect under any key (a posting's description names its kind and its day or month). Every month-end statement was written exactly once across all runs, and the files verify. A rerun with an empty run log closes, posts and writes nothing again. | A rerun that ignores the run log and the ledger's status closes whatever day is open and posts the day's accrual again, same description, under a fresh key. The once-per-date check must fail. |

The two phase 8 scenarios run last because they move the ledger's open day:
p8-midnight closes three days, then p8-4 leaves it on the first of the
current month. Before the first of them the harness SIGKILLs the ledger
process, whose day-close job (cut-off 24:00 Dubai) would otherwise close the
moved-back days by itself. p8-midnight also finishes, through recovery, any
payment an earlier scenario left open (p3-6's control abandons one), so that
none is settled on a moved-back day.

**What reconciliation says about p8-midnight.** Reconciliation joins one
date's camt.053 with the ledger's postings of the same date and never pairs
across days ([reconciliation.md](reconciliation.md), decision 2):

| payment | rail date | ledger date | report for D | report for D+1 |
|---|---|---|---|---|
| before | D | D | matched | - |
| late-acsc, unknown | D | D+1 | `missing_posting` | `missing_on_rail` |
| late-rjct | none | none | - | - |
| dropped | D+1 | D+1 | - | matched |
| rail-first | D+1 | D | `missing_on_rail` | `missing_posting` |

So a payment the two dated differently is two breaks, though no money is
missing. They stay open after D is reconciled again. Each proposes a suspense
posting; the two amounts cancel, and nothing is posted without staff
approval. Approving only one of the two would misstate the suspense account
(decision 14).

**OpenBao in the harness.** Both scenarios use one real OpenBao container,
compose's image, started by `deploy/openbao`'s own `entrypoint.sh` and
`init.sh`, with their transit key and `ledger-seal` policy, and tokens made
for the run. The ledger service signs in `CloseBusinessDay` and in its
day-close job, as `cmd/ledger` wires them. The connection is plain HTTP on
the loopback, and the server is OpenBao's dev mode, as in compose. Two other
users of OpenBao transit still have in-memory stand-ins here: the customers
service's PII key, and the cards token vault in both p7 scenarios.

The scenarios call the services' packages through the seams the commands
use; they do not run the `cmd/eod` binary. `cmd/eod` wires the same steps
from its environment: `CloseBusinessDay` over `EOD_TLS_*`, the product engine
from `PRODUCT_BOOK_FILE`, the reconciler from `RECON_DATABASE_URL`.

## Not here yet

The AML agent (PR #156) and its evaluation, the console and Kong in front of
the staff API (#148, #151, #174), and the browser test are not covered.

Reconciliation runs in p8-midnight, over date skew only. Reconciliation
against camt.053 with planted breaks (P3.9) and the mTLS-refusal evidence are
separate tasks.

Not covered by p8-midnight: end of day running after the settlement has
already posted on D+1, inbound payments and returns across the close, month
end with a payment in flight, a real midnight (the days are moved, the clock
is not), and staff approving the skew's suspense items.
