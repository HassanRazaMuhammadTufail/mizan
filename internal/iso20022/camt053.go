package iso20022

import (
	"encoding/xml"
	"strconv"
	"time"
)

// CreditDebit is CdtDbtInd.
type CreditDebit string

// Credit or debit indicator values.
const (
	Credit CreditDebit = "CRDT"
	Debit  CreditDebit = "DBIT"
)

// BalanceType is the Bal/Tp/CdOrPrtry/Cd code.
type BalanceType string

// Supported balance types.
const (
	BalanceOpening BalanceType = "OPBD"
	BalanceClosing BalanceType = "CLBD"
)

// Balance is a statement balance. Amount.Currency must equal the account's.
type Balance struct {
	Type      BalanceType
	Amount    Amount // >= 0; the sign is Indicator
	Indicator CreditDebit
	Date      time.Time // UTC date
}

// Entry is a booked statement entry (Sts BOOK is implied and the only
// supported status). EndToEndID and UETR are optional and, when set, are
// written under NtryDtls/TxDtls/Refs.
type Entry struct {
	Amount      Amount // > 0
	Indicator   CreditDebit
	BookingDate time.Time // UTC date
	ValueDate   time.Time // UTC date
	EndToEndID  string
	UETR        string
}

// Statement is a camt.053.001.08 with exactly one Stmt for one account. It
// must carry exactly one OPBD and one CLBD balance. All amounts must be in
// the account currency. The arithmetic open + entries = close is not checked.
type Statement struct {
	MessageID   string
	CreatedAt   time.Time
	StatementID string
	// AccountIBAN identifies the account. A participant-wide statement (all
	// of one bank's activity at a scheme) has no IBAN: it sets AccountOther
	// (Acct/Id/Othr/Id, here the bank's BIC) instead. Exactly one is set.
	AccountIBAN  string
	AccountOther string
	Currency     string
	Balances     []Balance
	Entries      []Entry
}

type camtDoc struct {
	XMLName xml.Name `xml:"urn:iso:std:iso:20022:tech:xsd:camt.053.001.08 Document"`
	Msg     camtBody `xml:"BkToCstmrStmt"`
}

type camtBody struct {
	GrpHdr grpHdrBasic `xml:"GrpHdr"`
	Stmts  []camtStmt  `xml:"Stmt"`
}

type camtStmt struct {
	ID    string     `xml:"Id"`
	Acct  camtAcct   `xml:"Acct"`
	Bals  []camtBal  `xml:"Bal"`
	Ntrys []camtNtry `xml:"Ntry"`
}

type othrXML struct {
	ID string `xml:"Id"`
}

type camtAcctID struct {
	IBAN string   `xml:"IBAN,omitempty"`
	Othr *othrXML `xml:"Othr,omitempty"`
}

type camtAcct struct {
	ID  camtAcctID `xml:"Id"`
	Ccy string     `xml:"Ccy"`
}

type balTpXML struct {
	CdOrPrtry cdXML `xml:"CdOrPrtry"`
}

type dateXML struct {
	Dt string `xml:"Dt"`
}

type camtBal struct {
	Tp        balTpXML `xml:"Tp"`
	Amt       amtXML   `xml:"Amt"`
	CdtDbtInd string   `xml:"CdtDbtInd"`
	Dt        dateXML  `xml:"Dt"`
}

type refsXML struct {
	EndToEndID string `xml:"EndToEndId,omitempty"`
	UETR       string `xml:"UETR,omitempty"`
}

type txDtlsXML struct {
	Refs refsXML `xml:"Refs"`
}

type ntryDtlsXML struct {
	TxDtls txDtlsXML `xml:"TxDtls"`
}

// bkTxCdXML is Ntry/BkTxCd, which camt.053.001.08 requires on every entry
// (ReportEntry10). Only the ISO domain form (Domn/Cd, Fmly/Cd, Fmly/SubFmlyCd)
// is written.
type bkTxCdXML struct {
	Domn struct {
		Cd   string `xml:"Cd"`
		Fmly struct {
			Cd        string `xml:"Cd"`
			SubFmlyCd string `xml:"SubFmlyCd"`
		} `xml:"Fmly"`
	} `xml:"Domn"`
}

// entryBankTxCode is the ISO bank transaction code of a booked entry: every
// entry Mizan reports is a domestic credit transfer (PMNT/xCDT/DMCT),
// received (RCDT) when it credits the account and issued (ICDT) when it
// debits it.
func entryBankTxCode(ind CreditDebit) *bkTxCdXML {
	b := &bkTxCdXML{}
	b.Domn.Cd = "PMNT"
	b.Domn.Fmly.Cd = "ICDT"
	if ind == Credit {
		b.Domn.Fmly.Cd = "RCDT"
	}
	b.Domn.Fmly.SubFmlyCd = "DMCT"
	return b
}

