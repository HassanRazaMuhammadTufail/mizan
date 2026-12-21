// Package iso8583 encodes and decodes an ISO 8583:1987-style subset that
// Mizan uses to talk to its simulated card network.
//
// This is a simplified profile of the ISO 8583 message format. It is NOT a
// certified implementation of the standard, and it is NOT the specification
// of any card network or scheme: field usage, MTI choice and response codes
// are Mizan's own simplified profile, for the simulator only.
//
// # Wire format
//
// One message is: 4 ASCII digits of MTI, a 16 character ASCII hex primary
// bitmap (upper case), a further 16 characters of secondary bitmap when bit 1
// of the primary is set (which happens exactly when a field above 64 is
// present), then the present fields in ascending order. All data is ASCII.
// There is no length header; the caller frames messages. Decode takes exactly
// one complete message.
//
// # MTIs
//
//	0100 authorisation request      0110 authorisation response
//	0120 authorisation advice
//	0200 financial request          0210 financial response
//	0220 financial advice (used as the capture / clearing presentment)
//	0400 reversal request           0410 reversal response
//
// Advices (0120, 0220) carry no response MTI in this profile.
//
// # Fields
//
//	 2 PAN                  n..19 (LLVAR)   Luhn checked
//	 3 processing code      n6
//	 4 amount               n12             int64 minor units (see 49)
//	 7 transmission time    n10 MMDDhhmmss
//	11 STAN                 n6
//	12 local time           n6  hhmmss
//	13 local date           n4  MMDD
//	14 expiry               n4  YYMM
//	18 merchant category    n4
//	22 POS entry mode       n3
//	32 acquirer id          n..11 (LLVAR)
//	37 RRN                  an12
//	38 authorisation code   an6
//	39 response code        an2
//	41 terminal id          ans8  (space padded on the wire)
//	42 merchant id          ans15 (space padded)
//	43 merchant name/loc    ans40 (space padded)
//	49 currency             n3 numeric ISO 4217 (784 is AED)
//	90 original data        n42: MTI4 STAN6 time10 acquirer11 forwarder11
//
// # Amounts
//
// Field 4 is the amount in minor units of the field 49 currency, as the
// ledger holds it; the currency exponent (AED 2, KWD 3, JPY 0) is only used to
// render a decimal (FormatAmount). Negative and over 12 digit amounts and
// unknown currencies are rejected.
//
// # Card data and privacy
//
// Mizan never stores a PAN. The PAN is carried only so the simulated network
// boundary can be exercised. PAN and Expiry are distinct types whose fmt,
// slog and JSON output is always masked (first 6 and last 4 for a PAN, stars
// for an expiry); the only way to the digits is PAN.Reveal. Message prints
// through String, Format, GoString and LogValue, all of which mask the PAN and
// never print field 14. Errors are *FieldError values carrying a field number,
// its name and a fixed reason, never a field value.
//
// # Hardening
//
// Input over MaxMessageSize is rejected, every length is checked against the
// buffer before it is read, unknown fields and non-canonical encodings (lower
// case bitmap, padding-only values, a secondary bitmap with no secondary
// fields, trailing bytes) are rejected, so a message that decodes always
// re-encodes to the same bytes.
//
// # Not supported
//
// Binary (b) fields and so MACs (64/128) and PIN blocks (52), tracks 1 and 2
// (35, 45), additional amounts (54), EMV data (55), fields other than those
// above, BCD or EBCDIC encoding, bitmap in binary, length headers, network
// management (08xx) and file action messages, response MTIs for advices, and
// any real scheme's field usage. Test card numbers in this package are
// synthetic and Luhn-valid.
package iso8583
