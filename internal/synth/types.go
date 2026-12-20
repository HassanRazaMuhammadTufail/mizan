// Package synth generates a deterministic, fully synthetic bank population
// with ground-truth labels for AML work (Phase 5): customers, accounts,
// payees and transactions over N days, with planted laundering typologies and
// hard negatives (legitimate bursts that look suspicious).
//
// Everything is invented (ADR-007: synthetic data only). Names are built from
// syllable tables, not drawn from any list of real people, and candidates that
// equal a small denylist of very common real full names are rejected. IBANs
// use the fictional bank code 999 for Mizan accounts and 990-998 for other
// fictional banks, so none can be a real account.
//
// Output is JSON Lines, one object per line, field order fixed; same seed and
// parameters give byte-identical files. Money is AED in minor units (fils,
// 100 per dirham). Timestamps are RFC 3339 in UTC; the simulated customers
// live in UTC+4 (Asia/Dubai), so diurnal peaks look shifted by 4 hours in UTC.
// The shapes are deliberately plain; Phase 4/5 map them to protobuf events.
package synth

import "time"

// GeneratorVersion changes whenever output for a given seed and parameters
// changes.
const GeneratorVersion = "1"

// Typology names. Hard negatives are prefixed hn_.
const (
	Structuring   = "structuring"
	Funnel        = "funnel_rapid_in_out"
	Velocity      = "velocity_spike"
	Ring          = "round_amount_ring"
	Dormant       = "dormant_reactivation"
	HNBusiness    = "hn_business_sales"
	HNEid         = "hn_eid_spend"
	HNNewLandlord = "hn_payday_new_landlord"
)

// Typologies lists every planted typology in a fixed order.
var Typologies = []string{Structuring, Funnel, Velocity, Ring, Dormant, HNBusiness, HNEid, HNNewLandlord}

// Customer is one row of customers.jsonl. Ground truth is NOT here; see Label.
type Customer struct {
	ID                 string `json:"id"`
	GivenName          string `json:"given_name"`
	FamilyName         string `json:"family_name"`
	FullName           string `json:"full_name"`
	Nationality        string `json:"nationality"` // ISO 3166-1 alpha-2
	BirthYear          int    `json:"birth_year"`
	Tier               string `json:"tier"` // basic, standard, premium
	Occupation         string `json:"occupation"`
	DeclaredIncomeBand string `json:"declared_monthly_income_band_aed"`
	DeclaredIncomeMin  int64  `json:"declared_income_band_min_minor"`
	DeclaredIncomeMax  int64  `json:"declared_income_band_max_minor"` // 0 means open-ended
	Status             string `json:"status"`
	CreatedAt          string `json:"created_at"`
}

// Account is one row of accounts.jsonl (one current account per customer).
type Account struct {
	ID                  string `json:"id"`
	CustomerID          string `json:"customer_id"`
	IBAN                string `json:"iban"`
	Currency            string `json:"currency"`
	OpenedAt            string `json:"opened_at"`
	OpeningBalanceMinor int64  `json:"opening_balance_minor"`
}

// Payee is one row of payees.jsonl: a saved beneficiary of a customer.
type Payee struct {
	ID           string `json:"id"`
	CustomerID   string `json:"customer_id"`
	Name         string `json:"name"`
	IBAN         string `json:"iban"`
	Kind         string `json:"kind"`         // person or business
	Relationship string `json:"relationship"` // landlord, utility, family, friend, other
	CreatedAt    string `json:"created_at"`
}

// Transaction is one row of transactions.jsonl, in time order. Balance never
// goes negative: Islamic retail has no overdraft, so outflows that would
// overdraw are never generated.
type Transaction struct {
	ID                string `json:"id"`
	Timestamp         string `json:"ts"`
	AccountID         string `json:"account_id"`
	CustomerID        string `json:"customer_id"`
	Direction         string `json:"direction"` // in or out
	Kind              string `json:"kind"`      // salary, rent, utility, card, transfer_out, transfer_in
	Channel           string `json:"channel"`   // wps, card, transfer
	AmountMinor       int64  `json:"amount_minor"`
	Currency          string `json:"currency"`
	BalanceAfterMinor int64  `json:"balance_after_minor"`
	CounterpartyIBAN  string `json:"counterparty_iban,omitempty"`
	CounterpartyName  string `json:"counterparty_name,omitempty"`
	PayeeID           string `json:"payee_id,omitempty"`
	MerchantCategory  string `json:"merchant_category,omitempty"`
}

// Label is one row of labels.jsonl: ground truth for a customer or a
// transaction. Entities without a label are normal. Suspicious is false for
// hard negatives, which are labelled so precision can be measured honestly.
type Label struct {
	ID          string `json:"id"`
	Entity      string `json:"entity"` // customer or transaction
	EntityID    string `json:"entity_id"`
	CustomerID  string `json:"customer_id"`
	Typology    string `json:"typology"`
	Suspicious  bool   `json:"suspicious"`
	InstanceID  string `json:"instance_id"` // one planted episode; transactions and customers of it share it
	Role        string `json:"role"`
	WindowStart string `json:"window_start"`
	WindowEnd   string `json:"window_end"`
}

// Dataset is the generated population.
type Dataset struct {
	Config       Config
	Customers    []Customer
	Accounts     []Account
	Payees       []Payee
	Transactions []Transaction
	Labels       []Label
	// DroppedForBalance counts candidate outflows never emitted because they
	// would have overdrawn the account.
	DroppedForBalance int
}

// Prevalence is the fraction of customers involved in each planted typology.
// Each non-zero rate yields at least one instance. Ring rates count customers,
// not rings.
type Prevalence struct {
	Structuring, Funnel, Velocity, Ring, Dormant float64
	HNBusiness, HNEid, HNNewLandlord             float64
}

// Config holds the generator parameters.
type Config struct {
	Seed      uint64
	Customers int
	Days      int
	// Start is the first simulated local date (UTC+4). Zero means 2026-01-01.
	Start time.Time
	// ThresholdMinor is the illustrative reporting threshold structuring
	// stays just below. Zero means AED 10,000.
	ThresholdMinor int64
	Prevalence     Prevalence
}

// Limits.
const (
	MinCustomers    = 50
	MaxCustomers    = 20000
	MinDays         = 14
	MaxDays         = 365
	MaxCustomerDays = 1000000
)

// DefaultPrevalence is used when every rate in a Config is zero.
func DefaultPrevalence() Prevalence {
	return Prevalence{
		Structuring: 0.010, Funnel: 0.010, Velocity: 0.010, Ring: 0.010, Dormant: 0.005,
		HNBusiness: 0.020, HNEid: 0.030, HNNewLandlord: 0.030,
	}
}
