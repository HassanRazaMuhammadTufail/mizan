package screening

import (
	"fmt"
	"math/rand"
	"testing"
)

var syll = []string{"za", "ar", "kon", "bel", "qa", "dir", "tav", "rish", "sul", "van", "dan", "er", "rak", "mir", "kal", "beit", "ost", "rekh", "nah", "ra", "wen", "ves", "lut", "faz"}
var firsts = []string{"Mohammed", "Ahmad", "Hussein", "Yusuf", "Khalid", "Omar", "Ibrahim", "Hassan", "Mahmud", "Ali", "Fatima", "Layla"}

func genWord(r *rand.Rand) string {
	n := 2 + r.Intn(3)
	w := ""
	for i := 0; i < n; i++ {
		w += syll[r.Intn(len(syll))]
	}
	return w
}

// genEntries builds n synthetic entries, each with a primary name of two or
// three tokens and one alias.
func genEntries(tb testing.TB, n int) []Entry {
	r := rand.New(rand.NewSource(1)) //nolint:gosec // deterministic benchmark data
	out := make([]Entry, 0, n)
	for i := 0; i < n; i++ {
		prim := fmt.Sprintf("%s %s %s", firsts[r.Intn(len(firsts))], genWord(r), genWord(r))
		alias := fmt.Sprintf("%s %s", genWord(r), genWord(r))
		pt, err := Normalise(prim)
		if err != nil {
			tb.Fatal(err)
		}
		at, err := Normalise(alias)
		if err != nil {
			tb.Fatal(err)
		}
		out = append(out, Entry{
			ID: fmt.Sprintf("g%06d", i), List: "UN", Kind: KindIndividual,
			Names: []Name{{Tokens: pt, Quality: QualityPrimary}, {Tokens: at, Quality: QualityLow}},
			DOBs:  []DOB{{Year: 1950 + r.Intn(50)}},
		})
	}
	return out
}

func BenchmarkScreen10kMiss(b *testing.B) {
	s, _ := NewScreener(genEntries(b, 10_000), DefaultConfig())
	q := Query{Name: "Mohammed Tarek Haddad", DateOfBirth: "1971-03-14"}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := s.Screen(q); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkScreen10kHit(b *testing.B) {
	es := genEntries(b, 10_000)
	name := ""
	for _, t := range es[5000].Names[0].Tokens {
		name += t + " "
	}
	s, _ := NewScreener(es, DefaultConfig())
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		rs, err := s.Screen(Query{Name: name})
		if err != nil || len(rs) == 0 || rs[0].EntryID != "g005000" {
			b.Fatal(err, rs)
		}
	}
}

func BenchmarkJaroWinkler(b *testing.B) {
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		JaroWinkler("belqadir", "belqadar")
	}
}

func BenchmarkNormalise(b *testing.B) {
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if _, err := Normalise("Abd al-Rahman Qarnaby Sulvani"); err != nil {
			b.Fatal(err)
		}
	}
}
