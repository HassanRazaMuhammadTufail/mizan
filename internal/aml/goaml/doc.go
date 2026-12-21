// Package goaml builds goAML-style Suspicious Transaction / Activity Reports
// (STR/SAR) for the compliance officer, and enforces the draft, approve,
// export workflow around them.
//
// # Not validated, not accepted
//
// The goAML XSD is NOT vendored and the output is NOT validated against the
// UAE FIU's schema. Element names and order follow the publicly documented
// goAML XML shape as the author understands it (see docs/design/goaml-export.md
// for the sources). Nothing here has been submitted to, or accepted by, the
// UAE FIU or any regulator. It is a goAML-style file for a portfolio project.
//
// # Amounts, dates, privacy
//
// Amounts are int64 fils (AED, two decimals), formatted with integer
// arithmetic only. Dates are xs:dateTime without a zone suffix, in Asia/Dubai
// wall-clock time (UTC+4). IBANs are parsed and only the masked form
// (AE07****3456) is ever written. Validation errors name the field, never the
// value.
package goaml
