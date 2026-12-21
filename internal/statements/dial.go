package statements

import (
	"fmt"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"

	ledgerv1 "github.com/HassanRazaMuhammadTufail/mizan/gen/mizan/ledger/v1"
)

// Dial connects to the ledger at addr. opts (tracing: otel Provider.DialOptions) are
// added after the transport credentials. The service name the ledger sees is
// the one in creds' client certificate; nothing here claims one. A nil creds
// is plaintext, for tests only (cmd/statements refuses it unless
// GRPC_INSECURE_FOR_TESTS=true). The connection is lazy.
func Dial(addr string, creds credentials.TransportCredentials, opts ...grpc.DialOption) (ledgerv1.LedgerServiceClient, *grpc.ClientConn, error) {
	if creds == nil {
		creds = insecure.NewCredentials()
	}
	conn, err := grpc.NewClient(addr, append([]grpc.DialOption{grpc.WithTransportCredentials(creds)}, opts...)...)
	if err != nil {
		return nil, nil, fmt.Errorf("statements: dial: %w", err)
	}
	return ledgerv1.NewLedgerServiceClient(conn), conn, nil
}
