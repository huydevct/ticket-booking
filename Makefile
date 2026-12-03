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
# Kubernetes (Phase 7). kubectl must stay within one minor version of every cluster it talks to:
# 1.36 covers kind (1.35, deploy/kind/cluster.yaml) and k3s at home (1.37, deploy/k3s/install.sh).
KIND_VERSION          := v0.33.0
KUBECTL_VERSION       := v1.36.7
TILT_VERSION          := 0.37.9
HELM_VERSION          := v3.22.1
# CI (Phase 8): the same versions run locally (`make ci`) and in GitHub Actions.
GOVULNCHECK_VERSION   := v1.10.0
ACTIONLINT_VERSION    := v1.7.12
HADOLINT_VERSION      := v2.15.1
KUBECONFORM_VERSION   := v0.8.0
KUSTOMIZE_VERSION     := v5.8.3
TRIVY_VERSION         := 0.77.0
# Production (Phase 9)
KUBESEAL_VERSION      := 0.41.2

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
	curl -sSfL https://raw.githubusercontent.com/golangci/golangci-lint/$(GOLANGCI_LINT_VERSION)/install.sh | sh -s -- -b $(BIN_DIR) $(GOLANGCI_LINT_VERSION)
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

$(BIN_DIR)/.kind-$(KIND_VERSION):
	@mkdir -p $(BIN_DIR) && rm -f $(BIN_DIR)/.kind-*
	GOBIN=$(BIN_DIR) go install sigs.k8s.io/kind@$(KIND_VERSION)
	@touch $@

$(BIN_DIR)/.kubectl-$(KUBECTL_VERSION):
	@mkdir -p $(BIN_DIR) && rm -f $(BIN_DIR)/.kubectl-*
	curl -sSfLo $(BIN_DIR)/kubectl https://dl.k8s.io/release/$(KUBECTL_VERSION)/bin/linux/amd64/kubectl && chmod +x $(BIN_DIR)/kubectl
	@touch $@

$(BIN_DIR)/.tilt-$(TILT_VERSION):
	@mkdir -p $(BIN_DIR) && rm -f $(BIN_DIR)/.tilt-*
	curl -sSfL https://github.com/tilt-dev/tilt/releases/download/v$(TILT_VERSION)/tilt.$(TILT_VERSION).linux.x86_64.tar.gz | tar -xz -C $(BIN_DIR) tilt
	@touch $@

$(BIN_DIR)/.helm-$(HELM_VERSION):
	@mkdir -p $(BIN_DIR) && rm -f $(BIN_DIR)/.helm-*
	curl -sSfL https://get.helm.sh/helm-$(HELM_VERSION)-linux-amd64.tar.gz | tar -xz -C $(BIN_DIR) --strip-components=1 linux-amd64/helm
	@touch $@

K8S_TOOLS := $(BIN_DIR)/.kind-$(KIND_VERSION) $(BIN_DIR)/.kubectl-$(KUBECTL_VERSION) $(BIN_DIR)/.tilt-$(TILT_VERSION) $(BIN_DIR)/.helm-$(HELM_VERSION) \
	$(BIN_DIR)/.kubeseal-$(KUBESEAL_VERSION)

$(BIN_DIR)/.govulncheck-$(GOVULNCHECK_VERSION):
	@mkdir -p $(BIN_DIR) && rm -f $(BIN_DIR)/.govulncheck-*
	GOBIN=$(BIN_DIR) go install golang.org/x/vuln/cmd/govulncheck@$(GOVULNCHECK_VERSION)
	@touch $@

$(BIN_DIR)/.actionlint-$(ACTIONLINT_VERSION):
	@mkdir -p $(BIN_DIR) && rm -f $(BIN_DIR)/.actionlint-*
	GOBIN=$(BIN_DIR) go install github.com/rhysd/actionlint/cmd/actionlint@$(ACTIONLINT_VERSION)
	@touch $@

$(BIN_DIR)/.hadolint-$(HADOLINT_VERSION):
	@mkdir -p $(BIN_DIR) && rm -f $(BIN_DIR)/.hadolint-*
	curl -sSfLo $(BIN_DIR)/hadolint https://github.com/hadolint/hadolint/releases/download/$(HADOLINT_VERSION)/hadolint-linux-x86_64 && chmod +x $(BIN_DIR)/hadolint
	@touch $@

