// Package e2e holds the AML service's end-to-end tests: synthetic payments
// published to Kafka, consumed through the inbox, evaluated by the rules
// engine into alerts in Postgres, and reviewed through the gRPC API. It
// has no code of its own.
package e2e
