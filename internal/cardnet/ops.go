package cardnet

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/iso8583"
)

const (
	procPurchase = "000000" // goods and services
	procRefund   = "200000" // return of goods (credit)
)

// AuthoriseRequest is the merchant side of a new authorisation.
type AuthoriseRequest struct {
	Token string `json:"token"`
	Merchant
	Amount   int64  `json:"amount_minor"`
	Currency string `json:"currency,omitempty"` // numeric ISO 4217, default 784
	// ValidityDays overrides how long the authorisation can be captured.
	ValidityDays int `json:"validity_days,omitempty"`
}

// AuthView is an authorisation as the control API shows it. It never holds
// the PAN.
type AuthView struct {
	ID           string       `json:"id"`
	Token        string       `json:"token"`
	PANMasked    string       `json:"pan_masked"`
	MerchantID   string       `json:"merchant_id"`
	State        string       `json:"state"`
	Amount       int64        `json:"amount_minor"`
	Currency     string       `json:"currency"`
	ResponseCode string       `json:"response_code,omitempty"`
	AuthCode     string       `json:"auth_code,omitempty"`
	StandIn      bool         `json:"stand_in,omitempty"`
	STAN         string       `json:"stan"`
	RRN          string       `json:"rrn"`
	AuthorisedOn string       `json:"authorised_on"`
	ExpiresOn    string       `json:"expires_on"`
	Expired      bool         `json:"expired"`
	Captured     int64        `json:"captured_minor"`
	Reversed     int64        `json:"reversed_minor"`
	Refunded     int64        `json:"refunded_minor"`
	ChargedBack  int64        `json:"charged_back_minor"`
	Raced        bool         `json:"reversal_raced_capture,omitempty"`
	Captures     []Movement   `json:"captures"`
	Reversals    []Movement   `json:"reversals"`
	Refunds      []Movement   `json:"refunds"`
	Chargebacks  []Chargeback `json:"chargebacks"`
}

const dateFmt = "2006-01-02"

// view must be called with n.mu held.
func (n *Network) view(a *auth) AuthView {
	nz := func(m []Movement) []Movement {
		if m == nil {
			return []Movement{}
		}
		return append([]Movement{}, m...)
	}
	cb := append([]Chargeback{}, a.chargebacks...)
	return AuthView{
		ID: a.id, Token: a.token, PANMasked: a.req.PAN.Masked(), MerchantID: a.merchant.ID, State: a.state,
		Amount: a.amount, Currency: a.currency, ResponseCode: a.respCode, AuthCode: a.authCode, StandIn: a.standIn,
		STAN: a.req.STAN, RRN: a.req.RRN, AuthorisedOn: a.on.Format(dateFmt), ExpiresOn: a.exp.Format(dateFmt),
		Expired:  n.date.After(a.exp),
		Captured: a.captured(), Reversed: a.reversed(), Refunded: a.refunded(), ChargedBack: a.disputed(),
		Raced: a.raced, Captures: nz(a.captures), Reversals: nz(a.reversals), Refunds: nz(a.refunds), Chargebacks: cb,
	}
}

// Authorisation returns one authorisation.
func (n *Network) Authorisation(id string) (AuthView, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	a := n.auths[id]
	if a == nil {
		return AuthView{}, fmt.Errorf("%w: authorisation %s", ErrNotFound, id)
	}
	return n.view(a), nil
}

// Authorisations lists them in creation order.
func (n *Network) Authorisations() []AuthView {
	n.mu.Lock()
	defer n.mu.Unlock()
	out := []AuthView{}
	for _, id := range n.order {
		out = append(out, n.view(n.auths[id]))
	}
	return out
}

func (n *Network) timeout() time.Duration {
	n.mu.Lock()
	defer n.mu.Unlock()
	return time.Duration(n.settings.TimeoutMS) * time.Millisecond
}

// lookup returns a private copy of an authorisation to work on; commit
// publishes it. Readers therefore never see a half-made change.
func (n *Network) lookup(id string) (*auth, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	a := n.auths[id]
	if a == nil {
		return nil, fmt.Errorf("%w: authorisation %s", ErrNotFound, id)
	}
	c := *a
	c.captures = append([]Movement(nil), a.captures...)
	c.refunds = append([]Movement(nil), a.refunds...)
	c.reversals = append([]Movement(nil), a.reversals...)
	c.chargebacks = append([]Chargeback(nil), a.chargebacks...)
	return &c, nil
}

