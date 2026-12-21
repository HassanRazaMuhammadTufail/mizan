package service

import (
	"context"
	"errors"
	"math"
	"strings"
	"time"

	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	customersv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/customers/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/customers/customerserr"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/customers/ledgerclient"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/customers/store"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/db"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/screening"
)

// ScreeningStore is the part of *store.Store sanctions screening uses.
type ScreeningStore interface {
	RecordScreening(ctx context.Context, id db.Identity, r store.ScreeningRun) (store.ScreeningApplied, error)
	GetCase(ctx context.Context, id db.Identity, caseID uuid.UUID) (store.Case, error)
	ListCases(ctx context.Context, id db.Identity, f store.CaseFilter) ([]store.Case, error)
	ConfirmCase(ctx context.Context, id db.Identity, caseID uuid.UUID) (store.CaseDecision, error)
	BeginDismissal(ctx context.Context, id db.Identity, caseID uuid.UUID, verifiedTier string) (store.CaseDecision, bool, error)
	SetCaseLedgerChange(ctx context.Context, id db.Identity, caseID, changeID uuid.UUID) error
	FinishDismissal(ctx context.Context, id db.Identity, caseID uuid.UUID, approver, verifiedTier string) (store.Case, error)
	CasesToSync(ctx context.Context, id db.Identity, limit int32) ([]store.CaseToSync, error)
	MarkCaseSynced(ctx context.Context, id db.Identity, caseID uuid.UUID, state string) error
	ListForScreening(ctx context.Context, id db.Identity, after uuid.UUID, limit int32) ([]store.Screenable, error)
	ListUnscreened(ctx context.Context, id db.Identity, limit int32) ([]store.Screenable, error)
}

var _ ScreeningStore = (*store.Store)(nil)

// System actors of screening, recorded in the audit log and sent to the
// ledger as the party responsible for a restriction.
const (
	actorScreening = "system:sanctions-screening"
	actorRescreen  = "system:rescreening"
)

// Screening triggers, as stored.
const (
	triggerOnboarding = "onboarding"
	triggerRescreen   = "rescreen"
)

// screeningBatch is how many customers one page of a re-screen or sweep takes.
const screeningBatch = 100

func screeningUnavailable() error {
	return customerserr.New(codes.Unavailable, customersv1.ErrorReason_ERROR_REASON_SCREENING_UNAVAILABLE,
		"sanctions screening unavailable; retry with the same idempotency key")
}

// validateScreenable refuses, at creation, a name the engine cannot match:
// Arabic script (the Emirates ID carries a Latin rendering, which is what
// must be supplied) or one with no usable letters. Failing here, rather
// than creating an unscreenable customer, keeps every customer screened.
func validateScreenable(name string) error {
	if _, err := screening.Normalise(name); err != nil {
		if errors.Is(err, screening.ErrArabicScript) {
			return invalid("full_name", "must be in Latin script, as printed on the Emirates ID")
		}
		return invalid("full_name", "must contain a Latin name")
	}
	return nil
}

// bestHits picks the best candidate per list from results (best first) and
// turns them into stored hits. Below the potential threshold is clear.
func bestHits(results []screening.Result) (un, pep store.Hit) {
	un, pep = store.Hit{Band: store.BandClear}, store.Hit{Band: store.BandClear}
	seenUN, seenPEP := false, false
	for _, r := range results {
		if r.Band == screening.BandClear {
			continue
		}
		h := store.Hit{Band: r.Band.String(), ScoreBP: int32(math.Round(r.Score * 10000)), EntryID: r.EntryID, //nolint:gosec // 0..10000
			NameMatch: r.Explanation.MatchedName, DOB: r.Explanation.DOB, Nationality: r.Explanation.Nationality}
		switch {
		case r.List == "PEP" && !seenPEP:
			pep, seenPEP = h, true
		case r.List != "PEP" && !seenUN:
			un, seenUN = h, true
		}
	}
	return un, pep
}

