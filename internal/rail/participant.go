package rail

import (
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
)

// Reason codes the rail itself produces. Others come from faults and
// participant configuration.
const (
	ReasonUnknownBank   = "RC01" // creditor agent is not a participant
	ReasonAmountLimit   = "AM02" // amount over the participant's per-transfer limit
	ReasonInsufficient  = "AM04" // sender's debit cap would be exceeded
	ReasonDefaultReject = "AC04" // default code of a fail fault
)

// Participant is a bank on the rail.
type Participant struct {
	// BIC is a test-and-training BIC: the eighth character (second character
	// of the location code) is 0, so it can never be a live institution.
	BIC string `json:"bic"`
	// Name is the Common Name of the certificate the participant presents,
	// and the server name its callback certificate must carry.
	Name string `json:"name"`
	// StatementReaders are further certificate names that act for this
	// participant read-only: they may GET /v1/camt053 (its accounts, or the
	// participant-wide statement) and nothing else. They are how a service
	// that must read statements, such as reconciliation, avoids presenting
	// the participant's own certificate, which can also move money.
	StatementReaders []string `json:"statement_readers,omitempty"`
	// CallbackURL receives pacs.002, inbound pacs.008 and pacs.004.
	CallbackURL string `json:"callback_url"`
	// Reject maps a creditor IBAN at this bank to the reason code its
	// transfers are rejected with (for example a closed account: AC04).
	Reject map[string]string `json:"reject,omitempty"`
	// MaxAmount rejects (AM02) a single transfer over this many minor units
	// sent by this participant. Zero is no limit.
	MaxAmount int64 `json:"max_amount,omitempty"`
	// DebitCap rejects (AM04) a transfer that would push this participant's
	// net position in the currency below minus this many minor units.
	// Zero is no cap.
	DebitCap int64 `json:"debit_cap,omitempty"`
}

var (
	testBICRE = regexp.MustCompile(`^[A-Z]{4}[A-Z]{2}[A-Z0-9]0([A-Z0-9]{3})?$`)
	nameRE    = regexp.MustCompile(`^[a-z][a-z0-9-]{1,30}$`)
	reasonRE  = regexp.MustCompile(`^[A-Z0-9]{2,4}$`)
)

// bic8 is the institution part of a BIC, which is what identifies a
// participant: branch codes are ignored.
func bic8(bic string) string {
	if len(bic) < 8 {
		return bic
	}
	return strings.ToUpper(bic[:8])
}

func (p Participant) validate(requireHTTPS bool) error {
	switch {
	case !testBICRE.MatchString(p.BIC):
		return errors.New("participant BIC must be a test-and-training BIC (location code ending in 0)")
	case !nameRE.MatchString(p.Name):
		return fmt.Errorf("participant %s: name is not a service name", p.BIC)
	}
	for _, n := range p.StatementReaders {
		if !nameRE.MatchString(n) || n == p.Name {
			return fmt.Errorf("participant %s: statement reader is not a distinct service name", p.BIC)
		}
	}
	for _, code := range p.Reject {
		if !reasonRE.MatchString(code) {
			return fmt.Errorf("participant %s: bad reject reason code", p.BIC)
		}
	}
	if p.MaxAmount < 0 || p.DebitCap < 0 {
		return fmt.Errorf("participant %s: limits cannot be negative", p.BIC)
	}
	if p.CallbackURL != "" {
		u, err := url.Parse(p.CallbackURL)
		if err != nil || u.Host == "" || (u.Scheme != "https" && (requireHTTPS || u.Scheme != "http")) {
			return fmt.Errorf("participant %s: callback_url must be an https URL", p.BIC)
		}
	}
	return nil
}
