package iso20022

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/iban"
)

// MaxMessageSize is the largest message Parse functions accept, in bytes.
const MaxMessageSize = 1 << 20

const maxDepth = 16

// Namespaces of the supported messages.
const (
	NamespacePacs008 = "urn:iso:std:iso:20022:tech:xsd:pacs.008.001.08"
	NamespacePacs002 = "urn:iso:std:iso:20022:tech:xsd:pacs.002.001.10"
	NamespacePacs004 = "urn:iso:std:iso:20022:tech:xsd:pacs.004.001.09"
	NamespaceCamt053 = "urn:iso:std:iso:20022:tech:xsd:camt.053.001.08"
)

// Structural errors. They carry no input data.
var (
	ErrSyntax    = errors.New("iso20022: malformed XML")
	ErrTooLarge  = errors.New("iso20022: message too large")
	ErrDoctype   = errors.New("iso20022: DOCTYPE and entity declarations are not allowed")
	ErrNamespace = errors.New("iso20022: unsupported namespace or message version")
)

// FieldError names the XML path of an invalid field and why. It never
// contains the field's value.
type FieldError struct {
	Path   string
	Reason string
}

func (e *FieldError) Error() string { return "iso20022: " + e.Path + ": " + e.Reason }

func fieldErr(path, reason string) error { return &FieldError{Path: path, Reason: reason} }

func firstErr(errs ...error) error {
	for _, e := range errs {
		if e != nil {
			return e
		}
	}
	return nil
}

var (
	bicRE     = regexp.MustCompile(`^[A-Z0-9]{4}[A-Z]{2}[A-Z0-9]{2}([A-Z0-9]{3})?$`)
	uetrRE    = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
	reasonRE  = regexp.MustCompile(`^[A-Z0-9]{2,4}$`)
	msgNameRE = regexp.MustCompile(`^[a-z]{4}\.[0-9]{3}\.[0-9]{3}\.[0-9]{2}$`)
	schemeRE  = regexp.MustCompile(`^[A-Z]{1,4}$`)
)

const (
	max34  = 34
	max35  = 35
	max140 = 140
)

// validText reports whether s is safe to carry as XML text unchanged: valid
// UTF-8, no control characters or XML non-characters, and no leading or
// trailing whitespace (so parse and rebuild are lossless).
func validText(s string) bool {
	if !utf8.ValidString(s) {
		return false
	}
	for _, r := range s {
		if r < 0x20 || r == 0xFFFE || r == 0xFFFF {
			return false
		}
	}
	first, _ := utf8.DecodeRuneInString(s)
	last, _ := utf8.DecodeLastRuneInString(s)
	return !unicode.IsSpace(first) && !unicode.IsSpace(last)
}

func checkText(path, s string, limit int, required bool) error {
	if s == "" {
		if required {
			return fieldErr(path, "required")
		}
		return nil
	}
	if utf8.RuneCountInString(s) > limit {
		return fieldErr(path, "longer than "+strconv.Itoa(limit)+" characters")
	}
	if !validText(s) {
		return fieldErr(path, "invalid characters or surrounding whitespace")
	}
	return nil
}

func checkPattern(path, s string, re *regexp.Regexp, what string) error {
	if s == "" {
		return fieldErr(path, "required")
	}
	if !re.MatchString(s) {
		return fieldErr(path, "invalid "+what)
	}
	return nil
}

func checkOneOf(path, s string, allowed ...string) error {
	if s == "" {
		return fieldErr(path, "required")
	}
	for _, a := range allowed {
		if s == a {
			return nil
		}
	}
	return fieldErr(path, "unsupported value")
}

func checkIBAN(path, s string) error {
	if s == "" {
		return fieldErr(path, "required")
	}
	p, err := iban.Parse(s)
	if err != nil || p.Electronic() != s {
		return fieldErr(path, "invalid IBAN")
	}
	return nil
}

func checkBIC(path, s string) error { return checkPattern(path, s, bicRE, "BIC") }

func checkUETR(path, s string) error { return checkPattern(path, s, uetrRE, "UETR (UUIDv4)") }

func checkDateTime(path string, t time.Time) error {
	if t.IsZero() {
		return fieldErr(path, "required")
	}
	if t.Location() != time.UTC || t.Nanosecond() != 0 || t.Year() < 1970 || t.Year() > 9999 {
		return fieldErr(path, "must be UTC, whole seconds, years 1970-9999")
	}
	return nil
}

func checkDate(path string, t time.Time) error {
	if t.IsZero() {
		return fieldErr(path, "required")
	}
	if t.Location() != time.UTC || !t.Equal(t.Truncate(24*time.Hour)) || t.Year() < 1970 || t.Year() > 9999 {
		return fieldErr(path, "must be a UTC date, years 1970-9999")
	}
	return nil
}

