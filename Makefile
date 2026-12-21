# Every check CI runs can be run locally with the same tool versions.
# Tools are pinned here and run with `go run`, so nothing is installed globally.
# CI overrides GOLANGCI, GOVULN and BUF with binaries it builds once, at these
# same versions, and caches (.github/workflows/ci.yml).

GOLANGCI  ?= go run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.16.0
GOVULN    ?= go run golang.org/x/vuln/cmd/govulncheck@v1.11.0
GITLEAKS  := go run github.com/zricethezav/gitleaks/v8@v8.30.1
BUF_PKG   := github.com/bufbuild/buf/cmd/buf@v1.76.0
BUF       ?= go run $(BUF_PKG)
BASE      ?= origin/develop
PROTO     := $(shell find proto -name '*.proto' 2>/dev/null)

# Migrations: goose built with `go run` in a pinned Go container (no host Go
# needed), joined to the compose Postgres container's network so that
# "localhost" matches the server certificate. Database drivers we do not use
# are left out of the build.
GO_IMAGE   := golang:1.27.5@sha256:3e9fdd830830e9c6005d172aefd8a14aa1fd193c9975c6cb244b7810173f6d1a
GOOSE_PKG  := github.com/pressly/goose/v3/cmd/goose@v3.30.2
GOOSE_TAGS := no_clickhouse no_libsql no_mssql no_mysql no_sqlite3 no_vertica no_ydb
LEDGER_DSN := host=localhost port=5432 dbname=ledger user=mizan_ledger_migrate sslmode=verify-full sslrootcert=/ca.crt
GOOSE_LEDGER = PGPASSWORD="$$(cat .secrets/ledger_migrate_password)" \
	docker run --rm -e PGPASSWORD --network "container:$$(docker compose --profile core ps -q postgres)" \
	-v "$(CURDIR)/migrations:/migrations:ro" -v "$(CURDIR)/.certs/ca.crt:/ca.crt:ro" \
	-v mizan-gomod:/go/pkg/mod -v mizan-gocache:/root/.cache/go-build $(GO_IMAGE) \
	go run -tags '$(GOOSE_TAGS)' $(GOOSE_PKG) -dir /migrations/ledger postgres '$(LEDGER_DSN)'
CUSTOMERS_DSN := host=localhost port=5432 dbname=customers user=mizan_customers_migrate sslmode=verify-full sslrootcert=/ca.crt
GOOSE_CUSTOMERS = PGPASSWORD="$$(cat .secrets/customers_migrate_password)" \
	docker run --rm -e PGPASSWORD --network "container:$$(docker compose --profile core ps -q postgres)" \
	-v "$(CURDIR)/migrations:/migrations:ro" -v "$(CURDIR)/.certs/ca.crt:/ca.crt:ro" \
	-v mizan-gomod:/go/pkg/mod -v mizan-gocache:/root/.cache/go-build $(GO_IMAGE) \
	go run -tags '$(GOOSE_TAGS)' $(GOOSE_PKG) -dir /migrations/customers postgres '$(CUSTOMERS_DSN)'
PAYMENTS_DSN := host=localhost port=5432 dbname=payments user=mizan_payments_migrate sslmode=verify-full sslrootcert=/ca.crt
GOOSE_PAYMENTS = PGPASSWORD="$$(cat .secrets/payments_migrate_password)" \
	docker run --rm -e PGPASSWORD --network "container:$$(docker compose --profile core ps -q postgres)" \
	-v "$(CURDIR)/migrations:/migrations:ro" -v "$(CURDIR)/.certs/ca.crt:/ca.crt:ro" \
	-v mizan-gomod:/go/pkg/mod -v mizan-gocache:/root/.cache/go-build $(GO_IMAGE) \
	go run -tags '$(GOOSE_TAGS)' $(GOOSE_PKG) -dir /migrations/payments postgres '$(PAYMENTS_DSN)'
