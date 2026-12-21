package fraud

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
)

// StepUpVerifier checks the extra authentication a StepUp decision asks for.
// The real one (an OTP or a signed in-app confirmation) is out of scope; the
// plan asks for a mocked step-up.
type StepUpVerifier interface {
	// Challenge returns an opaque challenge id for this payment.
	Challenge(ctx context.Context, customerID, paymentID string) (string, error)
	// Verify reports whether response answers the challenge for this payment.
	Verify(ctx context.Context, customerID, paymentID, challengeID, response string) (bool, error)
}

// MockStepUp is a deterministic StepUpVerifier for local runs and tests: the
// challenge is an HMAC of the payment under a per-process key, and the only
// accepted response is the fixed Code. It must never be wired in production.
type MockStepUp struct {
	Key  []byte
	Code string
}

var _ StepUpVerifier = MockStepUp{}

// ErrStepUp reports a mock misconfiguration.
var ErrStepUp = errors.New("fraud: mock step-up needs a key and a code")

func (m MockStepUp) challenge(customerID, paymentID string) string {
	mac := hmac.New(sha256.New, m.Key)
	mac.Write([]byte(customerID))
	mac.Write([]byte{0})
	mac.Write([]byte(paymentID))
	return hex.EncodeToString(mac.Sum(nil)[:12])
}

// Challenge implements StepUpVerifier.
func (m MockStepUp) Challenge(_ context.Context, customerID, paymentID string) (string, error) {
	if len(m.Key) == 0 || m.Code == "" {
		return "", ErrStepUp
	}
	return m.challenge(customerID, paymentID), nil
}

// Verify implements StepUpVerifier: the challenge must be the one issued for
// this customer and payment, and the response the fixed code.
func (m MockStepUp) Verify(_ context.Context, customerID, paymentID, challengeID, response string) (bool, error) {
	if len(m.Key) == 0 || m.Code == "" {
		return false, ErrStepUp
	}
	okC := hmac.Equal([]byte(challengeID), []byte(m.challenge(customerID, paymentID)))
	okR := hmac.Equal([]byte(response), []byte(m.Code))
	return okC && okR, nil
}
