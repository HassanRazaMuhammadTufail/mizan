package processing

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"strings"

	"github.com/google/uuid"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/cardnet"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/cards/ledgerclient"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/cards/store"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/cards/store/sqlcgen"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/mtls"
)

// Dispute states.
const (
	dispPending  = "pending"
	dispCredited = "credited"
	dispPartly   = "partly_credited"
	dispNone     = "not_credited"
)

// Chargeback errors, mapped to HTTP statuses by ChargebackHandler.
var (
	ErrUnknownTransaction = errors.New("processing: no authorisation matches the chargeback")
	ErrChargebackConflict = errors.New("processing: chargeback id reused with different content")
	ErrBadNotice          = errors.New("processing: invalid chargeback notice")
)

// DisputeView is what the chargeback endpoint answers.
type DisputeView struct {
	DisputeID     string `json:"dispute_id"`
	ChargebackID  string `json:"chargeback_id"`
	State         string `json:"state"`
	AmountMinor   int64  `json:"amount_minor"`
	CreditedMinor int64  `json:"credited_minor"`
}

func view(d sqlcgen.CardsDispute) DisputeView {
	return DisputeView{DisputeID: d.ID.String(), ChargebackID: d.ChargebackID, State: d.State, AmountMinor: d.AmountMinor,
		CreditedMinor: d.CreditedMinor}
}

var (
	cbIDRE   = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
	stanRE   = regexp.MustCompile(`^[0-9]{6}$`)
	rrnRE    = regexp.MustCompile(`^[A-Za-z0-9]{12}$`)
	reasonRE = regexp.MustCompile(`^[a-z_]{1,40}$`)
)

func validNotice(n cardnet.ChargebackNotice) bool {
	return cbIDRE.MatchString(n.ChargebackID) && reasonRE.MatchString(n.Reason) && n.Amount > 0 && n.Currency == "784" &&
		n.OriginalMTI == "0100" && stanRE.MatchString(n.OriginalSTAN) && rrnRE.MatchString(n.OriginalRRN)
}

// Chargeback records a dispute for n and credits the customer
// provisionally: never more than was captured and is neither refunded nor
// already credited by an earlier dispute. A repeated notice (same
// chargeback id and content) returns the recorded dispute.
func (e *Engine) Chargeback(ctx context.Context, n cardnet.ChargebackNotice) (DisputeView, error) {
	if !validNotice(n) {
		return DisputeView{}, ErrBadNotice
	}
	canon, _ := json.Marshal(n) //nolint:errchkjson // plain struct
	sum := sha256.Sum256(canon)
	if d, err := e.st.Q.GetDisputeByChargeback(ctx, n.ChargebackID); err == nil {
		if !bytes.Equal(d.RequestHash, sum[:]) {
			return DisputeView{}, ErrChargebackConflict
		}
		return e.resumeDisputeLocked(ctx, n.ChargebackID)
	} else if err := store.Err(err); !errors.Is(err, store.ErrNotFound) {
		return DisputeView{}, err
	}
	cands, err := e.st.Q.FindAuthorisationsBySTANRRN(ctx, sqlcgen.FindAuthorisationsBySTANRRNParams{Stan: n.OriginalSTAN, Rrn: n.OriginalRRN})
	if err != nil {
		return DisputeView{}, store.Err(err)
	}
	var a *sqlcgen.CardsAuthorisation
	for i := range cands {
		c := cands[i]
		if strings.TrimSpace(c.MerchantID) == strings.TrimSpace(n.MerchantID) && (n.AuthCode == "" || c.AuthCode.String == n.AuthCode) {
			a = &c
			break
		}
	}
	if a == nil {
		return DisputeView{}, ErrUnknownTransaction
	}
	ak := authKey{a.AcquirerID, a.Stan, a.TransmissionTime}
	release, err := e.st.Lock(ctx, "cards:auth:"+ak.String())
	if err != nil {
		return DisputeView{}, err
	}
	defer release()
	// Under the lock: a racing copy of this notice may have won.
	if d, err := e.st.Q.GetDisputeByChargeback(ctx, n.ChargebackID); err == nil {
		if !bytes.Equal(d.RequestHash, sum[:]) {
			return DisputeView{}, ErrChargebackConflict
		}
		return e.resumeDispute(ctx, d)
	}
	if err := e.resumeOpen(ctx, ak); err != nil {
		return DisputeView{}, err
	}
	pend, err := e.st.Q.PendingDisputesForAuthorisation(ctx, a.ID)
	if err != nil {
		return DisputeView{}, store.Err(err)
	}
	for _, d := range pend {
		if _, err := e.resumeDispute(ctx, d); err != nil {
			return DisputeView{}, err
		}
	}
	cur, err := e.st.Q.GetAuthorisation(ctx, a.ID)
	if err != nil {
		return DisputeView{}, store.Err(err)
	}
	credit := min(n.Amount, max(0, cur.CapturedMinor-cur.RefundedMinor-cur.ChargedBackMinor))
	id := uuid.Must(uuid.NewV7())
	var steps []Step
	if credit > 0 {
		steps = []Step{{Op: opPost, Tag: tagCredit, Key: "cards:chargeback:" + n.ChargebackID + ":1", Code: ledgerclient.CodeChargeback,
			Debit: e.cfg.SuspenseAccount.String(), Credit: cur.AccountID.String(), Amount: credit, Currency: "AED",
			Ref: id.String(), State: stPlanned}}
	}
	d, err := e.st.Q.InsertDispute(ctx, sqlcgen.InsertDisputeParams{ID: id, ChargebackID: n.ChargebackID, RequestHash: sum[:],
		AuthID: cur.ID, Reason: n.Reason, AmountMinor: n.Amount, Currency: n.Currency, Steps: encodeSteps(steps)})
	if err != nil {
		return DisputeView{}, store.Err(err)
	}
	return e.resumeDispute(ctx, d)
}

