// Package railclient is the payments service's client of the instant
// payment rail's participant API (internal/rail): it builds the pacs.008 of
// an outbound payment and submits it over mutual TLS.
//
// The rail answers a submission with 202 and reports the outcome later, by
// POSTing a pacs.002 to the participant's callback URL. It has no status
// query: a status is asked for again by submitting the same pacs.008 (same
// UETR, same content), which the rail treats idempotently. It never settles
// a UETR twice; for a transfer already decided it re-delivers the final
// pacs.002, for one it dropped it processes it again, and for one still in
// flight it only answers 202. Transfer builds the same message for every
// attempt of a payment, so a resubmission is never refused as a different
// transfer.
//
// Submit classifies the answer for the saga:
//
//	202                           Accepted: the rail has the transfer
//	400, 403, 404, 413, 422 ...   Refused: the rail did not take this message
//	409                           Unknown: the rail already has the UETR with
//	                              other content; never treated as a refusal
//	408, 429, 5xx, no answer      Unknown: it may or may not have it
//
// Nothing the rail sends back is logged or returned as text: errors carry
// the HTTP status only.
package railclient

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/iso20022"
)

// Outcome is what a submission tells the saga.
type Outcome int

// Outcomes of Submit.
const (
	// Unknown: the rail may or may not have the transfer. Keep the hold.
	Unknown Outcome = iota
	// Accepted: the rail has the transfer and will report on it.
	Accepted
	// Refused: the rail did not take this message, so it cannot settle it.
	Refused
)

func (o Outcome) String() string {
	switch o {
	case Accepted:
		return "accepted"
	case Refused:
		return "refused"
	}
	return "unknown"
}

// Client submits pacs.008 messages to the rail.
type Client struct {
	http *http.Client
	url  string
}

// New returns a client of the rail at baseURL (https://host:port). tlsCfg
// presents the payments certificate and verifies the rail's
// (mtls.ClientConfig); timeout bounds one submission, after which its
// outcome is Unknown.
func New(baseURL string, tlsCfg *tls.Config, timeout time.Duration) (*Client, error) {
	u, err := url.Parse(baseURL)
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return nil, errors.New("railclient: the rail URL must be https://host:port")
	}
	if tlsCfg == nil {
		return nil, errors.New("railclient: mutual TLS is required")
	}
	if timeout <= 0 {
		return nil, errors.New("railclient: the timeout must be positive")
	}
	return &Client{
		http: &http.Client{Timeout: timeout, Transport: &http.Transport{TLSClientConfig: tlsCfg.Clone(), ForceAttemptHTTP2: true}},
		url:  strings.TrimSuffix(u.String(), "/") + "/v1/pacs008",
	}, nil
}

// Submit posts one pacs.008. The error, when not nil, says why the outcome
// is not Accepted, with the HTTP status at most.
func (c *Client) Submit(ctx context.Context, pacs008 []byte) (Outcome, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url, bytes.NewReader(pacs008))
	if err != nil {
		return Unknown, fmt.Errorf("railclient: build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/xml")
	resp, err := c.http.Do(req)
	if err != nil {
		// A timeout, a reset or a refused connection: the message may have
		// arrived. The error text names the URL and the cause, not the body.
		return Unknown, fmt.Errorf("railclient: submit: %w", errors.Unwrap(err))
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
	return Classify(resp.StatusCode)
}

// Classify maps the rail's HTTP answer to a submission outcome.
func Classify(code int) (Outcome, error) {
	switch {
	case code == http.StatusAccepted:
		return Accepted, nil
	case code == http.StatusConflict:
		return Unknown, fmt.Errorf("railclient: the rail has this UETR with other content (HTTP %d)", code)
	case code == http.StatusRequestTimeout || code == http.StatusTooManyRequests || code >= 500:
		return Unknown, fmt.Errorf("railclient: rail answered HTTP %d", code)
	case code >= 400 && code < 500:
		return Refused, fmt.Errorf("railclient: rail refused the message (HTTP %d)", code)
	}
	return Unknown, fmt.Errorf("railclient: unexpected HTTP %d", code)
}

// Party is one side of a transfer as the pacs.008 names it.
type Party = iso20022.Party

// Transfer is what one outbound payment sends. Every field comes from the
// payment row (and the bank's fixed originator details), so every attempt
// builds the same message.
type Transfer struct {
	PaymentID  uuid.UUID
	CreatedAt  time.Time // the payment's creation time
	UETR       string
	EndToEndID string
	Amount     iso20022.Amount
	Debtor     Party
	Creditor   Party
	Reference  string // the payer's reference, optional
}

// MessageID is the pacs.008 message id of a payment: "MZ" and the payment
// id without dashes, 34 characters, the same on every attempt.
func MessageID(paymentID uuid.UUID) string {
	return "MZ" + strings.ReplaceAll(paymentID.String(), "-", "")
}

// Pacs008 renders t as a pacs.008.001.08 settled through the clearing
// system (CLRG).
func Pacs008(t Transfer) ([]byte, error) {
	return iso20022.BuildCreditTransfer(iso20022.CreditTransfer{
		MessageID:        MessageID(t.PaymentID),
		CreatedAt:        t.CreatedAt.UTC().Truncate(time.Second),
		SettlementMethod: iso20022.SettleCLRG,
		EndToEndID:       t.EndToEndID,
		UETR:             t.UETR,
		Amount:           t.Amount,
		Debtor:           t.Debtor,
		Creditor:         t.Creditor,
		RemittanceInfo:   t.Reference,
	})
}
