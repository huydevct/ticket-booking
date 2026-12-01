SHELL := /usr/bin/env bash
.SHELLFLAGS := -eu -o pipefail -c
.DEFAULT_GOAL := help
MAKEFLAGS += --no-print-directory

# ---------------------------------------------------------------------------
# Config — override in .env (copy from .env.example) or on the command line,
# e.g. `make run SERVICE=payment`.
# ---------------------------------------------------------------------------
-include .env

POSTGRES_USER     ?= booking
POSTGRES_PASSWORD ?= booking
POSTGRES_DB       ?= booking
POSTGRES_PORT     ?= 5432
DB_URL            ?= postgres://$(POSTGRES_USER):$(POSTGRES_PASSWORD)@localhost:$(POSTGRES_PORT)/$(POSTGRES_DB)?sslmode=disable

SERVICE        ?= booking
MIGRATIONS_DIR := services/$(SERVICE)/migrations

# Pinned tool versions — bump deliberately, never "latest".
GOLANGCI_LINT_VERSION := v2.15.0
GOOSE_VERSION         := v3.30.2
SQLC_VERSION          := v1.31.1

# Tools are installed per-project into ./bin so every machine/CI uses the same versions.
BIN_DIR := $(CURDIR)/bin
export PATH := $(BIN_DIR):$(PATH)

GOLANGCI_LINT := $(BIN_DIR)/golangci-lint
GOOSE         := $(BIN_DIR)/goose
SQLC          := $(BIN_DIR)/sqlc

# All Go modules in the workspace (go.work).
MODULES := $(shell go list -m -f '{{.Dir}}' 2>/dev/null)

# ---------------------------------------------------------------------------
##@ General
# ---------------------------------------------------------------------------
.PHONY: help
help: ## Show this help
	@awk 'BEGIN {FS = ":.*##"; printf "Usage: make \033[36m<target>\033[0m\n"} \
		/^[a-zA-Z0-9_-]+:.*?##/ { printf "  \033[36m%-16s\033[0m %s\n", $$1, $$2 } \
		/^##@/ { printf "\n\033[1m%s\033[0m\n", substr($$0, 5) }' $(MAKEFILE_LIST)

# ---------------------------------------------------------------------------
##@ Tools
# ---------------------------------------------------------------------------
# Stamp files (bin/.name-version) make tools reinstall automatically when a version is bumped.
$(BIN_DIR)/.golangci-lint-$(GOLANGCI_LINT_VERSION):
	@mkdir -p $(BIN_DIR) && rm -f $(BIN_DIR)/.golangci-lint-*
	curl -sSfL https://raw.githubusercontent.com/golangci/golangci-lint/HEAD/install.sh | sh -s -- -b $(BIN_DIR) $(GOLANGCI_LINT_VERSION)
	@touch $@

$(BIN_DIR)/.goose-$(GOOSE_VERSION):
	@mkdir -p $(BIN_DIR) && rm -f $(BIN_DIR)/.goose-*
	GOBIN=$(BIN_DIR) go install github.com/pressly/goose/v3/cmd/goose@$(GOOSE_VERSION)
	@touch $@

$(BIN_DIR)/.sqlc-$(SQLC_VERSION):
	@mkdir -p $(BIN_DIR) && rm -f $(BIN_DIR)/.sqlc-*
	GOBIN=$(BIN_DIR) go install github.com/sqlc-dev/sqlc/cmd/sqlc@$(SQLC_VERSION)
	@touch $@

.PHONY: tools
tools: $(BIN_DIR)/.golangci-lint-$(GOLANGCI_LINT_VERSION) $(BIN_DIR)/.goose-$(GOOSE_VERSION) $(BIN_DIR)/.sqlc-$(SQLC_VERSION) ## Install pinned dev tools into ./bin

# ---------------------------------------------------------------------------
##@ Local infrastructure (docker compose)
# ---------------------------------------------------------------------------
.PHONY: up
up: ## Start Postgres, Valkey, Redpanda (+ Console) and wait until healthy
	docker compose up -d --wait

.PHONY: down
down: ## Stop containers (keep data)
	docker compose down

.PHONY: nuke
nuke: ## Stop containers AND delete all local data volumes
	docker compose down -v

.PHONY: ps
ps: ## Show container status
	docker compose ps

.PHONY: logs
logs: ## Follow container logs (make logs s=redpanda)
	docker compose logs -f $(s)

.PHONY: psql
psql: ## Open psql shell to the local database
	docker compose exec postgres psql -U $(POSTGRES_USER) -d $(POSTGRES_DB)

# ---------------------------------------------------------------------------
##@ Development
# ---------------------------------------------------------------------------
SERVICE_ENV := services/$(SERVICE)/.env

.PHONY: run
run: ## Run a service API with services/<svc>/.env (make run SERVICE=booking)
	@test -f $(SERVICE_ENV) || (echo "missing $(SERVICE_ENV) — run: cp $(SERVICE_ENV).example $(SERVICE_ENV)" && exit 1)
	set -a && . ./$(SERVICE_ENV) && set +a && go run ./services/$(SERVICE)/cmd/api

.PHONY: generate
generate: $(BIN_DIR)/.sqlc-$(SQLC_VERSION) ## Generate code (sqlc) for a service
	cd services/$(SERVICE) && $(SQLC) generate