EOD_DSN := host=localhost port=5432 dbname=eod user=mizan_eod_migrate sslmode=verify-full sslrootcert=/ca.crt
GOOSE_EOD = PGPASSWORD="$$(cat .secrets/eod_migrate_password)" \
	docker run --rm -e PGPASSWORD --network "container:$$(docker compose --profile core ps -q postgres)" \
	-v "$(CURDIR)/migrations:/migrations:ro" -v "$(CURDIR)/.certs/ca.crt:/ca.crt:ro" \
	-v mizan-gomod:/go/pkg/mod -v mizan-gocache:/root/.cache/go-build $(GO_IMAGE) \
	go run -tags '$(GOOSE_TAGS)' $(GOOSE_PKG) -dir /migrations/eod postgres '$(EOD_DSN)'

.PHONY: ready help check lint test vuln secrets-scan proto-lint proto-breaking \
        schema-test concurrency-test secrets certs up down \
        kafka-up kafka-init kafka-check edge-config edge-up edge-check console-test console-e2e console-gen-check migrate migrate-status ledger-login customers-login payments-login \
        eod-login ledger-dsn service-dsns payments-env ledger-ready services-ready sims-up statements product-run eod-run smoke demo

help: ## List targets
	@grep -E '^[a-z-]+:.*##' $(MAKEFILE_LIST) | awk -F':.*## ' '{printf "  %-18s %s\n", $$1, $$2}'

check: lint test vuln secrets-scan proto-lint ## Everything CI runs on Go code

lint: ## golangci-lint, including gosec
	$(GOLANGCI) run ./...

test: ## Unit tests with the race detector
	go test -race -count=1 ./...

test-shard: ## One CI test shard: make test-shard SHARD=1 SHARDS=3 (same flags as test)
	go test -race -count=1 $$(scripts/test-shard.sh $(SHARD) $(SHARDS))

vuln: ## Known vulnerabilities in reachable code
	$(GOVULN) ./...

secrets-scan: ## Secrets anywhere in git history
	$(GITLEAKS) git --redact --no-banner .

proto-lint: ## Protobuf style (skipped until the first contract exists)
ifeq ($(PROTO),)
	@echo "proto-lint: no .proto files yet, skipped"
else
	$(BUF) lint
endif

proto-breaking: ## Refuse contract changes that break clients of BASE (default develop)
ifeq ($(PROTO),)
	@echo "proto-breaking: no .proto files yet, skipped"
else
	@git rev-parse --verify --quiet $(BASE) >/dev/null || { echo "proto-breaking: unknown base $(BASE)"; exit 1; }
	@if git ls-tree -r --name-only $(BASE) -- proto | grep -q '\.proto$$'; then \
		$(BUF) breaking --against '.git#ref=$(BASE)'; \
	else echo "proto-breaking: $(BASE) has no contracts yet, nothing to break"; fi
endif

schema-test: ## Ledger schema rule tests (Docker)
	docs/design/run-schema-tests.sh

concurrency-test: ## Ledger schema under concurrent load (Docker)
	docs/design/ledger-concurrency-test.sh

# Edge (docs/runbooks/edge.md): API client keys, the Keycloak staff users'
# passwords and TOTP seeds, the edge-check client's secret. The two RSA keys
# (customer token issuer, Keycloak realm signing key) are made below.
EDGE_STAFF   := analyst1 compliance1 ops1 supervisor1
EDGE_SECRETS := kong_key_mobile_app kong_key_partner_demo keycloak_edge_check_secret \
	$(foreach u,$(EDGE_STAFF),keycloak_$(u)_password keycloak_$(u)_totp)

secrets: ## Create local secrets for compose (git-ignored)
	@mkdir -p .secrets && chmod 700 .secrets
	@for f in postgres_password ledger_migrate_password ledger_app_password openbao_root_token openbao_ledger_token openbao_customers_token customers_migrate_password customers_app_password payments_migrate_password payments_app_password payments_counterparty_ref_key \
	  eod_migrate_password eod_app_password eod_ledger_reader_password $(EDGE_SECRETS); do \
	  test -f .secrets/$$f || (openssl rand -hex 24 > .secrets/$$f && chmod 600 .secrets/$$f && echo "created .secrets/$$f"); \
	done
	@for k in customer_idp_rsa keycloak_realm_rsa; do \
	  test -f .secrets/$$k.key || (umask 077; openssl genpkey -algorithm RSA -pkeyopt rsa_keygen_bits:2048 -out .secrets/$$k.key 2>/dev/null && echo "created .secrets/$$k.key"); \
	  test -f .secrets/$$k.pub || (umask 077; openssl pkey -in .secrets/$$k.key -pubout -out .secrets/$$k.pub && echo "created .secrets/$$k.pub"); \
	done
	@$(MAKE) --no-print-directory ledger-dsn service-dsns