// screenOne screens one customer against the lists in use, records the
// result and applies it (suspension, case, enhanced due diligence), then
// blocks the ledger accounts of a customer newly under review. The name,
// date of birth and nationality go to the engine and nowhere else: not to a
// log, an error or the audit log.
func (s *Service) screenOne(ctx context.Context, p store.Screenable, trigger, actor string) (store.ScreeningApplied, error) {
	set := s.lists.current()
	results, err := set.screener.Screen(screening.Query{
		Name: p.FullName, DateOfBirth: p.DateOfBirth.Format(time.DateOnly), Nationality: p.Nationality})
	if err != nil {
		// The engine's errors carry no query values.
		s.log.ErrorContext(ctx, "screening failed", "customer_id", p.ID.String(), "error", err.Error())
		return store.ScreeningApplied{}, errors.New("screening failed")
	}
	un, pep := bestHits(results)
	applied, err := s.screen.RecordScreening(ctx, s.system(actor), store.ScreeningRun{
		CustomerID: p.ID, Trigger: trigger, ListVersion: set.version,
		UNSha256: set.un[:], PEPSha256: set.pep[:], Sanctions: un, PEP: pep})
	if err != nil {
		return applied, err
	}
	if applied.Skipped {
		return applied, nil
	}
	s.log.InfoContext(ctx, "customer screened", "customer_id", p.ID.String(), "trigger", trigger,
		"sanctions_band", un.Band, "pep_band", pep.Band, "list_version", set.version, "new_case", applied.NewCase)
	if applied.NewCase {
		if err := s.syncCase(ctx, applied.CaseID, p.ID, store.CaseOpen, actor); err != nil {
			// The customer is suspended and the case recorded; the sweep
			// finishes the ledger block.
			s.log.ErrorContext(ctx, "ledger block after screening failed; the sweep will retry",
				"customer_id", p.ID.String(), "case_id", applied.CaseID.String(), "error", err.Error())
		}
	}
	return applied, nil
}

// ensureScreened screens a customer that was created but never screened (a
// crash between the insert and the screening) and returns them as stored.
func (s *Service) ensureScreened(ctx context.Context, id db.Identity, c store.Customer) (store.Customer, error) {
	if c.ScreeningStatus != "not_screened" {
		return c, nil
	}
	if _, err := s.screenOne(ctx, store.Screenable{ID: c.ID, FullName: c.FullName, DateOfBirth: c.DateOfBirth,
		Nationality: c.Nationality}, triggerOnboarding, actorScreening); err != nil {
		if _, ok := status.FromError(err); ok {
			return c, err
		}
		s.log.ErrorContext(ctx, "screening at onboarding failed", "customer_id", c.ID.String(), "error", err.Error())
		return c, screeningUnavailable()
	}
	out, err := s.store.GetCustomer(ctx, id, c.ID)
	if err != nil {
		return c, s.storeError("get customer", err)
	}
	return out, nil
}

// syncCase makes the customer's ledger accounts match a case: debit blocked
// while it is open, frozen once confirmed. Restrictions apply at once in the
// ledger (no second person), so a match is stopped without delay. It is
// idempotent, and only marks the case synced if every account was done and
// the case is still in the state the sync was for.
func (s *Service) syncCase(ctx context.Context, caseID, customerID uuid.UUID, state, actor string) error {
	to := ledgerclient.StatusDebitBlocked
	if state == store.CaseConfirmed {
		to = ledgerclient.StatusFrozen
	}
	sys := s.system(actorScreening)
	accounts, err := s.kyc.Accounts(ctx, sys, customerID)
	if err != nil {
		return err
	}
	for _, a := range accounts {
		if err := s.ledger.Restrict(ctx, a.LedgerAccountID, to, actor); err != nil {
			return err
		}
	}
	return s.screen.MarkCaseSynced(ctx, sys, caseID, state)
}

// SyncScreeningLedger finishes the ledger step of cases whose accounts do
// not yet reflect them (the ledger was down, or the service crashed after
// the decision). Returns how many it finished. Safe to repeat and to run
// from several workers.
func (s *Service) SyncScreeningLedger(ctx context.Context) (int, error) {
	todo, err := s.screen.CasesToSync(ctx, s.system(actorScreening), screeningBatch)
	if err != nil {
		return 0, s.storeError("list cases to sync", err)
	}
	var errs []error
	done := 0
	for _, c := range todo {
		if err := s.syncCase(ctx, c.CaseID, c.CustomerID, c.State, actorScreening); err != nil {
			s.log.ErrorContext(ctx, "screening ledger sync failed", "case_id", c.CaseID.String(), "error", err.Error())
			errs = append(errs, err)
			continue
		}
		done++
	}
	return done, errors.Join(errs...)
}

