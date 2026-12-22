// Command smoke drives the whole running platform end to end (`make smoke`
// after `make up`). It runs in the pinned Go container inside the rail's
// network namespace, which the card network simulator shares: both
// simulators' loopback-only control APIs are on 127.0.0.1 there, and the
// compose network's names resolve. Every call presents the certificate of
// the service that would make it in production.
//
//	smoke run     the money: customers, a Wakala savings contract,
//	              payments, the rail, cards, AML over Kafka, ledger
//	              balances, leaving open the business day it paid in for
//	              end of day to close; writes /state/state.json,
//	              /state/state.env, /state/wakala.json and the product book
//	              /state/book.json for the jobs
//	smoke verify  after make smoke has run eod, recon and statements as
//	              docker compose jobs: checks their output against the run,
//	              and the Wakala profit eod accrued in the ledger
//	smoke demo    the narrated demo's first part (make demo-full, demo.go):
//	              the same journeys, plus screening, a maker-checker change
//	              and AML alerts read by staff through Kong and the staff API
//	smoke demo-finish  after make demo-full has run eod and recon: their
//	              reports, then a customer token refused another
//	              customer's data through Kong
//
// `smoke run`, step by step (run.go):
//
//  1. onboarding -> customers: four customers (Alpha, Beta, Gamma, Delta)
//     and their KYC; customers opens each one's ledger account.
//  2. api -> payments: Alpha saves a payee (AddPayee); payments screens it.
//  3. On D0, the ledger's open day: a book with one Wakala savings contract
//     for Beta (expected rate 0.0325, published before the month); the
//     product engine's set-up for D0 as "product" (it opens the contract's
//     accounts); another bank pays Beta 10,000.00 AED over the rail and Beta
//     moves it into the savings (which have no IBAN); D0 is closed as eod.
//     The ledger closes a day only when asked (LEDGER_DAY_CLOSE_MANUAL), and
//     neither D0 nor D is ever the last day of a month (eod would then need
//     December's statements before December is over).
//  4. In D, the next day: the rail's business date is set
//     to D; another bank pays Alpha, Gamma and Delta over the rail, and
//     each payment is checked as the customer sees it, in the ledger and as
//     the event on Kafka; it also pays an IBAN nobody has, which payments
//     returns (pacs.004 AC01) with nothing posted; api -> payments sends
//     100.00 AED from Alpha to the payee over the rail and waits for the
//     rail's pacs.002. The smoke plays the other bank: it submits the
//     pacs.008 with the rail's second participant's certificate, and reads
//     the full IBANs from the customers database, since no API gives a
//     customer their own IBAN unmasked yet (inbound.go).
//  5. api -> payments: internal transfers, 250.00 Alpha -> Beta, and five of
//     9,000.00 into Beta (three from Gamma, two from Delta): a structuring
//     pattern (five inbound transfers just under 10,000.00 within a week).
//  6. Cards: a card for Alpha's account is issued the way the cards service
//     does it (processing.Engine.Issue: the card vault through OpenBao, then
//     the card row; there is no issuance API yet), loaded into the card
//     network, then authorised (75.00, a ledger hold) and captured through
//     cardnet -> cards -> ledger.
//  7. AML: payments' outbox publisher sends the payment.settled events of
//     those payments to payments.events.v1; the AML service's consumer
//     stores them and its rules raise a structuring
//     alert on Beta, read back as the staff API would.
//  8. The ledger's balances: Alpha 575.00, Beta 45,250.00, Gamma 13,000.00,
//     Delta 12,000.00.
//  9. D is still open. make smoke then runs end of day for D, which runs
//     the product engine (Beta's contract accrues D's profit) and closes D.
//
// Every run uses new customers, keys and a new business day, so it can be
// repeated. Synthetic data only.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/mtls"
)

// State is what `smoke run` hands to the jobs and to `smoke verify`.
type State struct {
	RunID        string `json:"run_id"`
	BusinessDate string `json:"business_date"` // D, YYYY-MM-DD
	// StatementMonth is the last month that is over in Asia/Dubai: the
	// statements job refuses one that is not.
	StatementMonth   string            `json:"statement_month"`
	StatementAccount string            `json:"statement_account"`
	Accounts         map[string]string `json:"accounts"` // name -> ledger account id
	// Inbound are the payments another bank sent the customers on D;
	// Returned is the one to an unknown IBAN, which payments sent back.
	Inbound           []inboundPayment `json:"inbound"`
	Returned          inboundPayment   `json:"returned"`
	OutboundPaymentID string           `json:"outbound_payment_id"`
	OutboundUETR      string           `json:"outbound_uetr"`
	OutboundMinor     int64            `json:"outbound_minor"`
	PaymentIDs        []string         `json:"payment_ids"` // every payment the run made
	LedgerTxns        []string         `json:"ledger_txns"` // every ledger transaction they made
	// The demo's customers (name -> login subject, name -> customer id), for
	// the refusal demo-finish shows.
	Subjects    map[string]string `json:"subjects,omitempty"`
	CustomerIDs map[string]string `json:"customer_ids,omitempty"`
}

const stateDir = "/state"

