package goaml

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/iban"
)

// Limits and fixed values.
const (
	MaxReason    = 4000
	MaxRefLen    = 255
	MaxIndicator = 20
	LocalCcy     = "AED"
	maxDigits    = 18
)

// Dubai is the wall-clock zone of every date in the file (UTC+4, no DST).
var Dubai = time.FixedZone("Asia/Dubai", 4*3600)

const dateTimeLayout = "2006-01-02T15:04:05"

// Report is the input model of one STR/SAR.
type Report struct {
	RentityID       int64     // reporting entity id assigned by the FIU
	RentityBranch   string    // optional
	SubmissionCode  string    // "E" electronic
	ReportCode      string    // "STR" or "SAR"
	EntityReference string    // our reference for this report
	SubmissionDate  time.Time // set at export; zero not allowed
	Reason          string    // narrative
	Action          string    // optional action taken
	Transactions    []Transaction
	Indicators      []string // e.g. "STRUCTURING"
}

// Transaction is one reported transaction. From and To are the two sides.
type Transaction struct {
	Number      string
	InternalRef string // optional
	Description string // optional
	Date        time.Time
	ModeCode    string // transmode_code, e.g. "O" other
	AmountMinor int64  // fils
	From, To    Party
	Comments    string // optional
}

// Party is one side of a transaction. At least one of Account or Person.
// With both, the person is written inside the account, as its signatory.
type Party struct {
	MyClient  bool   // the customer is ours (t_*_my_client)
	FundsCode string // funds code, e.g. "K" cash/ "L" account
	Country   string // ISO 3166-1 alpha-2
	Account   *Account
	Person    *Person
}

// Account is an account; only the masked IBAN is emitted.
type Account struct {
	InstitutionName string
	SWIFT           string // optional BIC
	IBAN            string // full IBAN, parsed and masked on output
	// Ref is an internal account reference (a ledger account id, or the
	// opaque reference payments computes for another bank's account), for
	// a party not resolved to an IBAN yet. Written as the account element,
	// with no iban element. Exactly one of IBAN and Ref is set.
	Ref          string
	CurrencyCode string
	AccountName  string // optional
	ClientNumber string // optional
}

// Person carries only the fields the report needs.
type Person struct {
	FirstName    string
	LastName     string
	Nationality1 string // optional ISO alpha-2
	Occupation   string // optional
}

// FieldError names the first offending field. It never carries the value.
type FieldError struct {
	Path   string
	Reason string
}

func (e *FieldError) Error() string { return "goaml: " + e.Path + ": " + e.Reason }

func fe(path, reason string) error { return &FieldError{path, reason} }

// ErrAmount is wrapped for amount formatting failures.
var ErrAmount = errors.New("invalid amount")

// FormatAmount renders fils as a decimal with exactly two fraction digits.
func FormatAmount(minor int64) (string, error) {
	if minor <= 0 {
		return "", fmt.Errorf("%w: must be positive", ErrAmount)
	}
	s := strconv.FormatInt(minor, 10)
	if len(s) < 3 {
		s = strings.Repeat("0", 3-len(s)) + s
	}
	if len(s) > maxDigits {
		return "", fmt.Errorf("%w: more than 18 digits", ErrAmount)
	}
	return s[:len(s)-2] + "." + s[len(s)-2:], nil
}

// ---- XML shapes (field order is the output order) ----

type xReport struct {
	XMLName        xml.Name `xml:"report"`
	RentityID      int64    `xml:"rentity_id"`
	RentityBranch  string   `xml:"rentity_branch,omitempty"`
	SubmissionCode string   `xml:"submission_code"`
	ReportCode     string   `xml:"report_code"`
	EntityRef      string   `xml:"entity_reference"`
	SubmissionDate string   `xml:"submission_date"`
	CurrencyLocal  string   `xml:"currency_code_local"`
	Reason         string   `xml:"reason"`
	Action         string   `xml:"action,omitempty"`
	Transactions   []xTx    `xml:"transaction"`
	Indicators     *xInds   `xml:"report_indicators"`
}