// ScreenUnscreened screens customers whose creation crashed before their
// screening. Returns how many it screened.
func (s *Service) ScreenUnscreened(ctx context.Context) (int, error) {
	todo, err := s.screen.ListUnscreened(ctx, s.system(actorScreening), screeningBatch)
	if err != nil {
		return 0, s.storeError("list unscreened customers", err)
	}
	var errs []error
	done := 0
	for _, p := range todo {
		if _, err := s.screenOne(ctx, p, triggerOnboarding, actorScreening); err != nil {
			errs = append(errs, err)
			continue
		}
		done++
	}
	return done, errors.Join(errs...)
}

// RescreenStats is what RescreenAll did.
type RescreenStats struct {
	Screened   int // customers screened
	NewCases   int // customers newly suspended for review
	PEPFlagged int // customers newly flagged for enhanced due diligence
	Failed     int // customers that could not be screened
}

// RescreenAll screens every customer that is not closed against the lists
// now in use, for when a list version changes. It takes customers a page at
// a time in id order. A customer already under a live case is recorded but
// not re-suspended. It is a function, not a scheduler (the scheduled
// re-screening job is later work); cmd/customers can run it after a reload.
// An error on one customer does not stop the others; the count is in Failed.
func (s *Service) RescreenAll(ctx context.Context) (RescreenStats, error) {
	var st RescreenStats
	var errs []error
	after := uuid.Nil
	for {
		page, err := s.screen.ListForScreening(ctx, s.system(actorRescreen), after, screeningBatch)
		if err != nil {
			return st, errors.Join(append(errs, s.storeError("list customers for screening", err))...)
		}
		if len(page) == 0 {
			break
		}
		for _, p := range page {
			after = p.ID
			applied, err := s.screenOne(ctx, p, triggerRescreen, actorRescreen)
			if err != nil {
				st.Failed++
				errs = append(errs, err)
				continue
			}
			if applied.Skipped {
				continue
			}
			st.Screened++
			if applied.NewCase {
				st.NewCases++
			}
			if applied.PEPFlagged {
				st.PEPFlagged++
			}
		}
		if err := ctx.Err(); err != nil {
			return st, errors.Join(append(errs, err)...)
		}
	}
	s.log.InfoContext(ctx, "rescreening finished", "list_version", s.lists.Version(),
		"screened", st.Screened, "new_cases", st.NewCases, "pep_flagged", st.PEPFlagged, "failed", st.Failed)
	return st, errors.Join(errs...)
}

// ---------------------------------------------------------------------------
// Staff RPCs
// ---------------------------------------------------------------------------

// isStaff says whether a caller may see screening and enhanced due diligence
// state. Anyone else gets neither, so a customer-facing caller cannot tip a
// customer off (ADR-007 section 4). The customer's status is still shown.
func isStaff(service string) bool {
	return service == Console || service == StaffAPI || service == Prove
}

// person returns the identity of a person making a decision, or refuses a
// job: sanctions decisions, and the ledger's approvals, are people's.
func (s *Service) person(ctx context.Context) (db.Identity, error) {
	id, err := s.identity.Identity(ctx)
	if err != nil {
		return id, err
	}
	if !strings.HasPrefix(id.Actor, "user:") {
		return id, customerserr.New(codes.PermissionDenied, customersv1.ErrorReason_ERROR_REASON_RPC_NOT_ALLOWED,
			"a person (actor user:<id>) must make this decision")
	}
	return id, nil
}

func caseNotFound() error {
	return customerserr.New(codes.NotFound, customersv1.ErrorReason_ERROR_REASON_SCREENING_CASE_NOT_FOUND, "no such screening case")
}

func caseState() error {
	return customerserr.New(codes.FailedPrecondition, customersv1.ErrorReason_ERROR_REASON_SCREENING_CASE_STATE_NOT_ALLOWED,
		"the case is not in a state that allows this")
}

func sameMakerChecker() error {
	return customerserr.New(codes.PermissionDenied, customersv1.ErrorReason_ERROR_REASON_SAME_MAKER_AND_CHECKER,
		"the approver must be a different person from the one who made the request")
}

