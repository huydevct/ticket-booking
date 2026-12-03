# Architecture

This document describes the **current** architecture of the system. For the target architecture and plan, see [ROADMAP.md](ROADMAP.md).
For the reasoning behind each decision, see [adr/](adr/).

## Overview

A monorepo of multiple Go modules, tied together by a Go workspace (`go.work`).
The system started as a **modular monolith** and splits into separate services only when there is a clear reason to ([ADR-0001](adr/0001-modular-monolith-first.md)).
Payment is the first one split out ([ADR-0007](adr/0007-payment-service-grpc.md)). Checkout is a saga orchestrated by booking;
booking and payment exchange commands and events through Kafka (Redpanda), published with a transactional outbox
([ADR-0010](adr/0010-transactional-outbox.md), [ADR-0011](adr/0011-checkout-saga-orchestration.md)).
Every seat status change is also published (`booking.seat-events`) and pushed to browsers over WebSocket by the
**realtime** service ([ADR-0013](adr/0013-realtime-seat-map.md)). Flash sales go through a Valkey waiting room, and buyer
writes are rate limited per user ([ADR-0014](adr/0014-flash-sale-waiting-room-rate-limit.md)).

```
┌──────────────────────────────────── Developer machine ─────────────────────────────────────┐
│                                                                                            │
│ client ──HTTP/JSON──▶ booking-api :8000          payment-api :9090 (gRPC) ──HTTP──▶ mockbank :9200
│                        (/v1, /docs)                 ▲ GetPayment (admin :9091)          ▲  │
│                                                     │                                   │  │
│                        booking-worker :9093 ────────┘   payment-worker :9092 ───────────┘  │
│                        expire holds · saga timeouts     commands consumer · reconcile      │
│                        outbox relay · events consumer   outbox relay                       │
│                              │      ▲                        ▲      │                      │
│                              ▼      │   payment.commands ───▶│      ▼                      │
│                       ┌─────────────┴────────────────────────┴─────────────┐               │
│                       │ Redpanda :19092    ◀─── payment.events             │◄─ Console :8080│
│                       │   booking.seat-events (outbox, key = event_id)      │               │
│                       └───────────────────────────┬────────────────────────┘               │
│                                                   ▼ every replica reads every partition    │
│ browser ◀──WebSocket── realtime :8085 (admin :9094)  — live seat map, no database          │
│   ┌────────────────────────────────────────────┐  ┌──────────┐                             │
│   │ Postgres :5432   databases: booking, payment│  │  Valkey  │                             │
│   └────────────────────────────────────────────┘  │  :16379  │                             │
│                                                    └──────────┘                             │
└────────────────────────────────────────────────────────────────────────────────────────────┘
```

Valkey holds the waiting rooms and the rate-limit buckets, and the seat locks when `HOLD_STRATEGY=redis`.

## Components

### Services

| Service | Module | API | Responsibility |
|---|---|---|---|
| booking | `services/booking` | Public REST (OpenAPI) | Accounts & auth, venues, events, seat maps, orders (seat holds), **checkout saga** (orchestrator) |
| payment | `services/payment` | Kafka commands/events (`payment.v1` messages) + internal gRPC (`payment.v1`) | Charges, refunds, double-entry ledger, bank client, reconciliation ([payments.md](payments.md)) |
| realtime | `services/realtime` | Public WebSocket (`GET /v1/events/{id}/seats/live`) | Pushes seat changes (from `booking.seat-events`) to browsers; stateless, any number of replicas ([realtime.md](realtime.md)) |

| Binary | Purpose |
|---|---|
| `booking/cmd/api` | HTTP API (`:8000`) + admin port (`:9095`) |
| `booking/cmd/worker` | Expires seat holds, relays booking's outbox, consumes payment events into the saga, acts on saga timeouts (admin `:9093`) |
| `payment/cmd/api` | gRPC API + admin port (`:9091`) |
| `payment/cmd/worker` | Consumes booking's commands (charge, refund), relays payment's outbox, reconciles with the bank (admin `:9092`) |
| `payment/cmd/mockbank` | Mock card acquirer (dev/test only) |
| `realtime/cmd/api` | WebSocket server (`:8085`) + admin port (`:9094`) |

