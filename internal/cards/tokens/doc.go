// Package tokens is Mizan's card token vault stand-in (P7.3): it replaces a
// card number (PAN) with a random token at the cards service's network edge,
// so nothing past the edge ever holds a number. See
// docs/design/card-tokens.md for the design and for what is demo-grade.
//
// Mizan is the issuer, and only test numbers in the simulated network's
// range (DefaultBIN, Luhn-valid) are accepted. This package makes no PCI DSS
// claim.
//
//   - Tokens are "ctk_" and 128 random bits in hex, never derived from the
//     number. One number has one token: a blind index (HMAC-SHA256 under
//     OpenBao transit key cards-index) finds it again.
//   - The number and expiry are stored only as an envelope
//     (internal/platform/envelope): AES-256-GCM under a per-row data key
//     wrapped by transit key cards-pan, with the token in the AAD.
//   - The vault has two sides with different rights. Tokenizer (Tokenize,
//     Lookup, Masked) can create envelopes but never open one. Detokenizer
//     (Detokenize, Rewrap, Reindex) opens them. Each has its own OpenBao
//     policy (deploy/openbao/cards-tokenize-policy.hcl,
//     cards-detokenize-policy.hcl) and database role (SQL's grants).
//   - Numbers and expiries travel as iso8583.PAN and iso8583.Expiry, whose
//     fmt, slog and JSON output is masked; Card and Masked print masked too.
//     Logs carry the token and the outcome, never a number, its index or its
//     envelope. Errors never carry a number.
//
// Go strings cannot be cleared, so a number passed in as a string stays in
// memory until the garbage collector reuses it; byte buffers built from it
// (the envelope payload, the index input) are zeroed after use, best effort.
package tokens
