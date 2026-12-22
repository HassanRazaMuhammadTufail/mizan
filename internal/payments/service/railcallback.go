package service

import (
	"context"
	"errors"
	"io"
	"net/http"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/iso20022"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/store"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/store/sqlcgen"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/db"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/mtls"
)

// StatusResult is what ApplyStatusReport did with a pacs.002.
type StatusResult string

// Results of ApplyStatusReport.
const (
	// StatusApplied: recorded, and acted on if final.
	StatusApplied StatusResult = "applied"
	// StatusDuplicate: the payment already has this final status.
	StatusDuplicate StatusResult = "duplicate"
	// StatusStale: an ACCP or PDNG that arrived after a final status, or a
	// status for a payment the rail had refused outright: ignored.
	StatusStale StatusResult = "stale"
	// StatusIncident: the status contradicts a final outcome (RJCT after
	// ACSC, ACSC after a void, a status for a payment never sent). Not
	// applied; logged as a rail incident.
	StatusIncident StatusResult = "incident"
	// StatusUnknownPayment: no outbound payment has the UETR.
	StatusUnknownPayment StatusResult = "unknown_payment"
)

// errRetryStatus means the payment moved while a status was applied: read
// it again and decide again.
var errRetryStatus = errors.New("payment moved; apply again")

// ApplyStatusReport applies a pacs.002 from the rail to the outbound
// payment with its UETR (docs/design/payments.md, "pacs.002 handling").
// It is idempotent: a status the payment already has changes nothing, and
// a final status (ACSC, RJCT) is never replaced. The status is recorded
// before the ledger is called, so a crash between the two is finished by
// recovery or by the rail re-delivering the same status.
func (s *Service) ApplyStatusReport(ctx context.Context, sr iso20022.StatusReport) (StatusResult, error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.callTimeout)
	defer cancel()
	id := db.Identity{Service: "payments", Actor: RailActor}
	for attempt := 0; attempt < 5; attempt++ {
		p, err := s.store.GetPaymentByUETR(ctx, id, sr.OriginalUETR)
		if errors.Is(err, store.ErrNotFound) {
			s.log.WarnContext(ctx, "status report for an unknown UETR", "uetr", sr.OriginalUETR, "status", string(sr.Status))
			return StatusUnknownPayment, nil
		}
		if err != nil {
			return "", err
		}
		if p.Kind != store.KindOutbound || p.EndToEndID.String != sr.OriginalEndToEndID {
			s.incident(ctx, "status_reference_mismatch", p, string(sr.Status))
			return StatusIncident, nil
		}
		res, err := s.applyStatus(ctx, id, p, sr)
		if errors.Is(err, errRetryStatus) {
			continue
		}
		return res, err
	}
	return "", errors.New("payments: the payment kept changing while a status report was applied")
}

func (s *Service) applyStatus(ctx context.Context, id db.Identity, p store.Payment, sr iso20022.StatusReport) (StatusResult, error) {
	st := store.RailStatus(sr.Status)
	final := st == store.RailACSC || st == store.RailRJCT
	cur := p.RailStatus.PaymentsRailStatus
	if !p.RailStatus.Valid {
		cur = ""
	}
	switch p.State {
	case store.StateCreated, store.StateRejected:
		s.incident(ctx, "status_for_unsent_payment", p, string(st))
		return StatusIncident, nil
	case store.StateSettled, store.StateReturned:
		switch st {
		case store.RailACSC:
			return StatusDuplicate, nil
		case store.RailRJCT:
			s.incident(ctx, "rjct_after_acsc", p, string(st))
			return StatusIncident, nil
		}
		return StatusStale, nil
	case store.StateVoided:
		switch {
		case st == store.RailRJCT && cur == store.RailRJCT:
			return StatusDuplicate, nil
		case st == store.RailACSC:
			s.incident(ctx, "acsc_after_void", p, string(st))
			return StatusIncident, nil
		}
		// ACCP, PDNG, or an RJCT for a message the rail refused outright.
		return StatusStale, nil
	}

	if p.RefusedReason.Valid {
		// Held and refused: it is being voided and its hold may be gone.
		// The same answers as once it is voided.
		if st == store.RailACSC {
			s.incident(ctx, "acsc_after_refusal", p, string(st))
			return StatusIncident, nil
		}
		return StatusStale, nil
	}

	// held, sent or unknown: the hold is in place.
	if cur == store.RailACSC || cur == store.RailRJCT {
		switch {
		case st == cur:
			// Recorded, but its ledger step was not finished (a crash
			// between the two): finish it now.
			_, err := s.finishOnRail(ctx, id, p)
			return StatusDuplicate, err
		case final:
			s.incident(ctx, "conflicting_final_status", p, string(st))
			return StatusIncident, nil
		}
		return StatusStale, nil
	}
	if cur == st {
		// ACCP or PDNG again. A payment that became unknown since the first
		// one is known to be at the rail after all.
		if p.State == store.StateHeld || p.State == store.StateUnknown {
			if _, err := s.move(ctx, id, p, store.StateSent); err != nil {
				return "", err
			}
		}
		return StatusDuplicate, nil
	}
	u := store.RailStatusUpdate{ID: p.ID, State: p.State,
		RailStatus: sqlcgen.NullPaymentsRailStatus{PaymentsRailStatus: st, Valid: true}}
	if st == store.RailRJCT {
		u.RailReasonCode = pgtype.Text{String: sr.ReasonCode, Valid: true}
	}
	q, err := s.store.SetRailStatus(ctx, id, u)
	if errors.Is(err, store.ErrStaleState) || errors.Is(err, store.ErrImmutable) {
		// Another status or worker got there first.
		return "", errRetryStatus
	}
	if err != nil {
		return "", s.internal(ctx, "record rail status", err)
	}
	s.log.InfoContext(ctx, "rail status recorded", "payment_id", p.ID.String(), "uetr", p.Uetr.String,
		"rail_status", string(st), "rail_reason", sr.ReasonCode)
	if !final {
		// The rail has the payment and is working on it.
		if q.State == store.StateHeld || q.State == store.StateUnknown {
			if _, err := s.move(ctx, id, q, store.StateSent); err != nil {
				return "", err
			}
		}
		return StatusApplied, nil
	}
	if _, err := s.finishOnRail(ctx, id, q); err != nil {
		return "", err
	}
	return StatusApplied, nil
}