certs: ## Create the local CA and service certificates in .certs/ (FORCE=1 to recreate)
	@scripts/certs.sh

# The ledger reads its whole DSN from one file (DATABASE_URL_FILE), built from
# the app login's password. The password is hex, so it needs no URL escaping.
# The host name "postgres" is in the server certificate's names.
ledger-dsn:
	@test -f .secrets/ledger_database_url || (umask 077; \
	  printf 'postgres://mizan_ledger_app_login:%s@postgres:5432/ledger?sslmode=verify-full&sslrootcert=/certs/ca.crt\n' \
	  "$$(cat .secrets/ledger_app_password)" > .secrets/ledger_database_url && echo "created .secrets/ledger_database_url")

# The other services' DSNs, one secret file each, built the same way from
# their app logins' passwords. eod has two: its own run log, and the ledger
# database as mizan_eod_ledger_reader (a member of mizan_ledger_reader).
# dsn NAME,LOGIN,PASSWORD-FILE,DATABASE
define dsn
	@test -f .secrets/$(1) || (umask 077; \
	  printf 'postgres://$(2):%s@postgres:5432/$(4)?sslmode=verify-full&sslrootcert=/certs/ca.crt\n' \
	  "$$(cat .secrets/$(3))" > .secrets/$(1) && echo "created .secrets/$(1)")
endef
service-dsns:
	$(call dsn,customers_database_url,mizan_customers_app_login,customers_app_password,customers)
	$(call dsn,payments_database_url,mizan_payments_app_login,payments_app_password,payments)
	$(call dsn,eod_database_url,mizan_eod_app_login,eod_app_password,eod)
	$(call dsn,eod_ledger_database_url,mizan_eod_ledger_reader,eod_ledger_reader_password,ledger)

# payments needs the id of the ledger's settlement:aani:AED account, which
# the ledger migration generates; read it after migrating, into an env file
# compose passes to payments.
payments-env:
	@id=$$(docker compose --profile core exec -T postgres psql -U postgres -d ledger -qAtX \
	  -c "SELECT id FROM ledger.accounts WHERE code = 'settlement:aani:AED'"); \
	  test -n "$$id" || { echo "payments-env: no settlement:aani:AED account (make migrate)"; exit 1; }; \
	  (umask 077; echo "RAIL_SETTLEMENT_ACCOUNT_ID=$$id" > .secrets/payments.env); echo "payments-env: settlement account $$id"

# Order matters: each service needs its app login's password and its schema
# (migrate), and both need Postgres running; payments needs the settlement
# account's id (payments-env). So Postgres and OpenBao come up first, then
# the logins and migrations, then the services. Customers calls the ledger
# and payments calls both, but each dials lazily, so they start together.
up: secrets certs ## Start the local stack (core profile): databases, migrations, ledger, customers, payments, rail simulator
	docker compose --profile core up -d --wait postgres openbao
	@$(MAKE) --no-print-directory migrate payments-env
	docker compose --profile core up -d --build ledger customers payments rail
	@$(MAKE) --no-print-directory services-ready

# The card network simulator (profile sims). Not in `make up`: its issuer,
# the cards service (phase 7), is not built yet.
sims-up: certs ## Start the card network simulator (profile sims)
	docker compose --profile sims up -d --build cardnet
	@$(MAKE) --no-print-directory ready NAME=cardnet PORT=$${CARDNET_HTTP_PORT:-8184}

