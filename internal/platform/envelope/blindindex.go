package envelope

import (
	"context"
	"errors"
	"strings"
)

// An Emirates ID number is 15 digits, usually written 784-YYYY-NNNNNNN-C:
// 784 (the UAE's ISO 3166 numeric code), four digits that are commonly
// described as the holder's year of birth, a seven-digit serial and a final
// check digit.
//
// NormaliseEmiratesID checks the format only. The check digit is widely
// reported to be a Luhn digit, but we have no official ICP specification to
// confirm it, so it is not validated: a number with a wrong check digit and
// the right shape is accepted. The year group is not checked for
// plausibility either.

// emiratesIDLen is the number of digits in an Emirates ID number.
const emiratesIDLen = 15

// ErrEmiratesID means a value is not in an Emirates ID number format.
var ErrEmiratesID = errors.New("not an Emirates ID number (want 784-YYYY-NNNNNNN-C)")

// NormaliseEmiratesID returns the 15 ASCII digits of an Emirates ID number
// written as 784YYYYNNNNNNNC, or as 784-YYYY-NNNNNNN-C with hyphens or single
// spaces between all four groups, with surrounding whitespace ignored. Any
// other form, separators in other places, mixed separators, non-ASCII digits
// or a number not starting 784 is an error. The error never repeats the
// input.
func NormaliseEmiratesID(s string) (string, error) {
	s = strings.TrimSpace(s)
	switch len(s) {
	case emiratesIDLen:
	case emiratesIDLen + 3:
		sep := s[3]
		if (sep != '-' && sep != ' ') || s[8] != sep || s[16] != sep {
			return "", ErrEmiratesID
		}
		s = s[0:3] + s[4:8] + s[9:16] + s[17:18]
	default:
		return "", ErrEmiratesID
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return "", ErrEmiratesID
		}
	}
	if !strings.HasPrefix(s, "784") {
		return "", ErrEmiratesID
	}
	return s, nil
}

// Index is a blind index: HMAC-SHA256 of a normalised value under a key held
// in OpenBao (transit key customers-index), and the version of that key.
// Equal values give equal indexes under the same key version, so a customer
// can be found by Emirates ID with an equality lookup on the index, without
// decrypting any envelope. Store both fields; look up on both.
//
// The index is independent of the encryption key: rotating customers-pii
// leaves every index unchanged.
//
// Rotating the index key changes the index. After
// bao write -f transit/keys/customers-index/rotate, new indexes come out
// under the new version and no longer equal the stored ones. The migration:
//  1. Before rotating, make lookups compute the index under every version
//     still in use (EmiratesIDIndexAt with each stored version) and match any.
//  2. Rotate. New and updated records get the new version.
//  3. Backfill: for each old record, decrypt the ID, compute
//     EmiratesIDIndex, and store the new index and version.
//  4. When no record has an old version, drop the extra lookups and have an
//     operator raise customers-index's minimum usable version so the old
//     key versions can no longer be used.
//
// Uniqueness of Emirates IDs cannot rest on the index during steps 2 and 3,
// since one number can have indexes under two versions; enforce it in the
// application across versions until the backfill is done.
//
// An index is a pseudonym, not encryption: anyone who can ask OpenBao for
// HMACs can test a guessed number, and Emirates IDs have little entropy.
// That is why the key stays in OpenBao and only the customers token may use
// it.
type Index struct {
	KeyVersion int
	MAC        []byte // 32 bytes
}

// emiratesIDLabel separates Emirates ID indexes from any other field indexed
// with the same key.
const emiratesIDLabel = "mizan/blind-index/emirates-id/v1\x00"

// EmiratesIDIndex normalises id and returns its blind index under the
// latest version of the index key.
func EmiratesIDIndex(ctx context.Context, h Hasher, id string) (Index, error) {
	return EmiratesIDIndexAt(ctx, h, id, 0)
}

// EmiratesIDIndexAt is EmiratesIDIndex under a given version of the index
// key (0 for the latest), for lookups while an index key rotation is being
// migrated.
func EmiratesIDIndexAt(ctx context.Context, h Hasher, id string, keyVersion int) (Index, error) {
	if h == nil {
		return Index{}, errors.New("envelope: no hasher")
	}
	n, err := NormaliseEmiratesID(id)
	if err != nil {
		return Index{}, err
	}
	in := make([]byte, 0, len(emiratesIDLabel)+len(n))
	in = append(in, emiratesIDLabel...)
	in = append(in, n...)
	defer zero(in)
	v, mac, err := h.HMAC(ctx, in, keyVersion)
	if err != nil {
		return Index{}, err
	}
	return Index{KeyVersion: v, MAC: mac}, nil
}
