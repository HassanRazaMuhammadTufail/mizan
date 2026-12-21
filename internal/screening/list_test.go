package screening

import (
	"bytes"
	"errors"
	"os"
	"strings"
	"testing"
)

func loadFixtures(tb testing.TB) []Entry {
	tb.Helper()
	x, err := os.ReadFile("testdata/un_list.xml")
	if err != nil {
		tb.Fatal(err)
	}
	un, err := LoadUNXML(bytes.NewReader(x), DefaultLimits())
	if err != nil {
		tb.Fatal(err)
	}
	c, err := os.ReadFile("testdata/pep.csv")
	if err != nil {
		tb.Fatal(err)
	}
	pep, err := LoadPEPCSV(bytes.NewReader(c), DefaultLimits())
	if err != nil {
		tb.Fatal(err)
	}
	return append(un, pep...)
}

func TestLoadFixtures(t *testing.T) {
	es := loadFixtures(t)
	if len(es) != 12+4+4 {
		t.Fatalf("entries=%d", len(es))
	}
	e := es[0]
	if e.ID != "1001" || e.Kind != KindIndividual || len(e.Names) != 3 ||
		e.Names[1].Quality != QualityGood || e.Names[2].Quality != QualityLow ||
		len(e.DOBs) != 1 || e.DOBs[0] != (DOB{1971, 3, 14}) || e.Nationalities[0] != "norvania" {
		t.Fatalf("unexpected entry %+v", e)
	}
	if es[1].DOBs[0] != (DOB{Year: 1965}) {
		t.Fatalf("year dob %+v", es[1].DOBs)
	}
	if es[12].Kind != KindEntity || len(es[12].Names[0].Tokens) != 2 {
		t.Fatalf("entity %+v", es[12])
	}
	if es[16].List != "PEP" || len(es[18].Names) != 3 {
		t.Fatalf("pep %+v", es[18])
	}
}

func TestLoadUNXMLRejects(t *testing.T) {
	wrap := func(inner string) string {
		return `<CONSOLIDATED_LIST><INDIVIDUALS>` + inner + `</INDIVIDUALS></CONSOLIDATED_LIST>`
	}
	ind := func(id, name, extra string) string {
		return `<INDIVIDUAL><DATAID>` + id + `</DATAID><FIRST_NAME>` + name + `</FIRST_NAME>` + extra + `</INDIVIDUAL>`
	}
	cases := map[string]struct {
		in   string
		want error
	}{
		"truncated":      {`<CONSOLIDATED_LIST><INDIVIDUALS><INDIVIDUAL>`, ErrMalformed},
		"mismatched":     {`<CONSOLIDATED_LIST></INDIVIDUALS>`, ErrMalformed},
		"wrong root":     {`<OTHER/>`, ErrMalformed},
		"not xml":        {`hello`, ErrMalformed},
		"empty":          {``, ErrMalformed},
		"trailing":       {wrap(ind("1", "Aaa", "")) + `<X/>`, ErrMalformed},
		"trailing text":  {wrap(ind("1", "Aaa", "")) + `junk`, ErrMalformed},
		"bad entity":     {wrap(ind("1", "A&bogus;", "")), ErrMalformed},
		"missing id":     {wrap(ind("", "Aaa", "")), ErrInvalidEntry},
		"duplicate id":   {wrap(ind("1", "Aaa", "") + ind("1", "Bbb", "")), ErrInvalidEntry},
		"empty name":     {wrap(ind("1", " ", "")), ErrInvalidEntry},
		"arabic name":    {wrap(ind("1", "محمد", "")), ErrInvalidEntry},
		"bad quality":    {wrap(ind("1", "Aaa", `<INDIVIDUAL_ALIAS><QUALITY>meh</QUALITY><ALIAS_NAME>B</ALIAS_NAME></INDIVIDUAL_ALIAS>`)), ErrInvalidEntry},
		"bad dob":        {wrap(ind("1", "Aaa", `<INDIVIDUAL_DATE_OF_BIRTH><DATE>1990-02-31</DATE></INDIVIDUAL_DATE_OF_BIRTH>`)), ErrInvalidEntry},
		"too many names": {wrap(ind("1", "Aaa", strings.Repeat(`<INDIVIDUAL_ALIAS><ALIAS_NAME>B</ALIAS_NAME></INDIVIDUAL_ALIAS>`, 3))), ErrInvalidEntry},
	}
	lim := DefaultLimits()
	lim.MaxNamesPerEntry = 3
	for name, c := range cases {
		_, err := LoadUNXML(strings.NewReader(c.in), lim)
		if !errors.Is(err, c.want) {
			t.Errorf("%s: got %v want %v", name, err, c.want)
		}
		if err != nil && (strings.Contains(err.Error(), "Aaa") || strings.Contains(err.Error(), "محمد")) {
			t.Errorf("%s: error embeds a name: %v", name, err)
		}
	}
}

