// Package rail is a simulated instant-payment rail that stands between
// banks. It exists so that Mizan's payment saga, reconciliation and proof
// harness (ADR-008 scenarios 6 to 8) can meet a counterparty that misbehaves
// on demand.
//
// # Transport
//
// Participants call the rail over HTTPS with mutual TLS (Handler). The body
// is the bare ISO 20022 XML of internal/iso20022:
//
//	POST /v1/pacs008          submit a credit transfer; answered 202, processed async
//	POST /v1/pacs004          return a settled transfer (from the creditor's bank)
//	GET  /v1/camt053?account=<IBAN>&date=<YYYY-MM-DD>   statement of settled entries
//
// The rail answers asynchronously by POSTing to each participant's callback
// URL (also mutual TLS, the rail presenting its own certificate): pacs.002
// status reports to the sender, pacs.008 to the receiving bank once settled,
// pacs.004 to the original sender after a return. A caller tells the
// messages apart by their XML namespace.
//
// A caller is the participant whose certificate name (Common Name) it
// presents; it may only send as, and read statements of, its own BIC.
//
// # Semantics
//
// Settlement is instant and final once ACSC. The rail keeps its own record
// of what settled (entries per account, net position per participant);
// camt.053 statements are generated from that record alone. A UETR is
// idempotent: resubmitting it never settles twice, and re-delivers the final
// status. A resubmission with different content is refused (409).
//
// # Faults
//
// The control API (ControlHandler, bound to 127.0.0.1 by cmd/rail) installs
// fault rules per participant, per UETR, or both, and a request can carry
// its own through the X-Rail-Fault header. Every fault that lands is
// counted (Counters, GET /faults). Randomness comes from one seeded source,
// so a sequential run with the same seed and requests repeats exactly.
//
// # Not simulated
//
// Liquidity beyond a simple per-participant debit cap, fees, FX, cut-off
// times, message signatures, the business application header, scheme rules
// beyond the reason codes below, and callback retries.
package rail
