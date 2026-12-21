package iso20022

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/xml"
	"time"
)

// SettlementMethod is SttlmInf/SttlmMtd.
type SettlementMethod string

// Settlement methods. An instant rail with a clearing system uses CLRG.
const (
	SettleINDA SettlementMethod = "INDA"
	SettleINGA SettlementMethod = "INGA"
	SettleCOVE SettlementMethod = "COVE"
	SettleCLRG SettlementMethod = "CLRG"
)

func checkSettlement(path string, m SettlementMethod) error {
	return checkOneOf(path, string(m), "INDA", "INGA", "COVE", "CLRG")
}

// Party is a debtor or creditor: name, account IBAN and the agent's BIC,
// and optionally an identification of the person (Id/PrvtId/Othr).
type Party struct {
	Name     string
	IBAN     string
	AgentBIC string
	// ID is the party's identification, for example the originator's
	// customer identification number (FATF R.16). Zero: none sent.
	ID PersonID
}

// PersonID is one PartyIdentification135 Id/PrvtId/Othr: an identifier,
// the code of its scheme (ExternalPersonIdentification1Code, for example
// CUST for a customer identification number or NIDN for a national
// identity number) and who issued it.
type PersonID struct {
	ID     string // Max35Text
	Scheme string // a code of 1 to 4 upper-case letters
	Issuer string // optional, Max35Text, for example the issuing bank's BIC
}

// IsZero reports whether no identification is set.
func (p PersonID) IsZero() bool { return p == PersonID{} }

// CreditTransfer is a pacs.008.001.08 with exactly one transaction. Charge
// bearer is always SLEV.
type CreditTransfer struct {
	MessageID        string
	CreatedAt        time.Time // UTC, whole seconds
	SettlementMethod SettlementMethod
	InstructionID    string // optional
	EndToEndID       string
	UETR             string // UUIDv4, lower case
	Amount           Amount // interbank settlement amount, > 0
	Debtor           Party
	Creditor         Party
	RemittanceInfo   string // optional, unstructured, max 140
}

// NewUETR returns a random UUIDv4 in the lower-case form UETR requires.
func NewUETR() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	h := hex.EncodeToString(b[:])
	return h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:], nil
}

type pacs008Doc struct {
	XMLName xml.Name    `xml:"urn:iso:std:iso:20022:tech:xsd:pacs.008.001.08 Document"`
	Msg     pacs008Body `xml:"FIToFICstmrCdtTrf"`
}

type pacs008Body struct {
	GrpHdr grpHdrSettle `xml:"GrpHdr"`
	Txs    []pacs008Tx  `xml:"CdtTrfTxInf"`
}

type pmtIDXML struct {
	InstrID    string `xml:"InstrId,omitempty"`
	EndToEndID string `xml:"EndToEndId"`
	UETR       string `xml:"UETR"`
}

type rmtInfXML struct {
	Ustrd string `xml:"Ustrd"`
}

// partyXML is PartyIdentification135 as far as Mizan uses it: Nm, then
// (PstlAdr not sent) Id/PrvtId/Othr.
type partyXML struct {
	Nm string      `xml:"Nm"`
	ID *partyIDXML `xml:"Id,omitempty"`
}

type partyIDXML struct {
	PrvtID prvtIDXML `xml:"PrvtId"`
}

type prvtIDXML struct {
	Othr othrIDXML `xml:"Othr"`
}

type othrIDXML struct {
	ID      string `xml:"Id"`
	SchmeNm cdXML  `xml:"SchmeNm"`
	Issr    string `xml:"Issr,omitempty"`
}

func partyOut(p Party) partyXML {
	x := partyXML{Nm: p.Name}
	if !p.ID.IsZero() {
		x.ID = &partyIDXML{PrvtID: prvtIDXML{Othr: othrIDXML{ID: p.ID.ID, SchmeNm: cdXML{Cd: p.ID.Scheme}, Issr: p.ID.Issuer}}}
	}
	return x
}

// partyIn reads the one identification Mizan models. Any other form a
// sender may use (OrgId, a proprietary scheme, date and place of birth)
// is not modelled and is dropped rather than refused, so a valid message
// from another bank is never rejected for it.
func partyIn(x partyXML) PersonID {
	if x.ID == nil {
		return PersonID{}
	}
	o := x.ID.PrvtID.Othr
	id := PersonID{ID: o.ID, Scheme: o.SchmeNm.Cd, Issuer: o.Issr}
	if checkPersonID("", id) != nil {
		return PersonID{}
	}
	return id
}

type pacs008Tx struct {
	PmtID    pmtIDXML   `xml:"PmtId"`
	Amt      amtXML     `xml:"IntrBkSttlmAmt"`
	ChrgBr   string     `xml:"ChrgBr"`
	Dbtr     partyXML   `xml:"Dbtr"`
	DbtrAcct acctXML    `xml:"DbtrAcct"`
	DbtrAgt  agentXML   `xml:"DbtrAgt"`
	CdtrAgt  agentXML   `xml:"CdtrAgt"`
	Cdtr     partyXML   `xml:"Cdtr"`
	CdtrAcct acctXML    `xml:"CdtrAcct"`
	RmtInf   *rmtInfXML `xml:"RmtInf,omitempty"`
}

const (
	p8Grp = "FIToFICstmrCdtTrf/GrpHdr/"
	p8Tx  = "FIToFICstmrCdtTrf/CdtTrfTxInf/"
)

