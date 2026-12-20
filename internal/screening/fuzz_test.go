package screening

import (
	"strings"
	"testing"
)

func FuzzNormalise(f *testing.F) {
	for _, s := range []string{"Abd al-Rahman", "محمد", "O'Brien", "Zoe\u0308", "", "\xff\xfe", "abu abu abu", "al al al", "abd", "LLC Ltd"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		toks, err := Normalise(s)
		if err != nil {
			return
		}
		if len(toks) == 0 || len(toks) > MaxTokens {
			t.Fatalf("bad token count %d", len(toks))
		}
		for _, tk := range toks {
			if tk == "" || strings.ContainsAny(tk, " \t\n") {
				t.Fatalf("bad token %q", tk)
			}
		}
		if j := JaroWinkler(toks[0], toks[0]); j != 1 {
			t.Fatalf("self similarity %v", j)
		}
	})
}

func FuzzLoad(f *testing.F) {
	f.Add([]byte(`<CONSOLIDATED_LIST><INDIVIDUALS><INDIVIDUAL><DATAID>1</DATAID><FIRST_NAME>Aaa</FIRST_NAME></INDIVIDUAL></INDIVIDUALS></CONSOLIDATED_LIST>`), true)
	f.Add([]byte("id,name,aliases,date_of_birth,nationality\n1,Aaa,B;C,1990-01-02,X\n"), false)
	f.Add([]byte("<<<"), true)
	f.Fuzz(func(t *testing.T, data []byte, xmlMode bool) {
		lim := Limits{MaxBytes: 1 << 16, MaxEntries: 100, MaxNamesPerEntry: 8}
		var es []Entry
		var err error
		if xmlMode {
			es, err = LoadUNXML(strings.NewReader(string(data)), lim)
		} else {
			es, err = LoadPEPCSV(strings.NewReader(string(data)), lim)
		}
		if err != nil {
			return
		}
		s, err := NewScreener(es, DefaultConfig())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.Screen(Query{Name: "Test Name", DateOfBirth: "1990"}); err != nil {
			t.Fatal(err)
		}
	})
}