func TestLoadLimits(t *testing.T) {
	doc := `<CONSOLIDATED_LIST><INDIVIDUALS>` +
		`<INDIVIDUAL><DATAID>1</DATAID><FIRST_NAME>Aaa</FIRST_NAME></INDIVIDUAL>` +
		`<INDIVIDUAL><DATAID>2</DATAID><FIRST_NAME>Bbb</FIRST_NAME></INDIVIDUAL>` +
		`</INDIVIDUALS></CONSOLIDATED_LIST>`
	lim := DefaultLimits()
	lim.MaxBytes = int64(len(doc)) - 1
	if _, err := LoadUNXML(strings.NewReader(doc), lim); !errors.Is(err, ErrListTooLarge) {
		t.Errorf("bytes: %v", err)
	}
	lim = DefaultLimits()
	lim.MaxBytes = int64(len(doc))
	if _, err := LoadUNXML(strings.NewReader(doc), lim); err != nil {
		t.Errorf("exact size should load: %v", err)
	}
	lim.MaxEntries = 1
	if _, err := LoadUNXML(strings.NewReader(doc), lim); !errors.Is(err, ErrListTooLarge) {
		t.Errorf("entries: %v", err)
	}
	if _, err := LoadUNXML(strings.NewReader(doc), Limits{}); err == nil {
		t.Error("zero limits must be rejected")
	}
}

func TestLoadPEPCSVRejects(t *testing.T) {
	const h = "id,name,aliases,date_of_birth,nationality\n"
	cases := map[string]string{
		"no header":    "1,Aaa,,,\n",
		"bad header":   "id,name\n1,Aaa\n",
		"short row":    h + "1,Aaa\n",
		"dup id":       h + "1,Aaa,,,\n1,Bbb,,,\n",
		"missing id":   h + ",Aaa,,,\n",
		"empty name":   h + "1,,,,\n",
		"bad dob":      h + "1,Aaa,,19xx,\n",
		"arabic":       h + "1,محمد,,,\n",
		"bad quote":    h + "1,\"Aaa,,,\n",
		"arabic alias": h + "1,Aaa,محمد,,\n",
	}
	for name, in := range cases {
		if _, err := LoadPEPCSV(strings.NewReader(in), DefaultLimits()); err == nil {
			t.Errorf("%s: expected error", name)
		} else if strings.Contains(err.Error(), "Aaa") {
			t.Errorf("%s: error embeds name: %v", name, err)
		}
	}
	lim := DefaultLimits()
	lim.MaxEntries = 1
	if _, err := LoadPEPCSV(strings.NewReader(h+"1,Aaa,,,\n2,Bbb,,,\n"), lim); !errors.Is(err, ErrListTooLarge) {
		t.Errorf("entries: %v", err)
	}
}

func TestParseDOB(t *testing.T) {
	ok := map[string]DOB{"1980": {1980, 0, 0}, "1980-02": {1980, 2, 0}, "1980-02-29": {1980, 2, 29}}
	for in, want := range ok {
		if got, err := ParseDOB(in); err != nil || got != want {
			t.Errorf("%q: %v %v", in, got, err)
		}
	}
	for _, in := range []string{"", "80", "1981-02-29", "1980-13", "1980-1-1", "abcd", "1980-02-03-04", "1700", "1980-00-01", "-1980"} {
		if _, err := ParseDOB(in); !errors.Is(err, ErrInvalidDOB) {
			t.Errorf("%q: expected error, got %v", in, err)
		}
	}
}