type camtNtry struct {
	Amt       amtXML       `xml:"Amt"`
	CdtDbtInd string       `xml:"CdtDbtInd"`
	Sts       cdXML        `xml:"Sts"`
	BookgDt   dateXML      `xml:"BookgDt"`
	ValDt     dateXML      `xml:"ValDt"`
	BkTxCd    *bkTxCdXML   `xml:"BkTxCd"`
	NtryDtls  *ntryDtlsXML `xml:"NtryDtls,omitempty"`
}

const (
	c53Grp  = "BkToCstmrStmt/GrpHdr/"
	c53Stmt = "BkToCstmrStmt/Stmt/"
)

func checkCdtDbt(path string, c CreditDebit) error {
	return checkOneOf(path, string(c), "CRDT", "DBIT")
}

func (m Statement) validate() error {
	if err := firstErr(
		checkText(c53Grp+"MsgId", m.MessageID, max35, true),
		checkDateTime(c53Grp+"CreDtTm", m.CreatedAt),
		checkText(c53Stmt+"Id", m.StatementID, max35, true),
	); err != nil {
		return err
	}
	if m.AccountOther != "" {
		if m.AccountIBAN != "" {
			return fieldErr(c53Stmt+"Acct/Id", "IBAN and Othr are alternatives")
		}
		if err := checkText(c53Stmt+"Acct/Id/Othr/Id", m.AccountOther, max34, true); err != nil {
			return err
		}
	} else if err := checkIBAN(c53Stmt+"Acct/Id/IBAN", m.AccountIBAN); err != nil {
		return err
	}
	if _, ok := Exponent(m.Currency); !ok {
		return fieldErr(c53Stmt+"Acct/Ccy", "unknown or missing currency")
	}
	if len(m.Balances) != 2 {
		return fieldErr(c53Stmt+"Bal", "exactly one OPBD and one CLBD required")
	}
	seen := map[BalanceType]bool{}
	for i, b := range m.Balances {
		p := c53Stmt + "Bal[" + strconv.Itoa(i) + "]/"
		if err := firstErr(
			checkOneOf(p+"Tp/CdOrPrtry/Cd", string(b.Type), "OPBD", "CLBD"),
			checkAmount(p+"Amt", b.Amount, false),
			checkCdtDbt(p+"CdtDbtInd", b.Indicator),
			checkDate(p+"Dt/Dt", b.Date),
		); err != nil {
			return err
		}
		if b.Amount.Currency != m.Currency {
			return fieldErr(p+"Amt/@Ccy", "differs from account currency")
		}
		if seen[b.Type] {
			return fieldErr(p+"Tp/CdOrPrtry/Cd", "duplicate balance type")
		}
		seen[b.Type] = true
	}
	for i, e := range m.Entries {
		p := c53Stmt + "Ntry[" + strconv.Itoa(i) + "]/"
		if err := firstErr(
			checkAmount(p+"Amt", e.Amount, true),
			checkCdtDbt(p+"CdtDbtInd", e.Indicator),
			checkDate(p+"BookgDt/Dt", e.BookingDate),
			checkDate(p+"ValDt/Dt", e.ValueDate),
			checkText(p+"NtryDtls/TxDtls/Refs/EndToEndId", e.EndToEndID, max35, false),
			optionalUETR(p+"NtryDtls/TxDtls/Refs/UETR", e.UETR),
		); err != nil {
			return err
		}
		if e.Amount.Currency != m.Currency {
			return fieldErr(p+"Amt/@Ccy", "differs from account currency")
		}
	}
	return nil
}

func optionalUETR(path, s string) error {
	if s == "" {
		return nil
	}
	return checkUETR(path, s)
}

