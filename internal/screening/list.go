package screening

import (
	"bytes"
	"encoding/csv"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"
)

// Errors returned by the loaders. They name entry ids or positions, never
// names.
var (
	ErrListTooLarge = errors.New("screening: list exceeds size limit")
	ErrMalformed    = errors.New("screening: malformed list")
	ErrInvalidEntry = errors.New("screening: invalid list entry")
	ErrInvalidDOB   = errors.New("screening: invalid date of birth")
)

// Limits are hard bounds on list input.
type Limits struct {
	MaxBytes         int64 // total input size
	MaxEntries       int   // individuals + entities, or CSV rows
	MaxNamesPerEntry int   // primary name plus aliases
}

// DefaultLimits suit a national consolidated list with generous headroom.
func DefaultLimits() Limits {
	return Limits{MaxBytes: 32 << 20, MaxEntries: 200_000, MaxNamesPerEntry: 64}
}

// Kind is the type of a listed party.
type Kind string

// Entry kinds.
const (
	KindIndividual Kind = "individual"
	KindEntity     Kind = "entity"
	KindPEP        Kind = "pep"
)

// Quality is how reliable a listed name is.
type Quality int

// Name qualities. Primary and good names weigh fully; low-quality aliases
// weigh less.
const (
	QualityPrimary Quality = iota
	QualityGood
	QualityLow
)

func (q Quality) String() string {
	switch q {
	case QualityPrimary:
		return "primary"
	case QualityGood:
		return "alias (good)"
	default:
		return "alias (low)"
	}
}

// Name is one normalised name of an entry.
type Name struct {
	Tokens  []string
	Quality Quality
}

// DOB is a possibly partial date of birth; zero Month or Day means unknown.
type DOB struct{ Year, Month, Day int }

// Entry is one listed individual, entity or PEP.
type Entry struct {
	ID            string
	List          string // "UN" or "PEP"
	Kind          Kind
	Names         []Name // Names[0] is the primary name
	DOBs          []DOB
	Nationalities []string // normalised, space-joined
}

// ParseDOB parses YYYY, YYYY-MM or YYYY-MM-DD.
func ParseDOB(s string) (DOB, error) {
	s = strings.TrimSpace(s)
	parts := strings.Split(s, "-")
	if len(parts) > 3 || len(parts[0]) != 4 {
		return DOB{}, ErrInvalidDOB
	}
	var v [3]int
	for i, p := range parts {
		width := 2
		if i == 0 {
			width = 4
		}
		if len(p) != width {
			return DOB{}, ErrInvalidDOB
		}
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 {
			return DOB{}, ErrInvalidDOB
		}
		v[i] = n
	}
	d := DOB{v[0], v[1], v[2]}
	if d.Year < 1850 || d.Year > 2200 {
		return DOB{}, ErrInvalidDOB
	}
	if len(parts) >= 2 && (d.Month < 1 || d.Month > 12) {
		return DOB{}, ErrInvalidDOB
	}
	if len(parts) == 3 {
		t := time.Date(d.Year, time.Month(d.Month), d.Day, 0, 0, 0, 0, time.UTC)
		if t.Day() != d.Day {
			return DOB{}, ErrInvalidDOB
		}
	}
	return d, nil
}

func readLimited(r io.Reader, lim Limits) ([]byte, error) {
	if lim.MaxBytes <= 0 || lim.MaxEntries <= 0 || lim.MaxNamesPerEntry <= 0 {
		return nil, fmt.Errorf("%w: limits must be positive", ErrMalformed)
	}
	data, err := io.ReadAll(io.LimitReader(r, lim.MaxBytes+1))
	if err != nil {
		return nil, fmt.Errorf("%w: read failed", ErrMalformed)
	}
	if int64(len(data)) > lim.MaxBytes {
		return nil, ErrListTooLarge
	}
	return data, nil
}

type unAlias struct {
	Quality string `xml:"QUALITY"`
	Name    string `xml:"ALIAS_NAME"`
}

type unDOB struct {
	Date string `xml:"DATE"`
	Year string `xml:"YEAR"`
}

