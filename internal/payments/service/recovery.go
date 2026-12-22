package service

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/paymentserr"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/railclient"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/store"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/db"
)

// recoveryBatch is how many open payments one RecoverStale pass looks at.
const recoveryBatch = 100

// RecoverStale finishes payments whose attempt stopped (a crash, a
// dependency that did not answer, a client that gave up) and that nobody
// has touched for longer than the lease. It returns how many it moved on.
// It looks at up to recoveryBatch of them, those that waited longest first;
// one it looked at and left as it was waits again from then (decision 70).
//
//   - internal created, outbound created or held: it takes the key over, as
//     the service that claimed it (the database scopes keys by service),
//     with actor RecoveryActor, and runs the same step a client retry runs:
//     decide if undecided, then post (internal) or hold and send (outbound),
//     with the same ledger keys and the same UETR.
//   - outbound sent or unknown: polls the rail (poll), which needs no key.
//   - an outbound key left in progress after its payment moved past held
//     (a crash between the two): completes it with the payment.
//   - inbound payments and returns left created: decides and posts them as
//     the rail's delivery would have (no key: the UETR, or the one live
//     return per payment, is their idempotency); inbound payments held in
//     suspense wait for compliance and are not listed.
//   - pacs.004 messages owed to the rail and not answered: sends them again.
func (s *Service) RecoverStale(ctx context.Context) (int, error) {
	sys := db.Identity{Service: "payments", Actor: RecoveryActor}
	open, err := s.store.ListOpenPayments(ctx, sys, s.staleBefore(), recoveryBatch)
	if err != nil {
		return 0, err
	}
	done := 0
	for _, p := range open {
		if s.recoverPayment(ctx, sys, p) {
			done++
		}
		// Looked at: behind the others next time if it is as it was
		// (decision 70), so payments that cannot move now do not keep
		// recovery from the rest.
		if err := s.store.MarkRecoveryAttempt(ctx, sys, p); err != nil {
			s.log.WarnContext(ctx, "recovery: attempt not recorded", "payment_id", p.ID.String(), "error", safeError(err))
		}
	}
	done += s.recoverInboundReturns(ctx, sys)
	n, err := s.completeStaleOutboundKeys(ctx, sys)
	return done + n, err
}

// recoverPayment is recovery's step for one open payment. It reports whether
// the payment moved on.
func (s *Service) recoverPayment(ctx context.Context, sys db.Identity, p store.Payment) bool {
	switch {
	case p.Kind == store.KindOutbound && (p.State == store.StateSent || p.State == store.StateUnknown):
		if s.rail == nil {
			return false
		}
		moved, err := s.poll(ctx, sys, p)
		if err != nil {
			s.log.WarnContext(ctx, "recovery: outbound payment not resolved", "payment_id", p.ID.String(), "error", safeError(err))
		}
		return moved
	case (p.Kind == store.KindInbound || p.Kind == store.KindReturn) && p.State == store.StateCreated:
		// Stored rail messages need no key: the UETR, or the one live
		// return per payment, is their idempotency.
		return s.recoverInbound(ctx, sys, p)
	case p.Kind == store.KindInternal && p.State == store.StateCreated:
	case p.Kind == store.KindOutbound && (p.State == store.StateCreated || p.State == store.StateHeld):
		if s.rail == nil {
			return false
		}
	default:
		return false
	}
	id, ref, ok := s.reclaimFor(ctx, sys, p.ID)
	if !ok {
		return false
	}
	var err error
	if p.Kind == store.KindInternal {
		// Recovery has no request, so no step-up answer: a payment it
		// decides is decided as if none was sent (it can only refuse more).
		_, err = s.settle(ctx, id, ref, p, nil)
	} else {
		_, err = s.runOutbound(ctx, id, ref, p, nil)
	}
	if err != nil && !isRefusal(err) {
		s.log.WarnContext(ctx, "recovery: payment not finished", "payment_id", p.ID.String(), "kind", string(p.Kind),
			"error", safeError(err))
		return false
	}
	s.log.InfoContext(ctx, "recovery: payment finished", "payment_id", p.ID.String(), "kind", string(p.Kind))
	return true
}

// reclaimFor takes over the key a payment was created with, as the service
// that claimed it. ok is false if someone else holds it or it is final.
func (s *Service) reclaimFor(ctx context.Context, sys db.Identity, paymentID uuid.UUID) (db.Identity, store.KeyRef, bool) {
	k, err := s.store.KeyForPayment(ctx, sys, paymentID)
	if err != nil {
		s.log.ErrorContext(ctx, "recovery: no key for payment", "payment_id", paymentID.String(), "error", safeError(err))
		return db.Identity{}, store.KeyRef{}, false
	}
	id := db.Identity{Service: k.Service, Actor: RecoveryActor}
	ref := store.KeyRef{ClientID: k.ClientID, Key: k.Key}
	if _, err := s.store.Reclaim(ctx, id, ref, s.staleBefore()); err != nil {
		if !errors.Is(err, store.ErrIdempotencyKeyNotInProgress) {
			s.log.ErrorContext(ctx, "recovery: reclaim", "payment_id", paymentID.String(), "error", safeError(err))
		}
		return db.Identity{}, store.KeyRef{}, false
	}
	return id, ref, true
}