type xInds struct {
	Indicator []string `xml:"indicator"`
}

type xTx struct {
	Number      string  `xml:"transactionnumber"`
	InternalRef string  `xml:"internal_ref_number,omitempty"`
	Description string  `xml:"transaction_description,omitempty"`
	Date        string  `xml:"date_transaction"`
	ModeCode    string  `xml:"transmode_code"`
	AmountLocal string  `xml:"amount_local"`
	From        *xParty `xml:",omitempty"`
	To          *xParty `xml:",omitempty"`
	Comments    string  `xml:"comments,omitempty"`
}

// xParty is marshalled with dynamic element names, see partyElem and
// partyChild. It holds an account or a person, not both.
type xParty struct {
	XMLName   xml.Name
	FundsCode xText
	Account   *xAcct
	Person    *xPerson
	Country   xText
}

// xText is a text element whose name is set at run time.
type xText struct {
	XMLName xml.Name
	Value   string `xml:",chardata"`
}

type xAcct struct {
	XMLName     xml.Name
	Institution string `xml:"institution_name"`
	SWIFT       string `xml:"swift,omitempty"`
	Account     string `xml:"account"`
	Currency    string `xml:"currency_code"`
	AccountName string `xml:"account_name,omitempty"`
	IBAN        string `xml:"iban,omitempty"`
	ClientNo    string `xml:"client_number,omitempty"`
	Signatory   *xSign `xml:"signatory"`
}

// xSign is the person of an account. goAML also wants the person's role on
// the account, which Mizan does not hold; it is left out, not guessed.
type xSign struct {
	Person *xPerson
}

type xPerson struct {
	XMLName     xml.Name
	FirstName   string `xml:"first_name"`
	LastName    string `xml:"last_name"`
	Nationality string `xml:"nationality1,omitempty"`
	Occupation  string `xml:"occupation,omitempty"`
}

// Build validates r and returns deterministic, indented XML.
func Build(r Report) ([]byte, error) {
	if err := r.validate(); err != nil {
		return nil, err
	}
	x := xReport{
		RentityID: r.RentityID, RentityBranch: r.RentityBranch,
		SubmissionCode: r.SubmissionCode, ReportCode: r.ReportCode,
		EntityRef:      r.EntityReference,
		SubmissionDate: r.SubmissionDate.In(Dubai).Format(dateTimeLayout),
		CurrencyLocal:  LocalCcy, Reason: r.Reason, Action: r.Action,
		Indicators: &xInds{Indicator: r.Indicators},
	}
	for _, t := range r.Transactions {
		amt, _ := FormatAmount(t.AmountMinor) // validated
		xt := xTx{
			Number: t.Number, InternalRef: t.InternalRef, Description: t.Description,
			Date: t.Date.In(Dubai).Format(dateTimeLayout), ModeCode: t.ModeCode,
			AmountLocal: amt, Comments: t.Comments,
			From: toX(t.From, "from"), To: toX(t.To, "to"),
		}
		x.Transactions = append(x.Transactions, xt)
	}
	var buf bytes.Buffer
	buf.WriteString(xml.Header)
	enc := xml.NewEncoder(&buf)
	enc.Indent("", "  ")
	if err := enc.Encode(x); err != nil {
		return nil, fmt.Errorf("goaml: marshal: %w", err)
	}
	buf.WriteByte('\n')
	return buf.Bytes(), nil
}

func partyElem(p Party, dir string) string {
	if p.MyClient {
		return "t_" + dir + "_my_client"
	}
	return "t_" + dir
}

// partyChild names a child of a party element: goAML prefixes them with the
// direction (from_account, to_country).
func partyChild(dir, name string) string { return dir + "_" + name }