type unIndividual struct {
	DataID  string    `xml:"DATAID"`
	First   string    `xml:"FIRST_NAME"`
	Second  string    `xml:"SECOND_NAME"`
	Third   string    `xml:"THIRD_NAME"`
	Fourth  string    `xml:"FOURTH_NAME"`
	Aliases []unAlias `xml:"INDIVIDUAL_ALIAS"`
	DOBs    []unDOB   `xml:"INDIVIDUAL_DATE_OF_BIRTH"`
	Nats    []string  `xml:"NATIONALITY>VALUE"`
}

type unEntity struct {
	DataID  string    `xml:"DATAID"`
	First   string    `xml:"FIRST_NAME"`
	Aliases []unAlias `xml:"ENTITY_ALIAS"`
}

type unList struct {
	XMLName     xml.Name       `xml:"CONSOLIDATED_LIST"`
	Individuals []unIndividual `xml:"INDIVIDUALS>INDIVIDUAL"`
	Entities    []unEntity     `xml:"ENTITIES>ENTITY"`
}

// LoadUNXML reads a list in the structure of the UN Security Council
// consolidated list. Malformed XML, trailing content, oversize input,
// duplicate or missing DATAIDs, unusable names and Arabic-script names are
// errors. DOB elements other than DATE and YEAR (ranges) are ignored.
func LoadUNXML(r io.Reader, lim Limits) ([]Entry, error) {
	data, err := readLimited(r, lim)
	if err != nil {
		return nil, err
	}
	dec := xml.NewDecoder(bytes.NewReader(data))
	var doc unList
	if err := dec.Decode(&doc); err != nil {
		return nil, fmt.Errorf("%w: xml", ErrMalformed)
	}
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("%w: xml", ErrMalformed)
		}
		switch t := tok.(type) {
		case xml.StartElement:
			return nil, fmt.Errorf("%w: trailing content", ErrMalformed)
		case xml.CharData:
			if len(bytes.TrimSpace(t)) > 0 {
				return nil, fmt.Errorf("%w: trailing content", ErrMalformed)
			}
		}
	}
	if len(doc.Individuals)+len(doc.Entities) > lim.MaxEntries {
		return nil, ErrListTooLarge
	}
	seen := map[string]bool{}
	out := make([]Entry, 0, len(doc.Individuals)+len(doc.Entities))
	add := func(e Entry, err error) error {
		if err != nil {
			return err
		}
		if seen[e.ID] {
			return fmt.Errorf("%w: duplicate id %s", ErrInvalidEntry, e.ID)
		}
		seen[e.ID] = true
		out = append(out, e)
		return nil
	}
	for i, ind := range doc.Individuals {
		if err := add(buildIndividual(i, ind, lim)); err != nil {
			return nil, err
		}
	}
	for i, ent := range doc.Entities {
		if err := add(buildEntity(i, ent, lim)); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func entryErr(id string, pos int, kind string, cause error) error {
	if id == "" {
		return fmt.Errorf("%w: %s #%d: %w", ErrInvalidEntry, kind, pos, cause)
	}
	return fmt.Errorf("%w: %s %s: %w", ErrInvalidEntry, kind, id, cause)
}

func parseQuality(s string) (Quality, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", "good":
		return QualityGood, nil
	case "low":
		return QualityLow, nil
	}
	return 0, errors.New("unknown alias quality")
}

func buildNames(primary string, aliases []unAlias, lim Limits) ([]Name, error) {
	if len(aliases)+1 > lim.MaxNamesPerEntry {
		return nil, errors.New("too many names")
	}
	toks, err := Normalise(primary)
	if err != nil {
		return nil, err
	}
	names := []Name{{Tokens: toks, Quality: QualityPrimary}}
	for _, a := range aliases {
		if strings.TrimSpace(a.Name) == "" {
			continue
		}
		q, err := parseQuality(a.Quality)
		if err != nil {
			return nil, err
		}
		t, err := Normalise(a.Name)
		if err != nil {
			return nil, err
		}
		names = append(names, Name{Tokens: t, Quality: q})
	}
	return names, nil
}

