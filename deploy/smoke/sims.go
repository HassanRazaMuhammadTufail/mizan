package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/google/uuid"

	ledgerv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/ledger/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/cards/store"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/cards/store/sqlcgen"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/cards/tokens"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/iso8583"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/db"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/envelope"
)

// The simulators' control APIs: loopback only, in the rail's network
// namespace, which this program shares (make smoke).
const (
	railControl    = "http://127.0.0.1:8081"
	cardnetControl = "http://127.0.0.1:8082"
)

var control = &http.Client{Timeout: 30 * time.Second}

// call sends a JSON request to a control API and decodes the JSON answer.
func call(ctx context.Context, method, url string, in, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, body)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := control.Do(req)
	if err != nil {
		return fmt.Errorf("%s %s: %w", method, url, err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("%s %s: HTTP %d: %s", method, url, resp.StatusCode, strings.TrimSpace(string(b)))
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(b, out)
}

// setRailDate moves the rail's business date to the ledger's day, so the
// rail books the outbound payment on the date the ledger posts it. The rail
// only moves forward.
func setRailDate(ctx context.Context, day string) error {
	step("rail control: business date -> %s", day)
	var cur struct {
		Date string `json:"date"`
	}
	if err := call(ctx, http.MethodGet, railControl+"/businessdate", nil, &cur); err != nil {
		return err
	}
	if cur.Date > day {
		return fmt.Errorf("the rail's business date %s is after the ledger's %s and cannot go back; make down V=1 up", cur.Date, day)
	}
	if err := call(ctx, http.MethodPut, railControl+"/businessdate", map[string]string{"date": day}, &cur); err != nil {
		return err
	}
	fmt.Printf("rail business date %s\n", cur.Date)
	return nil
}

// authView is the part of cardnet's AuthView the smoke reads.
type authView struct {
	ID           string `json:"id"`
	State        string `json:"state"`
	PANMasked    string `json:"pan_masked"`
	Amount       int64  `json:"amount_minor"`
	ResponseCode string `json:"response_code"`
	AuthCode     string `json:"auth_code"`
	StandIn      bool   `json:"stand_in"`
	RRN          string `json:"rrn"`
	Captured     int64  `json:"captured_minor"`
}

// cardJourney issues a card on the customer's account, loads it into the
// card network and runs an authorisation and its capture through
// cardnet -> cards -> ledger, checking the ledger after each.
func cardJourney(ctx context.Context, c clients, cu *customer, runID string) error {
	pan, err := testPAN()
	if err != nil {
		return err
	}
	const expiry = iso8583.Expiry("2912")
	tok, err := issueCard(ctx, pan, expiry, cu)
	if err != nil {
		return err
	}
	step("cardnet control: load the test card (token %s) into the network", tok)
	if err := call(ctx, http.MethodPost, cardnetControl+"/cards",
		map[string]string{"token": string(tok), "pan": pan.Reveal(), "expiry": expiry.Reveal()}, nil); err != nil {
		return err
	}

	const amount = 7_500
	step("cardnet -> cards (0100): authorise %s AED at a merchant", aed(amount))
	var a authView
	if err := call(ctx, http.MethodPost, cardnetControl+"/authorisations", map[string]any{"token": string(tok),
		"merchant_id": "SMOKE" + strings.ToUpper(runID), "merchant_name": "Smoke Cafe", "mcc": "5814", "amount_minor": amount}, &a); err != nil {
		return err
	}
	fmt.Printf("authorisation %s state=%s response=%s auth code=%s stand-in=%t card=%s rrn=%s\n", a.ID, a.State, a.ResponseCode,
		a.AuthCode, a.StandIn, a.PANMasked, a.RRN)
	if a.ResponseCode != "00" || a.StandIn {
		return fmt.Errorf("authorisation: want response 00 from the issuer, got %q (stand-in %t)", a.ResponseCode, a.StandIn)
	}
	if err := cardBalance(ctx, c, cu, 65_000, amount); err != nil {
		return err
	}

	step("cardnet -> cards (0220): capture %s AED", aed(amount))
	if err := call(ctx, http.MethodPost, cardnetControl+"/authorisations/"+a.ID+"/captures",
		map[string]int64{"amount_minor": amount}, &a); err != nil {
		return err
	}
	fmt.Printf("authorisation %s state=%s captured=%s\n", a.ID, a.State, aed(a.Captured))
	if a.Captured != amount {
		return fmt.Errorf("capture: network shows %s captured, want %s", aed(a.Captured), aed(amount))
	}
	return cardBalance(ctx, c, cu, 57_500, 0)
}

// cardBalance waits for the customer's account to show the card hold the
// issuer placed (pending) or settled (posted). Alpha has 650.00 posted before
// the capture and 575.00 after it.
func cardBalance(ctx context.Context, c clients, cu *customer, posted, pending int64) error {
	sys := actor(ctx, "x-mizan-actor", "system:smoke")
	abs := func(v int64) int64 {
		if v < 0 {
			return -v
		}
		return v
	}
	return poll(ctx, 15*time.Second, 300*time.Millisecond, func() (bool, string, error) {
		a, err := c.ledger.GetAccount(sys, &ledgerv1.GetAccountRequest{AccountId: cu.account})
		if err != nil {
			return false, "", fmt.Errorf("GetAccount: %w", err)
		}
		ok := a.GetPostedBalanceMinor() == posted && abs(a.GetPendingBalanceMinor()) == pending
		if ok {
			fmt.Printf("ledger: %s posted=%s pending=%s available=%s\n", cu.name, aed(a.GetPostedBalanceMinor()),
				aed(a.GetPendingBalanceMinor()), aed(a.GetAvailableBalanceMinor()))
		}
		return ok, fmt.Sprintf("%s posted %s pending %s, want posted %s pending %s", cu.name, aed(a.GetPostedBalanceMinor()),
			aed(a.GetPendingBalanceMinor()), aed(posted), aed(pending)), nil
	})
}

// issueCard does what the cards service's processing.Engine.Issue does (card
// issuance has no API yet): tokenise the number in the card vault through
// OpenBao transit with the cards service's own token (policy
// cards-tokenize), then record the card for the customer's account, with
// the cards service's database login.
func issueCard(ctx context.Context, pan iso8583.PAN, expiry iso8583.Expiry, cu *customer) (tokens.Token, error) {
	step("card issuance (cards vault and store, as cards): a card for %s's account", cu.name)
	dsn, err := os.ReadFile("/run/secrets/cards_database_url")
	if err != nil {
		return "", err
	}
	token, err := os.ReadFile("/run/secrets/openbao_cards_token")
	if err != nil {
		return "", err
	}
	pool, err := db.Open(ctx, db.Config{DSN: strings.TrimSpace(string(dsn)), MaxConns: 2})
	if err != nil {
		return "", err
	}
	defer pool.Close()
	transit, err := envelope.NewTransit(envelope.TransitConfig{Addr: "http://openbao:8200", Token: strings.TrimSpace(string(token)),
		PIIKey: tokens.PANKey, IndexKey: tokens.IndexKey, AllowPlaintext: true})
	if err != nil {
		return "", err
	}
	ts, err := tokens.NewPostgres(pool, "cards")
	if err != nil {
		return "", err
	}
	vault, err := tokens.NewTokenizer(transit, transit, ts, tokens.Config{})
	if err != nil {
		return "", err
	}
	r, err := vault.Tokenize(ctx, pan, expiry)
	if err != nil {
		return "", fmt.Errorf("tokenize: %w", err)
	}
	st, err := store.New(pool)
	if err != nil {
		return "", err
	}
	if _, err := st.Q.InsertCard(ctx, sqlcgen.InsertCardParams{Token: string(r.Token), CustomerID: uuid.MustParse(cu.id),
		AccountID: uuid.MustParse(cu.account), Currency: "AED", Expiry: expiry.Reveal()}); err != nil {
		return "", fmt.Errorf("insert card: %w", store.Err(err))
	}
	fmt.Printf("card %s token %s expiry %s, account %s\n", pan, r.Token, expiry, cu.account)
	return r.Token, nil
}

// testPAN is a random Luhn-valid test card number in the default BIN.
func testPAN() (iso8583.PAN, error) {
	n, err := rand.Int(rand.Reader, big.NewInt(1_000_000_000))
	if err != nil {
		return "", err
	}
	body := tokens.DefaultBIN + fmt.Sprintf("%09d", n.Int64())
	sum := 0
	for i := 0; i < len(body); i++ {
		d := int(body[len(body)-1-i] - '0')
		if i%2 == 0 { // doubled: every second digit from the right of the full number
			if d *= 2; d > 9 {
				d -= 9
			}
		}
		sum += d
	}
	return iso8583.PAN(body + fmt.Sprintf("%d", (10-sum%10)%10)), nil
}
