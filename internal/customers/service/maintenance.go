package service

import (
	"context"
	"errors"
	"time"
)

// maintenanceBatch is how many records one pass takes at a time.
const maintenanceBatch = 100

// ExpireKyc moves every verified KYC record past its lapse time to expired
// and suspends its active customer, one transaction per record, and returns
// how many it expired. It is safe to run from several workers and to repeat.
// An error on one record does not stop the others; the errors are joined.
func (s *Service) ExpireKyc(ctx context.Context) (int, error) {
	id := s.system(actorExpiry)
	var errs []error
	done := 0
	skip := map[string]bool{}
	for {
		due, err := s.kyc.ListExpiredKyc(ctx, id, s.now(), maintenanceBatch+int32(len(skip))) //nolint:gosec // bounded by the batch size
		if err != nil {
			return done, errors.Join(append(errs, s.storeError("list expired kyc", err))...)
		}
		progressed := false
		for _, d := range due {
			if skip[d.RecordID.String()] {
				continue
			}
			ok, err := s.kyc.ExpireKyc(ctx, id, d.RecordID)
			if err != nil {
				s.log.ErrorContext(ctx, "expire kyc failed", "kyc_record_id", d.RecordID.String(), "error", err.Error())
				errs = append(errs, err)
				skip[d.RecordID.String()] = true
				continue
			}
			progressed = true
			if ok {
				done++
				s.log.InfoContext(ctx, "kyc expired", "customer_id", d.CustomerID.String(), "kyc_record_id", d.RecordID.String())
			}
		}
		if !progressed || len(due) == 0 {
			return done, errors.Join(errs...)
		}
	}
}

// CompleteAccountOpenings finishes verifications that did not: active
// customers with verified KYC and no ledger account (a crash, or the ledger
// being down, after the verification committed). It returns how many it
// finished. Safe to run concurrently with SubmitKyc retries: the ledger call
// is idempotent and the link is a no-op if it exists.
func (s *Service) CompleteAccountOpenings(ctx context.Context) (int, error) {
	todo, err := s.kyc.ListUnlinked(ctx, s.system(actorOnboard), AccountCurrency, AccountProduct, maintenanceBatch)
	if err != nil {
		return 0, s.storeError("list unlinked customers", err)
	}
	var errs []error
	done := 0
	for _, u := range todo {
		accounts, err := s.ensureAccount(ctx, u.CustomerID)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if len(accounts) > 0 {
			done++
		}
	}
	return done, errors.Join(errs...)
}

// RunMaintenance runs ExpireKyc, CompleteAccountOpenings, ScreenUnscreened,
// ExpireChangeRequests and SyncScreeningLedger every interval
// until ctx ends. Failures are logged and retried at the next tick.
func (s *Service) RunMaintenance(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		if n, err := s.ExpireKyc(ctx); err != nil {
			s.log.ErrorContext(ctx, "kyc expiry pass failed", "expired", n)
		} else if n > 0 {
			s.log.InfoContext(ctx, "kyc expiry pass", "expired", n)
		}
		if n, err := s.CompleteAccountOpenings(ctx); err != nil {
			s.log.ErrorContext(ctx, "account opening pass failed", "completed", n)
		} else if n > 0 {
			s.log.InfoContext(ctx, "account opening pass", "completed", n)
		}
		if n, err := s.ScreenUnscreened(ctx); err != nil {
			s.log.ErrorContext(ctx, "unscreened customers pass failed", "screened", n)
		} else if n > 0 {
			s.log.InfoContext(ctx, "unscreened customers pass", "screened", n)
		}
		if n, err := s.ExpireChangeRequests(ctx); err != nil {
			s.log.ErrorContext(ctx, "change request expiry pass failed", "expired", n)
		} else if n > 0 {
			s.log.InfoContext(ctx, "change request expiry pass", "expired", n)
		}
		if n, err := s.SyncScreeningLedger(ctx); err != nil {
			s.log.ErrorContext(ctx, "screening ledger sync pass failed", "synced", n)
		} else if n > 0 {
			s.log.InfoContext(ctx, "screening ledger sync pass", "synced", n)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
