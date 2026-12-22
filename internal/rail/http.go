package rail

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/iso20022"
)

// FaultHeader carries per-request faults on a pacs.008 submission, e.g.
// "X-Rail-Fault: delay:200ms,duplicate" or "fail:AC01". See parseHeader.
const FaultHeader = "X-Rail-Fault"

type ctxKey struct{}

// Handler is the participant-facing API. Serve it over TLS that requires and
// verifies client certificates (mtls.ServerConfig); a request with no
// verified certificate, or one that is not a participant's, is refused.
func (r *Rail) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/pacs008", r.handlePacs008)
	mux.HandleFunc("POST /v1/pacs004", r.handlePacs004)
	mux.HandleFunc("GET /v1/camt053", r.handleCamt053)
	return r.cfg.Tracing.HTTPHandler(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		name, err := tlsPeer(req.TLS)
		if err != nil {
			http.Error(w, "client certificate required", http.StatusUnauthorized)
			return
		}
		p, readOnly := r.participantByName(name)
		if p == nil {
			http.Error(w, "not a participant", http.StatusForbidden)
			return
		}
		// A statement reader is allowed exactly one thing. This is an
		// allowlist, so an endpoint added later is closed to it by default.
		if readOnly && (req.Method != http.MethodGet || req.URL.Path != "/v1/camt053") {
			http.Error(w, "read-only statement certificate", http.StatusForbidden)
			return
		}
		mux.ServeHTTP(w, req.WithContext(context.WithValue(req.Context(), ctxKey{}, p)))
	}), "POST /v1/pacs008", "POST /v1/pacs004", "GET /v1/camt053")
}

func caller(req *http.Request) *Participant { return req.Context().Value(ctxKey{}).(*Participant) }

func readBody(w http.ResponseWriter, req *http.Request) ([]byte, bool) {
	b, err := io.ReadAll(http.MaxBytesReader(w, req.Body, iso20022.MaxMessageSize))
	if err != nil {
		http.Error(w, "message too large or unreadable", http.StatusRequestEntityTooLarge)
		return nil, false
	}
	return b, true
}

func reply(w http.ResponseWriter, res result) { http.Error(w, res.msg, res.code) }

