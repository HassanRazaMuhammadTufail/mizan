package iso20022

import (
	"strings"
	"unicode"
)

// MaxNameLength is the length of a party name (Max140Text), in characters
// as the validators count them: Unicode code points (runes).
const MaxNameLength = max140

// minWordCut is the shortest result a cut at a word boundary may leave;
// below it TruncateName hard-cuts at MaxNameLength instead.
const minWordCut = 100

// TruncateName returns a name that fits Max140Text, and whether it had to
// be shortened (issue #168: the stored legal name may be up to 200
// characters, the pacs.008 Dbtr/Nm only 140). The input is a normalised
// name: valid UTF-8, single spaces between words, none at either end. The
// rule, in characters (runes, as checkText counts them):
//
//  1. 140 characters or fewer: returned unchanged.
//  2. Otherwise, at a word boundary: drop everything from the last
//     whitespace among characters 101 to 141 on, which keeps the whole
//     words of the first 140 characters, at least 100 of them. With no such
//     whitespace, hard-cut after character 140.
//  3. Never split a combining mark (Unicode category M) from its base: while
//     the first dropped character is a combining mark, move the cut one
//     character earlier, so the base goes with its marks.
//  4. Trim trailing whitespace and separator punctuation (, ; : / & and the
//     Arabic comma and semicolon, and any dash, category Pd).
//  5. If nothing is left (a name of only marks or separators), hard-cut after
//     character 140 and trim trailing whitespace only.
//
// The result is never longer than 140 characters and, for a name with a
// non-space character among its first 140, never empty.
func TruncateName(s string) (string, bool) {
	r := []rune(s)
	if len(r) <= MaxNameLength {
		return s, false
	}
	cut := MaxNameLength
	for i := MaxNameLength; i >= minWordCut; i-- {
		if unicode.IsSpace(r[i]) {
			cut = i
			break
		}
	}
	for cut > 0 && unicode.Is(unicode.M, r[cut]) {
		cut--
	}
	out := strings.TrimRightFunc(string(r[:cut]), isTrailingSeparator)
	if out == "" {
		out = strings.TrimRightFunc(string(r[:MaxNameLength]), unicode.IsSpace)
	}
	return out, true
}

func isTrailingSeparator(c rune) bool {
	switch c {
	case ',', ';', ':', '/', '&', '\u060C', '\u061B':
		return true
	}
	return unicode.IsSpace(c) || unicode.Is(unicode.Pd, c)
}