// completeStaleOutboundKeys completes outbound keys whose payment is past
// held but whose attempt stopped before answering.
func (s *Service) completeStaleOutboundKeys(ctx context.Context, sys db.Identity) (int, error) {
	keys, err := s.store.ListStaleKeys(ctx, sys, s.staleBefore(), recoveryBatch)
	if err != nil {
		return 0, err
	}
	done := 0
	for _, k := range keys {
		if k.Operation != OpCreateOutbound || !k.PaymentID.Valid {
			continue
		}
		p, err := s.store.GetPayment(ctx, sys, k.PaymentID.Bytes)
		if err != nil || p.State == store.StateCreated || p.State == store.StateHeld {
			continue // the payments pass above drives those
		}
		id := db.Identity{Service: k.Service, Actor: RecoveryActor}
		ref := store.KeyRef{ClientID: k.ClientID, Key: k.Key}
		if _, err := s.store.Reclaim(ctx, id, ref, s.staleBefore()); err != nil {
			continue
		}
		if _, err := s.completeOutbound(ctx, id, ref, p); err != nil {
			s.log.WarnContext(ctx, "recovery: outbound key not completed", "payment_id", p.ID.String(), "error", safeError(err))
			continue
		}
		done++
	}
	return done, nil
}

// poll resolves an outbound payment in sent or unknown that has had no
// final status for longer than the lease. The rail has no status query; a
// status is asked for by submitting the same pacs.008 again, which the rail
// answers idempotently by UETR (re-delivering a final pacs.002 by callback,
// or processing a transfer it dropped). It reports whether the payment
// moved. The hold is never released here except by a recorded RJCT.
//
//	rail status ACSC or RJCT recorded   settle or void (a crash after recording)
//	sent                                -> unknown: no status report in time
//	unknown, resubmission answered 202  -> sent: the rail has it; wait for its pacs.002
//	unknown, no answer                  stays unknown
//	unknown, refused (4xx)              stays unknown, logged as an incident:
//	                                    the rail may have the first submission
//	unknown, customers silent           stays unknown, nothing resubmitted
//	unknown, originator refused         stays unknown, logged as an incident
func (s *Service) poll(ctx context.Context, id db.Identity, p store.Payment) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, s.callTimeout)
	defer cancel()
	if finalRailStatus(p) {
		_, err := s.finishOnRail(ctx, id, p)
		return err == nil, err
	}
	if p.State == store.StateSent {
		s.log.WarnContext(ctx, "no status report in time; outbound payment unknown, hold kept", "payment_id", p.ID.String(),
			"uetr", p.Uetr.String)
		q, err := s.move(ctx, id, p, store.StateUnknown)
		return err == nil && q.State != p.State, err
	}
	// The same pacs.008 again, so the originator is asked again: payments
	// does not keep it. Without it nothing is resubmitted and the payment
	// stays unknown (the first submission may be at the rail).
	o, refused, err := s.originatorOf(ctx, id.Actor, p)
	if err != nil {
		s.log.WarnContext(ctx, "outbound payment still unknown; customers did not give the originator", "payment_id", p.ID.String(),
			"uetr", p.Uetr.String, "error", safeError(err))
		return false, nil
	}
	if refused != "" {
		s.log.ErrorContext(ctx, "rail incident: resubmission not sent, originator refused", "incident", "resubmission_originator_refused",
			"payment_id", p.ID.String(), "uetr", p.Uetr.String, "state", string(p.State), "reason", refused)
		return false, nil
	}
	outcome, _, err := s.submit(ctx, p, o)
	switch outcome {
	case railclient.Accepted:
		s.log.InfoContext(ctx, "outbound payment resubmitted; rail has it", "payment_id", p.ID.String(), "uetr", p.Uetr.String)
		q, err := s.move(ctx, id, p, store.StateSent)
		return err == nil && q.State != p.State, err
	case railclient.Refused:
		s.incident(ctx, "resubmission_refused", p, "")
		return false, nil
	}
	s.log.WarnContext(ctx, "outbound payment still unknown; rail did not answer", "payment_id", p.ID.String(),
		"uetr", p.Uetr.String, "error", safeError(err))
	return false, nil
}

// isRefusal reports whether err is a payment refusal that settle recorded
// (the payment is final), as opposed to a failure that left it open.
func isRefusal(err error) bool {
	info := paymentserr.Info(err)
	return info != nil && info.GetMetadata()["payment_id"] != ""
}

// RunRecovery calls RecoverStale every interval until ctx ends.
func (s *Service) RunRecovery(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if n, err := s.RecoverStale(ctx); err != nil {
				s.log.ErrorContext(ctx, "recovery pass failed", "error", safeError(err))
			} else if n > 0 {
				s.log.InfoContext(ctx, "recovery pass", "finished", n)
			}
		}
	}
}