func buildIndividual(pos int, v unIndividual, lim Limits) (Entry, error) {
	id := strings.TrimSpace(v.DataID)
	if id == "" || len(id) > 64 {
		return Entry{}, entryErr("", pos, "individual", errors.New("missing or oversize DATAID"))
	}
	full := strings.Join([]string{v.First, v.Second, v.Third, v.Fourth}, " ")
	names, err := buildNames(full, v.Aliases, lim)
	if err != nil {
		return Entry{}, entryErr(id, pos, "individual", err)
	}
	e := Entry{ID: id, List: "UN", Kind: KindIndividual, Names: names}
	for _, d := range v.DOBs {
		s := strings.TrimSpace(d.Date)
		if s == "" {
			s = strings.TrimSpace(d.Year)
		}
		if s == "" {
			continue
		}
		dob, err := ParseDOB(s)
		if err != nil {
			return Entry{}, entryErr(id, pos, "individual", err)
		}
		e.DOBs = append(e.DOBs, dob)
	}
	for _, n := range v.Nats {
		if t, err := Normalise(n); err == nil {
			e.Nationalities = append(e.Nationalities, strings.Join(t, " "))
		} else if !errors.Is(err, ErrEmptyName) {
			return Entry{}, entryErr(id, pos, "individual", err)
		}
	}
	return e, nil
}

func buildEntity(pos int, v unEntity, lim Limits) (Entry, error) {
	id := strings.TrimSpace(v.DataID)
	if id == "" || len(id) > 64 {
		return Entry{}, entryErr("", pos, "entity", errors.New("missing or oversize DATAID"))
	}
	names, err := buildNames(v.First, v.Aliases, lim)
	if err != nil {
		return Entry{}, entryErr(id, pos, "entity", err)
	}
	return Entry{ID: id, List: "UN", Kind: KindEntity, Names: names}, nil
}

var pepHeader = []string{"id", "name", "aliases", "date_of_birth", "nationality"}

// LoadPEPCSV reads a PEP list. Lines starting with # are comments. The
// header is id,name,aliases,date_of_birth,nationality; aliases are separated
// by semicolons and treated as good quality.
func LoadPEPCSV(r io.Reader, lim Limits) ([]Entry, error) {
	data, err := readLimited(r, lim)
	if err != nil {
		return nil, err
	}
	cr := csv.NewReader(bytes.NewReader(data))
	cr.Comment = '#'
	cr.FieldsPerRecord = len(pepHeader)
	cr.ReuseRecord = false
	head, err := cr.Read()
	if err != nil || strings.Join(head, ",") != strings.Join(pepHeader, ",") {
		return nil, fmt.Errorf("%w: csv header", ErrMalformed)
	}
	seen := map[string]bool{}
	var out []Entry
	for row := 1; ; row++ {
		rec, err := cr.Read()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("%w: csv row %d", ErrMalformed, row)
		}
		if len(out) >= lim.MaxEntries {
			return nil, ErrListTooLarge
		}
		id := strings.TrimSpace(rec[0])
		if id == "" || len(id) > 64 || seen[id] {
			return nil, entryErr("", row, "pep", errors.New("missing, oversize or duplicate id"))
		}
		seen[id] = true
		var aliases []unAlias
		for _, a := range strings.Split(rec[2], ";") {
			aliases = append(aliases, unAlias{Quality: "good", Name: a})
		}
		names, err := buildNames(rec[1], aliases, lim)
		if err != nil {
			return nil, entryErr(id, row, "pep", err)
		}
		e := Entry{ID: id, List: "PEP", Kind: KindPEP, Names: names}
		if s := strings.TrimSpace(rec[3]); s != "" {
			dob, err := ParseDOB(s)
			if err != nil {
				return nil, entryErr(id, row, "pep", err)
			}
			e.DOBs = []DOB{dob}
		}
		if t, err := Normalise(rec[4]); err == nil {
			e.Nationalities = []string{strings.Join(t, " ")}
		} else if !errors.Is(err, ErrEmptyName) {
			return nil, entryErr(id, row, "pep", err)
		}
		out = append(out, e)
	}
	return out, nil
}