Every process has an internal **admin port** (`pkg/admin`): `/metrics`, `/healthz`, `/readyz`, `/debug/pprof/` — never exposed publicly
([observability.md](observability.md)).

Shared modules (module paths are prefixed with `github.com/huydevct/ticket-booking/`):

| Module | Contents |
|---|---|
| `pkg` | Infrastructure shared by services — never business logic: `logx` (slog + request/trace IDs), `clock`, `svcauth` (service tokens), `grpcx` (interceptors, metrics), `tracing` (OpenTelemetry setup + OTLP export, W3C propagation, pgx/HTTP span helpers, exemplars), `admin` (admin port: metrics, health, pprof), `kafkax` (message envelope, producer, at-least-once consumer with retry topic + DLQ, broadcast tail reader), `outbox` (transactional outbox, relay, inbox), `testkit/redpandatest` |
| `gen/go` | Code generated from `proto/` by `buf` (committed) |

Each service's `go.mod` points at `pkg` and `gen/go` with `replace` directives, so a module also builds outside the workspace (e.g. in a Docker build).

### Data infrastructure

| Component | Version | Role |
|---|---|---|
| PostgreSQL | 18 | Primary data store (source of truth) |
| Valkey | 9.2 | Waiting rooms (sorted sets), per-user rate limits (token buckets), distributed seat locks (redis hold strategy) — open-source Redis fork |
| Redpanda | 26.3 | Kafka API compatible broker: `payment.commands`, `payment.events` (+ `.retry` / `.dlq` topics per consumer group), `booking.seat-events` |

Each service owns its database (`booking`, `payment`) on the same Postgres instance; no service reads another's tables.

### Observability (local, `make obs-up`)

| Component | Version | Role |
|---|---|---|
| Prometheus | 3.8 | Scrapes every admin port (exemplars on), SLO recording rules and burn-rate alerts |
| Tempo | 2.9 | Receives spans over OTLP/HTTP; derives a service graph and span metrics into Prometheus |
| Grafana | 12.3 | Provisioned datasources and the "Ticket booking — RED" dashboard; exemplar → trace links |

Details: [observability.md](observability.md), [ADR-0015](adr/0015-observability-otel-traces-prometheus-slo.md).

### Deployment

Each service ships as one container image (distroless, non-root) holding all its commands. On Kubernetes the services run in namespace
`ticket-booking`, the data services in `ticket-booking-data` (PostgreSQL by CloudNativePG, Redpanda by its Helm chart, Valkey); a
migration Job per database runs before each rollout, and a pod is ready only once its schema version is applied. Locally: a kind cluster
driven by Tilt. Releases: every commit on main that passes CI builds signed images (GHCR, tagged with the git SHA) and, after approval, writes their
digests into `deploy/k8s/overlays/prod` — the cluster pulls from git ([ci-cd.md](ci-cd.md)). Design: [kubernetes.md](kubernetes.md); steps: [deployment.md](deployment.md).

## Service internals

booking and payment follow a **hexagonal (ports & adapters)** layout. booking:

```
services/booking/
├── cmd/api/                 # entrypoint: config, wiring, HTTP server, graceful shutdown
├── cmd/worker/              # entrypoint: background jobs (expire orders, outbox relay, saga consumer + timeouts)
├── api/openapi.yaml         # HTTP contract (embedded, served at /openapi.yaml)
├── migrations/              # goose SQL migrations (embedded for tests)
└── internal/
    ├── domain/              # entities + business rules — pure Go
    ├── app/                 # use cases + ports (interfaces they depend on)
    ├── adapter/
    │   ├── httpapi/         # HTTP handlers, middleware, RFC 9457 errors, Swagger UI
    │   ├── postgres/        # repositories (sqlc + pgx), unit of work; seat writes publish seat events
    │   ├── valkey/          # Lua scripts: seat lock (fencing tokens), waiting room, rate limiter
    │   ├── authn/           # argon2id password hashing, JWT access tokens, admission tokens
    │   ├── messaging/       # payment commands + seat events → outbox, payment events ← Kafka (proto JSON)
    │   └── paymentgrpc/     # gRPC client of payment: GetPayment for timed-out saga steps
    ├── config/              # environment configuration
    └── server/              # wires the API (server.go) and the worker (worker.go); shared by main and e2e tests
```