// Authorise sends a 0100 for the card behind req.Token.
func (n *Network) Authorise(ctx context.Context, req AuthoriseRequest) (AuthView, error) {
	n.opMu.Lock()
	defer n.opMu.Unlock()

	n.mu.Lock()
	c, ok := n.vault[req.Token]
	n.mu.Unlock()
	if !ok {
		return AuthView{}, fmt.Errorf("%w: card token", ErrNotFound)
	}
	if req.Currency == "" {
		req.Currency = "784"
	}
	if _, ok := iso8583.Exponent(req.Currency); !ok {
		return AuthView{}, bad("unsupported currency")
	}
	if req.Amount <= 0 || req.Amount > 999999999999 {
		return AuthView{}, bad("amount_minor must be positive")
	}
	if req.ID == "" || len(req.ID) > 15 {
		return AuthView{}, bad("merchant_id is required (at most 15 characters)")
	}
	m := req.Merchant
	if m.Name == "" {
		m.Name = "TEST MERCHANT DUBAI AE"
	}
	if m.MCC == "" {
		m.MCC = "5411"
	}
	if m.TerminalID == "" {
		m.TerminalID = "TERM0001"
	}
	if m.AcquirerID == "" {
		m.AcquirerID = n.cfg.AcquirerID
	}
	days := n.cfg.ValidityDays
	if req.ValidityDays > 0 {
		days = req.ValidityDays
	}

	n.mu.Lock()
	n.authSeq++
	a := &auth{
		id: fmt.Sprintf("auth-%d", n.authSeq), token: req.Token, merchant: m, amount: req.Amount, currency: req.Currency,
		on: n.date, exp: n.date.AddDate(0, 0, days),
		req: iso8583.Message{PAN: c.pan, Expiry: c.expiry, POSEntryMode: "012"},
	}
	n.mu.Unlock()
	a.req = n.base(a, iso8583.MTIAuthRequest, procPurchase, req.Amount, true)

	if _, ok := n.take(ModeCaptureBeforeAuth, a.token, m.ID, ""); ok {
		a.state, a.authCode = StateDeferred, fmt.Sprintf("N%05d", n.authSeq)
		return n.commit(a), nil
	}
	_, timeoutFault := n.take(ModeIssuerTimeout, a.token, m.ID, "")
	_, dupFault := n.take(ModeDuplicateAuth, a.token, m.ID, "")
	if err := n.deliver0100(ctx, a, timeoutFault, dupFault); err != nil {
		return AuthView{}, err
	}
	return n.commit(a), nil
}

func (n *Network) commit(a *auth) AuthView {
	n.mu.Lock()
	defer n.mu.Unlock()
	if _, ok := n.auths[a.id]; !ok {
		n.order = append(n.order, a.id)
	}
	n.auths[a.id] = a
	return n.view(a)
}

// Release sends the 0100 of a deferred authorisation (capture_before_auth).
func (n *Network) Release(ctx context.Context, id string) (AuthView, error) {
	n.opMu.Lock()
	defer n.opMu.Unlock()
	a, err := n.lookup(id)
	if err != nil {
		return AuthView{}, err
	}
	if a.state != StateDeferred {
		return AuthView{}, conflict("authorisation %s is not deferred", id)
	}
	if err := n.deliver0100(ctx, a, false, false); err != nil {
		return AuthView{}, err
	}
	return n.commit(a), nil
}

// deliver0100 sends a.req and settles the authorisation from the answer, or
// stands in when there is none.
func (n *Network) deliver0100(ctx context.Context, a *auth, hangUp, dup bool) error {
	t := n.timeout()
	resp, err := n.exchange(ctx, &a.req, xopt{reply: iso8583.MTIAuthResponse, hangUp: hangUp, timeout: t})
	if dup && err == nil {
		// The identical frame again; the issuer must answer the same.
		again, err2 := n.exchange(ctx, &a.req, xopt{reply: iso8583.MTIAuthResponse, timeout: t, note: "duplicate"})
		if err2 == nil && (again.ResponseCode != resp.ResponseCode || again.AuthCode != resp.AuthCode) {
			n.count(func(c *Counters) { c.DuplicateMismatch++ })
		}
	}
	switch {
	case err == nil:
		if resp.ResponseCode == iso8583.RespApproved && resp.AuthCode == "" {
			return fmt.Errorf("%w: approval without an authorisation code", ErrIssuerError)
		}
		a.respCode, a.authCode, a.standIn = resp.ResponseCode, resp.AuthCode, false
		a.state = StateDeclined
		if resp.ResponseCode == iso8583.RespApproved {
			a.state = StateApproved
		}
		return nil
	case isTimeout(err):
		return n.standIn(ctx, a)
	default:
		return err
	}
}