func (r *Rail) handlePacs008(w http.ResponseWriter, req *http.Request) {
	body, ok := readBody(w, req)
	if !ok {
		return
	}
	ct, err := iso20022.ParseCreditTransfer(body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	extra, err := parseHeader(req.Header.Get(FaultHeader))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	res := r.submit(req.Context(), caller(req), ct, extra)
	if !res.hang {
		reply(w, res)
		return
	}
	// A timeout fault: say nothing until the caller gives up (or HangMax).
	select {
	case <-req.Context().Done():
	case <-r.closing:
	case <-time.After(r.cfg.HangMax):
		http.Error(w, "gateway timeout", http.StatusGatewayTimeout)
	}
}

func (r *Rail) handlePacs004(w http.ResponseWriter, req *http.Request) {
	body, ok := readBody(w, req)
	if !ok {
		return
	}
	pr, err := iso20022.ParsePaymentReturn(body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	reply(w, r.returnPayment(req.Context(), caller(req), pr))
}

func (r *Rail) handleCamt053(w http.ResponseWriter, req *http.Request) {
	q := req.URL.Query()
	date := r.BusinessDate()
	if s := q.Get("date"); s != "" {
		d, err := time.Parse("2006-01-02", s)
		if err != nil {
			http.Error(w, "date must be YYYY-MM-DD", http.StatusBadRequest)
			return
		}
		date = d.UTC()
	}
	var st iso20022.Statement
	var res result
	if acct := q.Get("account"); acct != "" {
		st, res = r.statement(caller(req), acct, date)
	} else {
		st, res = r.participantStatement(caller(req), q.Get("currency"), date)
	}
	if res.code != http.StatusAccepted {
		reply(w, res)
		return
	}
	out, err := iso20022.BuildStatement(st)
	if err != nil {
		r.log.Error("build camt.053", "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/xml")
	_, _ = w.Write(out) //nolint:gosec // XML built by internal/iso20022, served as application/xml
}

// Stats is what GET /faults returns.
type Stats struct {
	Rules      []Rule         `json:"rules"`
	Counters   Counters       `json:"counters"`
	Deliveries map[string]int `json:"deliveries"`
}

// Stats snapshots rules, fault counters and callback outcomes.
func (r *Rail) Stats() Stats {
	return Stats{Rules: r.Rules(), Counters: r.Counters(), Deliveries: r.Deliveries()}
}

// TransferView is a transfer as the control API shows it.
type TransferView struct {
	UETR      string `json:"uetr"`
	State     State  `json:"state"`
	Reason    string `json:"reason,omitempty"`
	Amount    int64  `json:"amount_minor"`
	Currency  string `json:"currency"`
	Sender    string `json:"sender"`
	Receiver  string `json:"receiver"`
	SettledOn string `json:"settled_on,omitempty"`
	Returned  int64  `json:"returned_minor,omitempty"`
	// ReturnReason is the pacs.004's reason code, once returned.
	ReturnReason string `json:"return_reason,omitempty"`
}

// ControlHandler is the harness-facing API. It has no authentication: bind
// it to 127.0.0.1 only (cmd/rail refuses anything else).
//
//	GET    /faults            rules, fault counters, callback outcomes
//	POST   /faults            install a Rule (JSON); returns it with its id
//	DELETE /faults            remove all rules (?id=N for one); counters stay
//	GET    /transfers         the rail's record of every transfer
//	GET    /positions         net settled position per participant and currency
//	GET    /businessdate      {"date":"YYYY-MM-DD"}
//	PUT    /businessdate      move the business date forward
func (r *Rail) ControlHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /faults", func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, http.StatusOK, r.Stats()) })
	mux.HandleFunc("POST /faults", func(w http.ResponseWriter, req *http.Request) {
		var rule Rule
		dec := json.NewDecoder(http.MaxBytesReader(w, req.Body, 1<<16))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&rule); err != nil {
			http.Error(w, "bad rule: "+err.Error(), http.StatusBadRequest)
			return
		}
		added, err := r.AddRule(rule)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		writeJSON(w, http.StatusCreated, added)
	})
	mux.HandleFunc("DELETE /faults", func(w http.ResponseWriter, req *http.Request) {
		if s := req.URL.Query().Get("id"); s != "" {
			id, err := strconv.Atoi(s)
			if err != nil || !r.RemoveRule(id) {
				http.Error(w, "no such rule", http.StatusNotFound)
				return
			}
		} else {
			r.ClearRules()
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET /transfers", func(w http.ResponseWriter, _ *http.Request) {
		views := []TransferView{}
		for _, t := range r.Transfers() {
			v := TransferView{UETR: t.UETR, State: t.State, Reason: t.Reason, Amount: t.Amount.Minor,
				Currency: t.Amount.Currency, Sender: t.DebtorBIC, Receiver: t.CdtrBIC, Returned: t.Returned, ReturnReason: t.ReturnReason}
			if !t.SettledOn.IsZero() {
				v.SettledOn = t.SettledOn.Format("2006-01-02")
			}
			views = append(views, v)
		}
		writeJSON(w, http.StatusOK, views)
	})
	mux.HandleFunc("GET /positions", func(w http.ResponseWriter, _ *http.Request) {
		pos := r.Position()
		out := map[string]map[string]int64{}
		for _, k := range sortedKeys(pos) {
			out[k] = pos[k]
		}
		writeJSON(w, http.StatusOK, out)
	})
	mux.HandleFunc("GET /businessdate", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"date": r.BusinessDate().Format("2006-01-02")})
	})
	mux.HandleFunc("PUT /businessdate", func(w http.ResponseWriter, req *http.Request) {
		var in struct {
			Date string `json:"date"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, req.Body, 1<<10)).Decode(&in); err != nil {
			http.Error(w, "want {\"date\":\"YYYY-MM-DD\"}", http.StatusBadRequest)
			return
		}
		d, err := time.Parse("2006-01-02", in.Date)
		if err == nil {
			err = r.SetBusinessDate(d)
		}
		if err != nil {
			code := http.StatusBadRequest
			if errors.Is(err, errBackwards) {
				code = http.StatusConflict
			}
			http.Error(w, err.Error(), code)
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"date": r.BusinessDate().Format("2006-01-02")})
	})
	return mux
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}
