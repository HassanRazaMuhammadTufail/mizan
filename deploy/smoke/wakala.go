package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"os"
	"time"

	"github.com/google/uuid"
	"google.golang.org/grpc/credentials"

	ledgerv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/ledger/v1"
	paymentsv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/payments/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/money"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/mtls"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/product"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/product/ledgerclient"
)

// The smoke's Wakala savings contract: the product engine sets it up on D0,
// the day before D; the customer deposits into it on D0; end of day accrues the expected
// profit on D, on D's opening balance (the funding), and then closes D.
const (
	wakalaDepositMinor = 1_000_000 // 10,000.00 AED
	wakalaExpectedRate = "0.0325"  // a year, published before the month
	bookFile           = stateDir + "/book.json"
	wakalaFile         = stateDir + "/wakala.json"
)

// wakalaState is what smoke run hands to smoke verify about the contract.
type wakalaState struct {
	ContractID   string `json:"contract_id"`
	CustomerID   string `json:"customer_id"`
	SetUpDate    string `json:"set_up_date"`  // D0
	AccrualDate  string `json:"accrual_date"` // D
	Savings      string `json:"savings_account_id"`
	Payable      string `json:"profit_payable_account_id"`
	PayableCode  string `json:"profit_payable_code"`
	FundingTxn   string `json:"funding_txn"`
	FundingMinor int64  `json:"funding_minor"`
}

// writeBook writes the book eod reads (compose mounts bin/smoke/book.json
// when make smoke sets PRODUCT_BOOK): the contract and the expected rate of
// each month from D0's to D's, each published five days before its month.
func writeBook(c product.Contract, d0, d time.Time) error {
	type book struct {
		Contracts    []product.Contract    `json:"contracts"`
		WakalaMonths []product.WakalaMonth `json:"wakala_months"`
	}
	b := book{Contracts: []product.Contract{c}}
	for m := monthOf(d0); !m.After(monthOf(d)); m = m.AddDate(0, 1, 0) {
		b.WakalaMonths = append(b.WakalaMonths, product.WakalaMonth{Month: m.Format("2006-01"),
			ExpectedRate: wakalaExpectedRate, PublishedOn: m.AddDate(0, 0, -5).Format(time.DateOnly)})
	}
	raw, err := json.MarshalIndent(b, "", "  ")
	if err != nil {
		return err
	}
	// Synthetic, and read by the eod container's non-root user.
	return os.WriteFile(bookFile, append(raw, '\n'), 0o644) // #nosec G306 -- no secret in the book
}

func monthOf(d time.Time) time.Time { return time.Date(d.Year(), d.Month(), 1, 0, 0, 0, 0, time.UTC) }