// standIn decides for the issuer after a timeout: a 0120 advice with the
// decision, then (if configured) a 0400 for the 0100.
func (n *Network) standIn(ctx context.Context, a *auth) error {
	st := n.Settings()
	a.standIn = true
	a.respCode, a.authCode, a.state = iso8583.RespDoNotHonour, "", StateDeclined
	if a.amount <= st.StandInLimit {
		a.respCode, a.authCode, a.state = iso8583.RespApproved, fmt.Sprintf("S%05d", n.authSeq%100000), StateApproved
	}
	adv := a.req // same STAN, RRN and time: it is about that 0100
	adv.MTI, adv.AuthCode, adv.ResponseCode = iso8583.MTIAuthAdvice, a.authCode, a.respCode
	if adv.AuthCode == "" {
		adv.AuthCode = "000000" // field 38 is mandatory in a 0120; a decline has no code
	}
	if _, err := n.exchange(ctx, &adv, xopt{timeout: n.timeout(), note: "stand-in"}); err != nil {
		return err
	}
	n.count(func(c *Counters) { c.StandIns++ })
	n.log.Info("issuer did not answer, stood in", "auth", a.id, "response_code", a.respCode)
	if st.ReverseOnTimeout {
		rev := n.base(a, iso8583.MTIReversalRequest, procPurchase, a.amount, false)
		rev.OriginalData = iso8583.NewOriginalData(&a.req)
		resp, err := n.exchange(ctx, &rev, xopt{reply: iso8583.MTIReversalResp, timeout: n.timeout(), note: "stand-in reversal"})
		if err != nil {
			return err
		}
		if resp.ResponseCode == iso8583.RespApproved {
			a.reversals = append(a.reversals, n.movement(&rev, resp.ResponseCode))
			if a.state == StateApproved {
				a.state = StateReversed
			}
		}
	}
	return nil
}

func (n *Network) movement(m *iso8583.Message, code string) Movement {
	return Movement{STAN: m.STAN, RRN: m.RRN, Amount: m.Amount, ResponseCode: code, Date: n.BusinessDate().Format(dateFmt)}
}

