// Package ledgerclient is the product engine's client of the ledger's gRPC
// API. It speaks as service "product" (the certificate's name under mutual
// TLS; the x-mizan-service header only has to agree with it) and as actor
// system:product-engine. The ledger lets "product" open accounts, post,
// and read accounts and entries; nothing else (ledger service LedgerPolicy).
package ledgerclient

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"

	ledgerv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/ledger/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/ledger/ledgererr"
)

// Caller identity sent with every call.
const (
	ServiceName = "product"
	Actor       = "system:product-engine"
)

// ErrAccountMismatch means the ledger returned an account that is not the
// one asked for. Retrying cannot fix it.
var ErrAccountMismatch = errors.New("ledgerclient: ledger account does not match the request")

// maxPages bounds ListAllEntries (500 entries a page).
const maxPages = 10000

// Client wraps the ledger's generated client with the product identity.
type Client struct {
	ledger ledgerv1.LedgerServiceClient
}

// New wraps a ledger client.
func New(c ledgerv1.LedgerServiceClient) *Client { return &Client{ledger: c} }

// Dial connects to the ledger at addr. opts (tracing: otel Provider.DialOptions) are
// added after the transport credentials. A nil creds is plaintext, for tests
// only (cmd/product refuses it unless GRPC_INSECURE_FOR_TESTS=true). The
// connection is lazy: nothing is sent until the first call.
func Dial(addr string, creds credentials.TransportCredentials, opts ...grpc.DialOption) (*Client, *grpc.ClientConn, error) {
	if creds == nil {
		creds = insecure.NewCredentials()
	}
	conn, err := grpc.NewClient(addr, append([]grpc.DialOption{grpc.WithTransportCredentials(creds)}, opts...)...)
	if err != nil {
		return nil, nil, fmt.Errorf("ledgerclient: dial: %w", err)
	}
	return New(ledgerv1.NewLedgerServiceClient(conn)), conn, nil
}

func outgoing(ctx context.Context) context.Context {
	return metadata.AppendToOutgoingContext(ctx, "x-mizan-service", ServiceName, "x-mizan-actor", Actor)
}

// OpenAccount opens (or finds, by code) an account and returns its id. The
// ledger returns the existing account when the code and attributes match,
// so this is also how the engine looks an account up by its code.
func (c *Client) OpenAccount(ctx context.Context, req *ledgerv1.OpenAccountRequest) (uuid.UUID, error) {
	acc, err := c.ledger.OpenAccount(outgoing(ctx), req)
	if err != nil {
		return uuid.Nil, fmt.Errorf("open %s: %w", req.GetCode(), err)
	}
	id, perr := uuid.Parse(acc.GetId())
	if perr != nil || acc.GetCode() != req.GetCode() || acc.GetCurrency() != req.GetCurrency() {
		return uuid.Nil, ErrAccountMismatch
	}
	return id, nil
}

// Account returns an account with its balances.
func (c *Client) Account(ctx context.Context, id uuid.UUID) (*ledgerv1.Account, error) {
	return c.ledger.GetAccount(outgoing(ctx), &ledgerv1.GetAccountRequest{AccountId: id.String()})
}

// Post posts a transaction. A retry with the same request returns the
// original with Replayed set.
func (c *Client) Post(ctx context.Context, req *ledgerv1.PostRequest) (*ledgerv1.Transaction, error) {
	return c.ledger.Post(outgoing(ctx), req)
}

// Entry is one posted entry of an account, with its business date.
type Entry struct {
	Side          ledgerv1.EntrySide
	Amount        int64
	EffectiveDate time.Time // UTC midnight
}

// ListAllEntries returns the account's settled entries (kinds POSTED and
// POST_PENDING; holds are left out), oldest first.
func (c *Client) ListAllEntries(ctx context.Context, id uuid.UUID) ([]Entry, error) {
	var out []Entry
	token := ""
	for range maxPages {
		resp, err := c.ledger.ListEntries(outgoing(ctx), &ledgerv1.ListEntriesRequest{
			AccountId: id.String(), PageSize: 500, PageToken: token,
		})
		if err != nil {
			return nil, err
		}
		for _, it := range resp.GetItems() {
			k := it.GetKind()
			if k != ledgerv1.TransactionKind_TRANSACTION_KIND_POSTED &&
				k != ledgerv1.TransactionKind_TRANSACTION_KIND_POST_PENDING {
				continue
			}
			out = append(out, Entry{
				Side:          it.GetEntry().GetSide(),
				Amount:        it.GetEntry().GetAmountMinor(),
				EffectiveDate: FromPB(it.GetEffectiveDate().GetYear(), it.GetEffectiveDate().GetMonth(), it.GetEffectiveDate().GetDay()),
			})
		}
		token = resp.GetNextPageToken()
		if token == "" {
			// Newest first from the ledger; reverse to oldest first.
			for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
				out[i], out[j] = out[j], out[i]
			}
			return out, nil
		}
	}
	return nil, fmt.Errorf("ledgerclient: account %s has more than %d pages of entries", id, maxPages)
}

// FromPB turns google.type.Date fields into a UTC-midnight time.
func FromPB(y, m, d int32) time.Time {
	return time.Date(int(y), time.Month(m), int(d), 0, 0, 0, 0, time.UTC)
}

// EffectiveDate is the business date a transaction posted into.
func EffectiveDate(t *ledgerv1.Transaction) time.Time {
	d := t.GetEffectiveDate()
	return FromPB(d.GetYear(), d.GetMonth(), d.GetDay())
}

// IsReason reports whether err carries the ledger ErrorReason r.
func IsReason(err error, r ledgerv1.ErrorReason) bool {
	return err != nil && ledgererr.Reason(err) == ledgererr.ReasonName(r)
}
