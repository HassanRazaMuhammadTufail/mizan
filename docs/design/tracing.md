# Tracing: OpenTelemetry across gRPC, HTTP and Kafka

**Status:** accepted · task P4.5 (#40). The platform (#149), the wiring of
the thirteen service and job binaries in the table under "Wiring each
service", and the `obs` compose overlay with a trace viewer are built. The
command-line tools (`prove`, `synth`, `amleval`, `triageeval`) are not traced.
What is left out is in "Not done here"; the wiring is shown by tests, which use
an in-memory exporter.

One trace follows a change from the API call that makes it, through the
services it calls, into the outbox, across Kafka and into every consumer that
applies it, and on into the events those consumers write in turn.

## What is built

| Piece | Where | Off (default) | On |
|---|---|---|---|
| Provider from env | `internal/platform/otel` (`LoadConfig`, `Setup`) | `Disabled()`: no exporter, `TracerProvider()` is nil | OTLP/gRPC exporter, batched, parent-based ratio sampler |
| gRPC server | `Provider.ServerOptions()` | returns nil | otelgrpc stats handler: a server span per call |
| gRPC client | `Provider.DialOptions()` | returns nil | otelgrpc stats handler: a client span per call, `traceparent`/`tracestate` metadata |
| HTTP client | `Provider.HTTPTransport(base)` | returns base | a client span per request, `traceparent`/`tracestate` headers |
| HTTP server | `Provider.HTTPHandler(h, routes...)` | returns h | a server span per request, child of the caller's |
| One-shot job | `otel.StartJob(ctx, p, name)` | ctx unchanged | the run's root span |
| Outbox write | `outbox.Write` | no span in ctx, nothing stored | the span in ctx is stored with the row (`Event.TraceParent`/`TraceState`, when the caller left them empty) |
| Outbox publish | `outbox.Config.TracerProvider` | nil: stored context sent as is | a producer span per traced row, child of the stored context; the record carries the producer span's context |
| Inbox | `inbox.Config.TracerProvider` | nil: nothing | a consumer span per record, child of (and linked to) the producer span; the handler runs under it |
| Logs | `logging.WithTrace(log)` | not wrapped | `trace_id`, `span_id` on records logged with a context that has a span |
| Shutdown | `Provider.Shutdown` | no-op | flushes and stops the exporter; goes in `lifecycle.Options.OnShutdown` |

Modules (pinned in `go.mod`): `go.opentelemetry.io/otel`, `.../otel/trace`,
`.../otel/sdk` and `.../otel/exporters/otlp/otlptrace/otlptracegrpc` at
v1.48.0, `go.opentelemetry.io/contrib/instrumentation/google.golang.org/grpc/otelgrpc`
at v0.73.0. gRPC stays at v1.86.0.

## Configuration

| Variable | Default | Meaning |
|---|---|---|
| `TRACING_ENDPOINT` | empty: tracing off | OTLP/gRPC collector, `host:port` |
| `TRACING_SAMPLE_RATIO` | `1` | Share of new traces recorded, 0 to 1. A call or event that arrives with a trace context keeps its parent's decision |
| `TRACING_SERVER_NAME` | host of the endpoint | The collector's certificate name |
| `TRACING_INSECURE_FOR_TESTS` | `false` | `true` sends spans in plaintext; otherwise mutual TLS with the service's own `TLS_*` files (ADR-007) |

The names are Mizan's own, not the SDK's `OTEL_*`: their meaning (no URL
scheme, mTLS by default) differs, and explicit options win over anything the
SDK reads from `OTEL_*`. An unreachable collector costs dropped spans, never
failed requests.

## Trace context on the wire

- **gRPC**: W3C `traceparent` and `tracestate` metadata keys only. The
  propagator is `propagation.TraceContext` alone; **baggage is not
  propagated**, because it is free-form text that a caller could fill with
  anything. The `x-mizan-*` keys (service, actor, client id) are neither read
  nor written by tracing; they keep their meaning and Kong keeps stripping
  and setting them. Trace context is never identity.
- **Edge**: a server that Kong exposes passes `otel.PublicEndpoint()`, so a
  client outside the mesh cannot choose trace ids or force sampling: the
  server starts a new trace and links to the incoming one. Payments and the
  staff API do. Two consequences:
  - Payments does it for every caller, inside the mesh too. So a staff call
    or a reconciliation that asks payments something is two traces: the
    caller's, which ends in its client span, and payments' own, linked to it.
  - **Customers does not**, although Kong exposes it (the
    `customers-onboarding` route), and Kong passes `traceparent` through. A
    client there can pick a trace id and force sampling. It gives no access
    and no data. Closing it is not done: either Kong strips the headers, or
    the servers choose by the caller's certificate.
- **HTTP** (payments and the rail, recon and the rail, the card network's
  chargeback notice): the same two headers, over mutual TLS; see "The rail".
- **The AML triage model** (DeepSeek) is outside the bank: no trace header is
  sent.
- **Kafka**: the envelope's existing field 10, `TraceContext trace`
  (`proto/mizan/events/v1/envelope.proto`), plus `traceparent`/`tracestate`
  record headers, as the outbox already wrote them. **The envelope proto is
  unchanged**; `make proto-breaking` passes. Rows written without a trace
  give a byte-identical envelope with no field 10
  (`TestEnvelopeTraceIsOptional`), and the inbox applies envelopes without a
  trace, starting a new trace for them (`TestTraceFollowsEventThroughKafka`).
  The outbox table already had `traceparent` and `tracestate` columns: no
  migration.

Span shape for one transfer:

```
payments  Transfer (server)                      trace T
payments    ledger.v1.LedgerService/Post (client)
ledger        ledger.v1.LedgerService/Post (server)
payments    send mizan.payments (producer)       from the outbox row's context
aml           process mizan.payments (consumer)  parent = send, link = send
aml             (handler's queries, its own outbox writes ...)
```

The consumer span's parent is the producer span, so the whole flow is one
trace; it also links to it, as the messaging conventions ask, so viewers that
draw links show the hop.

## No personal data in spans (ADR-007)

Spans leave the process, like logs. Controls, in order of strength:

1. **Allow-list at export.** Every span goes through `otel.Scrub` before the
   exporter: attributes, event attributes and link attributes whose keys are
   not in `otel.AllowedAttributes` are dropped (counted in the dropped
   counts); events whose names are not in `otel.AllowedEvents` (`exception`,
   `retry`) are dropped; the status description is cleared (error messages
   are free text; the code stays). `exception.message` is not allowed, only
   `exception.type`. The list names codes, ids and network endpoints only;
   adding a key needs the same check.
2. **No bodies, no metadata.** otelgrpc records method, status code and
   server address, never request or response messages or metadata. The
   outbox and inbox spans carry topic, partition, offset, group, event id,
   event type, aggregate type and sequence: never the aggregate id (the
   record key), never the payload.
3. **Span names** are not filtered: they come from method names and topics.
   Code must never build a span name from request data.

`TestNoPersonalDataInSpans` makes a traced gRPC call over mTLS whose request,
metadata, handler attributes, handler event and error messages carry a test
name and IBAN, and checks that neither appears anywhere in any exported span.

## Tests

| Test | Shows |
|---|---|
| `otel.TestGRPCSpansParentChildOverMTLS` | caller span → client span → server span (remote child) → handler span, one trace, over a real mTLS connection (`mtlstest` certificates); `x-mizan-actor` arrives unchanged; every attribute is allow-listed |
| `otel.TestNoPersonalDataInSpans` | the PII check above, with the in-memory exporter |
| `otel.TestPublicEndpointStartsANewTrace` | edge servers do not join the caller's trace |
| `otel.TestTraceHeadersRoundTrip` | inject/extract; malformed context from another process is ignored |
| `otel.TestDisabledAllocatesNothing` | off: no gRPC options, nil TracerProvider, zero allocations in the per-record helpers |
| `otel.TestLoadConfig` | env parsing; TLS exporter refuses to build without certificates |
| `logging.TestWithTraceAddsIDsWhenASpanIsActive`, `...CostsNothingWithoutASpan` | ids on traced records, masking unchanged, no extra allocation without a span |
| `outbox.TestEnvelopeTraceIsOptional` | envelope backward compatibility |
| `inbox.TestTraceFollowsEventThroughKafka` | request span → `outbox.Write` → publisher producer span → Kafka → consumer span → handler ctx, on the shared test Postgres and Kafka; an untraced envelope still applies |

## Wiring each service

Every service has the same few lines; nothing changes until
`TRACING_ENDPOINT` is set. In each `cmd/<service>/main.go`:

```go
tc, err := otel.LoadConfig(l)                      // in load<Service>Config, with the same Loader
...
tracing, err := otel.Setup(ctx, cfg.Name, tc, sc.TLS) // after config, before servers
if err != nil {
	return err
}
log := logging.WithTrace(logging.New(os.Stdout, cfg.Name, sc.LogLevel))
...
lifecycle.Run(ctx, lifecycle.Options{
	...
	OnShutdown: []func(context.Context) error{
		/* existing entries first, so their last spans are flushed */,
		tracing.Shutdown,
	},
})
```

gRPC servers. Each service's `ServerOptions` (in `internal/<service>/service/server.go`)
gets one field, appended in `NewGRPCServer`:

```go
// ServerOptions
	Extra []grpc.ServerOption // e.g. tracing
// NewGRPCServer
	gs := grpc.NewServer(append([]grpc.ServerOption{
		grpc.Creds(creds), grpc.ChainUnaryInterceptor(unary...), grpc.ChainStreamInterceptor(stream...),
	}, o.Extra...)...)
// cmd/<service>/main.go
	opts.Extra = tracing.ServerOptions()                       // ledger, customers, aml (internal only)
	opts.Extra = tracing.ServerOptions(otel.PublicEndpoint())  // payments (behind Kong)
```

gRPC clients (`ledgerclient.Dial`, `customersclient.Dial`,
`statements.Dial`): take `opts ...grpc.DialOption` and append them to
`grpc.WithTransportCredentials(creds)`; callers pass `tracing.DialOptions()...`.

One-shot jobs (product, statements generate, eod, recon) have no incoming call,
so they start one root span for the run (`product.run_day`,
`statements.generate`, `eod.run`, `recon.run`, and `recon.suspense.approve`,
`.clear` and `.sync`; recon's other commands only use its database and are not
traced) and flush with `tracing.Shutdown` (5 s) in
a `defer` that runs after the span ends; every ledger call is then a child in one trace.

| Service | Server | Clients | Outbox publisher | Inbox | State |
|---|---|---|---|---|---|
| ledger | `ServerOptions()` | none | `startPublisher(..., tracing.TracerProvider(), log)` | none | wired |
| cards | `HTTPHandler` (chargebacks); the ISO 8583 listener has none | ledger (`DialOptions()`) | as ledger | none | wired |
| aml | `ServerOptions()` | none | none | `TracerProvider: tracing.TracerProvider()` | wired |
| rail | `HTTPHandler` (mutual-TLS API) | participants' callbacks (`HTTPTransport`) | none | none | wired |
| staffapi | `ServerOptions(otel.PublicEndpoint())` | customers, payments, ledger, AML (`DialOptions()`) | none | none | wired |
| amltriage | none | the model: a span, no headers | none | none | wired, root span per alert |
| recon | n/a | ledger, payments (`DialOptions()`), rail (`HTTPTransport`) | n/a | n/a | wired, root span |
| product | n/a | ledger (`DialOptions()`) | n/a | n/a | wired, root span |
| statements | n/a | ledger (`DialOptions()`) | n/a | n/a | wired, root span |
| cardnet | none | cards, chargeback notice only (`HTTPTransport`) | none | none | partly: the ISO 8583 exchange has no span |
| customers | `ServerOptions()` | ledger (`DialOptions()`) | as ledger | none | wired |
| payments | `ServerOptions(otel.PublicEndpoint())` | ledger, customers (`DialOptions()`), rail (`HTTPTransport`) | as ledger | none | wired |
| eod | n/a | ledger (`statements.Dial`, close-day, product, recon: all `DialOptions()`); recon's payments and rail (`recon.Dial`, shared with `cmd/recon`) | n/a | n/a | wired, root span |

Services that write events from a gRPC handler need nothing more:
`outbox.Write` picks up the server span from the handler's ctx.

### Payments

Payments sits behind Kong, so `opts.Extra = tracing.ServerOptions(otel.PublicEndpoint())`:
a call that reaches it starts a new trace and only links to the caller's
`traceparent`, so a client outside the mesh cannot pick trace ids or force
sampling. Its ledger and customers clients (`ledgerclient.Dial`,
`customersclient.Dial`) take `tracing.DialOptions()...`; the `x-mizan-*`
metadata is untouched. The rail client uses `Provider.HTTPTransport`
(`internal/platform/otel/http.go`): a client span named by the method only,
with `http.request.method`, `http.response.status_code`, `server.address` and
`server.port` (all allow-listed), and `traceparent`/`tracestate` headers; never
the URL path or query, headers or bodies (pacs.008 carries names and IBANs).

The outbox publisher (`cmd/payments/publisher.go`) takes
`tracing.TracerProvider()` like `cmd/ledger`'s. `outbox.Write` in the
settling transaction stores the server span (the handler's ctx; `settle`
keeps its values through `context.WithoutCancel`), so a payment's trace runs
from the payments server span through the outbox row and Kafka into the AML
consumer span. An outbound payment is settled by the rail's callback, so its
event is under the callback's span, in the same trace (next section). A
settlement finished by recovery has no request span: its event starts a new
trace at the publisher.

### The rail

The rail is an HTTP service over mutual TLS. An outbound payment is one trace
over both hops:

```
payments  CreateOutboundPayment (server)            trace T
payments    POST (client)
rail          POST /v1/pacs008 (server)
rail            POST (client)                       the callback, pacs.002
payments          POST / (server)                   the callback endpoint
payments            LedgerService/Post... (client)  the hold is settled
payments            send payments.events.v1 (producer), then AML
```

- **Our own helper, not otelhttp.** `HTTPTransport` was already there for
  payments' client; `HTTPHandler` is its other half, one file and no new
  direct dependency. otelhttp records the URL path, the
  user agent and client address and leaves it to `Scrub` to drop them; the
  helper never reads them. The cost: we maintain it, and it covers only what
  these services need (no metrics, no streaming).
- **The callback is a child, not a link.** The rail keeps the submission's
  span context with the transfer and makes the callback under it, whether it
  comes in milliseconds or late (`late_acsc`). So the payment reads as one
  trace, and the settled event and AML's work are in it too. The cost: a
  child can start long after its parents ended, so the trace's total time is
  the payment's time to settle, not the time of a request. A resubmission
  (recovery asking again) is a trace of its own, and the callbacks it causes
  belong to it. The rail holds the context in memory, as it holds the
  transfers: a restarted rail has neither.
- **Headers only.** Trace context is never put in an ISO 20022 message
  (`TestRailSubmissionAndCallbacksAreOneTrace` looks for it).
- **Both ends join the other's trace** because both are ours: the rail is a
  simulator inside the mesh. A real rail is another organisation. It would send
  no trace context back, and if it did the callback endpoint should link, not
  join, as at the edge; the callback would then start a trace of its own.
- **Names.** A server span is named after a route from a fixed list
  (`POST /v1/pacs008`), else by the method alone. The statement query carries
  an IBAN (`GET /v1/camt053?account=`): the query and any unlisted path are
  never recorded.

### AML triage

`cmd/amltriage` starts a new trace for each alert it takes (`triage alert`),
with the rule code, what became of it (`drafted`, `refused`, `deferred`,
`superseded`, `failed`) and the refusal or deferral code. It does not have the
alert id: that id contains the customer's. The worker's log lines have both the
alert id and `trace_id`. Under it, one client span per attempt at the model
(`chat`): provider, model asked for, token counts, and `error.type`
(`transient`, `timeout`, `rejected`, `provider`), not the HTTP status. No
prompt, no answer, no provider error text, and no trace header to the provider.
Database calls have no span, here as elsewhere. Exporting over mutual TLS needs
a certificate the worker otherwise has no use for: `TLS_*` is required only
then.

### Cards and the card network

The chargeback notice is HTTPS and carries the trace: a client span in the
network (tested), a server span in cards with its ledger calls under it (wired
in `cmd/cards`, without a test of its own). Authorisations, captures and reversals are framed ISO 8583 over
TCP. Neither side makes a span for them, and the message has no field we would
put a trace context in, so the ledger calls cards makes for them each start a
trace of their own.

## Trying it

```sh
export COMPOSE_FILE=compose.yaml:deploy/obs/compose.obs.yaml   # this shell only
docker compose up -d jaeger
make up                          # the whole stack, now with TRACING_ENDPOINT set
make smoke                       # something to look at
open http://127.0.0.1:16686      # Jaeger UI; pick service "payments", "recon" ...
```

`COMPOSE_FILE` layers the overlay under every make target that calls
`docker compose` without `-f`, the jobs included; `unset COMPOSE_FILE` and
`make up` turn tracing off again.

`deploy/obs/compose.obs.yaml` adds a Jaeger all-in-one container (pinned by
digest, traces in memory, UI on 127.0.0.1 only, OTLP port not published) and
sets `TRACING_ENDPOINT=jaeger:4317` and `TRACING_INSECURE_FOR_TESTS=true` on
the wired services. The plaintext exporter is for this local demo only; a real
collector is reached over mutual TLS. `compose.yaml` itself is unchanged: leave
the overlay out and tracing is off.

## Wiring tests

| Test | Shows |
|---|---|
| `ledger/service`, `aml/service`, `customers/service`: `TestServerOptionsExtraTraces` | a call to the server with `ServerOptions.Extra` makes a server span, the remote child of the caller's client span, with allow-listed attributes only (helper: `otel/oteltest`) |
| `cards/ledgerclient`, `product/ledgerclient`, `customers/ledgerclient`, `statements`: `TestDialTraces` | the service's `Dial` with `DialOptions()` makes client spans the server continues |
| `payments/service.TestServerOptionsExtraTraces` | as above, for payments |
| `payments/ledgerclient`, `payments/customersclient`: `TestDialTraces` | as above |
| `customers/service.TestNoPersonalDataInCustomersSpans` | traced CreateCustomer (create, replay, duplicate) and GetCustomer through the real service export no span with the test customer's name, Emirates ID, phone, email or IBAN |
| `payments/service.TestNoPersonalDataInPaymentsSpans` | traced AddPayee, CreateOutboundPayment (ledger, customers, rail) and GetPayment export no span containing the payee's name, IBANs, BIC, the payer's reference or the UETR; the server, ledger, customers and rail spans exist (needs Docker) |
| `otel.TestHTTPTransportTraces` | rail client span under the caller's span, `traceparent` sent, allow-listed attributes, no path, query, header or body |
| `cmd/ledger`, `cmd/aml`, `cmd/customers`, `cmd/payments`: `TestConfigTracing` | `TRACING_ENDPOINT` unset: tracing config empty; malformed endpoint refuses to start |
| `otel.TestHTTPHandlerTraces` | server span is the remote child of the client span, listed routes only, no path, query or invented method in it; 5xx is an error |
| `rail.TestRailSubmissionAndCallbacksAreOneTrace`, `TestRailTracingOff` | over mutual TLS: submission and callbacks in one trace, a late callback too, nothing in the messages, no name, IBAN, BIC or UETR in a span; tracing off sends no header |
| `payments/service.TestOutboundPaymentIsOneTrace` | the chain under "The rail" with the real payments service and the rail simulator, the callback after the RPC returned; the settled event's outbox row has the callback span's context (needs Docker) |
| `staffapi.TestStaffCallIsOneTraceWithoutPersonalData`, `TestDialTraces`, `cmd/staffapi.TestSetupTraces` | a staff call and its backend call are one trace that only links to the caller's; no token, subject, customer id or name in a span |
| `recon.TestReconciliationIsOneTrace` | one run over the connections both `cmd/recon` and `cmd/eod` use: every ledger, payments and rail call under `recon.run`, the statement's IBAN in no span |
| `triage.TestOneTracePerAlertAndNoneSentToTheProvider`, `TestModelCallFailuresAreTraced` | a trace per alert, a span per model attempt with token counts, no trace header to the provider, no prompt, answer, key or id in a span |
| `cardnet.TestChargebackNoticeIsTraced` | the notice has a client span and carries its context in the header only |
| `cmd/{rail,staffapi,recon,amltriage}.TestConfigTracing` | as the other `TestConfigTracing` |
| every existing test | `Extra`/`opts` are optional: nothing changed with tracing off |

Payments to AML in one trace is tested end to end by
`payments/service.TestPaymentsToAMLEndToEnd`: traced
`CreateInternalTransfer` calls, the payments publisher and the real AML inbox
consumer share an in-memory exporter; each payment's outbox row carries its
server span's `traceparent`, the producer span is the server span's child,
and the AML consumer span is the producer span's remote child, under one
trace id (and the AML engine raises the structuring alert those payments
make). It uses internal transfers rather than outbound payments: they are
the payments that name a Mizan customer on both sides.

## Not done here

- The ISO 8583 exchange between the card network and cards ("Cards and the
  card network").
- Customers joins the trace context of callers behind Kong ("Trace context on
  the wire").
- The rail's and the card network's loopback control APIs have no spans.
- Metrics: otelgrpc's meter is set to a no-op; expvar stays the metrics
  surface for now.
- Database spans (pgx tracer): left out; queries carry SQL text and
  arguments, which would need their own allow-list.
