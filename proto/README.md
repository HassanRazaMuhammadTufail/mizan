# Service contracts

One package per service and major version, for example
`proto/mizan/ledger/v1/ledger.proto`. Services talk to each other only through
these contracts (gRPC, mutual TLS); none reads another's database.

No contracts yet: the ledger's comes in phase 1. CI runs `buf lint` and a
breaking-change check against `main` once the first file exists.