func toX(p Party, dir string) *xParty {
	name := func(child string) xml.Name { return xml.Name{Local: partyChild(dir, child)} }
	xp := &xParty{XMLName: xml.Name{Local: partyElem(p, dir)},
		FundsCode: xText{name("funds_code"), p.FundsCode}, Country: xText{name("country"), p.Country}}
	if a := p.Account; a != nil {
		xp.Account = &xAcct{XMLName: name("account"), Institution: a.InstitutionName, SWIFT: a.SWIFT, Account: a.Ref,
			Currency: a.CurrencyCode, AccountName: a.AccountName, ClientNo: a.ClientNumber}
		if a.IBAN != "" {
			ib, _ := iban.Parse(a.IBAN) // validated
			xp.Account.Account = "****" + ib.AccountNumber()[max(0, len(ib.AccountNumber())-4):]
			xp.Account.IBAN = ib.Masked()
		}
	}
	if pe := p.Person; pe != nil {
		x := &xPerson{XMLName: name("person"), FirstName: pe.FirstName, LastName: pe.LastName,
			Nationality: pe.Nationality1, Occupation: pe.Occupation}
		if xp.Account != nil {
			x.XMLName.Local = "t_person"
			xp.Account.Signatory = &xSign{Person: x}
		} else {
			xp.Person = x
		}
	}
	return xp
}

// ---- validation ----

func (r Report) validate() error {
	if r.RentityID <= 0 {
		return fe("report/rentity_id", "required")
	}
	if err := text("report/rentity_branch", r.RentityBranch, MaxRefLen, false); err != nil {
		return err
	}
	if r.SubmissionCode != "E" {
		return fe("report/submission_code", "must be E")
	}
	if r.ReportCode != "STR" && r.ReportCode != "SAR" {
		return fe("report/report_code", "must be STR or SAR")
	}
	if err := text("report/entity_reference", r.EntityReference, MaxRefLen, true); err != nil {
		return err
	}
	if r.SubmissionDate.IsZero() {
		return fe("report/submission_date", "required")
	}
	if err := text("report/reason", r.Reason, MaxReason, true); err != nil {
		return err
	}
	if err := text("report/action", r.Action, MaxReason, false); err != nil {
		return err
	}
	if len(r.Transactions) == 0 {
		return fe("report/transaction", "at least one required")
	}
	for i, t := range r.Transactions {
		if err := t.validate(fmt.Sprintf("report/transaction[%d]", i+1)); err != nil {
			return err
		}
	}
	if len(r.Indicators) == 0 {
		return fe("report/report_indicators/indicator", "at least one required")
	}
	for i, in := range r.Indicators {
		if !validIndicator(in) {
			return fe(fmt.Sprintf("report/report_indicators/indicator[%d]", i+1), "must be 1-20 of A-Z 0-9 _")
		}
	}
	return nil
}

func validIndicator(s string) bool {
	if s == "" || len(s) > MaxIndicator {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < 'A' || c > 'Z') && (c < '0' || c > '9') && c != '_' {
			return false
		}
	}
	return true
}

func (t Transaction) validate(p string) error {
	if err := text(p+"/transactionnumber", t.Number, MaxRefLen, true); err != nil {
		return err
	}
	if err := text(p+"/internal_ref_number", t.InternalRef, MaxRefLen, false); err != nil {
		return err
	}
	if err := text(p+"/transaction_description", t.Description, MaxReason, false); err != nil {
		return err
	}
	if t.Date.IsZero() {
		return fe(p+"/date_transaction", "required")
	}
	if err := text(p+"/transmode_code", t.ModeCode, 10, true); err != nil {
		return err
	}
	if _, err := FormatAmount(t.AmountMinor); err != nil {
		return fe(p+"/amount_local", "must be positive and at most 18 digits")
	}
	if err := text(p+"/comments", t.Comments, MaxReason, false); err != nil {
		return err
	}
	if !t.From.MyClient && !t.To.MyClient {
		return fe(p, "one side must be our client")
	}
	if err := t.From.validate(p+"/"+partyElem(t.From, "from"), "from"); err != nil {
		return err
	}
	return t.To.validate(p+"/"+partyElem(t.To, "to"), "to")
}

