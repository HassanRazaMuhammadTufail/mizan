package screening

import (
	"errors"
	"reflect"
	"strings"
	"testing"
)

func TestNormalise(t *testing.T) {
	cases := []struct {
		in   string
		want []string
	}{
		{"  Mohammed   TARVEKH ", []string{"muhammad", "tarvekh"}},
		{"Muhammad", []string{"muhammad"}},
		{"Mohamad", []string{"muhammad"}},
		{"José Müller-Çelik", []string{"jose", "muller", "celik"}},
		{"Zoe\u0308 Rene\u0301", []string{"zoe", "rene"}}, // decomposed marks
		{"O'Brien", []string{"obrien"}},
		{"Ma\u02bfruf", []string{"maruf"}},
		{"Ahmad bin Rashid", []string{"ahmad", "rashid"}},
		{"Ahmad ibn Rashid al-Zaabi", []string{"ahmad", "rashid", "zaabi"}},
		{"Fatima bint El Sayed", []string{"fatima", "sayed"}},
		{"Abd al-Rahman Sulvani", []string{"abdulrahman", "sulvani"}},
		{"Abdul Rahman Sulvani", []string{"abdulrahman", "sulvani"}},
		{"Abdulrahman Sulvani", []string{"abdulrahman", "sulvani"}},
		{"Abdelrahman Sulvani", []string{"abdulrahman", "sulvani"}},
		{"Abdur Rahman", []string{"abdulrahman"}},
		{"Abd Allah", []string{"abdullah"}},
		{"Abdalla", []string{"abdullah"}},
		{"Abdulla", []string{"abdullah"}},
		{"Abdallah", []string{"abdullah"}},
		{"Abdelaziz", []string{"abdulaziz"}},
		{"Abu Bakr", []string{"abubakr"}},
		{"Abu", []string{"abu"}},
		{"Abdul", []string{"abdul"}},
		{"Yousef Youssef Yusuf", []string{"yusuf", "yusuf", "yusuf"}},
		{"Hussain Hussein Husain", []string{"hussein", "hussein", "hussein"}},
		{"Zorbex Trading LLC", []string{"zorbex", "trading"}},
		{"LLC", []string{"llc"}},
		{"Straße", []string{"strasse"}},
	}
	for _, c := range cases {
		got, err := Normalise(c.in)
		if err != nil {
			t.Errorf("%q: %v", c.in, err)
			continue
		}
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("%q: got %v want %v", c.in, got, c.want)
		}
	}
}

func TestNormaliseErrors(t *testing.T) {
	cases := []struct {
		in   string
		want error
	}{
		{"", ErrEmptyName},
		{" -- .. ", ErrEmptyName},
		{"محمد", ErrArabicScript},
		{"Mohammed محمد", ErrArabicScript},
		{strings.Repeat("a", MaxNameBytes+1), ErrNameTooLong},
		{strings.Repeat("a ", MaxTokens+1), ErrTooManyTokens},
	}
	for _, c := range cases {
		_, err := Normalise(c.in)
		if !errors.Is(err, c.want) {
			t.Errorf("%.20q: got %v want %v", c.in, err, c.want)
		}
		if err != nil && strings.Contains(err.Error(), strings.TrimSpace(c.in)) && strings.TrimSpace(c.in) != "" {
			t.Errorf("error embeds input: %v", err)
		}
	}
	if _, err := Normalise("bad\xff\xfebytes"); err != nil {
		t.Errorf("invalid utf8 should be separator, got %v", err)
	}
}

func TestNormaliseIdempotentOnVariants(t *testing.T) {
	for _, group := range [][]string{
		{"Mohammed", "Muhammad", "Mohamed", "Mohamad"},
		{"Yousef", "Yusuf", "Youssef"},
		{"Hussain", "Hussein", "Husain"},
		{"Abdulla", "Abdullah", "Abd Allah", "Abdallah"},
	} {
		first, _ := Normalise(group[0])
		for _, g := range group[1:] {
			got, _ := Normalise(g)
			if !reflect.DeepEqual(first, got) {
				t.Errorf("%q and %q normalise differently: %v %v", group[0], g, first, got)
			}
		}
	}
}
