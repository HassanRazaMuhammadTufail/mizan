// Package contractevents says which product postings are contract events
// (docs/design/events.md): a Wakala accrual, true-up or payout, or a
// Murabaha profit release. The product engine keeps no database, so the
// ledger writes these events to its own outbox in the posting's
// transaction; it asks this package what a posting means. The meaning comes
// from the posting's code and idempotency key, whose format the product
// engine owns (product.key: "<product>:<contract>:<part>:<detail>"); a test
// in package product keeps the two in step.
//
// It imports nothing from the ledger or the product engine, so both can use
// it.
package contractevents

import (
	"strings"

	"github.com/google/uuid"

	eventsv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/events/v1"
)

// Event types and the aggregate they belong to.
const (
	AggregateType     = "contract"
	TypeAccrualPosted = "contract.accrual_posted"
	TypeDistributed   = "contract.profit_distributed"
)

// Service is the service whose postings can be contract events.
const Service = "product"

// Product codes and ledger transaction codes, as the product engine uses
// them.
const (
	WakalaCode   = "wakala_savings"
	MurabahaCode = "murabaha"

	CodeProfitAccrual = "profit_accrual"
	CodeProfitRelease = "murabaha_profit_release"
)

// Posting is what the ledger knows about a transaction it is recording.
type Posting struct {
	Service        string // initiated_service
	Code           string // transaction code
	IdempotencyKey string
	ExternalRef    string
}

// Kind is what a posting means to its contract.
type Kind int

// Kinds.
const (
	None Kind = iota
	Accrual
	Distribution
)

// Meaning is a posting classified.
type Meaning struct {
	Kind        Kind
	ContractID  uuid.UUID
	ProductCode string
	Accrual     eventsv1.AccrualKind // for Accrual
	Period      string
}

// Classify says whether p is a contract event and which. Anything not
// posted by the product engine, or not in its key format, or whose key and
// external reference name different contracts, is None.
func Classify(p Posting) Meaning {
	if p.Service != Service {
		return Meaning{}
	}
	parts := strings.SplitN(p.IdempotencyKey, ":", 4)
	if len(parts) != 4 || parts[3] == "" {
		return Meaning{}
	}
	contract, err := uuid.Parse(parts[1])
	if err != nil || contract.String() != parts[1] || p.ExternalRef != parts[1] {
		return Meaning{}
	}
	m := Meaning{ContractID: contract, ProductCode: parts[0], Period: parts[3]}
	switch {
	case parts[0] == WakalaCode && p.Code == CodeProfitAccrual && parts[2] == "accrual":
		m.Kind, m.Accrual = Accrual, eventsv1.AccrualKind_ACCRUAL_KIND_DAILY
	case parts[0] == WakalaCode && p.Code == CodeProfitAccrual && parts[2] == "true_up":
		m.Kind, m.Accrual = Accrual, eventsv1.AccrualKind_ACCRUAL_KIND_TRUE_UP
	case parts[0] == WakalaCode && p.Code == CodeProfitAccrual && parts[2] == "payout":
		m.Kind = Distribution
	case parts[0] == MurabahaCode && p.Code == CodeProfitRelease && parts[2] == "release":
		m.Kind, m.Accrual = Accrual, eventsv1.AccrualKind_ACCRUAL_KIND_PROFIT_RELEASE
	default:
		return Meaning{}
	}
	return m
}