payment:

```
services/payment/
├── cmd/{api,worker,mockbank}/
├── migrations/              # payments, ledger (triggers enforce double entry)
└── internal/
    ├── domain/              # Money, Payment state machine, ledger transactions
    ├── app/                 # Charge / Refund / settle, saga commands (commands.go), Reconciler, ports
    ├── adapter/
    │   ├── grpcapi/         # payment.v1 server, error → gRPC status (+ retry pushback)
    │   ├── postgres/        # repositories (sqlc + pgx)
    │   └── bank/            # HTTP bank client: attempt timeout, retry + jitter, circuit breaker, metrics
    ├── resilience/          # Retry policy and circuit breaker (no dependencies)
    ├── mockbank/            # the mock bank (HTTP handler + fault injection)
    ├── config/
    └── server/              # gRPC server wiring, worker wiring, admin handler
```

realtime has no database and no use cases — it moves messages from Kafka to sockets:

```
services/realtime/
├── cmd/api/                 # entrypoint: tail reader, servers, shutdown (1001 to every client)
└── internal/
    ├── feed/                # Kafka (booking.seat-events) → client JSON → hub
    ├── hub/                 # in-memory fan-out by event, bounded buffer per subscriber
    ├── ws/                  # WebSocket handler: ping/pong, write timeout, connection limit
    ├── config/
    ├── server/              # wiring + Prometheus metrics; shared by main and e2e tests
    └── e2e/                 # two replicas + Redpanda
```

Dependency rule: `adapter → app → domain`. `domain` imports no infrastructure; `app` only knows the interfaces in `app/ports.go`.

| Layer | Owns | Example |
|---|---|---|
| domain | Invariants and state machines | An event can be published only as a draft with ≥ 1 seat and before it starts |
| app | Orchestration, authorization, transactions | `PublishEvent` locks the event row, counts seats, calls `Event.Publish`, saves; `PlaceOrder` runs the configured `SeatHolder` inside the order transaction |
| adapters | Translation to/from the outside world | `postgres.mapErr` turns a unique violation into a domain conflict → HTTP 409 |

### Errors

Domain and app code return `*domain.Error` with a kind (`validation`, `not_found`, `conflict`, `unauthenticated`, `forbidden`,
`unprocessable`, `unavailable`). booking's HTTP adapter maps the kind to a status code and renders an RFC 9457 problem;
payment's gRPC adapter maps its kinds to gRPC codes. Any other error becomes a generic 500 / `INTERNAL` and is logged with the request ID —
internal details never reach clients.

### Transactions

`app.UnitOfWork` runs a function inside one database transaction and hands it transaction-bound repositories.
State changes that read-then-write (publish, cancel, update, add seats, refresh token rotation) lock the row with `SELECT ... FOR UPDATE` first so concurrent requests are serialized.

Messages to other services are part of the same transaction: `Repositories.PaymentCommands` (booking) and `Repositories.Events` (payment)
write to the outbox table of that transaction and fail outside `UnitOfWork.Do`, so a state change and its message are committed together or not at all.

## Data model

Full reference (columns, constraints, indexes, queries, locking): [database.md](database.md).

```
users ─┬──< refresh_tokens            venues ──< events ──< seats ──┐ order_id (holder/owner)
       │     (family_id, replaced_by)              │                 │
       └──< orders >───────────────────────────────┘ (event)         │
              │ (idempotency_key, expires_at)                         │
              ├──< order_items >── seat ─────────────────────────────┘
              └──── order_sagas (1:1, checkout saga state)

outbox_messages (messages to publish)     inbox_messages (consumed message IDs)

Valkey (not durable state): waiting rooms {event}:queue/seq/state, rate-limit buckets per user, seat locks
```

