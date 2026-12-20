package service

import (
	"context"
	"time"

	"github.com/google/uuid"
)

// IDCheck is what an ID verifier is asked about. It carries no personal
// data: a real verifier would be given the document through its own secured
// channel, not through this interface.
type IDCheck struct {
	RecordID          uuid.UUID
	CustomerID        uuid.UUID
	DocumentExpiresOn time.Time // a date, UTC midnight
	// Today is the current date in the UAE (Asia/Dubai), UTC midnight.
	Today time.Time
}

// IDResult is a verifier's decision. RejectionReason is a code such as
// "document_expired", never free text, when Verified is false.
type IDResult struct {
	Verified        bool
	RejectionReason string
}

// IDVerifier checks an identity document. Verify must be idempotent per
// RecordID: SubmitKyc runs it again when a retry finds a record that is
// still pending.
//
// There is no real implementation. The only one in Mizan is MockIDVerifier,
// a stand-in for the UAE Pass / ICP Emirates ID check a bank would integrate.
type IDVerifier interface {
	Verify(ctx context.Context, c IDCheck) (IDResult, error)
}

// MockIDVerifier is a deterministic fake ID check. THIS IS A MOCK: it does
// not look at a document or call any external service. Its rules:
//
//  1. a customer listed in Reject is rejected with the listed reason code;
//  2. a document that expired before today is rejected as "document_expired";
//  3. everything else is verified.
//
// Tests drive the outcome through Reject and the document date.
type MockIDVerifier struct {
	// Reject maps customer ids to rejection reason codes.
	Reject map[uuid.UUID]string
}

// Verify implements IDVerifier.
func (m MockIDVerifier) Verify(_ context.Context, c IDCheck) (IDResult, error) {
	if reason, ok := m.Reject[c.CustomerID]; ok {
		return IDResult{RejectionReason: reason}, nil
	}
	if c.DocumentExpiresOn.Before(c.Today) {
		return IDResult{RejectionReason: "document_expired"}, nil
	}
	return IDResult{Verified: true}, nil
}
