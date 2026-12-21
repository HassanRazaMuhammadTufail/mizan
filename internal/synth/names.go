package synth

import "strings"

// Names are generated from syllable tables, so they look plausible but are
// not drawn from any list of real people. A candidate equal to a small
// denylist of very common real full names is rejected. Resemblance to a real
// person remains coincidence; the data is for tests only.
var (
	givenStart = []string{"Ar", "Bel", "Cal", "Dor", "El", "Fen", "Gal", "Hal", "Is", "Jor", "Kes", "Lav", "Mer", "Nor", "Ov", "Pel", "Quin", "Ras", "Sel", "Tav", "Ul", "Vor", "Wen", "Xan", "Yar", "Zel"}
	givenMid   = []string{"a", "e", "i", "o", "an", "en", "ar", "ir", "el", "av"}
	givenEnd   = []string{"a", "an", "dor", "en", "ia", "ir", "is", "la", "mir", "on", "ra", "ric", "sa", "tan", "vin", "yd"}
	famStart   = []string{"Al", "Bar", "Cor", "Dav", "Esk", "Fal", "Gor", "Hesh", "Ith", "Jam", "Kor", "Lun", "Mav", "Nes", "Orv", "Pra", "Qar", "Rhen", "Sav", "Thal", "Urv", "Vesh", "Wal", "Yor", "Zan"}
	famEnd     = []string{"ovan", "eski", "andri", "orth", "aven", "ulin", "iqar", "emon", "adi", "ursen", "ikar", "oshan", "elt", "avi"}
	bizSuffix  = []string{"Trading LLC", "Logistics", "Holdings", "Services FZE", "Supplies", "Consulting"}

	// commonRealNames is a small denylist of very common real full names.
	commonRealNames = map[string]bool{
		"mohammed ali": true, "muhammad ali": true, "mohammed khan": true, "muhammad khan": true,
		"john smith": true, "john doe": true, "jane doe": true, "ahmed hassan": true,
		"ahmed ali": true, "mohammed hassan": true, "david smith": true, "maria garcia": true,
		"jose garcia": true, "wei zhang": true, "li wei": true, "ali khan": true,
		"fatima khan": true, "fatima ali": true, "mohammed ahmed": true, "omar hassan": true,
	}

	nationalities = []string{"AE", "IN", "PK", "PH", "EG", "GB", "BD", "LK", "JO", "SD", "NP", "ZA"}
	natWeights    = []int{12, 28, 16, 10, 8, 4, 6, 4, 3, 3, 4, 2}
)

// IsCommonRealName reports whether a full name is on the denylist.
func IsCommonRealName(full string) bool { return commonRealNames[strings.ToLower(full)] }

func (g *gen) pick(s []string) string { return s[g.rng.IntN(len(s))] }

func (g *gen) givenName() string {
	n := g.pick(givenStart) + g.pick(givenMid)
	if g.rng.IntN(2) == 0 {
		n += g.pick(givenMid)
	}
	return n + g.pick(givenEnd)
}

func (g *gen) familyName() string { return g.pick(famStart) + g.pick(famEnd) }

// personName returns given, family and full name, never on the denylist.
func (g *gen) personName() (string, string, string) {
	for {
		gn, fn := g.givenName(), g.familyName()
		full := gn + " " + fn
		if !IsCommonRealName(full) {
			return gn, fn, full
		}
	}
}

func (g *gen) businessName() string { return g.familyName() + " " + g.pick(bizSuffix) }

func (g *gen) nationality() string {
	total := 0
	for _, w := range natWeights {
		total += w
	}
	r := g.rng.IntN(total)
	for i, w := range natWeights {
		if r < w {
			return nationalities[i]
		}
		r -= w
	}
	return nationalities[0]
}
