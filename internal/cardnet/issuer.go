package cardnet

import (
	"context"
	"fmt"
	"io"
	"time"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/iso8583"
)

// MessageRecord is one frame the network sent or received, with the PAN
// masked: what the control API shows for message-level assertions.
type MessageRecord struct {
	Seq          int    `json:"seq"`
	Direction    string `json:"direction"` // "to_issuer" or "from_issuer"
	MTI          string `json:"mti"`
	STAN         string `json:"stan"`
	RRN          string `json:"rrn"`
	PANMasked    string `json:"pan_masked,omitempty"`
	Processing   string `json:"processing_code,omitempty"`
	Amount       int64  `json:"amount_minor"`
	Currency     string `json:"currency"`
	AuthCode     string `json:"auth_code,omitempty"`
	ResponseCode string `json:"response_code,omitempty"`
	OriginalData string `json:"original_data,omitempty"`
	Note         string `json:"note,omitempty"`
}

const maxRecords = 10000

func (n *Network) record(dir string, m *iso8583.Message, note string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	r := MessageRecord{
		Seq: len(n.msgs) + 1, Direction: dir, MTI: m.MTI, STAN: m.STAN, RRN: m.RRN,
		Processing: m.ProcessingCode, Amount: m.Amount, Currency: m.Currency, AuthCode: m.AuthCode,
		ResponseCode: m.ResponseCode, OriginalData: m.OriginalData, Note: note,
	}
	if m.PAN != "" {
		r.PANMasked = m.PAN.Masked()
	}
	if len(n.msgs) < maxRecords {
		n.msgs = append(n.msgs, r)
	}
	key := m.MTI + " sent"
	if dir == "from_issuer" {
		key = m.MTI + " received"
	}
	n.counters.Messages[key]++
}

// Messages returns every frame so far, in order.
func (n *Network) Messages() []MessageRecord {
	n.mu.Lock()
	defer n.mu.Unlock()
	return append([]MessageRecord{}, n.msgs...)
}

func (n *Network) count(f func(c *Counters)) {
	n.mu.Lock()
	f(&n.counters)
	n.mu.Unlock()
}

// exchange options.
type xopt struct {
	reply   string // expected response MTI, "" for an advice
	hangUp  bool   // timeout fault: give up straight after sending
	note    string
	timeout time.Duration
}

// exchange sends m to the issuer on a fresh mutually authenticated
// connection and, for a request, reads the answer. A timeout returns
// errTimeout; every other failure is wrapped in ErrIssuerError.
func (n *Network) exchange(ctx context.Context, m *iso8583.Message, o xopt) (*iso8583.Message, error) {
	wire, err := iso8583.Encode(m)
	if err != nil {
		return nil, fmt.Errorf("%w: encode %s: %w", ErrIssuerError, m.MTI, err)
	}
	cctx, cancel := context.WithTimeout(ctx, o.timeout)
	defer cancel()
	conn, err := n.dial(cctx)
	if err != nil {
		n.count(func(c *Counters) { c.IssuerErrors++ })
		return nil, fmt.Errorf("%w: connect: %w", ErrIssuerError, err)
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(o.timeout))
	n.record("to_issuer", m, o.note)
	if err := WriteFrame(conn, wire); err != nil {
		n.count(func(c *Counters) { c.IssuerErrors++ })
		return nil, fmt.Errorf("%w: send: %w", ErrIssuerError, err)
	}
	if o.reply == "" {
		// An advice has no answer. Wait for the issuer to close the
		// connection, which it does once it has read the frame, so that
		// successive frames reach it in the order they were sent. A slow
		// close is not an error.
		_, _ = io.Copy(io.Discard, io.LimitReader(conn, 1024))
		return nil, nil
	}
	if o.hangUp {
		n.count(func(c *Counters) { c.Timeouts++ })
		return nil, errTimeout
	}
	b, err := ReadFrame(conn)
	if err != nil {
		if isTimeout(err) {
			n.count(func(c *Counters) { c.Timeouts++ })
			return nil, errTimeout
		}
		n.count(func(c *Counters) { c.IssuerErrors++ })
		return nil, fmt.Errorf("%w: receive: %w", ErrIssuerError, err)
	}
	resp, err := iso8583.Decode(b)
	if err != nil {
		n.count(func(c *Counters) { c.IssuerErrors++ })
		return nil, fmt.Errorf("%w: reply: %w", ErrIssuerError, err)
	}
	n.record("from_issuer", resp, "")
	if resp.MTI != o.reply || resp.STAN != m.STAN || resp.RRN != m.RRN {
		n.count(func(c *Counters) { c.IssuerErrors++ })
		return nil, fmt.Errorf("%w: reply does not match the request", ErrIssuerError)
	}
	return resp, nil
}

// next returns fresh STAN and RRN values.
func (n *Network) nextIDs() (stan, rrn string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.stan = n.stan%999999 + 1
	n.rrn++
	return fmt.Sprintf("%06d", n.stan), fmt.Sprintf("%012d", 600000000000+n.rrn)
}

// base builds the common fields of a request for a, with new STAN (and RRN
// when fresh). Times come from the business date and the clock.
func (n *Network) base(a *auth, mti, proc string, amount int64, fresh bool) iso8583.Message {
	stan, rrn := n.nextIDs()
	if !fresh {
		rrn = a.req.RRN
	}
	d := n.BusinessDate()
	t := n.now().UTC()
	hms := t.Format("150405")
	return iso8583.Message{
		MTI: mti, PAN: a.req.PAN, ProcessingCode: proc, Amount: amount,
		TransmissionDateTime: d.Format("0102") + hms, STAN: stan, LocalTime: hms, LocalDate: d.Format("0102"),
		Expiry: a.req.Expiry, MCC: a.merchant.MCC, POSEntryMode: a.req.POSEntryMode,
		AcquirerID: a.merchant.AcquirerID, RRN: rrn, TerminalID: a.merchant.TerminalID,
		MerchantID: a.merchant.ID, MerchantNameLocation: a.merchant.Name, Currency: a.currency,
	}
}