func (q Party) validate(p, dir string) error {
	child := func(name string) string { return p + "/" + partyChild(dir, name) }
	account, person := child("account"), child("person")
	if q.Account != nil {
		person = account + "/signatory/t_person"
	}
	if err := text(child("funds_code"), q.FundsCode, 10, true); err != nil {
		return err
	}
	if !alpha2(q.Country) {
		return fe(child("country"), "must be ISO alpha-2")
	}
	if q.Account == nil && q.Person == nil {
		return fe(p, "account or person required")
	}
	if a := q.Account; a != nil {
		if err := text(account+"/institution_name", a.InstitutionName, MaxRefLen, true); err != nil {
			return err
		}
		if err := text(account+"/swift", a.SWIFT, 11, false); err != nil {
			return err
		}
		switch {
		case a.IBAN == "" && !validRef(a.Ref):
			return fe(account, "an IBAN or a reference of 1-128 of A-Z a-z 0-9 _ . : - is required")
		case a.IBAN != "" && a.Ref != "":
			return fe(account, "an IBAN or a reference, not both")
		case a.IBAN != "":
			if _, err := iban.Parse(a.IBAN); err != nil {
				return fe(account+"/iban", "invalid IBAN")
			}
		}
		if a.CurrencyCode != LocalCcy && !alpha3(a.CurrencyCode) {
			return fe(account+"/currency_code", "must be ISO alpha-3")
		}
		if err := text(account+"/account_name", a.AccountName, MaxRefLen, false); err != nil {
			return err
		}
		if err := text(account+"/client_number", a.ClientNumber, MaxRefLen, false); err != nil {
			return err
		}
	}
	if pe := q.Person; pe != nil {
		if err := text(person+"/first_name", pe.FirstName, MaxRefLen, true); err != nil {
			return err
		}
		if err := text(person+"/last_name", pe.LastName, MaxRefLen, true); err != nil {
			return err
		}
		if pe.Nationality1 != "" && !alpha2(pe.Nationality1) {
			return fe(person+"/nationality1", "must be ISO alpha-2")
		}
		if err := text(person+"/occupation", pe.Occupation, MaxRefLen, false); err != nil {
			return err
		}
	}
	return nil
}

func validRef(s string) bool {
	if s == "" || len(s) > 128 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < 'A' || c > 'Z') && (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '_' && c != '.' && c != ':' && c != '-' {
			return false
		}
	}
	return true
}

func alpha2(s string) bool { return upperN(s, 2) }
func alpha3(s string) bool { return upperN(s, 3) }
func upperN(s string, n int) bool {
	if len(s) != n {
		return false
	}
	for i := 0; i < n; i++ {
		if s[i] < 'A' || s[i] > 'Z' {
			return false
		}
	}
	return true
}

// text enforces: valid UTF-8, no control characters other than \n and \t,
// no XML non-characters, length in runes, and non-empty when required.
func text(path, s string, limit int, required bool) error {
	if s == "" {
		if required {
			return fe(path, "required")
		}
		return nil
	}
	if !utf8.ValidString(s) {
		return fe(path, "invalid UTF-8")
	}
	n := 0
	for _, r := range s {
		n++
		switch {
		case r == '\n' || r == '\t':
		case r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f):
			return fe(path, "control character")
		case r == 0xFFFE || r == 0xFFFF || (r >= 0xFDD0 && r <= 0xFDEF) || r == utf8.RuneError:
			return fe(path, "forbidden character")
		}
	}
	if n > limit {
		return fe(path, "too long")
	}
	if strings.TrimSpace(s) == "" {
		return fe(path, "required")
	}
	return nil
}
