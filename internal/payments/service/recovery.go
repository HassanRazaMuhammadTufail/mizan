package service

import (
	"context"
	"errors"
	"time"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/paymentserr"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/payments/store"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/db"
)

// recoveryBatch is how many open payments one RecoverStale pass looks at.
const recoveryBatch = 100

// RecoverStale finishes internal transfers whose attempt stopped (a crash,
// a dependency that did not answer, a client that gave up) and that nobody
// has touched for longer than the lease. For each it takes the key over,
// as the service that claimed it (the database scopes keys by service),
// with actor RecoveryActor, and runs the same settle step a client retry
// runs: decide if undecided, post with the derived key, record. It returns
// how many it finished (settled or rejected).
//
// Outbound payments are left to the P3.5 saga's recovery.
func (s *Service) RecoverStale(ctx context.Context) (int, error) {
	sys := db.Identity{Service: "payments", Actor: RecoveryActor}
	open, err := s.store.ListOpenPayments(ctx, sys, s.staleBefore(), recoveryBatch)
	if err != nil {
		return 0, err
	}
	done := 0
	for _, p := range open {
		if p.Kind != store.KindInternal || p.State != store.StateCreated {
			continue
		}
		k, err := s.store.KeyForPayment(ctx, sys, p.ID)
		if err != nil {
			s.log.ErrorContext(ctx, "recovery: no key for payment", "payment_id", p.ID.String(), "error", safeError(err))
			continue
		}
		id := db.Identity{Service: k.Service, Actor: RecoveryActor}
		ref := store.KeyRef{ClientID: k.ClientID, Key: k.Key}
		if _, err := s.store.Reclaim(ctx, id, ref, s.staleBefore()); err != nil {
			if !errors.Is(err, store.ErrIdempotencyKeyNotInProgress) {
				s.log.ErrorContext(ctx, "recovery: reclaim", "payment_id", p.ID.String(), "error", safeError(err))
			}
			continue // someone else holds it, or it is finished
		}
		if _, err := s.settle(ctx, id, ref, p); err != nil && !isRefusal(err) {
			s.log.WarnContext(ctx, "recovery: transfer not finished", "payment_id", p.ID.String(), "error", safeError(err))
			continue
		}
		s.log.InfoContext(ctx, "recovery: transfer finished", "payment_id", p.ID.String())
		done++
	}
	return done, nil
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