// setUpWakala does D0: the book with one Wakala savings contract for cu, the
// engine's set-up for D0 (it opens the contract's accounts), the deposit (a
// payment from another bank to cu, then cu's transfer into the savings),
// and the close of D0. It returns D, the day the ledger opens next.
func setUpWakala(ctx context.Context, c clients, runID string, cu *customer, d0 string) (*wakalaState, string, error) {
	day0, err := time.Parse(time.DateOnly, d0)
	if err != nil {
		return nil, "", err
	}
	contract := product.Contract{ID: uuid.New(), Product: product.WakalaCode, CustomerID: uuid.MustParse(cu.id), Currency: "AED"}
	if err := writeBook(contract, day0, day0.AddDate(0, 0, 1)); err != nil {
		return nil, "", err
	}
	step("product engine (as product) for %s: set up a Wakala savings contract for %s, expected rate %s", d0, cu.name, wakalaExpectedRate)
	standInNote("the smoke runs the product engine's code itself for D0, with the product job's certificate and the book it " +
		"wrote (bin/smoke/book.json); end of day runs it for D")
	rep, err := runEngine(ctx, day0)
	if err != nil {
		return nil, "", err
	}
	outf("contract %s: %d contracts, %d posted, %d replayed\n", contract.ID, rep.Contracts, rep.Posted, rep.Replayed)
	savingsCode, payableCode := product.WakalaAccountCodes(contract)
	ids, err := accountsByCode(ctx, c, savingsCode, payableCode)
	if err != nil {
		return nil, "", err
	}
	w := &wakalaState{ContractID: contract.ID.String(), CustomerID: cu.id, SetUpDate: d0,
		Savings: ids[savingsCode], Payable: ids[payableCode], PayableCode: payableCode, FundingMinor: wakalaDepositMinor}
	outf("savings %s, profit payable %s\n", w.Savings, w.Payable)

	// The savings account has no IBAN, so the money arrives in Beta's current
	// account and Beta moves it: two real payments, both on D0.
	if err := setRailDate(ctx, d0); err != nil {
		return nil, "", err
	}
	if _, err := receive(ctx, c, cu, wakalaDepositMinor, d0); err != nil {
		return nil, "", err
	}
	step("payments.CreateInternalTransfer (as api, customer:%s): %s AED %s -> their Wakala savings", cu.sub, aed(wakalaDepositMinor), cu.name)
	as := asCustomer(ctx, cu)
	r, err := c.payments.CreateInternalTransfer(as, &paymentsv1.CreateInternalTransferRequest{
		IdempotencyKey: "smoke-" + runID + "-wakala", CustomerId: cu.id, DebtorAccountId: cu.account,
		Creditor:    &paymentsv1.CreateInternalTransferRequest_CreditorAccountId{CreditorAccountId: w.Savings},
		AmountMinor: wakalaDepositMinor, Currency: "AED", Reference: "Wakala deposit"})
	if err != nil {
		return nil, "", fmt.Errorf("deposit into the Wakala savings: %w", err)
	}
	p, err := settled(as, c, r.GetPayment())
	if err != nil {
		return nil, "", err
	}
	w.FundingTxn = p.GetLedgerTransactionId()
	es, err := c.ledger.ListEntries(actor(ctx, "x-mizan-actor", "system:smoke"), &ledgerv1.ListEntriesRequest{AccountId: w.Savings})
	if err != nil {
		return nil, "", fmt.Errorf("ListEntries: %w", err)
	}
	if len(es.GetItems()) != 1 || es.GetItems()[0].GetTransactionId() != w.FundingTxn {
		return nil, "", fmt.Errorf("the Wakala savings have %d entries, want the deposit alone", len(es.GetItems()))
	}
	got := fmtDate(es.GetItems()[0].GetEffectiveDate())
	outf("payment %s state=%s ledger txn=%s effective date %s\n", p.GetId(), p.GetState(), w.FundingTxn, got)
	if got != d0 {
		return nil, "", fmt.Errorf("the Wakala deposit is dated %s, not %s", got, d0)
	}

	if err := closeDay(ctx, c, d0, "D0, so the deposit is in D's opening balance; the smoke runs end of day for D only"); err != nil {
		return nil, "", err
	}
	d, err := openDay(ctx, c)
	if err != nil {
		return nil, "", err
	}
	if want := day0.AddDate(0, 0, 1).Format(time.DateOnly); d != want {
		return nil, "", fmt.Errorf("after closing %s the ledger's open day is %s, want %s", d0, d, want)
	}
	w.AccrualDate = d
	return w, d, nil
}

// standInNote is a stand-in line in the smoke and the demo alike.
func standInNote(s string) { outf("stand-in: %s\n", s) }

// runEngine runs the product engine for date over the book file, as
// cmd/product does: product.LoadBook, Wakala and Murabaha, the ledger as
// "product".
func runEngine(ctx context.Context, date time.Time) (product.Report, error) {
	raw, err := os.ReadFile(bookFile)
	if err != nil {
		return product.Report{}, err
	}
	book, err := product.LoadBook(bytes.NewReader(raw))
	if err != nil {
		return product.Report{}, err
	}
	tc, err := mtls.ClientConfig(certs("product"), "ledger")
	if err != nil {
		return product.Report{}, err
	}
	client, conn, err := ledgerclient.Dial("ledger:9090", credentials.NewTLS(tc))
	if err != nil {
		return product.Report{}, err
	}
	defer func() { _ = conn.Close() }()
	eng, err := product.NewEngine(product.Config{Ledger: client, Book: book, Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Products: []product.Product{product.WakalaSavingsV1(book), product.MurabahaV1()}})
	if err != nil {
		return product.Report{}, err
	}
	rep, err := eng.RunDay(ctx, date)
	if err != nil {
		return rep, fmt.Errorf("product engine for %s: %w", date.Format(time.DateOnly), err)
	}
	return rep, nil
}