$(BIN_DIR)/.kubeconform-$(KUBECONFORM_VERSION):
	@mkdir -p $(BIN_DIR) && rm -f $(BIN_DIR)/.kubeconform-*
	curl -sSfL https://github.com/yannh/kubeconform/releases/download/$(KUBECONFORM_VERSION)/kubeconform-linux-amd64.tar.gz | tar -xz -C $(BIN_DIR) kubeconform
	@touch $@

$(BIN_DIR)/.kustomize-$(KUSTOMIZE_VERSION):
	@mkdir -p $(BIN_DIR) && rm -f $(BIN_DIR)/.kustomize-*
	curl -sSfL https://github.com/kubernetes-sigs/kustomize/releases/download/kustomize%2F$(KUSTOMIZE_VERSION)/kustomize_$(KUSTOMIZE_VERSION)_linux_amd64.tar.gz | tar -xz -C $(BIN_DIR) kustomize
	@touch $@

$(BIN_DIR)/.trivy-$(TRIVY_VERSION):
	@mkdir -p $(BIN_DIR) && rm -f $(BIN_DIR)/.trivy-*
	curl -sSfL https://github.com/aquasecurity/trivy/releases/download/v$(TRIVY_VERSION)/trivy_$(TRIVY_VERSION)_Linux-64bit.tar.gz | tar -xz -C $(BIN_DIR) trivy
	@touch $@

$(BIN_DIR)/.kubeseal-$(KUBESEAL_VERSION):
	@mkdir -p $(BIN_DIR) && rm -f $(BIN_DIR)/.kubeseal-*
	curl -sSfL https://github.com/bitnami-labs/sealed-secrets/releases/download/v$(KUBESEAL_VERSION)/kubeseal-$(KUBESEAL_VERSION)-linux-amd64.tar.gz | tar -xz -C $(BIN_DIR) kubeseal
	@touch $@

CI_TOOLS := $(BIN_DIR)/.govulncheck-$(GOVULNCHECK_VERSION) $(BIN_DIR)/.actionlint-$(ACTIONLINT_VERSION) $(BIN_DIR)/.hadolint-$(HADOLINT_VERSION) \
	$(BIN_DIR)/.kubeconform-$(KUBECONFORM_VERSION) $(BIN_DIR)/.kustomize-$(KUSTOMIZE_VERSION) $(BIN_DIR)/.trivy-$(TRIVY_VERSION)

.PHONY: tools
tools: $(BIN_DIR)/.golangci-lint-$(GOLANGCI_LINT_VERSION) $(BIN_DIR)/.goose-$(GOOSE_VERSION) $(BIN_DIR)/.sqlc-$(SQLC_VERSION) $(PROTO_TOOLS) ## Install pinned dev tools into ./bin

.PHONY: k8s-tools
k8s-tools: $(K8S_TOOLS) ## Install kind, kubectl, tilt, helm and kubeseal into ./bin

.PHONY: kustomize-tool
kustomize-tool: $(BIN_DIR)/.kustomize-$(KUSTOMIZE_VERSION) # only kustomize (release.yml › promote)

.PHONY: ci-tools
ci-tools: $(CI_TOOLS) ## Install govulncheck, actionlint, hadolint, kubeconform, kustomize, trivy into ./bin

# ---------------------------------------------------------------------------
##@ Local infrastructure (docker compose)
# ---------------------------------------------------------------------------
.PHONY: up
up: ## Start Postgres, Valkey, Redpanda (+ Console) and wait until healthy
	docker compose up -d --wait

.PHONY: down
down: ## Stop containers (keep data), observability stack and app containers included
	docker compose --profile obs --profile app down

.PHONY: nuke
nuke: ## Stop containers AND delete all local data volumes
	docker compose --profile obs --profile app down -v

.PHONY: app-up
app-up: ## The whole system in containers, one command: API http://localhost:8000/docs, WebSocket :8085
	docker compose --profile app up -d --build
	@printf 'waiting for the API'; for i in $$(seq 90); do \
		curl -fs -o /dev/null http://localhost:$(or $(BOOKING_HTTP_PORT),8000)/readyz && { echo; echo "ready: http://localhost:$(or $(BOOKING_HTTP_PORT),8000)/docs — try: make demo"; exit 0; }; \
		printf .; sleep 2; done; echo; docker compose --profile app ps -a; exit 1