| Table | Notes |
|---|---|
| `users` | Lower-cased unique email, argon2id hash, role `user`/`admin` |
| `refresh_tokens` | SHA-256 of the token only; `family_id` = one login session; `replaced_by` links rotations |
| `venues` | Name, address |
| `events` | `draft`/`published`/`cancelled`, ISO 4217 currency, `waiting_room` (flash sale), `CHECK (ends_at > starts_at)`, index `(status, starts_at, id)` for keyset pagination |
| `seats` | Price in minor units, status `available`/`held`/`sold`, unique `(event_id, section, row_label, number)`; `order_id` + `held_until` = current holder/owner; `version` +1 on every status change (realtime merge) |
| `orders` | `pending`/`confirming`/`confirmed`/`failed`/`cancelled`/`expired`, `failure_reason`, `expires_at` (end of hold), unique `(user_id, idempotency_key)` |
| `order_items` | Seats of an order with the price captured at hold time |
| `order_sagas` | Checkout saga: `awaiting_payment` → `completed`/`aborted`, or `compensating` → `compensated`; `attempts`, `deadline_at` |
| `outbox_messages` | Transactional outbox, published in `id` order by the relay; also in the payment database |
| `inbox_messages` | `(consumer, message_id)` of handled messages: dedupe for at-least-once delivery |

