// Package cardnet is a simulated card network that stands between merchants
// (through their acquirer) and the issuer, which is Mizan. It exists so that
// card processing (phase 7) and the proof harness (ADR-008, refund then
// chargeback) meet a counterparty that misbehaves on demand. It mirrors
// internal/rail: a mutual-TLS participant side, a loopback-only control API
// with seeded faults and counters, a business date, in-memory state.
//
// # Transport to the issuer
//
// The network is the TLS client. For every exchange it opens a connection
// to the issuer's framed TCP listener (TLS 1.3, client certificates both
// ways), presenting the "simulators" certificate and requiring the issuer's
// certificate to carry the issuer's service name (default "cards"). A frame
// is a 2-byte big-endian length and one ISO 8583-style message
// of internal/iso8583 (WriteFrame, ReadFrame); length 0 or over
// iso8583.MaxMessageSize is refused. One connection carries one request and,
// for a request MTI, its response. Advices carry no response in the
// profile, so the network sends one and waits for the issuer to close the
// connection (which the issuer should do once it has read the frame), so
// that frames reach it in the order they were sent.
//
// # One card journey, message by message
//
//	authorise      0100  ->  0110 (field 39, field 38 auth code)
//	capture        0220  advice, fields 38 and 90 (the 0100's MTI, STAN, time,
//	               acquirer); partial or several, up to the authorised amount,
//	               each with its own STAN, all with the 0100's RRN
//	reversal       0400  ->  0410; releases some or all of the hold that is
//	               not captured (a merchant's void, or the rest after a
//	               partial capture)
//	refund         0200 with processing code 200000 (return of goods, the
//	               credit side of ISO 8583's financial request), field 90 to
//	               the 0100, its own STAN and RRN  ->  0210. The profile has
//	               no 0220/0420 credit or 1xxx messages, so 0200 is the
//	               nearest financial message that expects an answer.
//	chargeback     not an ISO 8583 frame: the profile has no dispute message
//	               (1xxx/14xx are unsupported and field 25/72 style reason
//	               data is not in the field table). The network POSTs
//	               ChargebackNotice JSON to the issuer's /v1/chargebacks over
//	               mutual TLS. It carries no card number.
//
// Authorisation expiry is a business-date rule: an authorisation can be
// captured through ExpiresOn (the date it was made plus ValidityDays). The
// network sends no message when one expires: the issuer expires its own
// hold. The network refuses a later capture unless the capture_after_expiry
// fault is on.
//
// # Stand-in
//
// If the issuer does not answer a 0100 within the timeout, the network
// decides for it: approve when the amount is within StandInLimit, otherwise
// do-not-honour (05). It sends a 0120 advice carrying the decision (same
// STAN, RRN and time as the 0100) and, when ReverseOnTimeout is on, a 0400
// for the 0100 straight after. The issuer's late 0110, if it was sent, is
// never read. Only a timeout stands in: a refused connection, a failed
// handshake or a bad answer is an error to the control caller (502) and
// leaves no authorisation behind.
//
// # Cards and the PAN
//
// The vault stand-in maps a token to a test PAN (Luhn-valid, 400000 prefix
// only). The PAN lives in memory, is sent only in field 2, and appears in no
// log, API response or message record: everything prints through the
// masking types of iso8583. The token is the control API's handle for a
// card, not Mizan's token; Mizan tokenises at its own edge.
//
// # Duplicates
//
// The network delivers duplicates when told to and never dedupes for the
// issuer. It compares the issuer's two answers to a duplicate 0100 and
// counts a difference (duplicate_mismatch).
//
// # Faults
//
// Rules (POST /faults) are consumed by the first matching operation and
// counted (GET /faults): issuer_timeout, duplicate_auth, duplicate_capture,
// capture_before_auth, capture_after_expiry, reversal_races_capture,
// chargeback_after_refund. See the Mode constants. A race is sequential
// delivery in an order set by the rule, or by the seeded source when not
// set, so a run repeats with the same seed.
//
// # Not simulated
//
// Interchange, fees, settlement files and net settlement, multi-currency
// conversion, 3-D Secure, PIN and EMV cryptograms, MACs, incremental or
// extended authorisations, tips, representment and arbitration, chargeback
// time limits, persistent connections and multiplexing, retries, and any
// real scheme's rules or reason codes. A refund the issuer declines is
// reported in the message log, not retried.
package cardnet