// BuildStatement validates m and renders a camt.053.001.08 document.
func BuildStatement(m Statement) ([]byte, error) {
	if err := m.validate(); err != nil {
		return nil, err
	}
	id := camtAcctID{IBAN: m.AccountIBAN}
	if m.AccountOther != "" {
		id = camtAcctID{Othr: &othrXML{ID: m.AccountOther}}
	}
	st := camtStmt{ID: m.StatementID, Acct: camtAcct{ID: id, Ccy: m.Currency}}
	for i, b := range m.Balances {
		amt, err := fmtAmt(b.Amount)
		if err != nil {
			return nil, fieldErr(c53Stmt+"Bal["+strconv.Itoa(i)+"]/Amt", err.Error())
		}
		st.Bals = append(st.Bals, camtBal{
			Tp:        balTpXML{CdOrPrtry: cdXML{Cd: string(b.Type)}},
			Amt:       amt,
			CdtDbtInd: string(b.Indicator),
			Dt:        dateXML{Dt: b.Date.Format(layoutDate)},
		})
	}
	for i, e := range m.Entries {
		amt, err := fmtAmt(e.Amount)
		if err != nil {
			return nil, fieldErr(c53Stmt+"Ntry["+strconv.Itoa(i)+"]/Amt", err.Error())
		}
		n := camtNtry{
			Amt:       amt,
			CdtDbtInd: string(e.Indicator),
			Sts:       cdXML{Cd: "BOOK"},
			BookgDt:   dateXML{Dt: e.BookingDate.Format(layoutDate)},
			ValDt:     dateXML{Dt: e.ValueDate.Format(layoutDate)},
			BkTxCd:    entryBankTxCode(e.Indicator),
		}
		if e.EndToEndID != "" || e.UETR != "" {
			n.NtryDtls = &ntryDtlsXML{TxDtls: txDtlsXML{Refs: refsXML{EndToEndID: e.EndToEndID, UETR: e.UETR}}}
		}
		st.Ntrys = append(st.Ntrys, n)
	}
	return marshalDoc(camtDoc{Msg: camtBody{
		GrpHdr: grpHdrBasic{MsgID: m.MessageID, CreDtTm: m.CreatedAt.Format(layoutDateTime)},
		Stmts:  []camtStmt{st},
	}})
}

// ParseStatement hardens, decodes and validates a camt.053.001.08.
func ParseStatement(data []byte) (Statement, error) {
	var doc camtDoc
	if err := decode(data, NamespaceCamt053, &doc); err != nil {
		return Statement{}, err
	}
	if len(doc.Msg.Stmts) != 1 {
		return Statement{}, fieldErr(c53Stmt[:len(c53Stmt)-1], "exactly one required")
	}
	created, err := parseDateTime(c53Grp+"CreDtTm", doc.Msg.GrpHdr.CreDtTm)
	if err != nil {
		return Statement{}, err
	}
	st := doc.Msg.Stmts[0]
	m := Statement{
		MessageID:   doc.Msg.GrpHdr.MsgID,
		CreatedAt:   created,
		StatementID: st.ID,
		AccountIBAN: st.Acct.ID.IBAN,
		Currency:    st.Acct.Ccy,
	}
	if st.Acct.ID.Othr != nil {
		m.AccountOther = st.Acct.ID.Othr.ID
	}
	for i, b := range st.Bals {
		p := c53Stmt + "Bal[" + strconv.Itoa(i) + "]/"
		amt, err := parseAmt(p+"Amt", b.Amt)
		if err != nil {
			return Statement{}, err
		}
		d, err := parseDate(p+"Dt/Dt", b.Dt.Dt)
		if err != nil {
			return Statement{}, err
		}
		m.Balances = append(m.Balances, Balance{
			Type: BalanceType(b.Tp.CdOrPrtry.Cd), Amount: amt, Indicator: CreditDebit(b.CdtDbtInd), Date: d,
		})
	}
	for i, n := range st.Ntrys {
		p := c53Stmt + "Ntry[" + strconv.Itoa(i) + "]/"
		if n.Sts.Cd != "BOOK" {
			return Statement{}, fieldErr(p+"Sts/Cd", "must be BOOK")
		}
		amt, err := parseAmt(p+"Amt", n.Amt)
		if err != nil {
			return Statement{}, err
		}
		bd, err := parseDate(p+"BookgDt/Dt", n.BookgDt.Dt)
		if err != nil {
			return Statement{}, err
		}
		vd, err := parseDate(p+"ValDt/Dt", n.ValDt.Dt)
		if err != nil {
			return Statement{}, err
		}
		e := Entry{Amount: amt, Indicator: CreditDebit(n.CdtDbtInd), BookingDate: bd, ValueDate: vd}
		if n.NtryDtls != nil {
			e.EndToEndID = n.NtryDtls.TxDtls.Refs.EndToEndID
			e.UETR = n.NtryDtls.TxDtls.Refs.UETR
		}
		m.Entries = append(m.Entries, e)
	}
	if err := m.validate(); err != nil {
		return Statement{}, err
	}
	return m, nil
}
