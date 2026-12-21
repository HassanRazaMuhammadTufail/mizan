# Service contracts

One package per service and major version, for example
`proto/mizan/ledger/v1/ledger.proto`. Services talk to each other only through
these contracts (gRPC, mutual TLS); none reads another's database.

| Contract | Design |
|---|---|
| `mizan/ledger/v1/ledger.proto` | `docs/design/ledger-api.md` |
| `mizan/customers/v1/customers.proto` | `docs/design/customers.md` |
| `mizan/payments/v1/payments.proto` | `docs/design/payments.md` |
| `mizan/events/v1/envelope.proto` | `docs/adr/003-outbox-over-2pc.md`, `internal/platform/outbox` (package doc) |

Dates use `google.type.Date` and times `google.protobuf.Timestamp`. Google's
types come from the `buf.build/googleapis/googleapis` dependency pinned in
`buf.lock`.

## Generated code

The Go code is committed under `gen/`; never edit it by hand. After changing a
`.proto` file, regenerate and commit the result:

```
go run github.com/bufbuild/buf/cmd/buf@v1.76.0 generate
```

The plugins (`protoc-gen-go`, `protoc-gen-go-grpc`) run through `go run` at the
versions pinned in `buf.gen.yaml`, so nothing needs installing. To update the
`buf.lock` pin: `go run github.com/bufbuild/buf/cmd/buf@v1.76.0 dep update`.

CI runs `make proto-lint` (`buf lint`) and `make proto-breaking`, which refuses
changes that would break existing clients. Stable field numbers matter: never
reuse or renumber one; add new fields and reserve removed ones.

## Errors

Every rule the ledger database enforces comes back as a gRPC status with a
`google.rpc.ErrorInfo` (domain `ledger.mizan`, reason = an `ErrorReason` name
without its prefix). The mapping lives in `internal/ledger/ledgererr`.
