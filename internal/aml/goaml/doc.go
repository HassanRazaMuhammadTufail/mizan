// Package goaml builds goAML-style Suspicious Transaction / Activity Reports
// (STR/SAR) for the compliance officer, and enforces the draft, approve,
// export workflow around them.
//
// # Not validated, not accepted
//
// The output has NOT been checked against the UAE FIU's schema, of which no
// public copy was found. It does not validate against the public one it was
// compared with (Luxembourg's, goAML 5.0.2): element names, order and nesting
// follow that schema, but mandatory data Mizan does not hold is missing and
// code lists differ by country. No XSD is vendored.
// docs/design/goaml-export.md lists every finding. Nothing here has been
// submitted to, or accepted by, the UAE FIU or any regulator. It is a
// goAML-style file for a portfolio project.
//
// # Amounts, dates, privacy
//
// Amounts are int64 fils (AED, two decimals), formatted with integer
// arithmetic only. Dates are xs:dateTime without a zone suffix, in Asia/Dubai
// wall-clock time (UTC+4). IBANs are parsed and only the masked form
// (AE07****3456) is ever written. Validation errors name the field, never the
// value.
package goaml
