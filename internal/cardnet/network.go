package cardnet

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/iso8583"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/mtls"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/otel"
)

// Config configures a Network.
type Config struct {
	// IssuerAddr is the host:port of the issuer's framed TCP listener.
	IssuerAddr string
	// IssuerName is the name the issuer's certificate must carry (the
	// issuer's service name); default "cards".
	IssuerName string
	// NotifyURL is the issuer's HTTPS base URL for chargeback notices,
	// e.g. https://cards:8443. The same mutual-TLS identity is used.
	NotifyURL string
	// TLS is the network's own certificate: the "simulators" identity.
	TLS mtls.Files
	// Seed seeds the fault randomness (the order of a reversal race).
	Seed int64
	// BusinessDate is the current day; zero is today (UTC).
	BusinessDate time.Time
	Now          func() time.Time
	Logger       *slog.Logger
	// Tracing, if enabled, gives each chargeback notice a client span. The ISO
	// 8583 exchange is not traced (docs/design/tracing.md). Nil is off.
	Tracing *otel.Provider

	// Timeout bounds one exchange with the issuer (default 3s). It can be
	// changed at run time through Settings.
	Timeout time.Duration
	// ValidityDays is how many days an authorisation can be captured after
	// the business date it was made on (default 7).
	ValidityDays int
	// StandInLimit is the largest amount, in minor units, the network
	// approves for the issuer when it does not answer. Zero declines all.
	StandInLimit int64
	// ReverseOnTimeout makes the network send a 0400 for a 0100 it stood in
	// for.
	ReverseOnTimeout bool
	// AcquirerID is field 32 for merchants that give none (default "400001").
	AcquirerID string
}

// Settings is what can change while the network runs.
type Settings struct {
	TimeoutMS        int64 `json:"timeout_ms"`
	StandInLimit     int64 `json:"standin_limit_minor"`
	ReverseOnTimeout bool  `json:"reverse_on_timeout"`
}

// Errors the control API maps to HTTP statuses.
var (
	ErrNotFound    = errors.New("not found")
	ErrBadRequest  = errors.New("bad request")
	ErrConflict    = errors.New("conflict")
	ErrIssuerError = errors.New("issuer exchange failed")
	errBackwards   = errors.New("business date cannot move backwards")
	errTimeout     = errors.New("issuer did not answer in time")
)

func bad(format string, a ...any) error {
	return fmt.Errorf("%w: %s", ErrBadRequest, fmt.Sprintf(format, a...))
}
func conflict(format string, a ...any) error {
	return fmt.Errorf("%w: %s", ErrConflict, fmt.Sprintf(format, a...))
}

// Authorisation states.
const (
	StateDeferred = "deferred" // 0100 held back by capture_before_auth
	StateApproved = "approved"
	StateDeclined = "declined"
	StateReversed = "reversed" // fully reversed
)

// Movement is one capture, refund or reversal the network sent.
type Movement struct {
	STAN         string `json:"stan"`
	RRN          string `json:"rrn"`
	Amount       int64  `json:"amount_minor"`
	ResponseCode string `json:"response_code,omitempty"`
	Date         string `json:"business_date"`
}

// Chargeback is one dispute raised.
type Chargeback struct {
	ID     string `json:"id"`
	Amount int64  `json:"amount_minor"`
	Reason string `json:"reason"`
	Date   string `json:"business_date"`
}

type auth struct {
	id       string
	token    string
	merchant Merchant
	amount   int64
	currency string
	state    string
	respCode string
	authCode string
	standIn  bool
	on, exp  time.Time
	req      iso8583.Message // the 0100; holds the PAN, in memory only

	captures    []Movement
	refunds     []Movement
	reversals   []Movement
	chargebacks []Chargeback
	raced       bool
}

func (a *auth) captured() int64 { return sum(a.captures) }
func (a *auth) refunded() int64 { return sum(a.refunds) }
func (a *auth) reversed() int64 { return sum(a.reversals) }
func (a *auth) disputed() (n int64) {
	for _, c := range a.chargebacks {
		n += c.Amount
	}
	return n
}

func sum(ms []Movement) (n int64) {
	for _, m := range ms {
		n += m.Amount
	}
	return n
}

// Merchant is the merchant side of a message: fields 18, 32, 41, 42, 43.
type Merchant struct {
	ID         string `json:"merchant_id"`
	Name       string `json:"merchant_name,omitempty"`
	MCC        string `json:"mcc,omitempty"`
	TerminalID string `json:"terminal_id,omitempty"`
	AcquirerID string `json:"acquirer_id,omitempty"`
}

type card struct {
	pan    iso8583.PAN
	expiry iso8583.Expiry
}

// Network is the simulator. Its methods are safe for concurrent use.
type Network struct {
	cfg  Config
	log  *slog.Logger
	now  func() time.Time
	dial func(ctx context.Context) (net.Conn, error)
	http *http.Client

	opMu sync.Mutex // serialises operations that talk to the issuer

	mu       sync.Mutex // guards everything below
	settings Settings
	vault    map[string]card
	auths    map[string]*auth
	order    []string
	faults   *faults
	msgs     []MessageRecord
	counters Counters
	date     time.Time
	stan     int
	rrn      int
	authSeq  int
	cbSeq    int
}

var tokenRE = regexp.MustCompile(`^[A-Za-z0-9_-]{4,64}$`)