# Batch jobs (profile jobs) against the running stack. Output under bin/statements.
#   make statements ARGS='generate -account <id> -month 2026-12 -out /out'
#   make product-run RUN_DATE=2026-12-21
#   make eod-run ARGS='run -date open -statements-dir /out'
statements: ## Run the statements job: ARGS='generate -account ID -month YYYY-MM -out /out'
	@mkdir -p bin/statements
	docker compose --profile jobs run --rm --build statements $(ARGS)

product-run: ## Run the product engine for RUN_DATE (default today, Asia/Dubai) over deploy/product/book.json
	docker compose --profile jobs run --rm --build -e RUN_DATE=$(RUN_DATE) product

eod-run: eod-login ## Run the end-of-day orchestrator: ARGS='run -date open -statements-dir /out' (default)
	@mkdir -p bin/statements
	docker compose --profile jobs run --rm --build eod $(or $(ARGS),run -date open -statements-dir /out)

# End-to-end smoke against `make up`: two customers through customers' gRPC
# (KYC opens their ledger accounts), funding, an internal transfer and an
# outbound payment over the rail through payments, then the ledger balances.
# deploy/smoke runs in the pinned Go container on the compose network.
smoke: ## Smoke the running stack: customers, internal transfer, outbound over the rail, ledger balances
	docker run --rm --network "$${COMPOSE_PROJECT_NAME:-mizan}_default" \
	  -v "$(CURDIR)":/src:ro -w /src -v "$(CURDIR)/.certs:/certs:ro" \
	  -v "$(CURDIR)/.secrets/payments_database_url:/run/secrets/payments_database_url:ro" \
	  -v mizan-gomod:/go/pkg/mod -v mizan-gocache:/root/.cache/go-build \
	  --env-file .secrets/payments.env -e PAYEE_COOLING_OFF=$(PAYEE_COOLING_OFF) -e GOFLAGS=-buildvcs=false $(GO_IMAGE) go run ./deploy/smoke

# Kafka (profile events, docs/runbooks/kafka.md). Not part of `make up`: the
# broker needs about 0.7 GB and nothing uses it before the outbox publisher.
kafka-up: certs ## Start Kafka (KRaft, TLS, ACLs), then create the topics and ACLs
	docker compose --profile events up -d --wait kafka
	@$(MAKE) --no-print-directory kafka-init

kafka-init: ## Create the topics and the per-service ACLs (idempotent)
	docker compose --profile events exec -T kafka /bin/sh -s < deploy/kafka/init.sh

kafka-check: ## Prove the broker's TLS and ACLs (denied writes, wrong group, no cert, wrong CA, TLS 1.2)
	@deploy/kafka/check.sh

# Edge (profile edge, docs/runbooks/edge.md): Kong DB-less in front of the
# gRPC services, Keycloak for staff. Not part of `make up`. Kong's
# configuration and Keycloak's realm are rendered from deploy/ into .secrets/
# (they hold keys and passwords) and read at start, so edge-up recreates Kong.
edge-config: secrets certs ## Render Kong's config and Keycloak's realm into .secrets/
	@deploy/kong/render.sh deploy/kong/kong.yml .secrets/kong.yml
	@deploy/kong/render.sh deploy/keycloak/mizan-staff-realm.json .secrets/keycloak-realm.json

# The staff API and the console sit behind Kong on the staff plane. Kong
# resolves its backends when a request comes, so the order only matters for
# make edge-check, which waits for everything to be up.
edge-up: edge-config ## Start Kong, Keycloak, the staff API and the console (profile edge)
	docker compose --profile edge up -d --wait --build keycloak console
	docker compose --profile edge up -d --build staffapi
	@$(MAKE) --no-print-directory ready NAME=staffapi PORT=$${STAFFAPI_HTTP_PORT:-8185}
	docker compose --profile edge up -d --wait --force-recreate kong

# The console (console/, docs/design/console.md): type check, unit tests,
# build and the Playwright browser tests against the mock server, in the
# pinned Playwright image (no host Node or browser needed).
console-test: ## Console: typecheck, unit tests, build, Playwright (Docker)
	console/test/e2e/run-in-docker.sh

