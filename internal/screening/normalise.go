package screening

import (
	"errors"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Errors returned by Normalise. None of them embeds the offending input.
var (
	ErrEmptyName     = errors.New("screening: name has no usable tokens")
	ErrNameTooLong   = errors.New("screening: name too long")
	ErrTooManyTokens = errors.New("screening: name has too many tokens")
	ErrArabicScript  = errors.New("screening: Arabic script is not supported, supply the Latin spelling")
)

const (
	// MaxNameBytes bounds the length of any single name accepted.
	MaxNameBytes = 512
	// MaxTokens bounds the tokens in one normalised name.
	MaxTokens = 16
)

var foldTable = map[rune]string{}

func init() {
	for _, p := range [][2]string{
		{"àáâãäåāăą", "a"}, {"çćĉċč", "c"}, {"ďđ", "d"}, {"èéêëēĕėęě", "e"},
		{"ĝğġģ", "g"}, {"ĥħ", "h"}, {"ìíîïĩīĭįı", "i"}, {"ĵ", "j"}, {"ķ", "k"},
		{"ĺļľŀł", "l"}, {"ñńņňŉ", "n"}, {"òóôõöøōŏő", "o"}, {"ŕŗř", "r"},
		{"śŝşš", "s"}, {"ţťŧ", "t"}, {"ùúûüũūŭůűų", "u"}, {"ŵ", "w"},
		{"ýÿŷ", "y"}, {"źżž", "z"}, {"ß", "ss"}, {"æ", "ae"}, {"œ", "oe"}, {"þ", "th"},
	} {
		for _, r := range p[0] {
			foldTable[r] = p[1]
		}
	}
}

// variants maps common transliteration spellings to one canonical token.
// It is deliberately small; fuzzy matching covers the long tail.
var variants = map[string]string{
	"mohammed": "muhammad", "mohamed": "muhammad", "mohamad": "muhammad",
	"mohammad": "muhammad", "muhammed": "muhammad", "mohd": "muhammad", "mhd": "muhammad",
	"abdulla": "abdullah", "abdallah": "abdullah",
	"yousef": "yusuf", "youssef": "yusuf", "yusef": "yusuf", "yousuf": "yusuf", "youssouf": "yusuf",
	"hussain": "hussein", "husain": "hussein", "hosein": "hussein", "husein": "hussein",
	"ahmed": "ahmad", "umar": "umar", "omar": "umar",
	"osama": "usama", "khaled": "khalid", "mahmoud": "mahmud", "mahmood": "mahmud",
	"ebrahim": "ibrahim", "hasan": "hassan",
	"abdurrahman": "abdulrahman", "abdelrahman": "abdulrahman", "abdalrahman": "abdulrahman",
	"abubakar": "abubakr", "abobakr": "abubakr",
}

// legalForms are company suffixes ignored when other tokens remain.
var legalForms = map[string]bool{
	"llc": true, "ltd": true, "limited": true, "fze": true, "fzco": true, "fzc": true,
	"inc": true, "co": true, "company": true, "pjsc": true, "jsc": true, "est": true,
	"corp": true, "corporation": true,
}

// Normalise turns a display name into canonical tokens: case folded,
// diacritics and punctuation removed, spaces collapsed, Arabic particles
// handled (al/el/bin/ibn/bint dropped; abu and abd/abdul/abdel joined to the
// following token, so "Abd al-Rahman" and "Abdul Rahman" both become
// "abdulrahman"), transliteration variants mapped to one spelling and
// company suffixes (LLC, Ltd...) dropped.
//
// Arabic script input is rejected with ErrArabicScript. Particles glued to a
// name ("Alhashimi", "Binrashid") are not split.
func Normalise(name string) ([]string, error) {
	if len(name) > MaxNameBytes {
		return nil, ErrNameTooLong
	}
	var sb strings.Builder
	sb.Grow(len(name))
	for _, r := range name {
		if r == utf8.RuneError {
			sb.WriteByte(' ')
			continue
		}
		if isArabic(r) {
			return nil, ErrArabicScript
		}
		r = unicode.ToLower(r)
		switch {
		case r == '\'' || r == '’' || r == '‘' || r == 'ʿ' || r == 'ʾ' || r == 'ʻ' || r == 'ʼ' || r == '`' || r == '´':
			// apostrophes and ayn/hamza marks join the letters around them
		case unicode.Is(unicode.Mn, r):
			// combining marks from decomposed input
		case foldTable[r] != "":
			sb.WriteString(foldTable[r])
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			sb.WriteRune(r)
		default:
			sb.WriteByte(' ')
		}
	}
	raw := strings.Fields(sb.String())
	toks := make([]string, 0, len(raw))
	for i := 0; i < len(raw); i++ {
		t := raw[i]
		switch t {
		case "al", "el", "bin", "ibn", "bint", "ben":
			continue
		case "abu", "abou", "abd", "abdul", "abdel", "abdal", "abdu", "abdur":
			j := i + 1
			for j < len(raw) && (raw[j] == "al" || raw[j] == "el") {
				j++
			}
			if j >= len(raw) {
				toks = append(toks, canonical(t))
				continue
			}
			next := raw[j]
			i = j
			if t == "abu" || t == "abou" {
				toks = append(toks, canonical("abu"+next))
			} else if next == "allah" || next == "ullah" {
				toks = append(toks, "abdullah")
			} else {
				toks = append(toks, canonical("abdul"+next))
			}
		default:
			toks = append(toks, canonical(t))
		}
	}
	kept := toks[:0:0]
	for _, t := range toks {
		if !legalForms[t] {
			kept = append(kept, t)
		}
	}
	if len(kept) > 0 {
		toks = kept
	}
	if len(toks) == 0 {
		return nil, ErrEmptyName
	}
	if len(toks) > MaxTokens {
		return nil, ErrTooManyTokens
	}
	return toks, nil
}

func canonical(t string) string {
	if len(t) > 5 && (strings.HasPrefix(t, "abdel") || strings.HasPrefix(t, "abdal")) {
		t = "abdul" + t[5:]
	}
	if c, ok := variants[t]; ok {
		return c
	}
	return t
}

func isArabic(r rune) bool {
	return (r >= 0x0600 && r <= 0x06FF) || (r >= 0x0750 && r <= 0x077F) ||
		(r >= 0x08A0 && r <= 0x08FF) || (r >= 0xFB50 && r <= 0xFDFF) || (r >= 0xFE70 && r <= 0xFEFF)
}