// accountsByCode finds accounts by code with ListAccounts, as eod (which may
// list accounts and nothing more).
func accountsByCode(ctx context.Context, c clients, codes ...string) (map[string]string, error) {
	out := map[string]string{}
	sys := actor(ctx, "x-mizan-actor", "system:smoke")
	token := ""
	for range 1000 {
		r, err := c.ledgerEOD.ListAccounts(sys, &ledgerv1.ListAccountsRequest{
			AccountClass: ledgerv1.AccountClass_ACCOUNT_CLASS_CUSTOMER, PageSize: 500, PageToken: token})
		if err != nil {
			return nil, fmt.Errorf("ListAccounts: %w", err)
		}
		for _, a := range r.GetAccounts() {
			for _, code := range codes {
				if a.GetCode() == code {
					out[code] = a.GetId()
				}
			}
		}
		if len(out) == len(codes) {
			return out, nil
		}
		if token = r.GetNextPageToken(); token == "" {
			break
		}
	}
	return nil, fmt.Errorf("the ledger has no accounts %v (found %v)", codes, out)
}

func writeWakala(w *wakalaState) error {
	b, err := json.MarshalIndent(w, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(wakalaFile, append(b, '\n'), 0o600)
}

// expectedAccrual is D's accrual, computed here rather than by the engine:
// D is the first day of the month with a balance (the deposit, dated D0, is
// D's opening balance), so there is no carried remainder and the posting is
// deposit x rate / 365 (Actual/365 Fixed) rounded half-even to the fils.
// 1,000,000 x 0.0325 / 365 = 89.04 fils: 0.89 AED.
func expectedAccrual() (int64, error) {
	r, ok := new(big.Rat).SetString(wakalaExpectedRate)
	if !ok {
		return 0, errors.New("bad rate")
	}
	exact := new(big.Rat).Mul(big.NewRat(wakalaDepositMinor, 365), r)
	return money.Round(exact, money.HalfEven)
}

// verifyWakala reads the contract's profit payable as a reader would: its
// entries through ListEntries, as statements (the read-only statement job's
// certificate). End of day must have posted one profit_accrual for D,
// crediting the payable with the expected amount.
func verifyWakala(st *State) error {
	b, err := os.ReadFile(wakalaFile)
	if err != nil {
		return fmt.Errorf("no Wakala state from smoke run: %w", err)
	}
	var w wakalaState
	if err := json.Unmarshal(b, &w); err != nil {
		return err
	}
	step("ledger.ListEntries (as statements): the Wakala contract's profit payable, %s", w.PayableCode)
	if w.AccrualDate != st.BusinessDate {
		return fmt.Errorf("the contract accrues on %s, the run's day is %s", w.AccrualDate, st.BusinessDate)
	}
	cc, err := dial("statements", "ledger:9090", "ledger")
	if err != nil {
		return err
	}
	defer func() { _ = cc.Close() }()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	r, err := ledgerv1.NewLedgerServiceClient(cc).ListEntries(actor(ctx, "x-mizan-actor", "system:smoke"),
		&ledgerv1.ListEntriesRequest{AccountId: w.Payable, PageSize: 500})
	if err != nil {
		return fmt.Errorf("ListEntries: %w", err)
	}
	var accruals []*ledgerv1.ListEntriesResponse_Item
	for _, it := range r.GetItems() {
		outf("%s %-15s %-6s %8s txn %s\n", fmtDate(it.GetEffectiveDate()), it.GetCode(),
			trimSide(it.GetEntry().GetSide()), aed(it.GetEntry().GetAmountMinor()), it.GetTransactionId())
		if it.GetCode() == "profit_accrual" && fmtDate(it.GetEffectiveDate()) == w.AccrualDate {
			accruals = append(accruals, it)
		}
	}
	want, err := expectedAccrual()
	if err != nil {
		return err
	}
	if len(accruals) != 1 {
		return fmt.Errorf("want one profit_accrual on the payable dated %s, found %d", w.AccrualDate, len(accruals))
	}
	e := accruals[0].GetEntry()
	if e.GetSide() != ledgerv1.EntrySide_ENTRY_SIDE_CREDIT || e.GetAmountMinor() != want || e.GetCurrency() != "AED" {
		return fmt.Errorf("the profit_accrual for %s is %s %s %s, want CREDIT %s AED", w.AccrualDate,
			trimSide(e.GetSide()), aed(e.GetAmountMinor()), e.GetCurrency(), aed(want))
	}
	outf("profit accrued on %s: %s AED on a %s AED deposit at %s a year (Actual/365, half-even): as expected\n",
		w.AccrualDate, aed(e.GetAmountMinor()), aed(w.FundingMinor), wakalaExpectedRate)
	return nil
}

func trimSide(s ledgerv1.EntrySide) string {
	switch s {
	case ledgerv1.EntrySide_ENTRY_SIDE_CREDIT:
		return "credit"
	case ledgerv1.EntrySide_ENTRY_SIDE_DEBIT:
		return "debit"
	}
	return s.String()
}
