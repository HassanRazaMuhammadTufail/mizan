package iso20022

import (
	"encoding/xml"
	"time"
)

// PaymentReturn is a pacs.004.001.09 returning exactly one transaction.
type PaymentReturn struct {
	MessageID          string
	CreatedAt          time.Time
	SettlementMethod   SettlementMethod
	ReturnID           string // optional
	OriginalEndToEndID string
	OriginalUETR       string
	Amount             Amount // returned interbank settlement amount, > 0
	ReasonCode         string // external return reason code, e.g. AC04, AC01, MD06
}

type pacs004Doc struct {
	XMLName xml.Name    `xml:"urn:iso:std:iso:20022:tech:xsd:pacs.004.001.09 Document"`
	Msg     pacs004Body `xml:"PmtRtr"`
}

type pacs004Body struct {
	GrpHdr grpHdrSettle `xml:"GrpHdr"`
	Txs    []pacs004Tx  `xml:"TxInf"`
}

type pacs004Tx struct {
	RtrID           string    `xml:"RtrId,omitempty"`
	OrgnlEndToEndID string    `xml:"OrgnlEndToEndId"`
	OrgnlUETR       string    `xml:"OrgnlUETR"`
	Amt             amtXML    `xml:"RtrdIntrBkSttlmAmt"`
	RtrRsnInf       reasonXML `xml:"RtrRsnInf"`
}

const (
	p4Grp = "PmtRtr/GrpHdr/"
	p4Tx  = "PmtRtr/TxInf/"
)

func (m PaymentReturn) validate() error {
	return firstErr(
		checkText(p4Grp+"MsgId", m.MessageID, max35, true),
		checkDateTime(p4Grp+"CreDtTm", m.CreatedAt),
		checkSettlement(p4Grp+"SttlmInf/SttlmMtd", m.SettlementMethod),
		checkText(p4Tx+"RtrId", m.ReturnID, max35, false),
		checkText(p4Tx+"OrgnlEndToEndId", m.OriginalEndToEndID, max35, true),
		checkUETR(p4Tx+"OrgnlUETR", m.OriginalUETR),
		checkAmount(p4Tx+"RtrdIntrBkSttlmAmt", m.Amount, true),
		checkPattern(p4Tx+"RtrRsnInf/Rsn/Cd", m.ReasonCode, reasonRE, "reason code"),
	)
}

// BuildPaymentReturn validates m and renders a pacs.004.001.09 document.
func BuildPaymentReturn(m PaymentReturn) ([]byte, error) {
	if err := m.validate(); err != nil {
		return nil, err
	}
	amt, err := fmtAmt(m.Amount)
	if err != nil {
		return nil, fieldErr(p4Tx+"RtrdIntrBkSttlmAmt", err.Error())
	}
	return marshalDoc(pacs004Doc{Msg: pacs004Body{
		GrpHdr: grpHdrSettle{
			MsgID:    m.MessageID,
			CreDtTm:  m.CreatedAt.Format(layoutDateTime),
			NbOfTxs:  "1",
			SttlmInf: settleXML{SttlmMtd: string(m.SettlementMethod)},
		},
		Txs: []pacs004Tx{{
			RtrID:           m.ReturnID,
			OrgnlEndToEndID: m.OriginalEndToEndID,
			OrgnlUETR:       m.OriginalUETR,
			Amt:             amt,
			RtrRsnInf:       reasonXML{Rsn: cdXML{Cd: m.ReasonCode}},
		}},
	}})
}

// ParsePaymentReturn hardens, decodes and validates a pacs.004.001.09.
func ParsePaymentReturn(data []byte) (PaymentReturn, error) {
	var doc pacs004Doc
	if err := decode(data, NamespacePacs004, &doc); err != nil {
		return PaymentReturn{}, err
	}
	g := doc.Msg.GrpHdr
	if g.NbOfTxs != "1" {
		return PaymentReturn{}, fieldErr(p4Grp+"NbOfTxs", "must be 1")
	}
	if len(doc.Msg.Txs) != 1 {
		return PaymentReturn{}, fieldErr(p4Tx[:len(p4Tx)-1], "exactly one required")
	}
	created, err := parseDateTime(p4Grp+"CreDtTm", g.CreDtTm)
	if err != nil {
		return PaymentReturn{}, err
	}
	tx := doc.Msg.Txs[0]
	amt, err := parseAmt(p4Tx+"RtrdIntrBkSttlmAmt", tx.Amt)
	if err != nil {
		return PaymentReturn{}, err
	}
	m := PaymentReturn{
		MessageID:          g.MsgID,
		CreatedAt:          created,
		SettlementMethod:   SettlementMethod(g.SttlmInf.SttlmMtd),
		ReturnID:           tx.RtrID,
		OriginalEndToEndID: tx.OrgnlEndToEndID,
		OriginalUETR:       tx.OrgnlUETR,
		Amount:             amt,
		ReasonCode:         tx.RtrRsnInf.Rsn.Cd,
	}
	if err := m.validate(); err != nil {
		return PaymentReturn{}, err
	}
	return m, nil
}
