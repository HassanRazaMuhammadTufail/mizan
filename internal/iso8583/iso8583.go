package iso8583

import (
	"errors"
	"strconv"
)

// MaxMessageSize is the largest message Decode accepts, in bytes.
const MaxMessageSize = 1024

// Message types in this profile.
const (
	MTIAuthRequest     = "0100"
	MTIAuthResponse    = "0110"
	MTIAuthAdvice      = "0120"
	MTIFinancialReq    = "0200"
	MTIFinancialResp   = "0210"
	MTIFinancialAdvice = "0220"
	MTIReversalRequest = "0400"
	MTIReversalResp    = "0410"
)

// A few response codes (field 39) used by the simulator. They are this
// profile's own set.
const (
	RespApproved          = "00"
	RespDoNotHonour       = "05"
	RespInvalidTxn        = "12"
	RespInvalidAmount     = "13"
	RespInvalidCard       = "14"
	RespFormatError       = "30"
	RespExpiredCard       = "54"
	RespInsufficientFunds = "51"
	RespSystemError       = "96"
)

// Structural errors. They carry no input data.
var (
	ErrTooLarge     = errors.New("iso8583: message too large")
	ErrTrailingData = errors.New("iso8583: trailing data after message")
)

// FieldError names the offending field and why. Field 0 is the MTI and field
// 1 the bitmap. It never contains the field's value.
type FieldError struct {
	Field  int
	Name   string
	Reason string
}

func (e *FieldError) Error() string {
	return "iso8583: field " + strconv.Itoa(e.Field) + " (" + e.Name + "): " + e.Reason
}

func fieldErr(no int, name, reason string) error {
	return &FieldError{Field: no, Name: name, Reason: reason}
}

// Message is one ISO 8583-style message. A string field is absent when empty.
// Amount and Currency map to fields 4 and 49 and are both required by every
// MTI. Use Validate (or Encode) to check required fields and values.
type Message struct {
	MTI                  string
	PAN                  PAN    // 2
	ProcessingCode       string // 3
	Amount               int64  // 4, minor units of Currency
	TransmissionDateTime string // 7 MMDDhhmmss
	STAN                 string // 11
	LocalTime            string // 12 hhmmss
	LocalDate            string // 13 MMDD
	Expiry               Expiry // 14 YYMM
	MCC                  string // 18
	POSEntryMode         string // 22
	AcquirerID           string // 32
	RRN                  string // 37
	AuthCode             string // 38
	ResponseCode         string // 39
	TerminalID           string // 41
	MerchantID           string // 42
	MerchantNameLocation string // 43
	Currency             string // 49 numeric ISO 4217
	OriginalData         string // 90
}

type kind int

const (
	kN kind = iota
	kAN
	kANS
)

type lenKind int

const (
	fixed lenKind = iota
	llvar
)

type spec struct {
	no   int
	name string
	kind kind
	lk   lenKind
	max  int // fixed length, or maximum for variable
	get  func(*Message) string
	set  func(*Message, string)
}

func str(p func(*Message) *string) (func(*Message) string, func(*Message, string)) {
	return func(m *Message) string { return *p(m) }, func(m *Message, v string) { *p(m) = v }
}

func mk(no int, name string, k kind, lk lenKind, size int, p func(*Message) *string) spec {
	g, s := str(p)
	return spec{no, name, k, lk, size, g, s}
}

// fields is the field table, ascending by number.
var fields = []spec{
	{2, "PAN", kN, llvar, 19,
		func(m *Message) string { return string(m.PAN) },
		func(m *Message, v string) { m.PAN = PAN(v) }},
	mk(3, "processing code", kN, fixed, 6, func(m *Message) *string { return &m.ProcessingCode }),
	{4, "amount", kN, fixed, 12,
		func(m *Message) string {
			if m.Amount == 0 && m.Currency == "" {
				return ""
			}
			if m.Amount < 0 || m.Amount > 999999999999 {
				return "?" // fails validation without echoing the value
			}
			return pad12(m.Amount)
		},
		func(m *Message, v string) { m.Amount, _ = strconv.ParseInt(v, 10, 64) }},
	mk(7, "transmission date and time", kN, fixed, 10, func(m *Message) *string { return &m.TransmissionDateTime }),
	mk(11, "STAN", kN, fixed, 6, func(m *Message) *string { return &m.STAN }),
	mk(12, "local time", kN, fixed, 6, func(m *Message) *string { return &m.LocalTime }),
	mk(13, "local date", kN, fixed, 4, func(m *Message) *string { return &m.LocalDate }),
	{14, "expiry", kN, fixed, 4,
		func(m *Message) string { return string(m.Expiry) },
		func(m *Message, v string) { m.Expiry = Expiry(v) }},
	mk(18, "merchant category code", kN, fixed, 4, func(m *Message) *string { return &m.MCC }),
	mk(22, "POS entry mode", kN, fixed, 3, func(m *Message) *string { return &m.POSEntryMode }),
	mk(32, "acquirer id", kN, llvar, 11, func(m *Message) *string { return &m.AcquirerID }),
	mk(37, "RRN", kAN, fixed, 12, func(m *Message) *string { return &m.RRN }),
	mk(38, "authorisation code", kAN, fixed, 6, func(m *Message) *string { return &m.AuthCode }),
	mk(39, "response code", kAN, fixed, 2, func(m *Message) *string { return &m.ResponseCode }),
	mk(41, "terminal id", kANS, fixed, 8, func(m *Message) *string { return &m.TerminalID }),
	mk(42, "merchant id", kANS, fixed, 15, func(m *Message) *string { return &m.MerchantID }),
	mk(43, "merchant name and location", kANS, fixed, 40, func(m *Message) *string { return &m.MerchantNameLocation }),
	mk(49, "currency", kN, fixed, 3, func(m *Message) *string { return &m.Currency }),
	mk(90, "original data elements", kN, fixed, 42, func(m *Message) *string { return &m.OriginalData }),
}

var fieldByNo = func() map[int]*spec {
	m := make(map[int]*spec, len(fields))
	for i := range fields {
		m[fields[i].no] = &fields[i]
	}
	return m
}()

func pad12(v int64) string {
	s := strconv.FormatInt(v, 10)
	for len(s) < 12 {
		s = "0" + s
	}
	return s
}

var (
	reqSet  = []int{2, 3, 4, 7, 11, 12, 13, 14, 18, 22, 32, 37, 41, 42, 43, 49}
	respSet = []int{3, 4, 7, 11, 32, 37, 39, 41, 49}
)

func join(a []int, more ...int) []int { return append(append([]int(nil), a...), more...) }

// required lists the mandatory fields for each supported MTI.
var required = map[string][]int{
	MTIAuthRequest:     reqSet,
	MTIAuthResponse:    respSet,
	MTIAuthAdvice:      join(reqSet, 38),
	MTIFinancialReq:    reqSet,
	MTIFinancialResp:   respSet,
	MTIFinancialAdvice: join(reqSet, 38, 90),
	MTIReversalRequest: join(reqSet, 90),
	MTIReversalResp:    respSet,
}