func main() {
	cmds := map[string]func(context.Context) error{
		"run":         run,
		"verify":      func(context.Context) error { return verify() },
		"demo":        demo,
		"demo-finish": demoFinish,
	}
	if len(os.Args) != 2 || cmds[os.Args[1]] == nil {
		fmt.Fprintln(os.Stderr, "usage: smoke run|verify|demo|demo-finish (see make smoke, make demo-full)")
		os.Exit(2)
	}
	demoMode = strings.HasPrefix(os.Args[1], "demo")
	if err := cmds[os.Args[1]](context.Background()); err != nil {
		if demoMode {
			fmt.Fprintln(os.Stderr, "\ndemo: FAILED:", err)
		} else {
			fmt.Fprintln(os.Stderr, "\nsmoke: FAILED:", err)
		}
		os.Exit(1)
	}
	if !demoMode {
		fmt.Printf("\nsmoke %s: OK\n", os.Args[1])
	}
}

// dial opens a mutual-TLS connection to addr presenting the certificate of
// service as, verifying the server's certificate names server.
func dial(as, addr, server string) (*grpc.ClientConn, error) {
	cfg, err := mtls.ClientConfig(certs(as), server)
	if err != nil {
		return nil, err
	}
	opts := []grpc.DialOption{grpc.WithTransportCredentials(credentials.NewTLS(cfg))}
	if as == "onboarding" || as == "api" {
		// Kong's customer-plane identities: customers and payments verify the
		// customer's token themselves, so the smoke sends one, as Kong would.
		opts = append(opts, grpc.WithUnaryInterceptor(withCustomerToken))
	}
	return grpc.NewClient(addr, opts...)
}

// withCustomerToken gives a call whose actor is customer:<sub>, and that
// carries no authorization, a fresh token for sub (customerToken, the demo
// identity provider's key): what Kong forwards after checking it.
func withCustomerToken(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
	md, _ := metadata.FromOutgoingContext(ctx)
	if a := md.Get("x-mizan-actor"); len(a) == 1 && len(md.Get("authorization")) == 0 {
		if sub, ok := strings.CutPrefix(a[0], "customer:"); ok {
			tok, err := customerToken(sub)
			if err != nil {
				return err
			}
			ctx = metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+tok)
		}
	}
	return invoker(ctx, method, req, reply, cc, opts...)
}

func certs(as string) mtls.Files {
	return mtls.Files{Cert: "/certs/" + as + ".crt", Key: "/certs/" + as + ".key", CA: "/certs/ca.crt"}
}

func actor(ctx context.Context, kv ...string) context.Context {
	return metadata.AppendToOutgoingContext(ctx, kv...)
}

// demoMode is set for the demo's subcommands: the same steps then print as
// indented detail under the demo's narration (demo.go).
var demoMode bool

// step names the call a step makes: a heading in the smoke, an indented
// "> " line under the narration in the demo.
func step(f string, a ...any) {
	if demoMode {
		fmt.Printf("    > "+f+"\n", a...)
		return
	}
	fmt.Printf("\n== "+f+"\n", a...)
}

// outf prints a step's result: as is in the smoke, indented in the demo.
func outf(f string, a ...any) {
	s := fmt.Sprintf(f, a...)
	if !demoMode {
		fmt.Print(s)
		return
	}
	for _, l := range strings.SplitAfter(s, "\n") {
		if l != "" {
			fmt.Print("      " + l)
		}
	}
}

func aed(minor int64) string {
	sign := ""
	if minor < 0 {
		sign, minor = "-", -minor
	}
	s := fmt.Sprintf("%d", minor/100)
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return fmt.Sprintf("%s%s.%02d", sign, s, minor%100)
}

// poll calls f every interval until it reports done, fails, or timeout
// passes; then it returns f's last reason as the error.
func poll(ctx context.Context, timeout, interval time.Duration, f func() (bool, string, error)) error {
	deadline := time.Now().Add(timeout)
	for {
		done, why, err := f()
		if err != nil {
			return err
		}
		if done {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("after %s: %s", timeout, why)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(interval):
		}
	}
}

// writeState writes the run's business date, statement month and account
// for the jobs that follow: ids and dates, no secret, so 0644 (the smoke
// runs as root in its container; the make targets read the files as the
// host user, which on Linux is another uid).
func writeState(st *State) error {
	b, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(stateDir+"/state.json", append(b, '\n'), 0o644); err != nil { // #nosec G306 -- dates and ids, no secret; read by make as the host user
		return err
	}
	env := fmt.Sprintf("SMOKE_DATE=%s\nSMOKE_MONTH=%s\nSMOKE_ACCOUNT=%s\n", st.BusinessDate, st.StatementMonth, st.StatementAccount)
	return os.WriteFile(stateDir+"/state.env", []byte(env), 0o644) // #nosec G306 -- as state.json
}

func readState() (*State, error) {
	b, err := os.ReadFile(stateDir + "/state.json")
	if err != nil {
		return nil, fmt.Errorf("no state from smoke run: %w", err)
	}
	var st State
	if err := json.Unmarshal(b, &st); err != nil {
		return nil, err
	}
	if st.BusinessDate == "" {
		return nil, errors.New("state.json has no business date")
	}
	return &st, nil
}
