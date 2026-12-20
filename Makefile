# Every check CI runs can be run locally with the same tool versions.
# Tools are pinned here and run with `go run`, so nothing is installed globally.

GOLANGCI  := go run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.16.0
GOVULN    := go run golang.org/x/vuln/cmd/govulncheck@v1.11.0
GITLEAKS  := go run github.com/zricethezav/gitleaks/v8@v8.30.1
BUF       := go run github.com/bufbuild/buf/cmd/buf@v1.76.0
BASE      ?= origin/develop
PROTO     := $(shell find proto -name '*.proto' 2>/dev/null)

.PHONY: help check lint test vuln secrets-scan proto-lint proto-breaking \
        schema-test concurrency-test secrets certs up down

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

secrets: ## Create local secrets for compose (git-ignored)
	@mkdir -p .secrets && chmod 700 .secrets
	@test -f .secrets/postgres_password || (openssl rand -hex 24 > .secrets/postgres_password && chmod 600 .secrets/postgres_password && echo "created .secrets/postgres_password")

certs: ## Create the local CA and service certificates in .certs/ (FORCE=1 to recreate)
	@scripts/certs.sh

up: secrets certs ## Start the local stack (core profile)
	docker compose --profile core up -d --wait

down: ## Stop the local stack, keep data
	docker compose --profile core down
