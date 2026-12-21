package cardnet

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"time"
)

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func fail(w http.ResponseWriter, err error) {
	code := http.StatusInternalServerError
	switch {
	case errors.Is(err, ErrBadRequest):
		code = http.StatusBadRequest
	case errors.Is(err, ErrNotFound):
		code = http.StatusNotFound
	case errors.Is(err, ErrConflict), errors.Is(err, errBackwards):
		code = http.StatusConflict
	case errors.Is(err, ErrIssuerError):
		code = http.StatusBadGateway
	}
	http.Error(w, err.Error(), code)
}

func decode(w http.ResponseWriter, req *http.Request, v any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, req.Body, 1<<16))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		http.Error(w, "bad request body", http.StatusBadRequest) // never echo the body: it may hold a card number
		return false
	}
	return true
}

// ControlHandler is the harness-facing API. It has no authentication and
// takes test card numbers: bind it to 127.0.0.1 only (cmd/cardnet refuses
// anything else). Amounts are minor units. The PAN is accepted once, on
// POST /cards, and never returned.
//
//	POST /cards                        {token, pan, expiry YYMM}: load a test card into the vault
//	GET  /cards                        tokens with masked PANs
//	POST /authorisations               {token, merchant_id, amount_minor, [currency, merchant_name, mcc, terminal_id, acquirer_id, validity_days]}: send 0100
//	GET  /authorisations[/{id}]        the network's record
//	POST /authorisations/{id}/release  send the 0100 held back by capture_before_auth
//	POST /authorisations/{id}/captures {amount_minor}: send 0220 (repeat for several captures)
//	POST /authorisations/{id}/reversal {amount_minor, optional}: send 0400
//	POST /authorisations/{id}/refunds  {amount_minor}: send 0200 credit
//	POST /authorisations/{id}/chargebacks {amount_minor, reason}: notify the issuer over HTTPS
//	GET  /messages                     every frame sent or received (PAN masked)
//	GET  /faults, POST /faults, DELETE /faults[?id=N]   rules and counters
//	GET/PUT /settings                  timeout_ms, standin_limit_minor, reverse_on_timeout
//	GET/PUT /businessdate              {"date":"YYYY-MM-DD"}, forward only
func (n *Network) ControlHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /cards", func(w http.ResponseWriter, req *http.Request) {
		var in struct {
			Token  string `json:"token"`
			PAN    string `json:"pan"`
			Expiry string `json:"expiry"`
		}
		if !decode(w, req, &in) {
			return
		}
		masked, err := n.AddCard(in.Token, in.PAN, in.Expiry)
		if err != nil {
			fail(w, err)
			return
		}
		writeJSON(w, http.StatusCreated, CardView{Token: in.Token, PAN: masked})
	})
	mux.HandleFunc("GET /cards", func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, http.StatusOK, n.Cards()) })
	mux.HandleFunc("POST /authorisations", func(w http.ResponseWriter, req *http.Request) {
		var in AuthoriseRequest
		if !decode(w, req, &in) {
			return
		}
		n.respond(w, http.StatusCreated)(n.Authorise(req.Context(), in))
	})
	mux.HandleFunc("GET /authorisations", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, n.Authorisations())
	})
	mux.HandleFunc("GET /authorisations/{id}", func(w http.ResponseWriter, req *http.Request) {
		n.respond(w, http.StatusOK)(n.Authorisation(req.PathValue("id")))
	})
	mux.HandleFunc("POST /authorisations/{id}/release", func(w http.ResponseWriter, req *http.Request) {
		n.respond(w, http.StatusOK)(n.Release(req.Context(), req.PathValue("id")))
	})
	amountOp := func(path string, op func(context.Context, string, int64) (AuthView, error)) {
		mux.HandleFunc("POST /authorisations/{id}/"+path, func(w http.ResponseWriter, req *http.Request) {
			var in struct {
				Amount int64 `json:"amount_minor"`
			}
			if !decode(w, req, &in) {
				return
			}
			n.respond(w, http.StatusCreated)(op(req.Context(), req.PathValue("id"), in.Amount))
		})
	}
	amountOp("captures", n.Capture)
	amountOp("reversal", n.Reverse)
	amountOp("refunds", n.Refund)
	mux.HandleFunc("POST /authorisations/{id}/chargebacks", func(w http.ResponseWriter, req *http.Request) {
		var in struct {
			Amount int64  `json:"amount_minor"`
			Reason string `json:"reason"`
		}
		if !decode(w, req, &in) {
			return
		}
		n.respond(w, http.StatusCreated)(n.Chargeback(req.Context(), req.PathValue("id"), in.Amount, in.Reason))
	})
	mux.HandleFunc("GET /messages", func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, http.StatusOK, n.Messages()) })
	mux.HandleFunc("GET /faults", func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, http.StatusOK, n.Stats()) })
	mux.HandleFunc("POST /faults", func(w http.ResponseWriter, req *http.Request) {
		var rule Rule
		if !decode(w, req, &rule) {
			return
		}
		added, err := n.AddRule(rule)
		if err != nil {
			fail(w, err)
			return
		}
		writeJSON(w, http.StatusCreated, added)
	})
	mux.HandleFunc("DELETE /faults", func(w http.ResponseWriter, req *http.Request) {
		if s := req.URL.Query().Get("id"); s != "" {
			id, err := strconv.Atoi(s)
			if err != nil || !n.RemoveRule(id) {
				http.Error(w, "no such rule", http.StatusNotFound)
				return
			}
		} else {
			n.ClearRules()
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET /settings", func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, http.StatusOK, n.Settings()) })
	mux.HandleFunc("PUT /settings", func(w http.ResponseWriter, req *http.Request) {
		s := n.Settings() // fields not given keep their value
		if !decode(w, req, &s) {
			return
		}
		if err := n.SetSettings(s); err != nil {
			fail(w, err)
			return
		}
		writeJSON(w, http.StatusOK, s)
	})
	mux.HandleFunc("GET /businessdate", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"date": n.BusinessDate().Format(dateFmt)})
	})
	mux.HandleFunc("PUT /businessdate", func(w http.ResponseWriter, req *http.Request) {
		var in struct {
			Date string `json:"date"`
		}
		if !decode(w, req, &in) {
			return
		}
		d, err := time.Parse(dateFmt, in.Date)
		if err == nil {
			err = n.SetBusinessDate(d)
		} else {
			err = bad("want {\"date\":\"YYYY-MM-DD\"}")
		}
		if err != nil {
			fail(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"date": n.BusinessDate().Format(dateFmt)})
	})
	return mux
}

func (n *Network) respond(w http.ResponseWriter, ok int) func(AuthView, error) {
	return func(v AuthView, err error) {
		if err != nil {
			fail(w, err)
			return
		}
		writeJSON(w, ok, v)
	}
}
