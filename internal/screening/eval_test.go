package screening

import (
	"fmt"
	"testing"
)

// evalCase is one labelled screening case against the fixtures in testdata.
// want is the entry id the query truly is, or "" when it is truly nobody on
// the lists. All names are invented; the "near miss" cases share common first
// names (or generic names) with listed entries and must not match.
type evalCase struct {
	cat, name, dob, nat, want string
}

var evalCases = []evalCase{
	// exact
	{"exact", "Mohammed Tarvekh Belqadir", "", "", "1001"},
	{"exact", "Abdulrahman Qarnaby Sulvani", "", "", "1002"},
	{"exact", "Hussein Danerrak Mirzovan", "", "", "1003"},
	{"exact", "Yusuf Kalbeit Ostrekh", "", "", "1004"},
	{"exact", "Ahmad Nahrawen", "", "", "1005"},
	{"exact", "Khalid Vessarin Lutfazi", "", "", "1006"},
	{"exact", "Zorbex Trading LLC", "", "", "2001"},
	{"exact", "Salim Ardovane Quiretti", "", "", "3001"},
	{"exact", "Tariq Osmenti Valk", "", "", "3003"},
	{"exact", "Dmitrel Vostrakin", "", "", "1011"},
	// transliteration variants
	{"translit", "Muhammad Tarvekh Belqadir", "", "", "1001"},
	{"translit", "Mohamed Tarvekh Belqadir", "", "", "1001"},
	{"translit", "Mohamad Tarvekh Belqadir", "", "", "1001"},
	{"translit", "Abd al-Rahman Qarnaby Sulvani", "", "", "1002"},
	{"translit", "Abdul Rahman Qarnaby Sulvani", "", "", "1002"},
	{"translit", "Hussain Danerrak Mirzovan", "", "", "1003"},
	{"translit", "Husain Danerrak Mirzovan", "", "", "1003"},
	{"translit", "Yousef Kalbeit Ostrekh", "", "", "1004"},
	{"translit", "Youssef Kalbeit Ostrekh", "", "", "1004"},
	{"translit", "Ahmed Nahrawen", "", "", "1005"},
	{"translit", "Khaled Vessarin Lutfazi", "", "", "1006"},
	{"translit", "Umar Harbeen Zorvak", "", "", "1007"},
	{"translit", "Ebrahim Qelmarod", "", "", "1008"},
	{"translit", "Mahmoud Tessaly Brinkov Dalvani", "", "", "1009"},
	// reordered
	{"reorder", "Belqadir Mohammed Tarvekh", "", "", "1001"},
	{"reorder", "Sulvani Qarnaby Abdulrahman", "", "", "1002"},
	{"reorder", "Mirzovan, Hussein Danerrak", "", "", "1003"},
	{"reorder", "Nahrawen Ahmad", "", "", "1005"},
	{"reorder", "Lutfazi Khalid Vessarin", "", "", "1006"},
	{"reorder", "Quiretti Salim Ardovane", "", "", "3001"},
	{"reorder", "Zorvak Omar Harbeen", "", "", "1007"},
	{"reorder", "Demerhan Layla", "", "", "3002"},
	// missing middle name
	{"middle", "Mohammed Belqadir", "", "", "1001"},
	{"middle", "Hussein Mirzovan", "", "", "1003"},
	{"middle", "Yusuf Ostrekh", "", "", "1004"},
	{"middle", "Khalid Lutfazi", "", "", "1006"},
	{"middle", "Mahmud Dalvani", "", "", "1009"},
	{"middle", "Salim Quiretti", "", "", "3001"},
	{"middle", "Fatima Quivari", "", "", "1010"},
	{"middle", "Omar Zorvak", "", "", "1007"},
	// typos
	{"typo", "Mohammed Tarvekh Belqadar", "", "", "1001"},
	{"typo", "Hussein Danerak Mirzovan", "", "", "1003"},
	{"typo", "Yusuf Kalbiet Ostrekh", "", "", "1004"},
	{"typo", "Khalid Vesarin Lutfazi", "", "", "1006"},
	{"typo", "Fatima Orsanel Quivary", "", "", "1010"},
	{"typo", "Dmitrel Vostrakyn", "", "", "1011"},
	{"typo", "Layla Demerhen", "", "", "3002"},
	{"typo", "Hasan Wolfram Teyrek", "", "", "1012"},
	{"typo", "Ibrahim Qelmarud", "", "", "1008"},
	// aliases
	{"alias", "Abu Tarvekh", "", "", "1001"},
	{"alias", "M. Belqadir", "", "", "1001"},
	{"alias", "Husseyn Danerrak", "", "", "1003"},
	{"alias", "Tarek Valk", "", "", "3003"},
	// entities
	{"entity", "Zorbex Trading", "", "", "2001"},
	{"entity", "Zorbex General Trading", "", "", "2001"},
	{"entity", "Qaltimar Holdings", "", "", "2002"},
	{"entity", "Nahrawen Shipping Co", "", "", "2003"},
	{"entity", "Velmora Exchange House", "", "", "2004"},
	{"entity", "Zorbex Tradng LLC", "", "", "2001"},
	// secondary factors on true matches
	{"secondary", "Mohammed Belqadir", "1971-03-14", "Norvania", "1001"},
	{"secondary", "Yusuf Ostrekh", "1975", "Valdoran", "1004"},
	// near misses: common first names, generic names, wrong secondary data
	{"nearmiss", "Mohammed Rashid Khan", "", "", ""},
	{"nearmiss", "Mohammed Al Mansoori", "", "", ""},
	{"nearmiss", "Mohammed Tarek Haddad", "", "", ""},
	{"nearmiss", "Hussein Ali Saeed", "", "", ""},
	{"nearmiss", "Yusuf Karim Nasser", "", "", ""},
	{"nearmiss", "Ahmad Said", "", "", ""},
	{"nearmiss", "Khalid Al Zaabi", "", "", ""},
	{"nearmiss", "Omar Farooq Sheikh", "", "", ""},
	{"nearmiss", "Ibrahim Saleh", "", "", ""},
	{"nearmiss", "Abdul Rahman Qasim Haddad", "", "", ""},
	{"nearmiss", "Fatima Hassan Ali", "", "", ""},
	{"nearmiss", "Layla Ahmed Karim", "", "", ""},
	{"nearmiss", "Hassan Ali Teymour", "", "", ""},
	{"nearmiss", "Ahmad Rashid", "", "", ""},
	{"nearmiss", "Mahmud Khalil Ansari", "", "", ""},
	{"nearmiss", "Salim Haddad", "", "", ""},
	{"nearmiss", "Noor Ahmed", "", "", ""},
	{"nearmiss", "John Smith", "", "", ""},
	{"nearmiss", "Maria Garcia", "", "", ""},
	{"nearmiss", "Priya Nair", "", "", ""},
	{"nearmiss", "Zorba Fisheries LLC", "", "", ""},
	{"nearmiss", "Velmore Hotels", "", "", ""},
	{"nearmiss", "Qalat Holdings FZE", "", "", ""},
	{"nearmiss", "Mohammed Belqadir", "1950-01-01", "Kestria", ""}, // same name, clearly different person
	{"nearmiss", "John Smith", "1971-03-14", "Norvania", ""},
}

