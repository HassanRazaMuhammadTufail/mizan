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
# The same for the services whose database, migrate login and directory are
# all named after them: $(call goose,aml) up
goose = PGPASSWORD="$$(cat .secrets/$(1)_migrate_password)" \
	docker run --rm -e PGPASSWORD --network "container:$$(docker compose --profile core ps -q postgres)" \
	-v "$(CURDIR)/migrations:/migrations:ro" -v "$(CURDIR)/.certs/ca.crt:/ca.crt:ro" \
	-v mizan-gomod:/go/pkg/mod -v mizan-gocache:/root/.cache/go-build $(GO_IMAGE) \
	go run -tags '$(GOOSE_TAGS)' $(GOOSE_PKG) -dir /migrations/$(1) postgres \
	'host=localhost port=5432 dbname=$(1) user=mizan_$(1)_migrate sslmode=verify-full sslrootcert=/ca.crt'

# How the local ledger closes business days (compose.yaml). Manual (the
# default): only end of day closes a day (the eod job, which also runs the
# product engine first). LEDGER_DAY_CLOSE_MANUAL=false gives the real 24:00
# Asia/Dubai cut-off, or with LEDGER_DAY_CLOSE_EVERY=30s a day that closes
# itself after 30 to 60s. Exported so compose and make smoke agree; make
# smoke refuses anything but manual.
LEDGER_DAY_CLOSE_MANUAL ?= true
LEDGER_DAY_CLOSE_EVERY ?=
export LEDGER_DAY_CLOSE_MANUAL LEDGER_DAY_CLOSE_EVERY

.PHONY: ready help check lint test vuln secrets-scan proto-lint proto-breaking \
        schema-test concurrency-test secrets certs up up-core down \
        demo-officer kafka-up kafka-init kafka-ui kafka-check triage-live triage-fake edge-config edge-up edge-check console-test console-e2e console-gen-check migrate migrate-status ledger-login customers-login payments-login \
        eod-login aml-login cards-login recon-login ledger-dsn service-dsns service-env payments-env ledger-ready services-ready cards-up \
        jobs-build statements product-run eod-run recon-run smoke demo demo-full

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
	@for f in postgres_password ledger_migrate_password ledger_app_password openbao_root_token openbao_ledger_token openbao_customers_token openbao_cards_token \
	  customers_migrate_password customers_app_password payments_migrate_password payments_app_password payments_counterparty_ref_key \
	  eod_migrate_password eod_app_password eod_ledger_reader_password aml_migrate_password aml_app_password \
	  cards_migrate_password cards_app_password recon_migrate_password recon_app_password \
	  ledger_publisher_password customers_publisher_password payments_publisher_password cards_publisher_password \
	  aml_triage_password $(EDGE_SECRETS); do \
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
# recon reads payments over gRPC, so it has only its own database.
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
	$(call dsn,aml_database_url,mizan_aml_app_login,aml_app_password,aml)
	$(call dsn,aml_triage_database_url,mizan_aml_triage_login,aml_triage_password,aml)
	$(call dsn,cards_database_url,mizan_cards_app_login,cards_app_password,cards)
	$(call dsn,recon_database_url,mizan_recon_app_login,recon_app_password,recon)
	$(call dsn,ledger_outbox_database_url,mizan_ledger_publisher_login,ledger_publisher_password,ledger)
	$(call dsn,customers_outbox_database_url,mizan_customers_publisher_login,customers_publisher_password,customers)
	$(call dsn,payments_outbox_database_url,mizan_payments_publisher_login,payments_publisher_password,payments)
	$(call dsn,cards_outbox_database_url,mizan_cards_publisher_login,cards_publisher_password,cards)

