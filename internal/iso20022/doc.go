// Package iso20022 builds and parses the subset of ISO 20022 messages that
// Mizan exchanges with its simulated instant payment rail.
//
// Messages and versions (one version each; any other namespace is rejected):
//
//	pacs.008.001.08  FI to FI customer credit transfer (CreditTransfer)
//	pacs.002.001.10  FI to FI payment status report    (StatusReport)
//	pacs.004.001.09  payment return                    (PaymentReturn)
//	camt.053.001.08  bank to customer statement        (Statement)
//
// Each message is a typed Go struct plus a Build function (validate, then
// marshal) and a Parse function (harden, decode, validate). The business
// application header (head.001.001.02) is NOT used: each file is a bare
// Document.
//
// # Amounts
//
// Amounts are int64 minor units plus an ISO 4217 code, as in the ledger
// proto. The XML decimal is derived from the currency exponent (AED 2, KWD 3,
// JPY 0, ...) with integer arithmetic only. Negative amounts, more fraction
// digits than the exponent, and more than 18 total digits are rejected.
//
// # Errors and privacy
//
// Validation errors are *FieldError values naming the XML path of the first
// offending field (for example "FIToFICstmrCdtTrf/CdtTrfTxInf/DbtrAcct/Id/IBAN")
// and a fixed reason. They never contain field values, so names and IBANs do
// not reach logs. Structural failures wrap ErrSyntax, ErrTooLarge, ErrDoctype
// or ErrNamespace, also without input text.
//
// # Parsing hardening
//
// Input over MaxMessageSize is rejected, any DOCTYPE or other markup
// declaration (so no entity can be defined) is rejected explicitly, elements
// must all be in the expected namespace, and nesting depth is capped. Unknown
// child elements inside the message are ignored, not rejected, and a repeated
// leaf element keeps its last value; the supported fields are validated.
//
// # XSD validation
//
// The golden files in testdata are validated with xmllint against the
// official ISO 20022 schemas in testdata/xsd (TestXSDValidation; CI fails
// without xmllint). That shows the shape of these sample messages is right.
// It does not check every message the package can build, nor any market's
// usage rules (a clearing system's own restrictions on the standard), which
// a real counterparty would require.
//
// # Not supported
//
// Multiple transactions per message, postal addresses, charges other than
// SLEV, agent clearing-system identifiers, intermediary agents, pacs.002
// group-level status, camt.053 pagination, reversals, bank transaction codes,
// date-time entry dates (only dates), and XML signatures. All sample data in
// testdata is synthetic: names, BICs and IBANs are fictional.
package iso20022