// caseError maps store errors of a case operation.
func (s *Service) caseError(what string, err error) error {
	switch {
	case errors.Is(err, store.ErrNotFound):
		return caseNotFound()
	case errors.Is(err, store.ErrCaseState):
		return caseState()
	}
	return s.storeError(what, err)
}

// ledgerError maps a ledger failure during a screening step. The decision is
// already recorded, so the message says to repeat the request.
func (s *Service) ledgerError(what string, err error) error {
	switch status.Code(err) {
	case codes.PermissionDenied:
		return sameMakerChecker()
	case codes.Unavailable, codes.DeadlineExceeded, codes.Canceled:
		s.log.Error("ledger unavailable", "op", what, "error", err.Error())
		return customerserr.New(codes.Unavailable, customersv1.ErrorReason_ERROR_REASON_LEDGER_UNAVAILABLE,
			"ledger unavailable; the decision is recorded, repeat the request to finish")
	}
	return s.internal(what, err)
}

// ListScreeningCases implements customersv1.CustomerServiceServer.
func (s *Service) ListScreeningCases(ctx context.Context, req *customersv1.ListScreeningCasesRequest) (*customersv1.ListScreeningCasesResponse, error) {
	id, err := s.identity.Identity(ctx)
	if err != nil {
		return nil, err
	}
	if err := notCustomer(id); err != nil {
		return nil, err
	}
	f := store.CaseFilter{Limit: req.GetPageSize()}
	if f.Limit < 0 || f.Limit > 100 {
		return nil, invalid("page_size", "1 to 100")
	}
	if f.Limit == 0 {
		f.Limit = 50
	}
	if req.GetCustomerId() != "" {
		if f.CustomerID, err = parseID("customer_id", req.GetCustomerId()); err != nil {
			return nil, err
		}
	}
	if req.GetState() != customersv1.ScreeningCaseState_SCREENING_CASE_STATE_UNSPECIFIED {
		if f.State = caseStateName(req.GetState()); f.State == "" {
			return nil, invalid("state", "a screening case state")
		}
	}
	cases, err := s.screen.ListCases(ctx, id, f)
	if err != nil {
		return nil, s.storeError("list screening cases", err)
	}
	resp := &customersv1.ListScreeningCasesResponse{}
	for _, c := range cases {
		resp.Cases = append(resp.Cases, toScreeningCase(c))
	}
	return resp, nil
}

// ResolveScreeningMatch implements customersv1.CustomerServiceServer. See
// the design note ("Sanctions and PEP screening") for the flows.
func (s *Service) ResolveScreeningMatch(ctx context.Context, req *customersv1.ResolveScreeningMatchRequest) (*customersv1.ResolveScreeningMatchResponse, error) {
	id, err := s.person(ctx)
	if err != nil {
		return nil, err
	}
	caseID, err := parseID("case_id", req.GetCaseId())
	if err != nil {
		return nil, err
	}
	switch req.GetDecision() {
	case customersv1.ScreeningDecision_SCREENING_DECISION_CONFIRM:
		return s.confirm(ctx, id, caseID)
	case customersv1.ScreeningDecision_SCREENING_DECISION_DISMISS:
		return s.dismiss(ctx, id, caseID)
	}
	return nil, invalid("decision", "CONFIRM or DISMISS")
}

// confirm freezes. Order: the decision commits first (case confirmed,
// customer's screening status confirmed_match; they are already suspended),
// then every ledger account is frozen. The ledger applies a freeze at once,
// so no second person is needed, and it is idempotent. If the ledger step
// fails the decision stands, the case stays unsynced, and repeating the
// request or the sweep finishes it.
func (s *Service) confirm(ctx context.Context, id db.Identity, caseID uuid.UUID) (*customersv1.ResolveScreeningMatchResponse, error) {
	dec, err := s.screen.ConfirmCase(ctx, id, caseID)
	if err != nil {
		return nil, s.caseError("confirm case", err)
	}
	if dec.Changed {
		s.log.InfoContext(ctx, "screening match confirmed", "case_id", caseID.String(), "customer_id", dec.Case.CustomerID.String())
	}
	if err := s.syncCase(ctx, caseID, dec.Case.CustomerID, store.CaseConfirmed, id.Actor); err != nil {
		return nil, s.ledgerError("freeze accounts", err)
	}
	c, err := s.screen.GetCase(ctx, id, caseID)
	if err != nil {
		return nil, s.caseError("get case", err)
	}
	return &customersv1.ResolveScreeningMatchResponse{ScreeningCase: toScreeningCase(c)}, nil
}

