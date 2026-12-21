# Every check CI runs can be run locally with the same tool versions.
# Tools are pinned here and run with `go run`, so nothing is installed globally.

GOLANGCI  := go run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.16.0
GOVULN    := go run golang.org/x/vuln/cmd/govulncheck@v1.11.0
GITLEAKS  := go run github.com/zricethezav/gitleaks/v8@v8.30.1
BUF_PKG   := github.com/bufbuild/buf/cmd/buf@v1.76.0
BUF       := go run $(BUF_PKG)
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

.PHONY: help check lint test vuln secrets-scan proto-lint proto-breaking \
        schema-test concurrency-test secrets certs up down \
        kafka-up kafka-init kafka-check edge-config edge-up edge-check migrate migrate-status ledger-login customers-login payments-login ledger-dsn ledger-ready demo

help: ## List targets
	@grep -E '^[a-z-]+:.*##' $(MAKEFILE_LIST) | awk -F':.*## ' '{printf "  %-18s %s\n", $$1, $$2}'

check: lint test vuln secrets-scan proto-lint ## Everything CI runs on Go code

lint: ## golangci-lint, including gosec
	$(GOLANGCI) run ./...

test: ## Unit tests with the race detector
	go test -race -count=1 ./...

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
	@for f in postgres_password ledger_migrate_password ledger_app_password openbao_root_token openbao_ledger_token openbao_customers_token customers_migrate_password customers_app_password payments_migrate_password payments_app_password $(EDGE_SECRETS); do \
	  test -f .secrets/$$f || (openssl rand -hex 24 > .secrets/$$f && chmod 600 .secrets/$$f && echo "created .secrets/$$f"); \
	done
	@for k in customer_idp_rsa keycloak_realm_rsa; do \
	  test -f .secrets/$$k.key || (umask 077; openssl genpkey -algorithm RSA -pkeyopt rsa_keygen_bits:2048 -out .secrets/$$k.key 2>/dev/null && echo "created .secrets/$$k.key"); \
	  test -f .secrets/$$k.pub || (umask 077; openssl pkey -in .secrets/$$k.key -pubout -out .secrets/$$k.pub && echo "created .secrets/$$k.pub"); \
	done
	@$(MAKE) --no-print-directory ledger-dsn

certs: ## Create the local CA and service certificates in .certs/ (FORCE=1 to recreate)
	@scripts/certs.sh

# The ledger reads its whole DSN from one file (DATABASE_URL_FILE), built from
# the app login's password. The password is hex, so it needs no URL escaping.
# The host name "postgres" is in the server certificate's names.
ledger-dsn:
	@test -f .secrets/ledger_database_url || (umask 077; \
	  printf 'postgres://mizan_ledger_app_login:%s@postgres:5432/ledger?sslmode=verify-full&sslrootcert=/certs/ca.crt\n' \
	  "$$(cat .secrets/ledger_app_password)" > .secrets/ledger_database_url && echo "created .secrets/ledger_database_url")

# Order matters: the ledger needs the app login's password (ledger-login) and
# the schema (migrate), and both need Postgres running. So Postgres and OpenBao
# come up first, then the logins and migrations, then the ledger.
up: secrets certs ## Start the local stack (core profile): databases, migrations, ledger
	docker compose --profile core up -d --wait postgres openbao
	@$(MAKE) --no-print-directory migrate
	docker compose --profile core up -d --build ledger
	@$(MAKE) --no-print-directory ledger-ready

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

edge-up: edge-config ## Start Kong and Keycloak (profile edge)
	docker compose --profile edge up -d --wait --build keycloak
	docker compose --profile edge up -d --wait --force-recreate kong

edge-check: ## Prove the edge: auth refusals, header hygiene, rate limits, staff tokens, upstream client certs
	@deploy/kong/check.sh

ledger-ready: ## Wait until the ledger answers /readyz (no shell in the image for a compose healthcheck)
	@i=0; until curl -fsS -o /dev/null http://127.0.0.1:$${LEDGER_HTTP_PORT:-8080}/readyz 2>/dev/null; do \
	  i=$$((i+1)); [ $$i -lt 60 ] || { echo "ledger: not ready after 60s; see docker compose --profile core logs ledger"; exit 1; }; sleep 1; done; \
	  echo "ledger: ready"

down: ## Stop the local stack, keep data (make down V=1 also deletes the volumes)
	docker compose --profile core --profile events --profile edge down $(if $(V),-v)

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

migrate: ledger-login customers-login payments-login ## Apply the ledger, customers and payments migrations to the local stack, each as its owner role over TLS
	@$(GOOSE_LEDGER) up
	@$(GOOSE_CUSTOMERS) up
	@$(GOOSE_PAYMENTS) up

migrate-status: ledger-login customers-login payments-login ## Show which migrations the local stack has
	@$(GOOSE_LEDGER) status
	@$(GOOSE_CUSTOMERS) status
	@$(GOOSE_PAYMENTS) status

# sqlc generates internal/ledger/store/sqlcgen from the goose migration and
# internal/ledger/store/queries. The generated code is committed.
SQLC := go run github.com/sqlc-dev/sqlc/cmd/sqlc@v1.31.1

.PHONY: sqlc sqlc-check
sqlc: ## Regenerate the ledger, customers and payments stores' sqlc code
	$(SQLC) generate

sqlc-check: ## Fail if the committed sqlc code is out of date
	$(SQLC) generate
	@git add -N internal/ledger/store/sqlcgen internal/customers/store/sqlcgen internal/payments/store/sqlcgen
	@git diff --exit-code -- internal/ledger/store/sqlcgen internal/customers/store/sqlcgen internal/payments/store/sqlcgen || { echo "sqlc-check: generated code is stale; run 'make sqlc' and commit"; exit 1; }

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
# PROVE_ON_HOST=1 runs the harness directly on this machine instead (with
# the Go version go.mod names on PATH: the harness builds ./cmd/ledger).
PROVE_SEED   ?= 20261220
PROVE_REPORT ?= bin/prove-report.json
PROVE_ARGS    = --embedded --seed $(PROVE_SEED) --controls --commit "$$(git rev-parse HEAD)" --report $(PROVE_REPORT)

.PHONY: prove
prove: ## Proof harness: invariants I1-I6, scenarios 1-5 and 9, and the negative controls (Docker)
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
