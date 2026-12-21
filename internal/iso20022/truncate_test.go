package iso20022

import (
	"strings"
	"testing"
	"unicode/utf8"
)

// words joins invented name parts with single spaces until the result is
// exactly n characters, padding the last part with 'a'.
func words(n int, parts ...string) string {
	var b strings.Builder
	for i := 0; ; i++ {
		p := parts[i%len(parts)]
		if b.Len() > 0 {
			if b.Len()+1 >= n {
				break
			}
			b.WriteByte(' ')
		}
		if b.Len()+len(p) >= n {
			b.WriteString(strings.Repeat("a", n-b.Len()))
			break
		}
		b.WriteString(p)
	}
	return b.String()
}

// TestTruncateName is issue #168: the rail-safe originator name, by the
// documented rule.
func TestTruncateName(t *testing.T) {
	acute := "\u0301" // COMBINING ACUTE ACCENT
	// 139 characters then "e" + combining accent at 140 and 141, then more.
	marks := strings.Repeat("x", 139) + "e" + acute + "zzzz"
	// Long Emirati-style name: given name, chain of "bin" patronymics, tribe.
	uae := strings.Repeat("Mohammed bin Rashid bin Saeed bin Maktoum bin Hasher ", 3) + "Al Maktoum"
	uaeHyphen := strings.Repeat("Abdulrahman Al-Shamsi ", 6) + "Al-Mansoori-Al-Dhaheri-Al-Nuaimi-Al-Kaabi-Al-Ketbi"

	cases := []struct {
		name, in, want string
		truncated      bool
	}{
		{"140 unchanged", strings.Repeat("a", 140), strings.Repeat("a", 140), false},
		{"short unchanged", "Shamsa Al Qubaisi", "Shamsa Al Qubaisi", false},
		{"141 one word hard-cut", strings.Repeat("a", 141), strings.Repeat("a", 140), true},
		{"200 single word hard-cut", strings.Repeat("b", 200), strings.Repeat("b", 140), true},
		{"141 words: last word dropped", strings.Repeat("a", 130) + " " + strings.Repeat("c", 10),
			strings.Repeat("a", 130), true},
		{"140 then a space: kept whole", strings.Repeat("a", 140) + " Hashimi", strings.Repeat("a", 140), true},
		{"word boundary too early: hard-cut", strings.Repeat("a", 90) + " " + strings.Repeat("d", 110),
			strings.Repeat("a", 90) + " " + strings.Repeat("d", 49), true},
		{"boundary keeps exactly 100", strings.Repeat("a", 100) + " " + strings.Repeat("e", 99),
			strings.Repeat("a", 100), true},
		{"trailing separators trimmed", strings.Repeat("a", 137) + ", -" + strings.Repeat("f", 60),
			strings.Repeat("a", 137), true},
		{"Arabic comma trimmed", strings.Repeat("a", 139) + "\u060C" + strings.Repeat("g", 60),
			strings.Repeat("a", 139), true},
		{"trailing spaces trimmed", strings.Repeat("a", 120) + "   " + strings.Repeat("h", 60),
			strings.Repeat("a", 120), true},
		{"combining mark not split", marks, strings.Repeat("x", 139), true},
		{"only marks: hard-cut", strings.Repeat(acute, 200), strings.Repeat(acute, 140), true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, tr := TruncateName(c.in)
			if got != c.want || tr != c.truncated {
				t.Fatalf("TruncateName = %q (%d), %v; want %q (%d), %v", got, utf8.RuneCountInString(got), tr,
					c.want, utf8.RuneCountInString(c.want), c.truncated)
			}
		})
	}

	// Names at the lengths customers accepts (up to 200): every result is
	// non-empty, at most 140, a prefix of the name, ends on a whole word for
	// multi-part names, and passes BuildCreditTransfer.
	inputs := []string{
		words(140, "Mariam", "Al", "Hashimi"), words(141, "Mariam", "Al", "Hashimi"),
		words(200, "Mariam", "Al", "Hashimi"), words(200, "Fatima", "bint", "Khalifa"),
		uae, uaeHyphen, strings.Repeat("z", 200), marks,
		strings.Repeat("Zoë ", 49) + "Zoë", // precomposed, non-ASCII
		strings.Repeat("e"+acute+"e"+acute+" ", 40)[:150],
		strings.Repeat("محمد بن راشد ", 15) + "آل مكتوم", // Arabic script
	}
	for _, in := range inputs {
		got, tr := TruncateName(in)
		n := utf8.RuneCountInString(got)
		if n == 0 || n > MaxNameLength || !strings.HasPrefix(in, got) || tr != (utf8.RuneCountInString(in) > MaxNameLength) {
			t.Errorf("TruncateName(%q) = %q (%d) %v", in, got, n, tr)
		}
		m := sampleTransfer(t)
		m.Debtor.Name = got
		if _, err := BuildCreditTransfer(m); err != nil {
			t.Errorf("BuildCreditTransfer with %q: %v", got, err)
		}
	}
	// Multi-part names are cut between words.
	for _, in := range []string{uae, uaeHyphen, words(200, "Mariam", "Al", "Hashimi"), words(200, "Fatima", "bint", "Khalifa")} {
		got, _ := TruncateName(in)
		if in[len(got)] != ' ' || utf8.RuneCountInString(got) < 100 {
			t.Errorf("TruncateName(%q) = %q: not cut at a word boundary", in, got)
		}
	}
	// Without truncation such names fail validation, which is the bug.
	m := sampleTransfer(t)
	m.Debtor.Name = uae
	if _, err := BuildCreditTransfer(m); err == nil {
		t.Fatal("a 200-character name passed Max140Text")
	}
}
