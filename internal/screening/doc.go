// Package screening is a standalone sanctions and PEP name-matching engine.
//
// It loads a list in the structure of the UN Security Council consolidated
// list XML and a small PEP list in CSV, normalises names, and scores a query
// name against every entry with a per-token Jaro-Winkler token-set
// comparison. Date of birth and nationality adjust a score but can never
// create a match alone.
//
// The engine is pure: no I/O after loading, no logging, and no raw names in
// errors. Explanations in Result carry normalised tokens and are meant for
// the calling service only; callers must not log or forward them to
// customers (tipping-off, ADR 007 section 4; names are PII, section 3).
//
// Arabic script is not supported. Normalise rejects it with ErrArabicScript
// rather than transliterating it badly; callers supply the Latin rendering
// (the lists carry one).
package screening
