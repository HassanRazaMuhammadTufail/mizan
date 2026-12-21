# mTLS across ledger, customers and payments

Proved by `internal/mtlsmatrix` (P3.10, issue #34). Design basis: ADR-007.

## Rules the servers enforce

- Transport: TLS 1.3 only (`mtls.ServerConfig`/`ClientConfig` set `MinVersion`),
  server requires and verifies a client certificate against the CA, client
  verifies the server certificate chain and name.
- Identity: the verified leaf's Common Name, which must look like a service
  name. A certificate with a URI SAN, or a CN that is not a service name, is
  refused with UNAUTHENTICATED (IDENTITY_MISSING), health included.
- Authorisation: deny by default, per RPC, per caller CN (`LedgerPolicy`,
  `CustomersPolicy`, `PaymentsPolicy`). Health is open to any verified
  certificate. A denied call is PERMISSION_DENIED (RPC_NOT_ALLOWED) before the
  handler or the database is reached.

## What the test proves

| Check | Result |
| --- | --- |
| No client certificate, certificate from another CA, expired client certificate, TLS 1.2 only, plaintext | connection refused (UNAVAILABLE) on all three servers |
| Wrong server name; expired server certificate | client refuses |
| URI SAN certificate; CN not a service name | UNAUTHENTICATED |
| Every caller CN `scripts/certs.sh` issues, plus `intruder`, x every RPC (own service and health) | allowed iff the policy row says so; allowed calls reach the handler (UNIMPLEMENTED stub, health OK), others get PERMISSION_DENIED RPC_NOT_ALLOWED |
| Denied `OpenAccount` against the real ledger and database | no `ledger.accounts` row written; the same request from `prove` writes one |
| Every RPC in each service descriptor has a policy row, and no row names a missing RPC | `TestPolicyCoversEveryRPC` |
| Every service named in a policy has a certificate in `scripts/certs.sh` | `TestPolicyCallersHaveCertificates` |

The matrix is generated from the descriptors and policy tables, so adding an
RPC without a row, or a policy caller without a certificate, fails the test.
The customers and payments servers run with stub handlers (the matrix is about
the transport and authz layers); only the ledger write check uses a database.

Run: `go test -race ./internal/mtlsmatrix/... ./internal/platform/mtls/...`