# The console's main staff path in a browser against the real stack, not the
# mock: its own compose project (mizane2e) with the core and edge profiles,
# make smoke's customer, Keycloak's login pages, then down -v (KEEP=1 keeps
# the stack). See console/test/stack/run.sh.
console-e2e: ## Console main path in Chromium against the real stack, own project mizane2e, torn down after (Docker)
	console/test/stack/run.sh

# The console's generated TypeScript (console/src/gen) from the same protos
# as the Go code, with the pinned buf and the lockfile's protoc-gen-es. Needs
# Node on the host (npm ci into console/node_modules, no install scripts).
console-gen-check: ## Fail if console/src/gen is stale
	cd console && npm ci --no-audit --no-fund
	$(BUF) generate --template console/buf.gen.yaml
	@git add -N console/src/gen
	@git diff --exit-code -- console/src/gen || { echo "console-gen-check: console/src/gen is stale; run 'npm --prefix console run gen' and commit"; exit 1; }

edge-check: ## Prove the edge: auth refusals, header hygiene, rate limits, staff tokens through the staff API, the console route, upstream client certs
	@deploy/kong/check.sh

ledger-ready: ## Wait until the ledger answers /readyz (no shell in the image for a compose healthcheck)
	@$(MAKE) --no-print-directory ready NAME=ledger PORT=$${LEDGER_HTTP_PORT:-8080}

services-ready: ## Wait until the ledger, customers, payments and the rail answer /readyz
	@$(MAKE) --no-print-directory ready NAME=ledger PORT=$${LEDGER_HTTP_PORT:-8080}
	@$(MAKE) --no-print-directory ready NAME=customers PORT=$${CUSTOMERS_HTTP_PORT:-8181}
	@$(MAKE) --no-print-directory ready NAME=payments PORT=$${PAYMENTS_HTTP_PORT:-8182}
	@$(MAKE) --no-print-directory ready NAME=rail PORT=$${RAIL_HTTP_PORT:-8183}

# ready NAME=<service> PORT=<published health port>: no shell in the images
# for a compose healthcheck, so wait from the host.
ready:
	@i=0; until curl -fsS -o /dev/null http://127.0.0.1:$(PORT)/readyz 2>/dev/null; do \
	  i=$$((i+1)); [ $$i -lt 60 ] || { echo "$(NAME): not ready after 60s; see docker compose logs $(NAME)"; exit 1; }; sleep 1; done; \
	  echo "$(NAME): ready"

down: ## Stop the local stack, keep data (make down V=1 also deletes the volumes)
	docker compose --profile core --profile sims --profile jobs --profile events --profile edge down $(if $(V),-v)

# The logins' passwords (migrate, and the ledger runtime's app login) live in
# .secrets/, not in the bootstrap SQL, so they are set (or rotated) here
# through the container's local socket.
ledger-login: secrets
	@(printf '\\set pw '; cat .secrets/ledger_migrate_password; \
	  echo "ALTER ROLE mizan_ledger_migrate PASSWORD :'pw';"; \
	  printf '\\set pw '; cat .secrets/ledger_app_password; \
	  echo "ALTER ROLE mizan_ledger_app_login PASSWORD :'pw';") \
	  | docker compose --profile core exec -T postgres psql -U postgres -qX -v ON_ERROR_STOP=1

customers-login: secrets
	@(printf '\\set pw '; cat .secrets/customers_migrate_password; \
	  echo "ALTER ROLE mizan_customers_migrate PASSWORD :'pw';"; \
	  printf '\\set pw '; cat .secrets/customers_app_password; \
	  echo "ALTER ROLE mizan_customers_app_login PASSWORD :'pw';") \
	  | docker compose --profile core exec -T postgres psql -U postgres -qX -v ON_ERROR_STOP=1

payments-login: secrets
	@(printf '\\set pw '; cat .secrets/payments_migrate_password; \
	  echo "ALTER ROLE mizan_payments_migrate PASSWORD :'pw';"; \
	  printf '\\set pw '; cat .secrets/payments_app_password; \
	  echo "ALTER ROLE mizan_payments_app_login PASSWORD :'pw';") \
	  | docker compose --profile core exec -T postgres psql -U postgres -qX -v ON_ERROR_STOP=1