# Ledger account ids the ledger migrations generate, read after migrating
# into env files compose passes on (.secrets/, git-ignored):
#   payments.env  RAIL_SETTLEMENT_ACCOUNT_ID   settlement:aani:AED
#                 RAIL_SUSPENSE_ACCOUNT_ID     suspense:AED
#   cards.env     CARDS_SETTLEMENT_ACCOUNT_ID  settlement:cards:AED
#                 CARDS_SUSPENSE_ACCOUNT_ID    suspense:AED
#   recon.env     RAIL_SETTLEMENT_ACCOUNT_ID   settlement:aani:AED
#                 SUSPENSE_ACCOUNT_ID          suspense:recon:AED
LEDGER_ID = docker compose --profile core exec -T postgres psql -U postgres -d ledger -qAtX \
	-c "SELECT id FROM ledger.accounts WHERE code = '$(1)'"
service-env:
	@aani=$$($(call LEDGER_ID,settlement:aani:AED)); cards=$$($(call LEDGER_ID,settlement:cards:AED)); \
	  susp=$$($(call LEDGER_ID,suspense:AED)); rsusp=$$($(call LEDGER_ID,suspense:recon:AED)); \
	  for v in "$$aani" "$$cards" "$$susp" "$$rsusp"; do \
	    test -n "$$v" || { echo "service-env: a ledger account is missing (make migrate)"; exit 1; }; done; \
	  umask 077; \
	  printf 'RAIL_SETTLEMENT_ACCOUNT_ID=%s\nRAIL_SUSPENSE_ACCOUNT_ID=%s\n' "$$aani" "$$susp" > .secrets/payments.env; \
	  printf 'CARDS_SETTLEMENT_ACCOUNT_ID=%s\nCARDS_SUSPENSE_ACCOUNT_ID=%s\n' "$$cards" "$$susp" > .secrets/cards.env; \
	  printf 'RAIL_SETTLEMENT_ACCOUNT_ID=%s\nSUSPENSE_ACCOUNT_ID=%s\n' "$$aani" "$$rsusp" > .secrets/recon.env; \
	  echo "service-env: settlement:aani $$aani, settlement:cards $$cards, suspense $$susp, suspense:recon $$rsusp"
payments-env: service-env

# Order matters: each service needs its app login's password and its schema
# (migrate), and both need Postgres running; payments, cards and recon need
# ledger account ids (service-env); AML needs Kafka's topics and ACLs
# (kafka-init). So Postgres and OpenBao come up first, then the logins and
# migrations, then the core and card services, Kafka and AML, then the edge.
# Services that call each other dial lazily, so they start together. The
# jobs' images are built last, so `make smoke` (and docker compose run) does
# not wait for a build.
up: secrets certs ## Start the whole platform: core, cards, Kafka + AML, edge; build the jobs (docs/runbooks/services.md)
	docker compose --profile core up -d --wait postgres openbao
	@$(MAKE) --no-print-directory migrate service-env
	docker compose --profile core --profile cards up -d --build ledger customers payments rail cards cardnet
	@$(MAKE) --no-print-directory services-ready cards-ready
	@$(MAKE) --no-print-directory kafka-up
	docker compose --profile events up -d --build aml
	@$(MAKE) --no-print-directory ready NAME=aml PORT=$${AML_HTTP_PORT:-8186}
	@$(MAKE) --no-print-directory demo-officer
	docker compose --profile ai up -d --build aml-triage
	@$(MAKE) --no-print-directory ready NAME=aml-triage PORT=$${AML_TRIAGE_HTTP_PORT:-8189}
	@$(MAKE) --no-print-directory edge-up
	@$(MAKE) --no-print-directory jobs-build

# DEMO DATA: puts the realm's demo user compliance1 (its fixed id in
# deploy/keycloak/mizan-staff-realm.json) in the register of who may approve a
# suspicious transaction report, as the register's owner role. In a bank an
# operator does this by hand (docs/design/aml.md, "Who may approve"). Running
# it again changes nothing, so an officer who was revoked stays revoked.
demo-officer: ## Demo data: let the demo user compliance1 approve STRs (make up runs it)
	@docker compose --profile core exec -T postgres psql -U postgres -d aml -qX -v ON_ERROR_STOP=1 \
	  -c "SET ROLE mizan_aml_owner" \
	  -c "INSERT INTO aml.compliance_officers (actor) VALUES ('user:0198b000-0000-7000-8000-000000000002') ON CONFLICT (actor) DO NOTHING"
	@echo "demo data: compliance1 is in the compliance officer register"