// Capture sends a 0220 presentment against authorisation id. Several
// captures, each for part of the amount, are allowed up to the authorised
// total; they all carry field 90 pointing at the same 0100.
func (n *Network) Capture(ctx context.Context, id string, amount int64) (AuthView, error) {
	n.opMu.Lock()
	defer n.opMu.Unlock()
	a, err := n.lookup(id)
	if err != nil {
		return AuthView{}, err
	}
	if amount <= 0 {
		return AuthView{}, bad("amount_minor must be positive")
	}
	switch a.state {
	case StateApproved, StateDeferred:
	default:
		return AuthView{}, conflict("authorisation %s is %s and cannot be captured", id, a.state)
	}
	if a.captured()+amount > a.amount-a.reversed() {
		return AuthView{}, conflict("capture would exceed the authorised amount")
	}
	if n.BusinessDate().After(a.exp) {
		if _, ok := n.take(ModeCaptureAfterExpiry, a.token, a.merchant.ID, a.id); !ok {
			return AuthView{}, conflict("authorisation %s expired on %s", id, a.exp.Format(dateFmt))
		}
	}
	capt := n.base(a, iso8583.MTIFinancialAdvice, procPurchase, amount, false)
	capt.AuthCode = a.authCode
	capt.OriginalData = iso8583.NewOriginalData(&a.req)

	_, dup := n.take(ModeDuplicateCapture, a.token, a.merchant.ID, a.id)
	order, race := n.take(ModeReversalRacesCapture, a.token, a.merchant.ID, a.id)
	t := n.timeout()
	send := func() error {
		if _, err := n.exchange(ctx, &capt, xopt{timeout: t}); err != nil {
			return err
		}
		if dup {
			if _, err := n.exchange(ctx, &capt, xopt{timeout: t, note: "duplicate"}); err != nil {
				return err
			}
		}
		return nil
	}
	if !race {
		if err := send(); err != nil {
			return AuthView{}, err
		}
		a.captures = append(a.captures, n.movement(&capt, ""))
		return n.commit(a), nil
	}
	rev := n.base(a, iso8583.MTIReversalRequest, procPurchase, a.amount-a.captured()-a.reversed(), false)
	rev.OriginalData = iso8583.NewOriginalData(&a.req)
	reverse := func() error {
		resp, err := n.exchange(ctx, &rev, xopt{reply: iso8583.MTIReversalResp, timeout: t, note: "race"})
		if err != nil {
			return err
		}
		if resp.ResponseCode == iso8583.RespApproved {
			a.reversals = append(a.reversals, n.movement(&rev, resp.ResponseCode))
		}
		return nil
	}
	if order == "" {
		n.mu.Lock()
		if n.faults.rng.Intn(2) == 0 {
			order = OrderReversalFirst
		} else {
			order = OrderCaptureFirst
		}
		n.mu.Unlock()
	}
	first, second := reverse, send
	if order == OrderCaptureFirst {
		first, second = send, reverse
	}
	if err := first(); err != nil {
		return AuthView{}, err
	}
	if err := second(); err != nil {
		return AuthView{}, err
	}
	a.captures = append(a.captures, n.movement(&capt, ""))
	a.raced = true
	return n.commit(a), nil
}

// Reverse sends a 0400 releasing amount of the hold (the rest of the hold
// when amount is zero). The merchant uses it to void an authorisation or to
// release what a partial capture left.
func (n *Network) Reverse(ctx context.Context, id string, amount int64) (AuthView, error) {
	n.opMu.Lock()
	defer n.opMu.Unlock()
	a, err := n.lookup(id)
	if err != nil {
		return AuthView{}, err
	}
	if a.state != StateApproved && a.state != StateDeferred {
		return AuthView{}, conflict("authorisation %s is %s and cannot be reversed", id, a.state)
	}
	open := a.amount - a.captured() - a.reversed()
	if amount == 0 {
		amount = open
	}
	if amount <= 0 || amount > open {
		return AuthView{}, conflict("only %d minor units of the hold are left to reverse", open)
	}
	rev := n.base(a, iso8583.MTIReversalRequest, procPurchase, amount, false)
	rev.OriginalData = iso8583.NewOriginalData(&a.req)
	resp, err := n.exchange(ctx, &rev, xopt{reply: iso8583.MTIReversalResp, timeout: n.timeout()})
	if err != nil {
		return AuthView{}, err
	}
	a.reversals = append(a.reversals, n.movement(&rev, resp.ResponseCode))
	if resp.ResponseCode != iso8583.RespApproved {
		a.reversals = a.reversals[:len(a.reversals)-1]
	} else if a.captured() == 0 && a.reversed() == a.amount {
		a.state = StateReversed
	}
	return n.commit(a), nil
}

// Refund sends a 0200 credit (processing code 200000) for amount, referring
// to the original 0100 in field 90. It is refused unless that much captured
// money is still unrefunded.
func (n *Network) Refund(ctx context.Context, id string, amount int64) (AuthView, error) {
	n.opMu.Lock()
	defer n.opMu.Unlock()
	a, err := n.lookup(id)
	if err != nil {
		return AuthView{}, err
	}
	if amount <= 0 {
		return AuthView{}, bad("amount_minor must be positive")
	}
	if amount > a.captured()-a.refunded() {
		return AuthView{}, conflict("only %d minor units are captured and not yet refunded", a.captured()-a.refunded())
	}
	rf := n.base(a, iso8583.MTIFinancialReq, procRefund, amount, true)
	rf.AuthCode = ""
	rf.OriginalData = iso8583.NewOriginalData(&a.req)
	resp, err := n.exchange(ctx, &rf, xopt{reply: iso8583.MTIFinancialResp, timeout: n.timeout()})
	if err != nil {
		return AuthView{}, err
	}
	if resp.ResponseCode == iso8583.RespApproved {
		a.refunds = append(a.refunds, n.movement(&rf, resp.ResponseCode))
	}
	return n.commit(a), nil
}