# eod's logins: its migrate and app logins (roles from 07-eod-roles.sql), and
# the ledger reader it reads the business day and holds with. That last one
# is a per-environment login (07-eod-roles.sql says so), created here.
eod-login: secrets
	@(printf '\\set pw '; cat .secrets/eod_migrate_password; \
	  echo "ALTER ROLE mizan_eod_migrate PASSWORD :'pw';"; \
	  printf '\\set pw '; cat .secrets/eod_app_password; \
	  echo "ALTER ROLE mizan_eod_app_login PASSWORD :'pw';"; \
	  echo "SELECT 'CREATE ROLE mizan_eod_ledger_reader LOGIN INHERIT NOSUPERUSER NOCREATEDB NOCREATEROLE' WHERE NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'mizan_eod_ledger_reader') \\gexec"; \
	  echo "GRANT mizan_ledger_reader TO mizan_eod_ledger_reader WITH INHERIT TRUE, SET FALSE;"; \
	  printf '\\set pw '; cat .secrets/eod_ledger_reader_password; \
	  echo "ALTER ROLE mizan_eod_ledger_reader PASSWORD :'pw';") \
	  | docker compose --profile core exec -T postgres psql -U postgres -qX -v ON_ERROR_STOP=1

migrate: ledger-login customers-login payments-login eod-login ## Apply every service's migrations (ledger, customers, payments, eod), each as its owner role over TLS
	@$(GOOSE_LEDGER) up
	@$(GOOSE_CUSTOMERS) up
	@$(GOOSE_PAYMENTS) up
	@$(GOOSE_EOD) up

migrate-status: ledger-login customers-login payments-login eod-login ## Show which migrations the local stack has
	@$(GOOSE_LEDGER) status
	@$(GOOSE_CUSTOMERS) status
	@$(GOOSE_PAYMENTS) status
	@$(GOOSE_EOD) status

# sqlc generates internal/ledger/store/sqlcgen from the goose migration and
# internal/ledger/store/queries. The generated code is committed.
SQLC := go run github.com/sqlc-dev/sqlc/cmd/sqlc@v1.31.1

.PHONY: sqlc sqlc-check
sqlc: ## Regenerate the ledger, customers and payments stores' sqlc code
	$(SQLC) generate

# Every sqlcgen folder in the tree, so a new service's store is checked too.
SQLC_OUT := $(shell find internal -type d -name sqlcgen 2>/dev/null | sort)

sqlc-check: ## Fail if the committed sqlc code is out of date
	$(SQLC) generate
	@git add -N $(SQLC_OUT)
	@git diff --exit-code -- $(SQLC_OUT) || { echo "sqlc-check: generated code is stale; run 'make sqlc' and commit"; exit 1; }

# Container image: one Dockerfile for every service. Trivy runs from its
# pinned image against a saved copy of the image (written under bin/, which is
# git-ignored and overwritten on each run), so nothing is installed globally
# and the Docker socket is never handed to a container.
SERVICE     ?= ledger
IMAGE       := mizan/$(SERVICE):dev
IMAGE_TAR   := bin/image-$(SERVICE).tar
TRIVY_IMAGE := aquasec/trivy:0.77.0@sha256:6c905f47039ccead7e05e9c452b9a880e02d5a410d7eb6b70fa71fd9f7f54a36
TRIVY       := docker run --rm -v mizan-trivycache:/root/.cache/trivy -v "$(CURDIR)/bin:/bin-in:ro" -v "$(CURDIR):/out" $(TRIVY_IMAGE) image --no-progress --input /bin-in/image-$(SERVICE).tar

.PHONY: image image-scan sbom
image: ## Build the SERVICE image (default ledger) as mizan/<service>:dev
	docker build --build-arg SERVICE=$(SERVICE) --build-arg REVISION=$$(git rev-parse HEAD) -t $(IMAGE) .

image-scan: ## Trivy: fail on HIGH/CRITICAL vulnerabilities that have a fix
	@mkdir -p bin && docker save $(IMAGE) -o $(IMAGE_TAR)
	$(TRIVY) --severity HIGH,CRITICAL --ignore-unfixed --exit-code 1

