# Ticket Booking

[![ci](https://github.com/huydevct/ticket-booking/actions/workflows/ci.yml/badge.svg?branch=main)](https://github.com/huydevct/ticket-booking/actions/workflows/ci.yml)
[![release](https://github.com/huydevct/ticket-booking/actions/workflows/release.yml/badge.svg?branch=main)](https://github.com/huydevct/ticket-booking/actions/workflows/release.yml)

An event ticket booking system written in **Go**, focused on the hard problems of real-world ticketing:
many users competing for the same seat, consistent payments, asynchronous event processing and realtime updates.

> 🚧 Work in progress — see [docs/ROADMAP.md](docs/ROADMAP.md) for progress.

## Features

- Accounts with argon2id passwords, short-lived JWT access tokens and rotating refresh tokens with reuse detection
- Venues, events (draft → published → cancelled) and seat maps, with role-based access (user / admin)
- **Seat holds under contention**: all-or-nothing orders held for 10 minutes, three interchangeable locking strategies (conditional UPDATE, `SELECT … FOR UPDATE`, Valkey lock + fencing token), idempotent `POST /v1/orders`, expiry worker with `SKIP LOCKED`
- **Load tested**: 5,000 simultaneous buyers for 100 seats — 0 double-sold seats for every strategy ([ADR-0005](docs/adr/0005-seat-hold-strategy.md))
- **Payment service over gRPC**: double-entry ledger enforced by the database, idempotent charges, retries with exponential backoff + jitter,
  circuit breaker, deadline propagation, reconciliation against a fault-injecting mock bank — never charges twice ([docs/payments.md](docs/payments.md))
- **Checkout saga over Kafka**: booking orchestrates pay → confirm (or release + refund) with a saga state table and per-step timeouts;
  transactional outbox (no dual writes), idempotent consumers (inbox), retry topic + DLQ, per-order partitioning, W3C trace context carried
  through Kafka headers — survives `kill -9` of the payment service mid-checkout (`make chaos-saga`)
- **Live seat map over WebSocket**: every seat change is published through the outbox and pushed by a stateless realtime service
  (any number of replicas, Kafka fan-out), with per-seat versions, bounded per-client buffers, ping/pong and graceful 1001 shutdown —
  10,000 connections ≈ 350 MiB, one update reaches all of them in < 100 ms ([docs/realtime.md](docs/realtime.md))
- **Flash sales**: a Valkey waiting room admits buyers at a fixed rate and hands out signed admission tokens; per-user token-bucket rate limit
- **Observability**: OpenTelemetry traces across HTTP → SQL → outbox → Kafka → gRPC → bank → WebSocket fan-out (Tempo), RED metrics with
  exemplars linking slow requests to their trace, SLOs with multi-window burn-rate alerts (unit-tested), provisioned Grafana dashboard,
  pprof on internal admin ports ([docs/observability.md](docs/observability.md))
- **Measured optimization**: the outbox relay wakes up on `LISTEN/NOTIFY` instead of waiting for its poll — checkout p50 204 → 35 ms
  ([ADR-0016](docs/adr/0016-outbox-relay-listen-notify.md))
- **Kubernetes**: distroless non-root images, kind cluster with Calico, Kustomize base/overlays, Tilt; CloudNativePG and Redpanda
  operators/charts; schema-gated readiness + migration Jobs, HPA, PDBs, default-deny NetworkPolicies (verified), Pod Security
  `restricted`, measured zero-downtime rollouts ([docs/kubernetes.md](docs/kubernetes.md))
- **CI/CD** on GitHub Actions, thin wrappers around `make` (`make ci` runs the same locally): per-module lint/test/govulncheck,
  buf breaking, hadolint, kubeconform, Trivy; releases push SHA-tagged images to GHCR with an SBOM, signed with cosign keyless,
  and promote them by digest into the GitOps overlay after approval ([docs/ci-cd.md](docs/ci-cd.md))
- **Production at home, GitOps**: k3s single node, Argo CD (app of apps + ApplicationSet, sync waves) syncing `main`, Sealed
  Secrets in git, CloudNativePG continuous backup to Cloudflare R2 with a scripted restore test and a rehearsed full rebuild
  (7 min 51 s from an empty cluster), exposed only through Cloudflare Tunnel (no open port) with Access, WAF and rate limiting
  ([docs/kubernetes.md › Production](docs/kubernetes.md#production-k3s--argo-cd))
- Service-to-service auth with short-lived JWTs, gRPC interceptors (logging, Prometheus metrics, recovery), `buf` lint + breaking-change checks
- RFC 9457 error responses, cursor pagination, request IDs, structured logging, graceful shutdown
- OpenAPI 3 spec with Swagger UI, enforced by contract tests

## Tech stack

Go · gRPC + Protobuf (buf) · PostgreSQL · Valkey · Redpanda (Kafka API) · OpenTelemetry · Prometheus · Tempo · Grafana · Docker · Kubernetes (k3s) · GitHub Actions · Cloudflare

## Quick start

Requirements: Go 1.27+, Docker (Compose v2), make.

```bash
make tools                                                   # install pinned dev tools into ./bin
make up                                                      # start Postgres, Valkey, Redpanda
cp services/booking/.env.example services/booking/.env       # local service config
cp services/payment/.env.example services/payment/.env
cp services/realtime/.env.example services/realtime/.env
make migrate-up && make db-create SERVICE=payment && make migrate-up SERVICE=payment
make run-mockbank                                            # terminal 1: mock bank :9200
make run SERVICE=payment                                     # terminal 2: payment gRPC :9090
make run-worker SERVICE=payment                              # terminal 3: payment worker (Kafka commands, reconciliation)
make run-worker                                              # terminal 4: booking worker (outbox, checkout saga, expiry)
make run                                                     # terminal 5: booking API on http://localhost:8000
make run SERVICE=realtime                                    # terminal 6 (optional): live seat map ws://localhost:8085
```

Then open **http://localhost:8000/docs** (Swagger UI). Run the tests with `make check`.

Or everything in a local Kubernetes cluster: `make k8s-tools && make tilt-up` → http://localhost:30080/docs
(step by step: [docs/deployment.md](docs/deployment.md)).
For traces, metrics and dashboards: `make obs-up`, uncomment `OTEL_EXPORTER_OTLP_ENDPOINT` in the `.env` files, open http://localhost:3000.

Details: [docs/getting-started.md](docs/getting-started.md).

## Documentation

| Document | Contents |
|---|---|
| [Getting started](docs/getting-started.md) | Setup, running the code, running tests, troubleshooting |
| [Deployment runbook](docs/deployment.md) | Step by step with checks: compose, observability stack, images, local Kubernetes, day-2 operations, CI/CD setup and releases, production on k3s + Cloudflare (manual dashboard steps), backups and disaster recovery, shutting everything down phase by phase |
| [API](docs/api.md) | Endpoints, authentication, errors, pagination, Swagger |
| [API flows](docs/api-flows.md) | Step by step: what each endpoint does inside (layers, SQL, transactions, errors) |
| [Payments](docs/payments.md) | Payment service, checkout saga (Kafka commands/events), gRPC API, ledger, bank resilience, reconciliation, mock bank |
| [Realtime & flash sales](docs/realtime.md) | Live seat map (WebSocket protocol, fan-out, backpressure, capacity), waiting room, rate limits |
| [Observability](docs/observability.md) | Traces, metrics, logs, SLOs and alerts, dashboard, slow request → span walkthrough, pprof, benchmarks |
| [CI/CD](docs/ci-cd.md) | Pull request checks, signed releases, promotion to production, caching, local equivalents — and why |
| [Kubernetes](docs/kubernetes.md) | Images, manifests, probes, graceful shutdown, security, data services, Tilt, production (Argo CD, Sealed Secrets, backups, Tunnel) — and why |
| [Database](docs/database.md) | ER diagram, tables, constraints, indexes, queries, locking (booking and payment databases) |
| [Architecture](docs/architecture.md) | Components, layers, data model, key flows |
| [Development](docs/development.md) | Repo layout, Make targets, code/test/migration/API/ADR conventions |
| [Configuration](docs/configuration.md) | Environment variables and ports |
| [ADRs](docs/adr/) | Architecture decisions and their rationale |
| [Roadmap](docs/ROADMAP.md) | Phased development plan |