type tally struct{ tp, fp, fn, tn int }

func (t tally) prec() float64 {
	if t.tp+t.fp == 0 {
		return 1
	}
	return float64(t.tp) / float64(t.tp+t.fp)
}
func (t tally) rec() float64 {
	if t.tp+t.fn == 0 {
		return 1
	}
	return float64(t.tp) / float64(t.tp+t.fn)
}

// evaluate runs the cases whose index parity matches half (0 = tune half,
// 1 = report half) and returns tallies at "strong" and "potential or above".
func evaluate(t *testing.T, s *Screener, half int) (strong, pot tally, miss []string) {
	for i, c := range evalCases {
		if i%2 != half {
			continue
		}
		rs, err := s.Screen(Query{Name: c.name, DateOfBirth: c.dob, Nationality: c.nat})
		if err != nil {
			t.Fatalf("case %d: %v", i, err)
		}
		band, id := BandClear, ""
		if len(rs) > 0 {
			band, id = rs[0].Band, rs[0].EntryID
		}
		for _, x := range []struct {
			tl *tally
			b  Band
		}{{&strong, BandStrong}, {&pot, BandPotential}} {
			predicted := band >= x.b
			switch {
			case c.want != "" && predicted && id == c.want:
				x.tl.tp++
			case c.want != "" && predicted: // matched the wrong entry: wrong and missed
				x.tl.fp++
				x.tl.fn++
			case c.want != "":
				x.tl.fn++
			case predicted:
				x.tl.fp++
			default:
				x.tl.tn++
			}
		}
		if (c.want != "") != (band >= BandPotential) || (c.want != "" && id != c.want) {
			miss = append(miss, fmt.Sprintf("#%d [%s] want=%q got id=%q band=%s", i, c.cat, c.want, id, band))
		}
	}
	return
}

// recallFloor is the minimum recall for true matches at potential or above on
// the report half. The measured value is printed by the test.
const recallFloor = 0.95

// precisionFloor guards against a threshold change that floods analysts.
const precisionFloor = 0.90

func TestEvaluation(t *testing.T) {
	if len(evalCases) < 60 {
		t.Fatalf("need at least 60 labelled cases, have %d", len(evalCases))
	}
	s := newTestScreener(t)
	pos := 0
	for _, c := range evalCases {
		if c.want != "" {
			pos++
		}
	}
	t.Logf("cases=%d (matches=%d, non-matches=%d); defaults: potential=%.2f strong=%.2f",
		len(evalCases), pos, len(evalCases)-pos, s.cfg.Potential, s.cfg.Strong)
	var reportPot tally
	for half, label := range []string{"TUNE half (even indexes, used to choose thresholds)", "REPORT half (odd indexes, not used for tuning)"} {
		st, po, miss := evaluate(t, s, half)
		t.Logf("%s", label)
		t.Logf("  band        TP  FP  FN  TN  precision  recall")
		t.Logf("  strong      %2d  %2d  %2d  %2d  %.3f      %.3f", st.tp, st.fp, st.fn, st.tn, st.prec(), st.rec())
		t.Logf("  potential+  %2d  %2d  %2d  %2d  %.3f      %.3f", po.tp, po.fp, po.fn, po.tn, po.prec(), po.rec())
		for _, m := range miss {
			t.Logf("  miss: %s", m)
		}
		if half == 1 {
			reportPot = po
		}
	}
	if r := reportPot.rec(); r < recallFloor {
		t.Errorf("report-half recall at potential or above %.3f below floor %.2f", r, recallFloor)
	}
	if p := reportPot.prec(); p < precisionFloor {
		t.Errorf("report-half precision at potential or above %.3f below floor %.2f", p, precisionFloor)
	}
}