sbom: ## CycloneDX SBOM of the SERVICE image in sbom-<service>.cdx.json (git-ignored)
	@mkdir -p bin && docker save $(IMAGE) -o $(IMAGE_TAR)
	$(TRIVY) --format cyclonedx --output /out/sbom-$(SERVICE).cdx.json

# Proof harness (ADR-008): Postgres in a throwaway container, the ledger
# in-process behind mTLS plus the ledger binary as a separate process (which
# the harness SIGKILLs and restarts), fault proxies on the client-ledger and
# ledger-Postgres hops, the main run, then the negative controls, which must
# each make their invariant fail. Exit 0 only if the main run holds every
# invariant and every control is caught. The JSON report is git-ignored
# under bin/.
#
# The harness runs in a Go container on the Docker host's own network
# (--network host), not on this machine (#106). On macOS, Docker Desktop
# reaches a container's published port through its port forwarder, and under
# memory pressure that forwarder stalled data and even socket closes for 20 s
# and more, which showed up as slow calls and orphaned transactions that
# were the transport's fault, not the ledger's. On the Docker host's network
# the harness reaches Postgres's published port inside the VM, with no
# forwarder in between. TESTCONTAINERS_HOST_OVERRIDE=localhost makes
# testcontainers use that address instead of guessing a gateway from inside
# a container, and the Docker socket is passed in so it can start Postgres
# (and Ryuk, its clean-up container). On Linux (CI) the same command runs on
# the runner's network, so local runs and CI take the same path.
# PROVE_IDLE_IN_TX=5s (opt-in, off by default) sets
# idle_in_transaction_session_timeout on the ledger's database login, so
# Postgres ends a transaction its client abandoned.
# PROVE_ON_HOST=1 runs the harness directly on this machine instead (with
# the Go version go.mod names on PATH: the harness builds ./cmd/ledger).
PROVE_SEED   ?= 20261220
PROVE_REPORT ?= bin/prove-report.json
PROVE_ARGS    = --embedded --seed $(PROVE_SEED) --controls --commit "$$(git rev-parse HEAD)" --report $(PROVE_REPORT) $(if $(PROVE_IDLE_IN_TX),--idle-in-tx-timeout $(PROVE_IDLE_IN_TX))

.PHONY: prove
prove: ## Proof harness: invariants I1-I6, scenarios 1-5 and 9, the negative controls, and the phase 2-8 gate scenarios (Docker)
	@mkdir -p $(dir $(PROVE_REPORT))
ifeq ($(PROVE_ON_HOST),1)
	go run ./cmd/prove $(PROVE_ARGS)
else
	docker run --rm --init --network host \
		-v /var/run/docker.sock:/var/run/docker.sock \
		-e TESTCONTAINERS_HOST_OVERRIDE=localhost \
		-e TESTCONTAINERS_DOCKER_SOCKET_OVERRIDE=/var/run/docker.sock \
		-v "$(CURDIR)":/src -w /src \
		-v mizan-gomod:/go/pkg/mod -v mizan-gocache:/root/.cache/go-build \
		$(GO_IMAGE) go run ./cmd/prove $(PROVE_ARGS)
endif

# Demo against the running stack: scripts/ledger-demo.sh. grpcurl runs from a
# pinned image inside the ledger container's network namespace, with a client
# certificate from .certs/ and the contract compiled into bin/ledger.protoset
# (gRPC reflection stays off).
.PHONY: ledger-protoset
ledger-protoset: ## Compile the ledger contract for grpcurl into bin/ledger.protoset
	@mkdir -p bin
	@docker run --rm -v "$(CURDIR)":/src -w /src -v mizan-gomod:/go/pkg/mod -v mizan-gocache:/root/.cache/go-build $(GO_IMAGE) \
	  go run $(BUF_PKG) build --path proto/mizan/ledger/v1/ledger.proto -o bin/ledger.protoset

demo: ledger-protoset ## Ledger demo over mutual TLS: accounts, transfer, hold, settle, two refusals
	@scripts/ledger-demo.sh