// resumeDisputeLocked takes the authorisation's lock and finishes the
// dispute if it is pending.
func (e *Engine) resumeDisputeLocked(ctx context.Context, chargebackID string) (DisputeView, error) {
	d, err := e.st.Q.GetDisputeByChargeback(ctx, chargebackID)
	if err != nil {
		return DisputeView{}, store.Err(err)
	}
	if d.State != dispPending {
		return view(d), nil
	}
	a, err := e.st.Q.GetAuthorisation(ctx, d.AuthID)
	if err != nil {
		return DisputeView{}, store.Err(err)
	}
	release, err := e.st.Lock(ctx, "cards:auth:"+authKey{a.AcquirerID, a.Stan, a.TransmissionTime}.String())
	if err != nil {
		return DisputeView{}, err
	}
	defer release()
	if d, err = e.st.Q.GetDisputeByChargeback(ctx, chargebackID); err != nil {
		return DisputeView{}, store.Err(err)
	}
	return e.resumeDispute(ctx, d)
}

// resumeDispute runs a dispute's undecided steps and finishes it. The
// caller holds the authorisation's lock.
func (e *Engine) resumeDispute(ctx context.Context, d sqlcgen.CardsDispute) (DisputeView, error) {
	if d.State != dispPending {
		return view(d), nil
	}
	steps, err := decodeSteps(d.Steps)
	if err != nil {
		return DisputeView{}, err
	}
	sink := func(ctx context.Context, q *sqlcgen.Queries, steps []Step) error {
		return q.SetDisputeSteps(ctx, sqlcgen.SetDisputeStepsParams{ID: d.ID, Steps: encodeSteps(steps)})
	}
	if err := e.runSteps(ctx, uuid.Nil, steps, sink); err != nil {
		return DisputeView{}, err
	}
	credited := int64(0)
	if len(steps) > 0 && steps[0].State == stDone {
		credited = steps[0].Amount
	}
	state := dispNone
	switch {
	case credited == d.AmountMinor:
		state = dispCredited
	case credited > 0:
		state = dispPartly
	}
	txn := ""
	if credited > 0 {
		txn = steps[0].Txn
	}
	err = e.st.TxEvents(ctx, func(q *sqlcgen.Queries, emit store.Emit) error {
		a, err := q.GetAuthorisation(ctx, d.AuthID)
		if err != nil {
			return err
		}
		a.ChargedBackMinor += credited
		if credited < d.AmountMinor {
			addFlag(&a, flagCBAfterRefund)
		}
		if err := q.UpdateAuthorisation(ctx, authUpdate(a)); err != nil {
			return err
		}
		if err := emit(*chargebackEvent(a, d, credited, state, txn)); err != nil {
			return err
		}
		return q.FinishDispute(ctx, sqlcgen.FinishDisputeParams{ID: d.ID, CreditedMinor: credited, State: state, Steps: encodeSteps(steps)})
	})
	if err != nil {
		return DisputeView{}, store.Err(err)
	}
	e.log.Info("chargeback", "dispute", d.ID.String(), "chargeback_id", d.ChargebackID, "amount_minor", d.AmountMinor,
		"credited_minor", credited, "state", state)
	d.State, d.CreditedMinor = state, credited
	return view(d), nil
}

// ChargebackHandler serves POST /v1/chargebacks over mutual TLS. Only the
// network's certificate (Config.Network) may call it. Bodies are never
// echoed or logged.
func (e *Engine) ChargebackHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/chargebacks", func(w http.ResponseWriter, r *http.Request) {
		if r.TLS == nil {
			http.Error(w, "mutual TLS required", http.StatusUnauthorized)
			return
		}
		peer, err := mtls.PeerName(*r.TLS)
		if err != nil || peer != e.cfg.Network {
			e.log.Warn("chargeback refused: caller is not the card network", "peer", peer)
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		var n cardnet.ChargebackNotice
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&n); err != nil {
			http.Error(w, "bad request body", http.StatusBadRequest)
			return
		}
		v, err := e.Chargeback(r.Context(), n)
		switch {
		case errors.Is(err, ErrBadNotice):
			http.Error(w, "invalid chargeback notice", http.StatusBadRequest)
		case errors.Is(err, ErrUnknownTransaction):
			http.Error(w, "no such transaction", http.StatusNotFound)
		case errors.Is(err, ErrChargebackConflict):
			http.Error(w, "chargeback id reused", http.StatusConflict)
		case err != nil:
			e.log.Error("chargeback not processed", "error", err.Error())
			http.Error(w, "try again later", http.StatusServiceUnavailable)
		default:
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusAccepted)
			_ = json.NewEncoder(w).Encode(v)
		}
	})
	return mux
}