.PHONY: demo
demo: ## Two-minute tour through the API: publish an event, two buyers race for a seat, checkout saga (needs app-up)
	API=http://localhost:$(or $(BOOKING_HTTP_PORT),8000) WS=ws://localhost:$(or $(REALTIME_PORT),8085) scripts/demo.sh

.PHONY: demo-gif
demo-gif: ## Record docs/assets/demo.gif of `make demo` with VHS (in Docker; needs app-up)
	docker build -q -t ticket-booking/demo-recorder -f scripts/demo-recorder.Dockerfile scripts >/dev/null
	docker run --rm --network host -v "$(CURDIR):/vhs" -w /vhs --user "$$(id -u):$$(id -g)" -e HOME=/tmp \
		-e PROMOTE="psql -q postgres://$(or $(POSTGRES_USER),booking):$(or $(POSTGRES_PASSWORD),booking)@localhost:$(or $(POSTGRES_PORT),5432)/booking" \
		-e API=http://localhost:$(or $(BOOKING_HTTP_PORT),8000) -e WS=ws://localhost:$(or $(REALTIME_PORT),8085) \
		ticket-booking/demo-recorder scripts/demo.tape

.PHONY: app-down
app-down: ## Stop and remove the app containers (infrastructure and data stay)
	docker compose --profile app rm -sf booking-api booking-worker booking-migrate payment-api payment-worker payment-migrate mockbank realtime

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
	docker run --rm -v $(PROM_DIR):/etc/prometheus:ro --entrypoint promtool $(PROMETHEUS_IMAGE) test rules /etc/prometheus/tests/slo_test.yml /etc/prometheus/tests/ops_test.yml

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
proto-breaking: $(BIN_DIR)/.buf-$(BUF_VERSION) ## Fail if .proto changes break compatibility with main (against=<git ref>, e.g. origin/main)
	$(BUF) breaking --against '.git#ref=$(or $(against),main)'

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
check: lint test ## Lint + all tests (the quick local gate; `make ci` runs everything CI runs)