func checkParty(tx, party, acct, agent string, p Party) error {
	return firstErr(
		checkText(tx+party+"/Nm", p.Name, max140, true),
		checkPersonID(tx+party+"/Id/PrvtId/Othr/", p.ID),
		checkIBAN(tx+acct+"/Id/IBAN", p.IBAN),
		checkBIC(tx+agent+"/FinInstnId/BICFI", p.AgentBIC),
	)
}

func checkPersonID(path string, id PersonID) error {
	if id.IsZero() {
		return nil
	}
	return firstErr(
		checkText(path+"Id", id.ID, max35, true),
		checkPattern(path+"SchmeNm/Cd", id.Scheme, schemeRE, "person identification scheme code"),
		checkText(path+"Issr", id.Issuer, max35, false),
	)
}

func (m CreditTransfer) validate() error {
	return firstErr(
		checkText(p8Grp+"MsgId", m.MessageID, max35, true),
		checkDateTime(p8Grp+"CreDtTm", m.CreatedAt),
		checkSettlement(p8Grp+"SttlmInf/SttlmMtd", m.SettlementMethod),
		checkText(p8Tx+"PmtId/InstrId", m.InstructionID, max35, false),
		checkText(p8Tx+"PmtId/EndToEndId", m.EndToEndID, max35, true),
		checkUETR(p8Tx+"PmtId/UETR", m.UETR),
		checkAmount(p8Tx+"IntrBkSttlmAmt", m.Amount, true),
		checkParty(p8Tx, "Dbtr", "DbtrAcct", "DbtrAgt", m.Debtor),
		checkParty(p8Tx, "Cdtr", "CdtrAcct", "CdtrAgt", m.Creditor),
		checkText(p8Tx+"RmtInf/Ustrd", m.RemittanceInfo, max140, false),
	)
}

// BuildCreditTransfer validates m and renders a pacs.008.001.08 document.
func BuildCreditTransfer(m CreditTransfer) ([]byte, error) {
	if err := m.validate(); err != nil {
		return nil, err
	}
	amt, err := fmtAmt(m.Amount)
	if err != nil {
		return nil, fieldErr(p8Tx+"IntrBkSttlmAmt", err.Error())
	}
	tx := pacs008Tx{
		PmtID:    pmtIDXML{InstrID: m.InstructionID, EndToEndID: m.EndToEndID, UETR: m.UETR},
		Amt:      amt,
		ChrgBr:   "SLEV",
		Dbtr:     partyOut(m.Debtor),
		DbtrAcct: acctXML{ID: ibanXML{IBAN: m.Debtor.IBAN}},
		DbtrAgt:  agentXML{FinInstnID: bicXML{BICFI: m.Debtor.AgentBIC}},
		CdtrAgt:  agentXML{FinInstnID: bicXML{BICFI: m.Creditor.AgentBIC}},
		Cdtr:     partyOut(m.Creditor),
		CdtrAcct: acctXML{ID: ibanXML{IBAN: m.Creditor.IBAN}},
	}
	if m.RemittanceInfo != "" {
		tx.RmtInf = &rmtInfXML{Ustrd: m.RemittanceInfo}
	}
	return marshalDoc(pacs008Doc{Msg: pacs008Body{
		GrpHdr: grpHdrSettle{
			MsgID:    m.MessageID,
			CreDtTm:  m.CreatedAt.Format(layoutDateTime),
			NbOfTxs:  "1",
			SttlmInf: settleXML{SttlmMtd: string(m.SettlementMethod)},
		},
		Txs: []pacs008Tx{tx},
	}})
}

// ParseCreditTransfer hardens, decodes and validates a pacs.008.001.08.
func ParseCreditTransfer(data []byte) (CreditTransfer, error) {
	var doc pacs008Doc
	if err := decode(data, NamespacePacs008, &doc); err != nil {
		return CreditTransfer{}, err
	}
	g := doc.Msg.GrpHdr
	if g.NbOfTxs != "1" {
		return CreditTransfer{}, fieldErr(p8Grp+"NbOfTxs", "must be 1")
	}
	if len(doc.Msg.Txs) != 1 {
		return CreditTransfer{}, fieldErr(p8Tx[:len(p8Tx)-1], "exactly one required")
	}
	tx := doc.Msg.Txs[0]
	if tx.ChrgBr != "SLEV" {
		return CreditTransfer{}, fieldErr(p8Tx+"ChrgBr", "must be SLEV")
	}
	created, err := parseDateTime(p8Grp+"CreDtTm", g.CreDtTm)
	if err != nil {
		return CreditTransfer{}, err
	}
	amt, err := parseAmt(p8Tx+"IntrBkSttlmAmt", tx.Amt)
	if err != nil {
		return CreditTransfer{}, err
	}
	m := CreditTransfer{
		MessageID:        g.MsgID,
		CreatedAt:        created,
		SettlementMethod: SettlementMethod(g.SttlmInf.SttlmMtd),
		InstructionID:    tx.PmtID.InstrID,
		EndToEndID:       tx.PmtID.EndToEndID,
		UETR:             tx.PmtID.UETR,
		Amount:           amt,
		Debtor: Party{Name: tx.Dbtr.Nm, IBAN: tx.DbtrAcct.ID.IBAN, AgentBIC: tx.DbtrAgt.FinInstnID.BICFI,
			ID: partyIn(tx.Dbtr)},
		Creditor: Party{Name: tx.Cdtr.Nm, IBAN: tx.CdtrAcct.ID.IBAN, AgentBIC: tx.CdtrAgt.FinInstnID.BICFI,
			ID: partyIn(tx.Cdtr)},
	}
	if tx.RmtInf != nil {
		m.RemittanceInfo = tx.RmtInf.Ustrd
	}
	if err := m.validate(); err != nil {
		return CreditTransfer{}, err
	}
	return m, nil
}
