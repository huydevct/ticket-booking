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
SERVICE        ?= booking
# Every service owns its database, named after the service (booking, payment).
DB_NAME        ?= $(SERVICE)
DB_URL         ?= postgres://$(POSTGRES_USER):$(POSTGRES_PASSWORD)@localhost:$(POSTGRES_PORT)/$(DB_NAME)?sslmode=disable
MIGRATIONS_DIR := services/$(SERVICE)/migrations

# Pinned tool versions — bump deliberately, never "latest".
GOLANGCI_LINT_VERSION := v2.15.0
GOOSE_VERSION         := v3.30.2
SQLC_VERSION          := v1.31.1
BUF_VERSION           := v1.75.0
PROTOC_GEN_GO_VERSION := v1.36.12
PROTOC_GEN_GO_GRPC_VERSION := v1.6.2

# Tools are installed per-project into ./bin so every machine/CI uses the same versions.
BIN_DIR := $(CURDIR)/bin
export PATH := $(BIN_DIR):$(PATH)

GOLANGCI_LINT := $(BIN_DIR)/golangci-lint
GOOSE         := $(BIN_DIR)/goose
SQLC          := $(BIN_DIR)/sqlc
BUF           := $(BIN_DIR)/buf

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

$(BIN_DIR)/.buf-$(BUF_VERSION):
	@mkdir -p $(BIN_DIR) && rm -f $(BIN_DIR)/.buf-*
	GOBIN=$(BIN_DIR) go install github.com/bufbuild/buf/cmd/buf@$(BUF_VERSION)
	@touch $@

$(BIN_DIR)/.protoc-gen-go-$(PROTOC_GEN_GO_VERSION):
	@mkdir -p $(BIN_DIR) && rm -f $(BIN_DIR)/.protoc-gen-go-v*
	GOBIN=$(BIN_DIR) go install google.golang.org/protobuf/cmd/protoc-gen-go@$(PROTOC_GEN_GO_VERSION)
	@touch $@

$(BIN_DIR)/.protoc-gen-go-grpc-$(PROTOC_GEN_GO_GRPC_VERSION):
	@mkdir -p $(BIN_DIR) && rm -f $(BIN_DIR)/.protoc-gen-go-grpc-*
	GOBIN=$(BIN_DIR) go install google.golang.org/grpc/cmd/protoc-gen-go-grpc@$(PROTOC_GEN_GO_GRPC_VERSION)
	@touch $@

PROTO_TOOLS := $(BIN_DIR)/.buf-$(BUF_VERSION) $(BIN_DIR)/.protoc-gen-go-$(PROTOC_GEN_GO_VERSION) $(BIN_DIR)/.protoc-gen-go-grpc-$(PROTOC_GEN_GO_GRPC_VERSION)

.PHONY: tools
tools: $(BIN_DIR)/.golangci-lint-$(GOLANGCI_LINT_VERSION) $(BIN_DIR)/.goose-$(GOOSE_VERSION) $(BIN_DIR)/.sqlc-$(SQLC_VERSION) $(PROTO_TOOLS) ## Install pinned dev tools into ./bin

# ---------------------------------------------------------------------------
##@ Local infrastructure (docker compose)
# ---------------------------------------------------------------------------
.PHONY: up
up: ## Start Postgres, Valkey, Redpanda (+ Console) and wait until healthy
	docker compose up -d --wait

.PHONY: down
down: ## Stop containers (keep data), observability stack included
	docker compose --profile obs down

.PHONY: nuke
nuke: ## Stop containers AND delete all local data volumes
	docker compose --profile obs down -v

.PHONY: ps
ps: ## Show container status
	docker compose ps

.PHONY: logs
logs: ## Follow container logs (make logs s=redpanda)
	docker compose logs -f $(s)

.PHONY: psql
psql: ## Open psql on a service database (make psql SERVICE=payment)
	docker compose exec postgres psql -U $(POSTGRES_USER) -d $(DB_NAME)

.PHONY: db-create
db-create: ## Create the service database if missing (make db-create SERVICE=payment)
	@docker compose exec -T postgres psql -U $(POSTGRES_USER) -d postgres -tAc \
		"SELECT 1 FROM pg_database WHERE datname = '$(DB_NAME)'" | grep -q 1 \
		&& echo "database $(DB_NAME) exists" \
		|| docker compose exec -T postgres createdb -U $(POSTGRES_USER) $(DB_NAME)

# ---------------------------------------------------------------------------
##@ Observability (Prometheus, Tempo, Grafana — compose profile "obs")
# ---------------------------------------------------------------------------
PROMETHEUS_IMAGE := prom/prometheus:v3.8.0
PROM_DIR         := $(CURDIR)/compose/observability/prometheus

.PHONY: obs-up
obs-up: ## Start the infrastructure plus Prometheus :19090, Tempo :4318, Grafana http://localhost:3000
	docker compose --profile obs up -d --wait
	@echo "Grafana: http://localhost:3000 — set OTEL_EXPORTER_OTLP_ENDPOINT=http://localhost:4318 in services/*/.env to send traces"

.PHONY: obs-down
obs-down: ## Stop only the observability stack (keep its data)
	docker compose --profile obs stop prometheus tempo grafana

.PHONY: obs-reload
obs-reload: ## Reload Prometheus config and rules after editing compose/observability/prometheus
	curl -fsS -X POST http://localhost:$${PROMETHEUS_PORT:-19090}/-/reload && echo reloaded