// dismiss restores. With no ledger account the one person's decision
// restores the customer. With one, the ledger's own rule holds: lifting a
// block needs a second person. So the first person's decision commits
// (dismissal_requested), the ledger is asked to lift the block (the request
// waits), and ApproveScreeningDismissal, by someone else, approves it and
// restores the customer.
func (s *Service) dismiss(ctx context.Context, id db.Identity, caseID uuid.UUID) (*customersv1.ResolveScreeningMatchResponse, error) {
	dec, done, err := s.screen.BeginDismissal(ctx, id, caseID, VerifiedTier)
	if err != nil {
		return nil, s.caseError("dismiss case", err)
	}
	if !done {
		pending, err := s.requestUnblock(ctx, id, dec)
		if err != nil {
			return nil, err
		}
		if !pending {
			if _, err := s.screen.FinishDismissal(ctx, id, caseID, "", VerifiedTier); err != nil {
				return nil, s.caseError("finish dismissal", err)
			}
		}
	}
	c, err := s.screen.GetCase(ctx, id, caseID)
	if err != nil {
		return nil, s.caseError("get case", err)
	}
	if done || c.State == store.CaseDismissed {
		s.log.InfoContext(ctx, "screening match dismissed", "case_id", caseID.String(), "customer_id", c.CustomerID.String())
	}
	return &customersv1.ResolveScreeningMatchResponse{ScreeningCase: toScreeningCase(c)}, nil
}

// pendingAccount returns the customer's account that is still restricted,
// if any. Today a customer has one account (design note); more than one
// restricted account would need one change per account, which the case does
// not record, so it is refused rather than half done.
func (s *Service) pendingAccount(ctx context.Context, accounts []uuid.UUID) (uuid.UUID, bool, error) {
	var out []uuid.UUID
	for _, a := range accounts {
		st, err := s.ledger.Status(ctx, a)
		if err != nil {
			return uuid.Nil, false, s.ledgerError("account status", err)
		}
		if st == ledgerclient.StatusDebitBlocked || st == ledgerclient.StatusFrozen {
			out = append(out, a)
		}
	}
	switch len(out) {
	case 0:
		return uuid.Nil, false, nil
	case 1:
		return out[0], true, nil
	}
	return uuid.Nil, false, s.internal("several restricted accounts", errors.New("one change per case is recorded"))
}

// requestUnblock asks the ledger to lift the block on the customer's
// restricted account, as the person who dismissed the case, and records the
// request. It reports whether a request is waiting for approval. A repeat
// reuses the request already made.
func (s *Service) requestUnblock(ctx context.Context, id db.Identity, dec store.CaseDecision) (bool, error) {
	acct, restricted, err := s.pendingAccount(ctx, dec.Accounts)
	if err != nil {
		return false, err
	}
	if !restricted {
		return false, nil
	}
	if dec.Case.LedgerChangeID != uuid.Nil {
		return true, nil
	}
	change, err := s.ledger.RequestUnblock(ctx, acct, id.Actor)
	if err != nil {
		return false, s.ledgerError("request unblock", err)
	}
	if change == uuid.Nil {
		return false, nil
	}
	if err := s.screen.SetCaseLedgerChange(ctx, id, dec.Case.ID, change); err != nil {
		return false, s.caseError("record ledger change", err)
	}
	return true, nil
}