The payment database (`payments`, `ledger_accounts`, `ledger_transactions`, `ledger_entries`, `outbox_messages`) is described in
[database.md › Payment database](database.md#payment-database).

IDs are UUIDv7 generated by the application (time-ordered, good index locality, usable as a pagination key).
Timestamps come from an injected `Clock`, never from `now()` in SQL, so tests can control time.

## Key flows

Per-endpoint flows with sequence diagrams: [api-flows.md](api-flows.md).

### Login and token refresh

```
login ──▶ verify argon2id ──▶ new family F ──▶ store hash(R1) ──▶ return JWT + R1
refresh(R1) ──▶ tx: lock R1 ──▶ R1 revoked? ──yes──▶ revoke family F, commit, 401
                                    │no
                                    ▼
                      store R2 (family F), mark R1 replaced_by R2 ──▶ return JWT + R2
```

Details and trade-offs: [ADR-0003](adr/0003-refresh-token-rotation.md).

### Seat hold (placing an order)

```
POST /v1/orders ─▶ replay check (idempotency key) ─▶ event on sale? ─▶ [redis: lock seats in Valkey]
   ─▶ BEGIN ─▶ INSERT order ─▶ hold seats (strategy) ─▶ INSERT items ─▶ COMMIT ─▶ 201 pending (expires in 10 min)
                                     │ any seat not holdable
                                     └─▶ ROLLBACK (all or nothing) ─▶ 409
```

Three interchangeable strategies stop two orders from winning the same seat (`HOLD_STRATEGY`): one conditional `UPDATE` (default),
`SELECT … FOR UPDATE`, or a Valkey lock with fencing tokens. Measured comparison: [ADR-0005](adr/0005-seat-hold-strategy.md).
Expired holds are reclaimed lazily by the next buyer and cleaned up by `cmd/worker` (`FOR UPDATE SKIP LOCKED`).

### Checkout saga (confirming an order)

```
POST /confirm ─▶ BEGIN order pending→confirming · extend hold · saga awaiting_payment · outbox ChargeRequested COMMIT ─▶ 202
                                     │ booking relay
                                     ▼
                       payment.commands (key = order_id) ─▶ payment worker: Charge (idempotent per order) ─▶ bank
                                                             BEGIN payment status + ledger + outbox PaymentSucceeded|Failed COMMIT
                                     ┌───────────────────────────────────────┘ payment relay
                                     ▼
                       payment.events (key = order_id) ─▶ booking worker (inbox dedupe), one transaction:
                            succeeded ─▶ order confirmed, seats sold, saga completed
                                         (seats lost meanwhile ─▶ order failed "seats_lost", RefundRequested, saga compensating)
                            failed ────▶ order failed "payment_declined:<reason>", seats released, saga aborted

saga timeout job (deadline passed): ask payment (gRPC GetPayment) ─▶ known: apply · unknown: re-send ChargeRequested
                                    attempts used up ─▶ order failed "payment_timeout", seats released, RefundRequested, compensating
compensating: PaymentRefunded | PaymentFailed ─▶ compensated · timeout ─▶ re-send RefundRequested (growing delay)
```

Every step is one local transaction; messages go through the outbox, so a crash at any point leaves either the old or the new state, never half.
Details: [payments.md](payments.md#checkout-saga), [ADR-0011](adr/0011-checkout-saga-orchestration.md), [ADR-0012](adr/0012-kafka-consumer-delivery.md).

### Live seat map

```
any seat status change (hold · sell · release), in its own transaction:
  UPDATE seats … version = version + 1 RETURNING ─▶ outbox SeatsChanged (key = event_id) ─▶ COMMIT
booking relay ─▶ booking.seat-events ─▶ every realtime replica (tail reader, all partitions) ─▶ hub[event] ─▶ each client's buffer ─▶ WebSocket
browser: connect ─▶ "subscribed" ─▶ GET seat map (with versions) ─▶ apply updates whose version is newer
```

`seatRepo` is the only code that writes seat statuses, and it publishes every change in the same transaction — no use case can forget.
A client that falls behind (buffer full) is disconnected and reloads; see [realtime.md](realtime.md), [ADR-0013](adr/0013-realtime-seat-map.md).

### Flash sale (waiting room)

```
POST /v1/events/{id}/queue ─▶ Valkey Lua: join (keeps place) + admit WAITING_ROOM_BATCH per WAITING_ROOM_INTERVAL
   waiting  ─▶ 200 {position, estimated_wait_seconds} + Retry-After ─▶ poll GET …/queue
   admitted ─▶ 200 {admission_token} (HS256, user + event, 10 min)
POST /v1/orders + Admission-Token ─▶ verify signature only (no I/O) ─▶ seat hold as above
```

Buyer writes (place order, confirm, cancel, join queue) also pass a per-user token bucket in Valkey (429 when empty; fails open).
Details: [realtime.md](realtime.md#flash-sales), [ADR-0014](adr/0014-flash-sale-waiting-room-rate-limit.md).

### Event lifecycle

```
draft ──(add seats, edit)──▶ draft ──publish──▶ published ──cancel──▶ cancelled
  └────────────────────────────cancel──────────────────────────────▲
```

Non-admins only ever see `published` events; anything else returns 404 so drafts do not leak.

### Request handling

`requestID → traceRequests → metrics → accessLog → recoverer → securityHeaders → authenticate → router (captures the route pattern) → [rate limit] → handler`

The rate limit wraps only the buyer write routes; it needs the authenticated user, so it runs after `authenticate`.

Every log line written with the request context includes `request_id` (also returned in the `X-Request-ID` header and in error bodies)
and `trace_id`/`span_id`. `traceRequests` starts an OpenTelemetry server span (continuing an incoming W3C `traceparent`) and returns its
trace ID in `X-Trace-ID`. The span is renamed after the matched route pattern (`POST /v1/orders/{id}/confirm`), and the same pattern
labels the RED metrics (`metrics.instrument`), whose duration histogram carries the trace ID as an exemplar.

**Tracing across Kafka**: the outbox stores `traceparent` and `x-request-id` with each message; the relay sends them as Kafka headers;
the consumer starts a child span from them and passes the request ID on. One trace ID follows a checkout from the HTTP request through
`ChargeRequested`, payment's handling, `PaymentSucceeded` and booking's saga step. The relay adds a producer span `publish <type>` that starts
when the row was written, so the time a message waited in the outbox is visible. Database queries, Valkey commands, gRPC calls and bank
requests get child spans too; spans are exported over OTLP to Tempo when `OTEL_EXPORTER_OTLP_ENDPOINT` is set
([observability.md › Traces](observability.md#traces)).

**Outbox relay wake-up**: `Enqueue` also runs `pg_notify('outbox_messages')` in the same transaction; the relay `LISTEN`s on a dedicated
connection and publishes as soon as a transaction commits, polling every `OUTBOX_POLL_INTERVAL` (1 s) only as a safety net
([ADR-0016](adr/0016-outbox-relay-listen-notify.md)).

gRPC calls go through `RequestID → Logging → Metrics → Recovery → Auth → handler` (`pkg/grpcx`); the request ID travels from booking to payment
in metadata `x-request-id`.

### Graceful shutdown

booking, on `SIGTERM`/`SIGINT`: `/readyz` starts returning 503 → wait `HTTP_SHUTDOWN_DELAY` (lets a load balancer stop routing) → `Server.Shutdown` waits for in-flight requests up to `HTTP_SHUTDOWN_TIMEOUT` → DB pool closes.

payment: the gRPC health service reports `NOT_SERVING` → wait `SHUTDOWN_DELAY` → `GracefulStop` (in-flight calls finish) bounded by `SHUTDOWN_TIMEOUT`, then `Stop`.

realtime: stops accepting connections (503), sends **1001 going away** to every client (they reconnect to another replica and reload),
waits for them up to `SHUTDOWN_TIMEOUT` — `http.Server.Shutdown` does not track hijacked WebSocket connections, the handler does.

workers: every job finishes its current round or message; consumers commit only fully handled batches and leave the group, so their
partitions move to another replica at once (a crashed consumer is replaced after the 10s session timeout).

## Architecture decisions

| ADR | Title | Status |
|---|---|---|
| [0001](adr/0001-modular-monolith-first.md) | Start with a modular monolith, split services later | Accepted |
| [0002](adr/0002-sqlc-pgx-instead-of-orm.md) | Use sqlc + pgx instead of an ORM | Accepted |
| [0003](adr/0003-refresh-token-rotation.md) | Short-lived JWT + rotating refresh tokens with reuse detection | Accepted |
| [0004](adr/0004-openapi-contract-first.md) | Hand-written OpenAPI spec enforced by contract tests | Accepted |
| [0005](adr/0005-seat-hold-strategy.md) | Seat hold strategy under contention — conditional UPDATE by default | Accepted |
| [0006](adr/0006-idempotency-in-orders-table.md) | Idempotency for placing orders, stored in the `orders` table | Accepted |
| [0007](adr/0007-payment-service-grpc.md) | Split payment into its own service, talk gRPC, authenticate services with short-lived tokens | Accepted |
| [0008](adr/0008-double-entry-ledger.md) | Double-entry ledger; balances always derived from entries, rules enforced by the database | Accepted |
| [0009](adr/0009-payment-resilience.md) | Calling the bank: idempotency keys, retry at one layer, circuit breaker, reconciliation | Accepted |
| [0010](adr/0010-transactional-outbox.md) | Publish events with a transactional outbox + relay, never directly to Kafka | Accepted |
| [0011](adr/0011-checkout-saga-orchestration.md) | Checkout is a saga orchestrated by booking; payment talks over Kafka | Accepted |
| [0012](adr/0012-kafka-consumer-delivery.md) | At-least-once idempotent consumers, retry topic + DLQ, partition key = order_id | Accepted |
| [0013](adr/0013-realtime-seat-map.md) | Realtime seat map: separate service, WebSocket, fan-out with a Kafka tail reader, per-seat versions | Accepted |
| [0014](adr/0014-flash-sale-waiting-room-rate-limit.md) | Flash sales: Valkey waiting room with lazy windowed admission, HMAC admission tokens, token-bucket rate limit | Accepted |
| [0015](adr/0015-observability-otel-traces-prometheus-slo.md) | Observability: OpenTelemetry traces, Prometheus metrics linked by exemplars, SLOs with burn-rate alerts | Accepted |
| [0016](adr/0016-outbox-relay-listen-notify.md) | Outbox relay wakes up on LISTEN/NOTIFY; polling is only a safety net | Accepted |
| [0017](adr/0017-kubernetes-local-platform.md) | Local Kubernetes: kind + Calico + Tilt, Kustomize base/overlays, operators for data, schema-gated readiness, zero-downtime shutdown | Accepted |
| [0018](adr/0018-ci-cd-supply-chain.md) | CI/CD: thin GitHub Actions over `make`, cosign keyless signing + SBOM, GitOps promotion by digest via a deploy key | Accepted |
| [0019](adr/0019-production-gitops-home-k3s.md) | Production on home k3s: Argo CD GitOps, Sealed Secrets, CloudNativePG backups to R2, Cloudflare Tunnel (Cloudflare configured by hand) | Accepted |
| [0020](adr/0020-hardening-from-chaos.md) | Hardening from chaos tests: bounded argon2id concurrency (503), dead database connections detected in seconds (`pkg/dbx`), one PostgreSQL instance | Accepted |
