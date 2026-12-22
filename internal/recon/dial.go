package recon

import (
	"net/http"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"

	ledgerv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/ledger/v1"
	paymentsv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/payments/v1"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/mtls"
	"github.com/HassanRazaMuhammadTufail/mizan/internal/platform/otel"
)

// Endpoints are the services a reconciliation reads, all over mutual TLS.
type Endpoints struct {
	LedgerAddr, LedgerServer     string // host:port and certificate name
	PaymentsAddr, PaymentsServer string
	TLS                          mtls.Files // the "recon" certificate, for the ledger and payments
	RailServer                   string
	RailTLS                      mtls.Files // the read-only "recon" one, or the participant's
}

// Conns are the clients Dial makes.
type Conns struct {
	Ledger   ledgerv1.LedgerServiceClient
	Payments paymentsv1.PaymentServiceClient
	Rail     *http.Client

	conns []*grpc.ClientConn
}

// Dial makes the ledger, payments and rail clients of a reconciliation
// (cmd/recon, and cmd/eod's reconcile step). Nothing connects until the first
// call. With tracing enabled each call has a client span and carries the trace
// context; a nil or disabled provider changes nothing.
func Dial(e Endpoints, tracing *otel.Provider) (*Conns, error) {
	c := &Conns{}
	dial := func(addr, server string) (*grpc.ClientConn, error) {
		tc, err := mtls.ClientConfig(e.TLS, server)
		if err != nil {
			return nil, err
		}
		conn, err := grpc.NewClient(addr, append([]grpc.DialOption{grpc.WithTransportCredentials(credentials.NewTLS(tc))}, tracing.DialOptions()...)...)
		if err == nil {
			c.conns = append(c.conns, conn)
		}
		return conn, err
	}
	ledger, err := dial(e.LedgerAddr, e.LedgerServer)
	if err != nil {
		return nil, err
	}
	payments, err := dial(e.PaymentsAddr, e.PaymentsServer)
	if err != nil {
		c.Close()
		return nil, err
	}
	rtc, err := mtls.ClientConfig(e.RailTLS, e.RailServer)
	if err != nil {
		c.Close()
		return nil, err
	}
	c.Ledger, c.Payments = ledgerv1.NewLedgerServiceClient(ledger), paymentsv1.NewPaymentServiceClient(payments)
	c.Rail = &http.Client{Timeout: 30 * time.Second, Transport: tracing.HTTPTransport(&http.Transport{TLSClientConfig: rtc})}
	return c, nil
}

// Close closes the connections.
func (c *Conns) Close() {
	for _, conn := range c.conns {
		_ = conn.Close()
	}
	if c.Rail != nil {
		c.Rail.CloseIdleConnections()
	}
}