// MessageHeader names the message in a rail callback.
const MessageHeader = "X-Rail-Message"

// RailCallbackHandler is the endpoint the rail POSTs its messages to. Serve
// it over TLS that requires and verifies client certificates
// (mtls.ServerConfig); only a caller whose certificate names railPeer (the
// rail's service name, "simulators") is heard.
//
// pacs.002 status reports are applied with ApplyStatusReport, inbound
// pacs.008 with ApplyCreditTransfer and pacs.004 with ApplyPaymentReturn.
// The rail does not retry a callback, so a pacs.008 or pacs.004 is answered
// 200 only once it is recorded in the database; 400 means it could not be
// read or recorded, 500 that the database failed (both left to
// reconciliation against camt.053, P3.9). Answers carry no message content.
func (s *Service) RailCallbackHandler(railPeer string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if req.TLS == nil {
			http.Error(w, "client certificate required", http.StatusUnauthorized)
			return
		}
		name, err := mtls.PeerName(*req.TLS)
		if err != nil || name != railPeer {
			http.Error(w, "not the rail", http.StatusForbidden)
			return
		}
		body, err := io.ReadAll(http.MaxBytesReader(w, req.Body, iso20022.MaxMessageSize))
		if err != nil {
			http.Error(w, "message too large or unreadable", http.StatusRequestEntityTooLarge)
			return
		}
		switch req.Header.Get(MessageHeader) {
		case "pacs.008":
			s.handleCreditTransfer(w, req, body)
			return
		case "pacs.004":
			s.handlePaymentReturn(w, req, body)
			return
		}
		sr, err := iso20022.ParseStatusReport(body)
		if err != nil {
			// iso20022 errors name the XML path, never a value.
			s.log.WarnContext(req.Context(), "unreadable status report", "error", err.Error())
			http.Error(w, "not a pacs.002.001.10 this service can read", http.StatusBadRequest)
			return
		}
		res, err := s.ApplyStatusReport(req.Context(), sr)
		if err != nil {
			s.log.ErrorContext(req.Context(), "status report not applied; left to recovery", "uetr", sr.OriginalUETR,
				"status", string(sr.Status), "error", safeError(err))
			http.Error(w, "not applied", http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, string(res))
	})
}

func (s *Service) handleCreditTransfer(w http.ResponseWriter, req *http.Request, body []byte) {
	ct, err := iso20022.ParseCreditTransfer(body)
	if err != nil {
		s.log.ErrorContext(req.Context(), "rail incident: unreadable inbound pacs.008", "incident", "inbound_unreadable",
			"error", err.Error())
		http.Error(w, "not a pacs.008.001.08 this service can read", http.StatusBadRequest)
		return
	}
	res, err := s.ApplyCreditTransfer(req.Context(), ct)
	if errors.Is(err, errInboundInvalid) {
		s.log.ErrorContext(req.Context(), "rail incident: inbound pacs.008 not recorded", "incident", "inbound_invalid",
			"uetr", ct.UETR, "error", err.Error())
		http.Error(w, "not recorded", http.StatusBadRequest)
		return
	}
	if err != nil {
		s.log.ErrorContext(req.Context(), "rail incident: inbound pacs.008 not recorded", "incident", "inbound_not_recorded",
			"uetr", ct.UETR, "error", safeError(err))
		http.Error(w, "not recorded", http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, string(res))
}

func (s *Service) handlePaymentReturn(w http.ResponseWriter, req *http.Request, body []byte) {
	pr, err := iso20022.ParsePaymentReturn(body)
	if err != nil {
		s.log.ErrorContext(req.Context(), "rail incident: unreadable pacs.004", "incident", "return_unreadable",
			"error", err.Error())
		http.Error(w, "not a pacs.004.001.09 this service can read", http.StatusBadRequest)
		return
	}
	res, err := s.ApplyPaymentReturn(req.Context(), pr)
	if err != nil {
		s.log.ErrorContext(req.Context(), "rail incident: pacs.004 not recorded", "incident", "return_not_recorded",
			"uetr", pr.OriginalUETR, "error", safeError(err))
		http.Error(w, "not recorded", http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, string(res))
}