up-core: secrets certs ## Start only the core: Postgres, OpenBao, ledger, customers, payments, the rail (no Kafka, cards, edge)
	docker compose --profile core up -d --wait postgres openbao
	@$(MAKE) --no-print-directory migrate service-env
	docker compose --profile core up -d --build ledger customers payments rail
	@$(MAKE) --no-print-directory services-ready

# The cards service and the card network simulator (profile cards), on a
# running core (cardnet lives in the rail's network namespace).
cards-up: certs ## Start the cards service and the card network simulator (profile cards)
	docker compose --profile core --profile cards up -d --build cards cardnet
	@$(MAKE) --no-print-directory cards-ready

cards-ready:
	@$(MAKE) --no-print-directory ready NAME=cards PORT=$${CARDS_HTTP_PORT:-8187}
	@$(MAKE) --no-print-directory ready NAME=cardnet PORT=$${CARDNET_HTTP_PORT:-8184}

jobs-build: ## Build the batch jobs' images (statements, product, eod, recon)
	docker compose --profile jobs build statements product eod recon

# Batch jobs (profile jobs) against the running stack. Output under bin/statements.
#   make statements ARGS='generate -account <id> -month 2026-12 -out /out'
#   make product-run RUN_DATE=2026-12-21
#   make eod-run ARGS='run -date open -statements-dir /out'
#   make recon-run ARGS='run -date 2026-12-21'
statements: ## Run the statements job: ARGS='generate -account ID -month YYYY-MM -out /out'
	@mkdir -p bin/statements
	docker compose --profile jobs run --rm --build statements $(ARGS)

product-run: ## Run the product engine for RUN_DATE (default today, Asia/Dubai) over deploy/product/book.json
	docker compose --profile jobs run --rm --build -e RUN_DATE=$(RUN_DATE) product

eod-run: eod-login ## Run the end-of-day orchestrator: ARGS='run -date open -statements-dir /out' (default)
	@mkdir -p bin/statements
	docker compose --profile jobs run --rm --build eod $(or $(ARGS),run -date open -statements-dir /out)

recon-run: ## Run reconciliation: ARGS='run -date YYYY-MM-DD' (or show, suspense list, ...)
	docker compose --profile jobs run --rm --build recon $(ARGS)

# End-to-end smoke against `make up` (docs/runbooks/services.md, "The smoke
# test"). deploy/smoke runs in the pinned Go container inside the rail's
# network namespace, where the rail's and the card network's control APIs
# listen (loopback only) and the compose network's names resolve. It
# presents, for each call, the certificate of the service that would make it
# in production. Then the jobs, as docker compose run would in production:
# eod for the business day the smoke paid in, which runs the product engine
# over the smoke's book (bin/smoke/book.json: one Wakala contract, which
# accrues profit that day) and then closes the day; recon for that day;
# statements for the last month that is over. Then deploy/smoke checks their
# output and the accrual in the ledger. Each step prints its result; any
# mismatch fails the target.
SMOKE_BASE = docker run --rm --network "container:$$(docker compose --profile core ps -q rail)" \
	  -v "$(CURDIR)":/src:ro -w /src -v "$(CURDIR)/.certs:/certs:ro" \
	  -v "$(CURDIR)/bin/smoke:/state" -v "$(CURDIR)/bin/statements:/statements:ro" \
	  -v "$(CURDIR)/.secrets/customers_database_url:/run/secrets/customers_database_url:ro" \
	  -v "$(CURDIR)/.secrets/cards_database_url:/run/secrets/cards_database_url:ro" \
	  -v "$(CURDIR)/.secrets/openbao_cards_token:/run/secrets/openbao_cards_token:ro" \
	  -v "$(CURDIR)/.secrets/customer_idp_rsa.key:/run/secrets/demo/customer_idp_rsa.key:ro" \
	  -v mizan-gomod:/go/pkg/mod -v mizan-gocache:/root/.cache/go-build \
	  --env-file .secrets/payments.env --env-file .secrets/cards.env \
	  -e PAYEE_COOLING_OFF=$(PAYEE_COOLING_OFF) -e LEDGER_DAY_CLOSE_MANUAL -e LEDGER_DAY_CLOSE_EVERY -e GOFLAGS=-buildvcs=false