// Chargeback reasons: this simulator's own codes, not a scheme's.
var chargebackReasons = map[string]bool{
	"fraud": true, "not_received": true, "not_as_described": true, "duplicate_processing": true, "credit_not_processed": true,
}

// ChargebackNotice is the JSON the network POSTs to the issuer's
// /v1/chargebacks over mutual TLS. The ISO 8583 profile has no dispute
// message (the 1xxx and 14xx families are not supported), so a chargeback is
// not a frame. The notice carries no card number: the issuer finds the
// transaction by the original STAN, RRN and authorisation code.
type ChargebackNotice struct {
	ChargebackID string `json:"chargeback_id"`
	Reason       string `json:"reason"`
	Amount       int64  `json:"amount_minor"`
	Currency     string `json:"currency"`
	OriginalMTI  string `json:"original_mti"`
	OriginalSTAN string `json:"original_stan"`
	OriginalRRN  string `json:"original_rrn"`
	AuthCode     string `json:"auth_code"`
	MerchantID   string `json:"merchant_id"`
	PANMasked    string `json:"pan_masked"`
	BusinessDate string `json:"business_date"`
}

// Chargeback tells the issuer the cardholder disputes amount of what was
// captured. Without the chargeback_after_refund fault it is limited to
// captured money that is neither refunded nor already disputed.
func (n *Network) Chargeback(ctx context.Context, id string, amount int64, reason string) (AuthView, error) {
	n.opMu.Lock()
	defer n.opMu.Unlock()
	a, err := n.lookup(id)
	if err != nil {
		return AuthView{}, err
	}
	if !chargebackReasons[reason] {
		return AuthView{}, bad("reason must be one of fraud, not_received, not_as_described, duplicate_processing, credit_not_processed")
	}
	if amount <= 0 {
		return AuthView{}, bad("amount_minor must be positive")
	}
	if n.cfg.NotifyURL == "" {
		return AuthView{}, conflict("no issuer notification URL is configured")
	}
	avail := a.captured() - a.refunded() - a.disputed()
	if _, ok := n.take(ModeChargebackAfterRefund, a.token, a.merchant.ID, a.id); ok {
		avail = a.captured() - a.disputed() // ignores the refund: the cardholder would be paid twice
	}
	if amount > avail {
		return AuthView{}, conflict("only %d minor units can be charged back", avail)
	}
	n.mu.Lock()
	n.cbSeq++
	cb := Chargeback{ID: fmt.Sprintf("cb-%d", n.cbSeq), Amount: amount, Reason: reason, Date: n.date.Format(dateFmt)}
	n.mu.Unlock()
	body, _ := json.Marshal(ChargebackNotice{
		ChargebackID: cb.ID, Reason: reason, Amount: amount, Currency: a.currency, OriginalMTI: a.req.MTI,
		OriginalSTAN: a.req.STAN, OriginalRRN: a.req.RRN, AuthCode: a.authCode, MerchantID: a.merchant.ID,
		PANMasked: a.req.PAN.Masked(), BusinessDate: cb.Date,
	})
	cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(cctx, http.MethodPost, strings.TrimRight(n.cfg.NotifyURL, "/")+"/v1/chargebacks", bytes.NewReader(body))
	if err != nil {
		return AuthView{}, bad("bad notification URL")
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := n.http.Do(req)
	if err != nil {
		n.count(func(c *Counters) { c.IssuerErrors++ })
		return AuthView{}, fmt.Errorf("%w: chargeback notice: %w", ErrIssuerError, err)
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
	if resp.StatusCode/100 != 2 {
		n.count(func(c *Counters) { c.IssuerErrors++ })
		return AuthView{}, fmt.Errorf("%w: chargeback notice answered %d", ErrIssuerError, resp.StatusCode)
	}
	a.chargebacks = append(a.chargebacks, cb)
	n.log.Info("chargeback raised", "auth", a.id, "chargeback", cb.ID, "amount_minor", amount, "reason", reason)
	return n.commit(a), nil
}
