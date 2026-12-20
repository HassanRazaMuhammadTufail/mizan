package iso20022

import (
	"encoding/xml"
	"time"
)

// TxStatus is TxInfAndSts/TxSts.
type TxStatus string

// Supported transaction statuses.
const (
	StatusACSC TxStatus = "ACSC" // settlement completed
	StatusACCP TxStatus = "ACCP" // accepted, customer profile checked
	StatusRJCT TxStatus = "RJCT" // rejected; ReasonCode required
	StatusPDNG TxStatus = "PDNG" // pending
)

// StatusReport is a pacs.002.001.10 reporting on exactly one transaction.
type StatusReport struct {
	MessageID           string
	CreatedAt           time.Time
	OriginalMessageID   string
	OriginalMessageName string // e.g. "pacs.008.001.08"
	OriginalEndToEndID  string
	OriginalUETR        string
	Status              TxStatus
	ReasonCode          string // external status reason code (e.g. AC04); required for RJCT
}

type pacs002Doc struct {
	XMLName xml.Name    `xml:"urn:iso:std:iso:20022:tech:xsd:pacs.002.001.10 Document"`
	Msg     pacs002Body `xml:"FIToFIPmtStsRpt"`
}

type pacs002Body struct {
	GrpHdr grpHdrBasic `xml:"GrpHdr"`
	Orgnl  orgnlGrpXML `xml:"OrgnlGrpInfAndSts"`
	Txs    []pacs002Tx `xml:"TxInfAndSts"`
}

type orgnlGrpXML struct {
	OrgnlMsgID   string `xml:"OrgnlMsgId"`
	OrgnlMsgNmID string `xml:"OrgnlMsgNmId"`
}

type pacs002Tx struct {
	OrgnlEndToEndID string     `xml:"OrgnlEndToEndId"`
	OrgnlUETR       string     `xml:"OrgnlUETR"`
	TxSts           string     `xml:"TxSts"`
	StsRsnInf       *reasonXML `xml:"StsRsnInf,omitempty"`
}

const (
	p2Grp = "FIToFIPmtStsRpt/GrpHdr/"
	p2Org = "FIToFIPmtStsRpt/OrgnlGrpInfAndSts/"
	p2Tx  = "FIToFIPmtStsRpt/TxInfAndSts/"
	p2Rsn = p2Tx + "StsRsnInf/Rsn/Cd"
)

func (m StatusReport) validate() error {
	var rsn error
	if m.ReasonCode != "" {
		rsn = checkPattern(p2Rsn, m.ReasonCode, reasonRE, "reason code")
	} else if m.Status == StatusRJCT {
		rsn = fieldErr(p2Rsn, "required when status is RJCT")
	}
	return firstErr(
		checkText(p2Grp+"MsgId", m.MessageID, max35, true),
		checkDateTime(p2Grp+"CreDtTm", m.CreatedAt),
		checkText(p2Org+"OrgnlMsgId", m.OriginalMessageID, max35, true),
		checkPattern(p2Org+"OrgnlMsgNmId", m.OriginalMessageName, msgNameRE, "message name"),
		checkText(p2Tx+"OrgnlEndToEndId", m.OriginalEndToEndID, max35, true),
		checkUETR(p2Tx+"OrgnlUETR", m.OriginalUETR),
		checkOneOf(p2Tx+"TxSts", string(m.Status), "ACSC", "ACCP", "RJCT", "PDNG"),
		rsn,
	)
}

// BuildStatusReport validates m and renders a pacs.002.001.10 document.
func BuildStatusReport(m StatusReport) ([]byte, error) {
	if err := m.validate(); err != nil {
		return nil, err
	}
	tx := pacs002Tx{OrgnlEndToEndID: m.OriginalEndToEndID, OrgnlUETR: m.OriginalUETR, TxSts: string(m.Status)}
	if m.ReasonCode != "" {
		tx.StsRsnInf = &reasonXML{Rsn: cdXML{Cd: m.ReasonCode}}
	}
	return marshalDoc(pacs002Doc{Msg: pacs002Body{
		GrpHdr: grpHdrBasic{MsgID: m.MessageID, CreDtTm: m.CreatedAt.Format(layoutDateTime)},
		Orgnl:  orgnlGrpXML{OrgnlMsgID: m.OriginalMessageID, OrgnlMsgNmID: m.OriginalMessageName},
		Txs:    []pacs002Tx{tx},
	}})
}

// ParseStatusReport hardens, decodes and validates a pacs.002.001.10.
func ParseStatusReport(data []byte) (StatusReport, error) {
	var doc pacs002Doc
	if err := decode(data, NamespacePacs002, &doc); err != nil {
		return StatusReport{}, err
	}
	if len(doc.Msg.Txs) != 1 {
		return StatusReport{}, fieldErr(p2Tx[:len(p2Tx)-1], "exactly one required")
	}
	created, err := parseDateTime(p2Grp+"CreDtTm", doc.Msg.GrpHdr.CreDtTm)
	if err != nil {
		return StatusReport{}, err
	}
	tx := doc.Msg.Txs[0]
	m := StatusReport{
		MessageID:           doc.Msg.GrpHdr.MsgID,
		CreatedAt:           created,
		OriginalMessageID:   doc.Msg.Orgnl.OrgnlMsgID,
		OriginalMessageName: doc.Msg.Orgnl.OrgnlMsgNmID,
		OriginalEndToEndID:  tx.OrgnlEndToEndID,
		OriginalUETR:        tx.OrgnlUETR,
		Status:              TxStatus(tx.TxSts),
	}
	if tx.StsRsnInf != nil {
		m.ReasonCode = tx.StsRsnInf.Rsn.Cd
	}
	if err := m.validate(); err != nil {
		return StatusReport{}, err
	}
	return m, nil
}