.PHONY: promote-admin
promote-admin: ## Give a registered user the admin role (make promote-admin email=you@example.com)
	@test -n "$(email)" || (echo "usage: make promote-admin email=<email>" && exit 1)
	@# SQL goes through stdin because psql does not interpolate :'variables' in -c commands.
	echo "UPDATE users SET role = 'admin', updated_at = now() WHERE email = lower(:'email') RETURNING email, role;" | \
		docker compose exec -T postgres psql -U $(POSTGRES_USER) -d $(POSTGRES_DB) -v ON_ERROR_STOP=1 -v email="$(email)"

.PHONY: build
build: ## Compile all modules (output discarded; see build-bin for binaries)
	@for m in $(MODULES); do echo "==> build $$m"; (cd $$m && go build -o /dev/null ./...); done

.PHONY: build-bin
build-bin: ## Build a service binary into ./dist (make build-bin SERVICE=booking)
	@mkdir -p dist
	CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o dist/$(SERVICE)-api ./services/$(SERVICE)/cmd/api
	@echo "built dist/$(SERVICE)-api"

.PHONY: tidy
tidy: ## go mod tidy for every module
	@for m in $(MODULES); do echo "==> tidy $$m"; (cd $$m && go mod tidy); done

.PHONY: fmt
fmt: $(BIN_DIR)/.golangci-lint-$(GOLANGCI_LINT_VERSION) ## Format code (gofumpt + goimports)
	@for m in $(MODULES); do echo "==> fmt $$m"; (cd $$m && $(GOLANGCI_LINT) fmt --config $(CURDIR)/.golangci.yml ./...); done

.PHONY: lint
lint: $(BIN_DIR)/.golangci-lint-$(GOLANGCI_LINT_VERSION) ## Run golangci-lint on every module
	@for m in $(MODULES); do echo "==> lint $$m"; (cd $$m && $(GOLANGCI_LINT) run --config $(CURDIR)/.golangci.yml ./...); done

.PHONY: test
test: ## Run all tests (unit + integration + e2e; needs Docker) with race detector
	@for m in $(MODULES); do echo "==> test $$m"; (cd $$m && go test -race -count=1 ./...); done

.PHONY: test-unit
test-unit: ## Run unit tests only (-short skips tests that need Docker)
	@for m in $(MODULES); do echo "==> test-unit $$m"; (cd $$m && go test -race -count=1 -short ./...); done

.PHONY: cover
cover: ## Run tests with coverage report (coverage/<module>.out)
	@mkdir -p coverage
	@for m in $(MODULES); do \
		name=$$(basename $$m); echo "==> cover $$name"; \
		(cd $$m && go test -race -count=1 -covermode=atomic -coverpkg=./... -coverprofile=$(CURDIR)/coverage/$$name.out ./...); \
		go tool cover -func=coverage/$$name.out | tail -1; \
	done

.PHONY: check
check: lint test ## What CI runs: lint + test

# ---------------------------------------------------------------------------
##@ Database migrations (goose) — SERVICE=booking by default
# ---------------------------------------------------------------------------
GOOSE_ENV := GOOSE_DRIVER=postgres GOOSE_DBSTRING="$(DB_URL)" GOOSE_MIGRATION_DIR=$(MIGRATIONS_DIR)

.PHONY: migrate-up
migrate-up: $(BIN_DIR)/.goose-$(GOOSE_VERSION) ## Apply all pending migrations
	$(GOOSE_ENV) $(GOOSE) up

.PHONY: migrate-down
migrate-down: $(BIN_DIR)/.goose-$(GOOSE_VERSION) ## Roll back the latest migration
	$(GOOSE_ENV) $(GOOSE) down

.PHONY: migrate-status
migrate-status: $(BIN_DIR)/.goose-$(GOOSE_VERSION) ## Show migration status
	$(GOOSE_ENV) $(GOOSE) status

.PHONY: migrate-create
migrate-create: $(BIN_DIR)/.goose-$(GOOSE_VERSION) ## Create a SQL migration (make migrate-create name=create_events)
	@test -n "$(name)" || (echo "usage: make migrate-create name=<snake_case_name>" && exit 1)
	$(GOOSE_ENV) $(GOOSE) -s create $(name) sql

# ---------------------------------------------------------------------------
##@ Load testing (k6 in Docker) — WIPES the local database
# ---------------------------------------------------------------------------
strategy ?= conditional

.PHONY: loadtest
loadtest: build-bin ## Seat contention test: make loadtest strategy=conditional|pessimistic|redis [USERS=5000 SEATS=100]
	./loadtest/run.sh $(strategy)

.PHONY: loadtest-all
loadtest-all: build-bin ## Run the seat contention test for all three strategies
	@for s in conditional pessimistic redis; do ./loadtest/run.sh $$s; done

.PHONY: run-worker
run-worker: ## Run the background worker with services/<svc>/.env
	@test -f $(SERVICE_ENV) || (echo "missing $(SERVICE_ENV) — run: cp $(SERVICE_ENV).example $(SERVICE_ENV)" && exit 1)
	set -a && . ./$(SERVICE_ENV) && set +a && go run ./services/$(SERVICE)/cmd/worker

# ---------------------------------------------------------------------------
##@ Cleanup
# ---------------------------------------------------------------------------
.PHONY: clean
clean: ## Remove build/coverage artifacts (keeps ./bin tools)
	rm -rf coverage dist