# ---------------------------------------------------------------------------
##@ CI — what .github/workflows/ci.yml runs (docs/ci-cd.md). MODULES=<dir> limits Go targets to one module.
# ---------------------------------------------------------------------------
# Every kustomization that is deployed somewhere; all of them are validated.
KUSTOMIZATIONS := deploy/k8s/base deploy/k8s/overlays/local deploy/k8s/overlays/prod deploy/k8s/data/local deploy/k8s/data/prod \
	deploy/argocd/bootstrap deploy/argocd/apps $(wildcard deploy/platform/*)
# Schemas: Kubernetes itself (matching the cluster version) + community schemas for the CRDs
# (CloudNativePG), pinned to a commit of the catalog.
KUBECONFORM_K8S := $(patsubst v%,%,$(KUBECTL_VERSION))
# CustomResourceDefinition objects (from third-party installs: Argo CD, cert-manager…) are skipped: no
# JSON schema is published for that kind, and the API server validates them on apply. The custom
# resources themselves (Application, Cluster, SealedSecret…) are validated through CRD_SCHEMAS.
# Downloaded schemas are cached (one download per schema instead of one per resource).
KUBECONFORM_CACHE := $(HOME)/.cache/kubeconform
CRD_SCHEMAS     := https://raw.githubusercontent.com/datreeio/CRDs-catalog/a156431e79b70bc42c4a280a90abc1d5f1045e69/{{.Group}}/{{.ResourceKind}}_{{.ResourceAPIVersion}}.json
# Image scan policy: fail on HIGH/CRITICAL vulnerabilities that have a fix available.
TRIVY_SEVERITY  ?= HIGH,CRITICAL

.PHONY: ci
ci: lint mod-check vuln cover proto-check lint-docker lint-k8s lint-actions images scan ## Everything CI runs on a pull request, locally

.PHONY: vuln
# GOWORK=off: check each module with the versions in its own go.mod — what the Dockerfile ships. In
# workspace mode Go picks the highest version any module asks for, which can hide an old, vulnerable
# dependency of one service behind a newer one required elsewhere.
vuln: $(BIN_DIR)/.govulncheck-$(GOVULNCHECK_VERSION) ## govulncheck every module (as shipped: GOWORK=off): known vulnerabilities in code that is actually called
	@for m in $(MODULES); do echo "==> vuln $$m"; (cd $$m && GOWORK=off govulncheck ./...); done

.PHONY: mod-check
mod-check: ## Fail if a go.mod/go.sum is not tidy outside the workspace (the Docker build uses GOWORK=off)
	@for m in $(MODULES); do echo "==> mod-check $$m"; (cd $$m && GOWORK=off go mod tidy -diff) || exit 1; done

.PHONY: proto-check
proto-check: $(PROTO_TOOLS) ## buf lint + fail if the generated code in gen/go is not up to date
	$(BUF) lint
	$(BUF) generate
	@# Generated files only (go.mod/go.sum of gen/go are not generated); untracked = a new file not committed.
	@changed=$$(git status --porcelain -- ':(glob)gen/go/**/*.pb.go'); \
	if [ -n "$$changed" ]; then echo "$$changed"; echo "gen/go is out of date: run make proto and commit the result"; exit 1; fi

.PHONY: lint-docker
lint-docker: $(BIN_DIR)/.hadolint-$(HADOLINT_VERSION) ## hadolint the Dockerfile
	hadolint Dockerfile

.PHONY: lint-k8s
lint-k8s: $(BIN_DIR)/.kustomize-$(KUSTOMIZE_VERSION) $(BIN_DIR)/.kubeconform-$(KUBECONFORM_VERSION) ## Render every kustomization and validate it against the API schemas (offline from the cluster)
	@mkdir -p $(KUBECONFORM_CACHE)
	@for k in $(KUSTOMIZATIONS); do echo "==> kubeconform $$k"; \
		kustomize build $$k | kubeconform -strict -summary -cache $(KUBECONFORM_CACHE) -kubernetes-version $(KUBECONFORM_K8S) -skip CustomResourceDefinition \
			-schema-location default -schema-location '$(CRD_SCHEMAS)' || exit 1; \
	done

.PHONY: lint-actions
lint-actions: $(BIN_DIR)/.actionlint-$(ACTIONLINT_VERSION) ## actionlint the GitHub workflows (+ shellcheck of run: scripts when installed)
	actionlint

.PHONY: images
images: ## Build the service images (buildx, linux/amd64): ticket-booking/<svc>:$(IMAGE_TAG)
	@for s in $(IMAGES); do \
		docker buildx build --platform linux/amd64 --load --build-arg SERVICE=$$s \
			--build-arg VERSION=$$(git rev-parse --short=12 HEAD) -t ticket-booking/$$s:$(IMAGE_TAG) . || exit 1; \
	done

.PHONY: scan
scan: $(BIN_DIR)/.trivy-$(TRIVY_VERSION) ## Trivy: fail on fixable HIGH/CRITICAL vulnerabilities in the images (build them first: make images)
	@for s in $(IMAGES); do echo "==> trivy ticket-booking/$$s:$(IMAGE_TAG)"; \
		trivy image --quiet --exit-code 1 --ignore-unfixed --severity $(TRIVY_SEVERITY) ticket-booking/$$s:$(IMAGE_TAG) || exit 1; \
	done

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

K6_IMAGE ?= grafana/k6:1.8.3
.PHONY: loadtest-prod
loadtest-prod: ## Moderate traffic against a deployment: make loadtest-prod BASE_URL=https://api.<domain> ADMIN_EMAIL=… ADMIN_PASSWORD=… (or EVENT_ID=…)
	@test -n "$(BASE_URL)" || (echo "usage: make loadtest-prod BASE_URL=https://api.<domain> ADMIN_EMAIL=… ADMIN_PASSWORD=… [RATE=20 BOOK_RATE=2 DURATION=3m]" && exit 1)
	@mkdir -p loadtest/results
	docker run --rm -i --network host --user "$$(id -u):$$(id -g)" -v "$(CURDIR)/loadtest:/loadtest" \
		-e BASE_URL="$(BASE_URL)" -e EVENT_ID="$(EVENT_ID)" -e ADMIN_EMAIL="$(ADMIN_EMAIL)" -e ADMIN_PASSWORD \
		-e RATE="$(or $(RATE),20)" -e BOOK_RATE="$(or $(BOOK_RATE),2)" -e DURATION="$(or $(DURATION),3m)" \
		-e USERS="$(or $(USERS),10)" -e CHECKOUT="$(CHECKOUT)" \
		$(K6_IMAGE) run --summary-export /loadtest/results/prod-summary.json /loadtest/prod.js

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
##@ Kubernetes (kind + Tilt) — docs/kubernetes.md
# ---------------------------------------------------------------------------
KIND_CLUSTER     := ticket-booking
KUBE_CONTEXT     := kind-$(KIND_CLUSTER)
KUBECTL          := $(BIN_DIR)/kubectl --context $(KUBE_CONTEXT)
HELM             := $(BIN_DIR)/helm --kube-context $(KUBE_CONTEXT)
CNPG_CHART_VERSION           := 0.29.2
REDPANDA_CHART_VERSION       := 26.3.1
METRICS_SERVER_CHART_VERSION := 3.14.0
IMAGES           := booking payment realtime
IMAGE_TAG        ?= dev

.PHONY: k8s-up
k8s-up: $(K8S_TOOLS) ## Create the local kind cluster (1 control plane + 2 workers, Calico CNI)
	@kind get clusters 2>/dev/null | grep -qx $(KIND_CLUSTER) || kind create cluster --config deploy/kind/cluster.yaml
	$(KUBECTL) apply --server-side -k deploy/kind/calico >/dev/null
	$(KUBECTL) wait nodes --all --for=condition=Ready --timeout=5m
	@$(KUBECTL) cluster-info | head -1

.PHONY: k8s-down
k8s-down: ## Delete the kind cluster and everything in it
	kind delete cluster --name $(KIND_CLUSTER)

.PHONY: k8s-addons
k8s-addons: $(K8S_TOOLS) ## Install metrics-server, the CloudNativePG operator and Redpanda with Helm (idempotent)
	$(HELM) repo add metrics-server https://kubernetes-sigs.github.io/metrics-server/ --force-update >/dev/null
	$(HELM) repo add cnpg https://cloudnative-pg.github.io/charts --force-update >/dev/null
	$(HELM) repo add redpanda https://charts.redpanda.com --force-update >/dev/null
	$(HELM) upgrade --install metrics-server metrics-server/metrics-server --version $(METRICS_SERVER_CHART_VERSION) \
		--namespace kube-system -f deploy/helm/metrics-server.yaml --wait
	$(HELM) upgrade --install cnpg cnpg/cloudnative-pg --version $(CNPG_CHART_VERSION) \
		--namespace cnpg-system --create-namespace -f deploy/helm/cnpg.yaml --wait
	$(KUBECTL) apply -f deploy/k8s/data/base/namespace.yaml
	$(HELM) upgrade --install redpanda redpanda/redpanda --version $(REDPANDA_CHART_VERSION) \
		--namespace ticket-booking-data -f deploy/helm/redpanda.yaml --wait --timeout 10m

.PHONY: k8s-images
k8s-images: images ## Build the service images and load them into kind
	@for s in $(IMAGES); do kind load docker-image --name $(KIND_CLUSTER) ticket-booking/$$s:$(IMAGE_TAG) || exit 1; done

.PHONY: k8s-deploy
k8s-deploy: k8s-up k8s-addons k8s-images ## Everything without Tilt: add-ons, data services, migrations, services
	$(KUBECTL) apply -k deploy/k8s/data/local
	$(KUBECTL) -n ticket-booking-data wait cluster/pg --for=condition=Ready --timeout=5m
	$(KUBECTL) -n ticket-booking delete job booking-migrate payment-migrate --ignore-not-found # a Job's template is immutable
	$(KUBECTL) apply -k deploy/k8s/overlays/local
	$(KUBECTL) -n ticket-booking wait job/booking-migrate job/payment-migrate --for=condition=Complete --timeout=5m
	@for d in booking-api booking-worker payment-api payment-worker mockbank realtime; do \
		$(KUBECTL) -n ticket-booking rollout status deployment/$$d --timeout=5m || exit 1; done
	@echo "booking API: http://localhost:30080/docs   realtime: ws://localhost:30085"

.PHONY: k8s-validate
k8s-validate: $(K8S_TOOLS) ## Render every kustomization and validate it against the cluster's API (server-side dry run)
	@$(KUBECTL) apply -f deploy/k8s/base/namespace.yaml -f deploy/k8s/data/base/namespace.yaml >/dev/null # dry runs need them
	@for k in deploy/k8s/base deploy/k8s/overlays/local deploy/k8s/data/local; do \
		echo "==> $$k"; $(KUBECTL) kustomize $$k | $(KUBECTL) apply --dry-run=server -f - >/dev/null || exit 1; done

.PHONY: tilt-up
tilt-up: k8s-up ## Create the cluster if needed and start Tilt (UI on http://localhost:10350)
	tilt up --context $(KUBE_CONTEXT)

.PHONY: tilt-down
tilt-down: ## Remove what Tilt deployed (the cluster stays; make k8s-down removes it)
	tilt down --context $(KUBE_CONTEXT)

.PHONY: k8s-netpol-check
k8s-netpol-check: ## Verify the NetworkPolicies: what each workload may and may not reach
	KUBECTL=$(BIN_DIR)/kubectl deploy/scripts/netpol-check.sh --context $(KUBE_CONTEXT)

.PHONY: k8s-psql
k8s-psql: ## psql (as superuser) into a database in the cluster: make k8s-psql SERVICE=payment
	$(KUBECTL) -n ticket-booking-data exec -it pg-1 -c postgres -- psql -d $(DB_NAME)

.PHONY: k8s-seed
k8s-seed: ## Demo data in the cluster: a published event with SEATS seats (EMPTIES the booking tables first)
	$(KUBECTL) -n ticket-booking-data exec -i pg-1 -c postgres -- psql -q -d booking -v users=0 -v seats=$(or $(SEATS),100) < loadtest/seed.sql

.PHONY: k8s-rollout-test
k8s-rollout-test: ## Zero-downtime check: steady traffic through the NodePort while services roll (ARGS="…")
	cd loadtest/rollout && go run . -kubectl "$(BIN_DIR)/kubectl" -context $(KUBE_CONTEXT) $(ARGS)

# Chaos in a running cluster (docs/kubernetes.md › Chaos): kind by default; production with
# CONTEXT=k3s-home API=https://api.<domain>. Creates its own users and event, resets nothing.
SCENARIO ?= payment
.PHONY: k8s-chaos
k8s-chaos: ## Delete pods mid-traffic and check the data: SCENARIO=payment|postgres [CONTEXT=… API=… ARGS="…"]
	cd loadtest/k8schaos && go run . -kubectl "$(BIN_DIR)/kubectl" -context $(or $(CONTEXT),$(KUBE_CONTEXT)) \
		-api $(or $(API),http://localhost:30080) -scenario $(SCENARIO) $(ARGS)

# ---------------------------------------------------------------------------
##@ Production — k3s at home + Argo CD (docs/deployment.md › I). Cloudflare steps are manual.
# ---------------------------------------------------------------------------
PROD_CONTEXT := k3s-home
PROD_KUBECTL := $(BIN_DIR)/kubectl --context $(PROD_CONTEXT)
# Placeholders replaced by `make prod-config` (they are in git until you run it).
PROD_DOMAIN_FILES := deploy/argocd/bootstrap/kustomization.yaml deploy/argocd/bootstrap/ingress.yaml \
	deploy/k8s/overlays/prod/patches/realtime-origins.yaml deploy/k8s/overlays/prod/ingress.yaml
PROD_R2_FILES := deploy/k8s/data/prod/backup/backup.yaml

.PHONY: prod-config
prod-config: ## Put your domain and Cloudflare account ID into the prod manifests: make prod-config DOMAIN=example.org R2_ACCOUNT_ID=…
	@test -n "$(DOMAIN)" -a -n "$(R2_ACCOUNT_ID)" || (echo "usage: make prod-config DOMAIN=<your domain> R2_ACCOUNT_ID=<32-hex account id>" && exit 1)
	@grep -q 'example\.com' $(PROD_DOMAIN_FILES) || (echo "domain already set — edit $(PROD_DOMAIN_FILES) by hand" && exit 1)
	sed -i 's/example\.com/$(DOMAIN)/g' $(PROD_DOMAIN_FILES)
	sed -i 's/R2_ACCOUNT_ID/$(R2_ACCOUNT_ID)/g' $(PROD_R2_FILES)
	@git --no-pager diff --stat -- $(PROD_DOMAIN_FILES) $(PROD_R2_FILES)

.PHONY: argocd-bootstrap
argocd-bootstrap: $(K8S_TOOLS) ## Install Argo CD into k3s-home once; from then on it syncs everything from git (main)
	@# Twice: the first pass creates Argo CD's CRDs; they must be established before anything using them.
	$(PROD_KUBECTL) apply --server-side --force-conflicts -k deploy/argocd/bootstrap || true
	$(PROD_KUBECTL) wait crd/applications.argoproj.io crd/applicationsets.argoproj.io --for=condition=Established --timeout=2m
	$(PROD_KUBECTL) apply --server-side --force-conflicts -k deploy/argocd/bootstrap
	$(PROD_KUBECTL) apply --server-side -f deploy/argocd/root.yaml
	$(PROD_KUBECTL) -n argocd rollout status deployment/argocd-server --timeout=5m

.PHONY: argocd-password
argocd-password: ## Print Argo CD's initial admin password (user: admin) — change it after the first login
	@$(PROD_KUBECTL) -n argocd get secret argocd-initial-admin-secret -o jsonpath='{.data.password}' | base64 -d; echo

.PHONY: argocd-ui
argocd-ui: ## Argo CD UI on http://localhost:8080 without Cloudflare (port-forward)
	$(PROD_KUBECTL) -n argocd port-forward svc/argocd-server 8080:80

.PHONY: seal-secrets
seal-secrets: $(K8S_TOOLS) ## Create the production Secrets as SealedSecrets (NAMES="unit …" to (re)create some)
	CONTEXT=$(PROD_CONTEXT) KUBECTL=$(BIN_DIR)/kubectl KUBESEAL=$(BIN_DIR)/kubeseal NAMES="$(NAMES)" deploy/scripts/seal-secrets.sh

.PHONY: sealed-secrets-key-backup
sealed-secrets-key-backup: ## Export the Sealed Secrets private key to ~/sealed-secrets-key-<date>.yaml (store it offline, then delete it)
	@f=$(HOME)/sealed-secrets-key-$$(date +%Y%m%d).yaml; umask 077; \
	$(PROD_KUBECTL) -n kube-system get secret -l sealedsecrets.bitnami.com/sealed-secrets-key -o yaml > $$f; \
	echo "wrote $$f ($$(grep -c 'tls.key' $$f) key(s)) — copy it to your password manager / offline storage, then: shred -u $$f"

.PHONY: prod-status
prod-status: ## Argo CD applications, pods and backups in production
	$(PROD_KUBECTL) -n argocd get applications
	$(PROD_KUBECTL) get pods -A --field-selector=status.phase!=Succeeded | grep -vE '^kube-system'
	$(PROD_KUBECTL) -n ticket-booking-data get cluster,backups,scheduledbackups

.PHONY: pg-backup-now
pg-backup-now: ## Take a base backup of production PostgreSQL to R2 now
	printf 'apiVersion: postgresql.cnpg.io/v1\nkind: Backup\nmetadata: {name: pg-manual-%s}\nspec: {cluster: {name: pg}, method: plugin, pluginConfiguration: {name: barman-cloud.cloudnative-pg.io}}\n' "$$(date +%Y%m%d%H%M%S)" | \
		$(PROD_KUBECTL) -n ticket-booking-data create -f -
	@echo "follow: $(PROD_KUBECTL) -n ticket-booking-data get backups -w"

.PHONY: pg-restore-test
pg-restore-test: ## Restore the R2 backups into a throw-away cluster pg-restore and compare row counts with pg
	CONTEXT=$(PROD_CONTEXT) KUBECTL=$(BIN_DIR)/kubectl deploy/scripts/pg-restore-test.sh

# ---------------------------------------------------------------------------
##@ Cleanup
# ---------------------------------------------------------------------------
.PHONY: clean
clean: ## Remove build/coverage artifacts (keeps ./bin tools)
	rm -rf coverage dist