SMOKE = $(SMOKE_BASE) $(GO_IMAGE) go run ./deploy/smoke
JOB = docker compose --profile jobs run --rm --no-deps -T
smoke: ## Smoke the whole platform: payments, rail, AML over Kafka, cards, eod, recon, statements
	@mkdir -p bin/smoke bin/statements && rm -f bin/smoke/*
	@$(SMOKE) run
	@. bin/smoke/state.env && \
	  printf "\n== %s\n" "eod run -date $$SMOKE_DATE (job)" && \
	  { PRODUCT_BOOK=./bin/smoke/book.json $(JOB) eod run -date "$$SMOKE_DATE" -statements-dir /out > bin/smoke/eod.json 2> bin/smoke/eod.log || \
	    { cat bin/smoke/eod.json bin/smoke/eod.log; echo "smoke: FAILED: eod run"; exit 1; }; } && \
	  echo "eod: done" && \
	  printf "\n== %s\n" "recon run -date $$SMOKE_DATE (job)" && \
	  { $(JOB) recon run -date "$$SMOKE_DATE" > bin/smoke/recon.json 2> bin/smoke/recon.log || \
	    { cat bin/smoke/recon.log; echo "smoke: FAILED: recon run"; exit 1; }; } && \
	  echo "recon: done" && \
	  printf "\n== %s\n" "statements generate -month $$SMOKE_MONTH (job)" && \
	  { $(JOB) statements generate -account "$$SMOKE_ACCOUNT" -month "$$SMOKE_MONTH" -format both -out /out > bin/smoke/statements.log 2>&1 && \
	    $(JOB) statements verify "/out/$$SMOKE_MONTH-$$SMOKE_ACCOUNT.json" >> bin/smoke/statements.log 2>&1 || \
	    { cat bin/smoke/statements.log; echo "smoke: FAILED: statements"; exit 1; }; } && \
	  echo "statements: done"
	@$(SMOKE) verify

# Kafka (profile events, docs/runbooks/kafka.md). `make up` runs kafka-up;
# `make up-core` leaves the broker (about 0.7 GB) out.
kafka-up: certs ## Start Kafka (KRaft, TLS, ACLs), then create the topics and ACLs
	docker compose --profile events up -d --wait kafka
	@$(MAKE) --no-print-directory kafka-init

kafka-init: ## Create the topics and the per-service ACLs (idempotent)
	docker compose --profile events exec -T kafka /bin/sh -s < deploy/kafka/init.sh

triage-live: ## The AML triage worker on DeepSeek (needs .secrets/deepseek_api_key, which you create; capped by TRIAGE_DAILY_CALLS, default 50)
	@test -s .secrets/deepseek_api_key || { echo "triage-live: create .secrets/deepseek_api_key (one line, mode 600) first"; exit 1; }
	docker compose -f compose.yaml -f deploy/ai/compose.deepseek.yaml --profile ai up -d aml-triage
	@$(MAKE) --no-print-directory ready NAME=aml-triage PORT=$${AML_TRIAGE_HTTP_PORT:-8189}

triage-fake: ## Back to the fake model (no network, no key)
	docker compose --profile ai up -d --force-recreate aml-triage

kafka-ui: certs ## Kafka UI on http://127.0.0.1:8090 (read-only, after make up): topics, messages decoded, consumer groups
	@umask 077; cat .certs/kafkaui.key .certs/kafkaui.crt > .certs/kafkaui.pem
	@$(MAKE) --no-print-directory kafka-init >/dev/null
	docker compose --profile kafka-ui up -d kafka-ui
	@echo "kafka-ui: http://127.0.0.1:$${KAFKA_UI_PORT:-8090} (read-only)"

kafka-check: ## Prove the broker's TLS and ACLs (denied writes, wrong group, no cert, wrong CA, TLS 1.2)
	@deploy/kafka/check.sh

# Edge (profile edge, docs/runbooks/edge.md): Kong DB-less in front of the
# gRPC services, Keycloak for staff. `make up` runs edge-up last. Kong's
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

services-ready: ## Wait until the ledger, customers, payments and the rail answer /readyz (cards-ready: cards and cardnet)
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
	docker compose --profile core --profile cards --profile jobs --profile events --profile ai --profile kafka-ui --profile edge down $(if $(V),-v)

# The logins' passwords (migrate, and the ledger runtime's app login) live in
# .secrets/, not in the bootstrap SQL, so they are set (or rotated) here
# through the container's local socket.
ledger-login: secrets
	@(printf '\\set pw '; cat .secrets/ledger_migrate_password; \
	  echo "ALTER ROLE mizan_ledger_migrate PASSWORD :'pw';"; \
	  printf '\\set pw '; cat .secrets/ledger_app_password; \
	  echo "ALTER ROLE mizan_ledger_app_login PASSWORD :'pw';"; \
	  printf '\\set pw '; cat .secrets/ledger_publisher_password; \
	  echo "ALTER ROLE mizan_ledger_publisher_login PASSWORD :'pw';") \
	  | docker compose --profile core exec -T postgres psql -U postgres -qX -v ON_ERROR_STOP=1

customers-login: secrets
	@(printf '\\set pw '; cat .secrets/customers_migrate_password; \
	  echo "ALTER ROLE mizan_customers_migrate PASSWORD :'pw';"; \
	  printf '\\set pw '; cat .secrets/customers_app_password; \
	  echo "ALTER ROLE mizan_customers_app_login PASSWORD :'pw';"; \
	  printf '\\set pw '; cat .secrets/customers_publisher_password; \
	  echo "ALTER ROLE mizan_customers_publisher_login PASSWORD :'pw';") \
	  | docker compose --profile core exec -T postgres psql -U postgres -qX -v ON_ERROR_STOP=1

payments-login: secrets
	@(printf '\\set pw '; cat .secrets/payments_migrate_password; \
	  echo "ALTER ROLE mizan_payments_migrate PASSWORD :'pw';"; \
	  printf '\\set pw '; cat .secrets/payments_app_password; \
	  echo "ALTER ROLE mizan_payments_app_login PASSWORD :'pw';"; \
	  printf '\\set pw '; cat .secrets/payments_publisher_password; \
	  echo "ALTER ROLE mizan_payments_publisher_login PASSWORD :'pw';") \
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

# aml, cards and recon: the migrate and app logins (roles from
# deploy/postgres/init). recon also reads payments as a per-environment
# login in mizan_payments_reader (10-recon-roles.sql says so), created here.
# login_pair SERVICE
define login_pair
	@(printf '\\set pw '; cat .secrets/$(1)_migrate_password; \
	  echo "ALTER ROLE mizan_$(1)_migrate PASSWORD :'pw';"; \
	  printf '\\set pw '; cat .secrets/$(1)_app_password; \
	  echo "ALTER ROLE mizan_$(1)_app_login PASSWORD :'pw';") \
	  | docker compose --profile core exec -T postgres psql -U postgres -qX -v ON_ERROR_STOP=1
endef
aml-login: secrets
	$(call login_pair,aml)
	@(printf '\\set pw '; cat .secrets/aml_triage_password; \
	  echo "ALTER ROLE mizan_aml_triage_login PASSWORD :'pw';") \
	  | docker compose --profile core exec -T postgres psql -U postgres -qX -v ON_ERROR_STOP=1
cards-login: secrets
	$(call login_pair,cards)
	@(printf '\\set pw '; cat .secrets/cards_publisher_password; \
	  echo "ALTER ROLE mizan_cards_publisher_login PASSWORD :'pw';") \
	  | docker compose --profile core exec -T postgres psql -U postgres -qX -v ON_ERROR_STOP=1
recon-login: secrets
	$(call login_pair,recon)

SERVICE_LOGINS := ledger-login customers-login payments-login eod-login aml-login cards-login recon-login
migrate: $(SERVICE_LOGINS) ## Apply every service's migrations (ledger, customers, payments, eod, aml, cards, recon), each as its owner role over TLS
	@$(GOOSE_LEDGER) up
	@$(GOOSE_CUSTOMERS) up
	@$(GOOSE_PAYMENTS) up
	@$(GOOSE_EOD) up
	@$(call goose,aml) up
	@$(call goose,cards) up
	@$(call goose,recon) up

migrate-status: $(SERVICE_LOGINS) ## Show which migrations the local stack has
	@$(GOOSE_LEDGER) status
	@$(GOOSE_CUSTOMERS) status
	@$(GOOSE_PAYMENTS) status
	@$(GOOSE_EOD) status
	@$(call goose,aml) status
	@$(call goose,cards) status
	@$(call goose,recon) status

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

# The narrated demo of the whole platform against `make up`
# (docs/runbooks/services.md, "The demo"): the smoke's code (deploy/smoke
# demo, demo-finish) in the same container, plus the files a client of the
# edge holds: the customer identity provider's signing key and the mobile
# app's API key (customer tokens through Kong), and the staff people's
# Keycloak passwords and TOTP secrets with the scripted-check client's
# secret (staff tokens). Between the two halves, the eod and recon jobs for
# the business day it paid in, as in make smoke.
DEMO_SECRETS := kong_key_mobile_app keycloak_edge_check_secret \
	$(foreach u,analyst1 compliance1 ops1 supervisor1,keycloak_$(u)_password keycloak_$(u)_totp)
DEMO = $(SMOKE_BASE) $(foreach f,$(DEMO_SECRETS),-v "$(CURDIR)/.secrets/$(f):/run/secrets/demo/$(f):ro") \
	  $(GO_IMAGE) go run ./deploy/smoke
.PHONY: demo-full
demo-full: ## Narrated demo of the whole platform on make up: onboarding, maker-checker, payments, rail, cards, AML, eod, recon, a refusal
	@mkdir -p bin/smoke bin/statements && rm -f bin/smoke/*
	@$(DEMO) demo
	@. bin/smoke/state.env && \
	  echo "    > eod run -date $$SMOKE_DATE (the end-of-day job, docker compose run)" && \
	  { $(JOB) eod run -date "$$SMOKE_DATE" -statements-dir /out > bin/smoke/eod.json 2> bin/smoke/eod.log || \
	    { cat bin/smoke/eod.json bin/smoke/eod.log; echo "demo: FAILED: eod run"; exit 1; }; } && \
	  echo "    > recon run -date $$SMOKE_DATE (the reconciliation job, docker compose run)" && \
	  { $(JOB) recon run -date "$$SMOKE_DATE" > bin/smoke/recon.json 2> bin/smoke/recon.log || \
	    { cat bin/smoke/recon.log; echo "demo: FAILED: recon run"; exit 1; }; }
	@$(DEMO) demo-finish
	@echo && echo "demo: done. The jobs' reports are in bin/smoke/ (eod.json, recon.json)."