.PHONY: rules-test
rules-test: ## Check the Prometheus config and unit-test the SLO / alert rules with promtool
	docker run --rm -v $(PROM_DIR):/etc/prometheus:ro --entrypoint promtool $(PROMETHEUS_IMAGE) check config /etc/prometheus/prometheus.yml
	docker run --rm -v $(PROM_DIR):/etc/prometheus:ro --entrypoint promtool $(PROMETHEUS_IMAGE) test rules /etc/prometheus/tests/slo_test.yml

# ---------------------------------------------------------------------------
##@ Development
# ---------------------------------------------------------------------------
SERVICE_ENV := services/$(SERVICE)/.env

.PHONY: run
run: ## Run a service API with services/<svc>/.env (make run SERVICE=booking|payment|realtime)
	@test -f $(SERVICE_ENV) || (echo "missing $(SERVICE_ENV) — run: cp $(SERVICE_ENV).example $(SERVICE_ENV)" && exit 1)
	set -a && . ./$(SERVICE_ENV) && set +a && go run ./services/$(SERVICE)/cmd/api

.PHONY: generate
generate: $(BIN_DIR)/.sqlc-$(SQLC_VERSION) ## Generate code (sqlc) for a service
	cd services/$(SERVICE) && $(SQLC) generate

.PHONY: proto
proto: $(PROTO_TOOLS) ## Lint .proto files and generate Go code into gen/go
	$(BUF) lint
	$(BUF) generate

.PHONY: proto-breaking
proto-breaking: $(BIN_DIR)/.buf-$(BUF_VERSION) ## Fail if .proto changes break compatibility with main (against=<git ref>)
	$(BUF) breaking --against '.git#branch=$(or $(against),main)'

.PHONY: run-mockbank
run-mockbank: ## Run the mock bank used by the payment service (latency + random failures)
	@test -f services/payment/.env || (echo "missing services/payment/.env — run: cp services/payment/.env.example services/payment/.env" && exit 1)
	set -a && . ./services/payment/.env && set +a && go run ./services/payment/cmd/mockbank

.PHONY: promote-admin
promote-admin: ## Give a registered user the admin role (make promote-admin email=you@example.com)
	@test -n "$(email)" || (echo "usage: make promote-admin email=<email>" && exit 1)
	@# SQL goes through stdin because psql does not interpolate :'variables' in -c commands.
	echo "UPDATE users SET role = 'admin', updated_at = now() WHERE email = lower(:'email') RETURNING email, role;" | \
		docker compose exec -T postgres psql -U $(POSTGRES_USER) -d booking -v ON_ERROR_STOP=1 -v email="$(email)"

.PHONY: build
build: ## Compile all modules (output discarded; see build-bin for binaries)
	@for m in $(MODULES); do echo "==> build $$m"; (cd $$m && go build -o /dev/null ./...); done

.PHONY: build-bin
build-bin: ## Build every binary of a service into ./dist (make build-bin SERVICE=payment -> dist/payment-api, ...)
	@mkdir -p dist
	@for c in services/$(SERVICE)/cmd/*/; do \
		name=$(SERVICE)-$$(basename $$c); \
		CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o dist/$$name ./$$c && echo "built dist/$$name"; \
	done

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

.PHONY: chaos-saga
chaos-saga: ## Kill payment mid-checkout, restart it, verify consistency (uses its own booking_chaos + payment_chaos DBs)
	$(MAKE) build-bin SERVICE=booking
	$(MAKE) build-bin SERVICE=payment
	@echo "==> scenario 1: short outage — the saga re-sends, orders get confirmed"
	cd loadtest/sagachaos && go run . -root $(CURDIR) -down 5s $(ARGS)
	@echo "==> scenario 2: long outage — the saga gives up: orders fail, charges are refunded"
	cd loadtest/sagachaos && go run . -root $(CURDIR) -down 40s $(ARGS)

BENCH ?= .
COUNT ?= 1
BENCHSTAT_VERSION := v0.0.0-20261117185222-4febdb082b2c

.PHONY: bench
bench: ## Go benchmarks of every module (BENCH=regex COUNT=6; save two runs and compare with `make benchstat`)
	@for d in $(MODULES); do (cd $$d && go test -short -run '^$$' -bench '$(BENCH)' -benchmem -count $(COUNT) ./... | { grep -Ev '^(\?|ok|PASS)|no test files' || true; }); done

.PHONY: benchstat
benchstat: ## Compare two benchmark outputs: make benchstat old=old.txt new=new.txt
	go run golang.org/x/perf/cmd/benchstat@$(BENCHSTAT_VERSION) $(old) $(new)

.PHONY: checkout-latency
checkout-latency: ## Measure confirm → confirmed of sequential checkouts + idle DB load (own DBs; ARGS="-orders 100")
	$(MAKE) build-bin SERVICE=booking
	$(MAKE) build-bin SERVICE=payment
	cd loadtest/sagachaos && go run . -root $(CURDIR) -scenario latency -orders 50 $(ARGS)

.PHONY: ws-fanout
ws-fanout: ## Realtime: memory of N WebSocket connections + fan-out latency of one update (needs `make up`; ARGS="-conns 10000")
	$(MAKE) build-bin SERVICE=realtime
	cd loadtest/wsfanout && go run . -root $(CURDIR) $(ARGS)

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