// New validates cfg and returns a Network.
func New(cfg Config) (*Network, error) {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 3 * time.Second
	}
	if cfg.ValidityDays <= 0 {
		cfg.ValidityDays = 7
	}
	if cfg.IssuerName == "" {
		cfg.IssuerName = "cards"
	}
	if cfg.AcquirerID == "" {
		cfg.AcquirerID = "400001"
	}
	if cfg.IssuerAddr == "" {
		return nil, errors.New("cardnet: issuer address is required")
	}
	tcfg, err := mtls.ClientConfig(cfg.TLS, cfg.IssuerName)
	if err != nil {
		return nil, err
	}
	d := cfg.BusinessDate
	if d.IsZero() {
		d = cfg.Now()
	}
	n := &Network{
		cfg: cfg, log: cfg.Logger, now: cfg.Now,
		settings: Settings{TimeoutMS: cfg.Timeout.Milliseconds(), StandInLimit: cfg.StandInLimit, ReverseOnTimeout: cfg.ReverseOnTimeout},
		vault:    map[string]card{}, auths: map[string]*auth{}, faults: newFaults(cfg.Seed),
		counters: Counters{Messages: map[string]int{}},
		date:     time.Date(d.Year(), d.Month(), d.Day(), 0, 0, 0, 0, time.UTC),
	}
	n.dial = func(ctx context.Context) (net.Conn, error) {
		return (&tls.Dialer{NetDialer: &net.Dialer{Timeout: 5 * time.Second}, Config: tcfg}).DialContext(ctx, "tcp", cfg.IssuerAddr)
	}
	n.http = &http.Client{Timeout: 5 * time.Second, Transport: cfg.Tracing.HTTPTransport(&http.Transport{TLSClientConfig: tcfg})}
	return n, nil
}

// Close releases idle connections.
func (n *Network) Close() { n.http.CloseIdleConnections() }

// Settings returns the run-time settings.
func (n *Network) Settings() Settings {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.settings
}

// SetSettings replaces the run-time settings.
func (n *Network) SetSettings(s Settings) error {
	if s.TimeoutMS <= 0 || s.StandInLimit < 0 {
		return bad("timeout_ms must be positive and standin_limit_minor not negative")
	}
	n.mu.Lock()
	n.settings = s
	n.mu.Unlock()
	return nil
}

// BusinessDate returns the current business date.
func (n *Network) BusinessDate() time.Time {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.date
}

// SetBusinessDate moves the business date forward (or leaves it).
func (n *Network) SetBusinessDate(d time.Time) error {
	d = time.Date(d.Year(), d.Month(), d.Day(), 0, 0, 0, 0, time.UTC)
	n.mu.Lock()
	defer n.mu.Unlock()
	if d.Before(n.date) {
		return errBackwards
	}
	n.date = d
	return nil
}

// AddRule installs a fault rule.
func (n *Network) AddRule(r Rule) (Rule, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	out, err := n.faults.add(r)
	if err != nil {
		return Rule{}, bad("%v", err)
	}
	return out, nil
}

// RemoveRule removes one rule.
func (n *Network) RemoveRule(id int) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.faults.remove(id)
}

// ClearRules removes every rule; counters stay.
func (n *Network) ClearRules() {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.faults.clear()
}

// Stats is what GET /faults returns.
type Stats struct {
	Rules    []Rule   `json:"rules"`
	Counters Counters `json:"counters"`
}

// Stats snapshots the rules and counters.
func (n *Network) Stats() Stats {
	n.mu.Lock()
	defer n.mu.Unlock()
	c := n.counters
	c.Messages = map[string]int{}
	for k, v := range n.counters.Messages {
		c.Messages[k] = v
	}
	c.Applied = map[Mode]int{}
	for k, v := range n.faults.applied {
		c.Applied[k] = v
	}
	return Stats{Rules: n.faults.list(), Counters: c}
}

// take consumes a matching fault rule.
func (n *Network) take(mode Mode, token, merchant, authID string) (string, bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.faults.take(mode, token, merchant, authID)
}

func isTimeout(err error) bool {
	var ne net.Error
	return errors.Is(err, os.ErrDeadlineExceeded) || errors.Is(err, errTimeout) || (errors.As(err, &ne) && ne.Timeout())
}

func luhnOK(s string) bool {
	sum, dbl := 0, false
	for i := len(s) - 1; i >= 0; i-- {
		d := int(s[i] - '0')
		if dbl {
			if d *= 2; d > 9 {
				d -= 9
			}
		}
		sum += d
		dbl = !dbl
	}
	return sum%10 == 0
}

// testBIN is the only PAN prefix the vault accepts, so a real card number
// cannot be loaded by mistake.
const testBIN = "400000"

// AddCard puts a test card in the vault stand-in under token. The PAN is
// kept in memory only and never returned or logged.
func (n *Network) AddCard(token, pan, expiry string) (masked string, err error) {
	if !tokenRE.MatchString(token) {
		return "", bad("token must be 4 to 64 letters, digits, - or _")
	}
	if len(pan) < 12 || len(pan) > 19 || strings.Trim(pan, "0123456789") != "" || !strings.HasPrefix(pan, testBIN) || !luhnOK(pan) {
		return "", bad("pan must be a Luhn-valid test number starting with %s", testBIN)
	}
	if len(expiry) != 4 || strings.Trim(expiry, "0123456789") != "" || expiry[2:] < "01" || expiry[2:] > "12" {
		return "", bad("expiry must be YYMM")
	}
	c := card{pan: iso8583.PAN(pan), expiry: iso8583.Expiry(expiry)}
	n.mu.Lock()
	n.vault[token] = c
	n.mu.Unlock()
	return c.pan.Masked(), nil
}

// CardView is a vault entry as the control API shows it.
type CardView struct {
	Token string `json:"token"`
	PAN   string `json:"pan_masked"`
}

// Cards lists the vault, masked.
func (n *Network) Cards() []CardView {
	n.mu.Lock()
	defer n.mu.Unlock()
	out := []CardView{}
	for t, c := range n.vault {
		out = append(out, CardView{Token: t, PAN: c.pan.Masked()})
	}
	return out
}