const (
	layoutDateTime = "2006-01-02T15:04:05Z"
	layoutDate     = "2006-01-02"
)

func parseDateTime(path, s string) (time.Time, error) {
	if s == "" {
		return time.Time{}, fieldErr(path, "required")
	}
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return time.Time{}, fieldErr(path, "invalid date-time")
	}
	t = t.UTC().Truncate(time.Second)
	if err := checkDateTime(path, t); err != nil {
		return time.Time{}, err
	}
	return t, nil
}

func parseDate(path, s string) (time.Time, error) {
	if s == "" {
		return time.Time{}, fieldErr(path, "required")
	}
	t, err := time.Parse(layoutDate, s)
	if err != nil {
		return time.Time{}, fieldErr(path, "invalid date")
	}
	if err := checkDate(path, t); err != nil {
		return time.Time{}, err
	}
	return t, nil
}

// scan enforces the parsing limits before any decoding into structs.
func scan(data []byte, ns string) error {
	if len(data) > MaxMessageSize {
		return ErrTooLarge
	}
	dec := xml.NewDecoder(bytes.NewReader(data))
	depth, roots := 0, 0
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return ErrSyntax
		}
		switch t := tok.(type) {
		case xml.Directive:
			return ErrDoctype
		case xml.StartElement:
			if depth == 0 {
				roots++
				if roots > 1 {
					return ErrSyntax
				}
			}
			if t.Name.Space != ns {
				return ErrNamespace
			}
			if depth == 0 && t.Name.Local != "Document" {
				return ErrSyntax
			}
			depth++
			if depth > maxDepth {
				return ErrSyntax
			}
		case xml.EndElement:
			depth--
		case xml.CharData:
			if depth == 0 && len(bytes.TrimSpace(t)) > 0 {
				return ErrSyntax
			}
		}
	}
	if roots != 1 {
		return ErrSyntax
	}
	return nil
}

func decode(data []byte, ns string, v any) error {
	if err := scan(data, ns); err != nil {
		return err
	}
	if err := xml.Unmarshal(data, v); err != nil {
		return ErrSyntax
	}
	return nil
}

func marshalDoc(v any) ([]byte, error) {
	b, err := xml.MarshalIndent(v, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("iso20022: marshal: %w", ErrSyntax)
	}
	out := make([]byte, 0, len(xml.Header)+len(b)+1)
	out = append(out, xml.Header...)
	out = append(out, b...)
	return append(out, '\n'), nil
}

// Shared wire fragments.

type amtXML struct {
	Ccy   string `xml:"Ccy,attr"`
	Value string `xml:",chardata"`
}

type ibanXML struct {
	IBAN string `xml:"IBAN"`
}

type acctXML struct {
	ID ibanXML `xml:"Id"`
}

type bicXML struct {
	BICFI string `xml:"BICFI"`
}

type agentXML struct {
	FinInstnID bicXML `xml:"FinInstnId"`
}

type cdXML struct {
	Cd string `xml:"Cd"`
}

type reasonXML struct {
	Rsn cdXML `xml:"Rsn"`
}

type settleXML struct {
	SttlmMtd string `xml:"SttlmMtd"`
}

type grpHdrBasic struct {
	MsgID   string `xml:"MsgId"`
	CreDtTm string `xml:"CreDtTm"`
}

type grpHdrSettle struct {
	MsgID    string    `xml:"MsgId"`
	CreDtTm  string    `xml:"CreDtTm"`
	NbOfTxs  string    `xml:"NbOfTxs"`
	SttlmInf settleXML `xml:"SttlmInf"`
}

func parseAmt(path string, a amtXML) (Amount, error) {
	if _, ok := Exponent(a.Ccy); !ok {
		return Amount{}, fieldErr(path+"/@Ccy", "unknown or missing currency")
	}
	minor, err := ParseAmount(a.Value, a.Ccy)
	if err != nil {
		return Amount{}, fieldErr(path, err.Error())
	}
	return Amount{Minor: minor, Currency: a.Ccy}, nil
}

func fmtAmt(a Amount) (amtXML, error) {
	s, err := FormatAmount(a.Minor, a.Currency)
	if err != nil {
		return amtXML{}, err
	}
	return amtXML{Ccy: a.Currency, Value: s}, nil
}

// checkAmount validates an amount; positive requires it to be non-zero.
func checkAmount(path string, a Amount, positive bool) error {
	if _, ok := Exponent(a.Currency); !ok {
		return fieldErr(path+"/@Ccy", "unknown or missing currency")
	}
	if positive && a.Minor <= 0 {
		return fieldErr(path, "must be greater than zero")
	}
	if _, err := FormatAmount(a.Minor, a.Currency); err != nil {
		return fieldErr(path, err.Error())
	}
	return nil
}
