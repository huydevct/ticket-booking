# Ticket Booking

[![ci](https://github.com/huydevct/ticket-booking/actions/workflows/ci.yml/badge.svg?branch=main)](https://github.com/huydevct/ticket-booking/actions/workflows/ci.yml)
[![release](https://github.com/huydevct/ticket-booking/actions/workflows/release.yml/badge.svg?branch=main)](https://github.com/huydevct/ticket-booking/actions/workflows/release.yml)

An event ticket booking system written in **Go**, focused on the hard problems of real-world ticketing:
many users competing for the same seat, payments that must never charge twice, asynchronous processing that survives crashes,
and a seat map that updates live. Every claim below is backed by a test you can run.

![make demo: two buyers race for one seat, the winner pays, the checkout saga confirms the order](docs/assets/demo.gif)

## Try it in two minutes

Requirements: Docker (with Compose v2), `make`, `curl`.

```bash
git clone https://github.com/huydevct/ticket-booking && cd ticket-booking
make up          # Postgres, Valkey, Redpanda
make app-up      # builds the three service images, runs the migrations, starts all services (first build: a few minutes)
make demo        # the purchase in the GIF above, through the public API
```

Then open **http://localhost:8000/docs** (Swagger UI) and try the API yourself. `make down` stops everything (`make nuke` also deletes
the data). Ports taken on your machine? Set them in `.env` ([configuration.md](docs/configuration.md#local-infrastructure-docker-compose)).

## How it works

```mermaid
flowchart LR
  browser([Browser / API client])
  subgraph booking [booking service]
    api[booking-api<br/>REST, OpenAPI]
    worker[booking-worker<br/>saga · expiry · outbox relay]
  end
  subgraph payment [payment service]
    papi[payment-api<br/>gRPC]
    pworker[payment-worker<br/>commands · reconciliation · outbox relay]
  end
  bank[(mock bank<br/>fails on purpose)]
  rt[realtime<br/>WebSocket fan-out]
  pg[(PostgreSQL<br/>booking · payment DBs)]
  vk[(Valkey<br/>waiting room · rate limit)]
  kafka{{Redpanda / Kafka}}

  browser -- HTTP --> api
  browser -- WebSocket --> rt
  api --> pg & vk
  worker -- outbox --> kafka
  kafka -- payment.commands --> pworker
  pworker -- payment.events --> kafka
  kafka -- payment.events --> worker
  kafka -- booking.seat-events --> rt
  pworker --> bank
  worker -. GetPayment .-> papi
  pworker & papi --> pg
  worker --> pg
```

1. **Hold.** `POST /v1/orders` holds the seats for 10 minutes, all or nothing. One conditional `UPDATE` decides which concurrent
   buyer wins, and the `Idempotency-Key` makes retries safe.
2. **Pay.** `POST /v1/orders/{id}/confirm` starts a **checkout saga** owned by booking:
   - A `charge` command goes through a transactional **outbox** to Kafka.
   - The payment service charges the bank with retries and a circuit breaker, and records it in a double-entry **ledger**.
   - It answers with an event. The saga then confirms the order, or releases the seats and refunds.
3. **See it live.** Every seat change is published too; the stateless **realtime** service pushes it to every browser watching that
   event.

Details: [architecture.md](docs/architecture.md), [payments.md](docs/payments.md), [realtime.md](docs/realtime.md).

## Measured

| What | Result | How to reproduce |
|---|---|---|
| Seat contention | 5,000 simultaneous buyers for 100 seats: **0 seats sold twice**, all three locking strategies; up to 6,554 req/s, p99 397 ms (Valkey locks) | `make loadtest-all` · [ADR-0005](docs/adr/0005-seat-hold-strategy.md) |
| Payment crash mid-checkout | `kill -9` of payment during checkouts: every order ends confirmed ⇔ paid, or failed and refunded; ledger balanced | `make chaos-saga` |
| Same, in Kubernetes | Every payment pod deleted mid-checkout: 40/40 orders confirmed, settled in 35 s | `make k8s-chaos SCENARIO=payment` |
| Database primary deleted under load | Back in ~11 s; **0 acknowledged writes lost** (clients retry with the same Idempotency-Key) | `make k8s-chaos SCENARIO=postgres` · [ADR-0020](docs/adr/0020-hardening-from-chaos.md) |
| Checkout latency | confirm → confirmed p50 **204 → 35 ms** after waking the outbox relay with `LISTEN/NOTIFY` | `make checkout-latency` · [ADR-0016](docs/adr/0016-outbox-relay-listen-notify.md) |
| Live seat map | 10,000 WebSocket connections ≈ 350 MiB; one update reaches all of them in < 100 ms | `make ws-fanout` |
| Rolling updates | 0 reset/EOF in 20+ rollouts under steady traffic (~36,000 requests each) | `make k8s-rollout-test` |
| Disaster recovery | Empty cluster → everything back from git + R2 backups in **7 min 51 s**, including writes made after the last base backup | [deployment.md › I9](docs/deployment.md#i9-disaster-recovery-the-disk-is-gone) |
| Continuous delivery | Merge → new pods in production in ~3.5 min, no manual step, CI holds no cluster credentials | [ci-cd.md](docs/ci-cd.md) |

Chaos testing also found two real bugs, now fixed and covered by tests ([kubernetes.md › What it found](docs/kubernetes.md#what-it-found)):
- 20 simultaneous logins got the API OOM-killed; password hashing is now bounded.
- After a database failover, the outbox relay could stall for minutes on a dead TCP connection; dead connections are now detected
  in seconds.

## Features

- **Seat holds under contention**: all-or-nothing orders, three interchangeable locking strategies (conditional `UPDATE`,
  `SELECT … FOR UPDATE`, Valkey lock + fencing token), idempotent `POST /v1/orders`, expiry worker with `SKIP LOCKED`
- **Payments over gRPC**: double-entry ledger enforced by the database, idempotent charges, retries with backoff + jitter, circuit
  breaker, deadline propagation, reconciliation against a fault-injecting mock bank
- **Checkout saga over Kafka**: orchestration with per-step timeouts, transactional outbox (no dual writes), idempotent consumers
  (inbox), retry topic + DLQ, per-order partitioning, trace context through Kafka headers
- **Realtime & flash sales**: live seat map over WebSocket (stateless, any number of replicas), Valkey waiting room with signed
  admission tokens, per-user token-bucket rate limit
- **Accounts**: argon2id (bounded concurrency), short-lived JWTs, rotating refresh tokens with reuse detection, roles
- **Observability**: OpenTelemetry traces HTTP → SQL → outbox → Kafka → gRPC → bank → WebSocket, RED metrics with exemplars, SLOs with
  multi-window burn-rate alerts and operational alerts (unit-tested), Grafana dashboard, pprof, [runbooks](docs/runbooks.md)
- **Kubernetes**: distroless non-root images, Kustomize, CloudNativePG, Redpanda, HPA, PDBs, default-deny NetworkPolicies (verified),
  Pod Security `restricted`, graceful shutdown measured to drop nothing
- **CI/CD**: per-module lint/test/govulncheck, buf breaking, hadolint, kubeconform, Trivy; releases signed with cosign keyless with an
  SBOM, promoted by digest through GitOps
- **Production for $0**: k3s on a home machine, Argo CD, Sealed Secrets, continuous PostgreSQL backups to Cloudflare R2 with a scripted
  restore test, exposed only through Cloudflare Tunnel (no open port)
- RFC 9457 errors, cursor pagination, request IDs, structured logging, OpenAPI 3 enforced by contract tests

**Stack:** Go · PostgreSQL (pgx, sqlc, goose) · Valkey · Redpanda (Kafka API, franz-go) · gRPC + Protobuf (buf) · OpenTelemetry ·
Prometheus · Tempo · Grafana · Docker · Kubernetes (kind, k3s, CloudNativePG, Argo CD) · GitHub Actions · Cloudflare

## Developing

For day-to-day work, run the infrastructure in Docker and the services as processes: a code change is a restart, not an image build.
Requirements: Go 1.27+, Docker, make.

```bash
make tools                                                   # pinned dev tools into ./bin
make up
for s in booking payment realtime; do cp services/$s/.env.example services/$s/.env; done
make migrate-up && make migrate-up SERVICE=payment
make run-mockbank                                            # terminal 1: mock bank :9200
make run SERVICE=payment                                     # terminal 2: payment gRPC :9090
make run-worker SERVICE=payment                              # terminal 3: payment worker
make run-worker                                              # terminal 4: booking worker
make run                                                     # terminal 5: booking API http://localhost:8000
make run SERVICE=realtime                                    # terminal 6: live seat map ws://localhost:8085
make check                                                   # lint + all tests (needs Docker)
```

Do not run this together with `make app-up`: they use the same ports. Other setups:
- Local Kubernetes: `make k8s-tools && make tilt-up` → http://localhost:30080/docs.
- Traces and dashboards: `make obs-up` → http://localhost:3000.
- Step by step: [getting-started.md](docs/getting-started.md) and the [deployment runbook](docs/deployment.md).

## Documentation

| Document | Contents |
|---|---|
| [Getting started](docs/getting-started.md) | Setup, running the code, running tests, troubleshooting |
| [Architecture](docs/architecture.md) | Components, layers, data model, key flows, ADR index |
| [API](docs/api.md) · [API flows](docs/api-flows.md) | Endpoints, auth, errors, pagination · what each endpoint does inside (layers, SQL, transactions) |
| [Payments](docs/payments.md) | Payment service, checkout saga, gRPC API, ledger, bank resilience, reconciliation |
| [Realtime & flash sales](docs/realtime.md) | WebSocket protocol, fan-out, backpressure, capacity, waiting room, rate limits |
| [Database](docs/database.md) | ER diagram, tables, constraints, indexes, queries, locking |
| [Observability](docs/observability.md) | Traces, metrics, logs, SLOs and alerts, dashboard, pprof, benchmarks |
| [Docker](docs/docker.md) | Images (how and why), Compose profiles (infrastructure, observability, the whole app), Docker in tests and CI |
| [Kubernetes](docs/kubernetes.md) | Manifests, probes, graceful shutdown, security, data services, Tilt, chaos and load tests, production (Argo CD, Sealed Secrets, backups, Tunnel) |
| [CI/CD](docs/ci-cd.md) | Pull request checks, signed releases, promotion to production — and why |
| [Deployment runbook](docs/deployment.md) | Step by step with checks: compose, images, local Kubernetes, CI/CD setup, production on k3s + Cloudflare, backups and disaster recovery, shutting everything down |
| [Runbooks](docs/runbooks.md) | When production misbehaves: tunnel/certificate, database down or full, outbox stuck, Kafka lag and dead letters, backups |
| [Development](docs/development.md) | Repo layout, Make targets, conventions (code, tests, migrations, API, ADRs) |
| [Configuration](docs/configuration.md) | Environment variables and ports |
| [ADRs](docs/adr/) | 20 architecture decisions and their rationale (index in [architecture.md](docs/architecture.md#architecture-decisions)) |
| [Roadmap](docs/ROADMAP.md) | Phased development plan and progress |
| [Retrospective (blog, Vietnamese)](docs/blog/2026-12-tong-ket-ticket-booking.md) | What was hard, what was measured, the two bugs chaos testing found, what is still open |