// ApproveScreeningDismissal implements customersv1.CustomerServiceServer.
func (s *Service) ApproveScreeningDismissal(ctx context.Context, req *customersv1.ApproveScreeningDismissalRequest) (*customersv1.ApproveScreeningDismissalResponse, error) {
	id, err := s.person(ctx)
	if err != nil {
		return nil, err
	}
	caseID, err := parseID("case_id", req.GetCaseId())
	if err != nil {
		return nil, err
	}
	c, err := s.screen.GetCase(ctx, id, caseID)
	if err != nil {
		return nil, s.caseError("get case", err)
	}
	switch c.State {
	case store.CaseDismissed:
		return &customersv1.ApproveScreeningDismissalResponse{ScreeningCase: toScreeningCase(c)}, nil
	case store.CaseDismissalRequested:
	default:
		return nil, caseState()
	}
	if c.DecidedBy == id.Actor {
		return nil, sameMakerChecker()
	}
	accounts, err := s.kyc.Accounts(ctx, id, c.CustomerID)
	if err != nil {
		return nil, s.storeError("list accounts", err)
	}
	ids := make([]uuid.UUID, 0, len(accounts))
	for _, a := range accounts {
		ids = append(ids, a.LedgerAccountID)
	}
	if _, restricted, err := s.pendingAccount(ctx, ids); err != nil {
		return nil, err
	} else if restricted {
		if c.LedgerChangeID == uuid.Nil {
			// The first person's decision committed but the ledger request
			// did not: they repeat it, which makes the request.
			return nil, customerserr.New(codes.FailedPrecondition, customersv1.ErrorReason_ERROR_REASON_SCREENING_CASE_STATE_NOT_ALLOWED,
				"the ledger request is not made yet; the person who dismissed the case repeats the dismissal")
		}
		if err := s.ledger.ApproveChange(ctx, c.LedgerChangeID, id.Actor); err != nil {
			return nil, s.ledgerError("approve change", err)
		}
	}
	done, err := s.screen.FinishDismissal(ctx, id, caseID, id.Actor, VerifiedTier)
	if err != nil {
		return nil, s.caseError("finish dismissal", err)
	}
	s.log.InfoContext(ctx, "screening dismissal approved", "case_id", caseID.String(), "customer_id", c.CustomerID.String())
	return &customersv1.ApproveScreeningDismissalResponse{ScreeningCase: toScreeningCase(done)}, nil
}

func caseStateName(s customersv1.ScreeningCaseState) string {
	switch s {
	case customersv1.ScreeningCaseState_SCREENING_CASE_STATE_OPEN:
		return store.CaseOpen
	case customersv1.ScreeningCaseState_SCREENING_CASE_STATE_CONFIRMED:
		return store.CaseConfirmed
	case customersv1.ScreeningCaseState_SCREENING_CASE_STATE_DISMISSAL_REQUESTED:
		return store.CaseDismissalRequested
	case customersv1.ScreeningCaseState_SCREENING_CASE_STATE_DISMISSED:
		return store.CaseDismissed
	}
	return ""
}

func caseStateProto(s string) customersv1.ScreeningCaseState {
	switch s {
	case store.CaseOpen:
		return customersv1.ScreeningCaseState_SCREENING_CASE_STATE_OPEN
	case store.CaseConfirmed:
		return customersv1.ScreeningCaseState_SCREENING_CASE_STATE_CONFIRMED
	case store.CaseDismissalRequested:
		return customersv1.ScreeningCaseState_SCREENING_CASE_STATE_DISMISSAL_REQUESTED
	case store.CaseDismissed:
		return customersv1.ScreeningCaseState_SCREENING_CASE_STATE_DISMISSED
	}
	return customersv1.ScreeningCaseState_SCREENING_CASE_STATE_UNSPECIFIED
}

func bandProto(s string) customersv1.ScreeningBand {
	switch s {
	case store.BandClear:
		return customersv1.ScreeningBand_SCREENING_BAND_CLEAR
	case store.BandPotential:
		return customersv1.ScreeningBand_SCREENING_BAND_POTENTIAL
	case store.BandStrong:
		return customersv1.ScreeningBand_SCREENING_BAND_STRONG
	}
	return customersv1.ScreeningBand_SCREENING_BAND_UNSPECIFIED
}

func toScreeningCase(c store.Case) *customersv1.ScreeningCase {
	out := &customersv1.ScreeningCase{
		Id: c.ID.String(), CustomerId: c.CustomerID.String(), State: caseStateProto(c.State),
		Band: bandProto(c.Band), Score: float64(c.ScoreBP) / 10000, ListEntryId: c.EntryID, ListVersion: c.ListVersion,
		OpenedAt: timestamppb.New(c.OpenedAt), DecidedBy: c.DecidedBy, ApprovedBy: c.ApprovedBy, LedgerSynced: c.LedgerSynced,
	}
	if !c.DecidedAt.IsZero() {
		out.DecidedAt = timestamppb.New(c.DecidedAt)
	}
	if !c.ApprovedAt.IsZero() {
		out.ApprovedAt = timestamppb.New(c.ApprovedAt)
	}
	return out
}
