# Architecture

This document describes the **current** architecture of the system. For the target architecture and plan, see [ROADMAP.md](ROADMAP.md).
For the reasoning behind each decision, see [adr/](adr/).

## Overview

A monorepo of multiple Go modules, tied together by a Go workspace (`go.work`).
The system started as a **modular monolith** and splits into separate services only when there is a clear reason to ([ADR-0001](adr/0001-modular-monolith-first.md)).
Payment is the first one split out ([ADR-0007](adr/0007-payment-service-grpc.md)). Checkout is a saga orchestrated by booking;
booking and payment exchange commands and events through Kafka (Redpanda), published with a transactional outbox
([ADR-0010](adr/0010-transactional-outbox.md), [ADR-0011](adr/0011-checkout-saga-orchestration.md)).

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
│                       └────────────────────────────────────────────────────┘               │
│   ┌────────────────────────────────────────────┐  ┌──────────┐                             │
│   │ Postgres :5432   databases: booking, payment│  │  Valkey  │                             │
│   └────────────────────────────────────────────┘  │  :16379  │                             │
│                                                    └──────────┘                             │
└────────────────────────────────────────────────────────────────────────────────────────────┘
```

Valkey is used for seat locks when `HOLD_STRATEGY=redis`.

## Components

### Services

| Service | Module | API | Responsibility |
|---|---|---|---|
| booking | `services/booking` | Public REST (OpenAPI) | Accounts & auth, venues, events, seat maps, orders (seat holds), **checkout saga** (orchestrator) |
| payment | `services/payment` | Kafka commands/events (`payment.v1` messages) + internal gRPC (`payment.v1`) | Charges, refunds, double-entry ledger, bank client, reconciliation ([payments.md](payments.md)) |

| Binary | Purpose |
|---|---|
| `booking/cmd/api` | HTTP API |
| `booking/cmd/worker` | Expires seat holds, relays booking's outbox, consumes payment events into the saga, acts on saga timeouts (admin `:9093`) |
| `payment/cmd/api` | gRPC API + admin port (`/metrics`, `/readyz`) |
| `payment/cmd/worker` | Consumes booking's commands (charge, refund), relays payment's outbox, reconciles with the bank (admin `:9092`) |
| `payment/cmd/mockbank` | Mock card acquirer (dev/test only) |

Shared modules (module paths are prefixed with `github.com/huydevct/ticket-booking/`):

| Module | Contents |
|---|---|
| `pkg` | Infrastructure shared by services — never business logic: `logx` (slog + request/trace IDs), `clock`, `svcauth` (service tokens), `grpcx` (interceptors, metrics), `tracing` (OpenTelemetry, W3C propagation), `kafkax` (message envelope, producer, at-least-once consumer with retry topic + DLQ), `outbox` (transactional outbox, relay, inbox), `testkit/redpandatest` |
| `gen/go` | Code generated from `proto/` by `buf` (committed) |

Each service's `go.mod` points at `pkg` and `gen/go` with `replace` directives, so a module also builds outside the workspace (e.g. in a Docker build).

### Data infrastructure

| Component | Version | Role |
|---|---|---|
| PostgreSQL | 18 | Primary data store (source of truth) |
| Valkey | 9.2 | Distributed seat locks (redis hold strategy); later cache and rate limiting (open-source Redis fork) |
| Redpanda | 26.3 | Kafka API compatible broker: `payment.commands`, `payment.events` (+ `.retry` / `.dlq` topics per consumer group) |

Each service owns its database (`booking`, `payment`) on the same Postgres instance; no service reads another's tables.

## Service internals

Both services follow a **hexagonal (ports & adapters)** layout. booking:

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
    │   ├── postgres/        # repositories (sqlc + pgx), outbox-backed PaymentEvents
    │   ├── messaging/       # commands ← Kafka, events → outbox, unit of work, error mapping
    │   ├── valkey/          # distributed seat lock (Lua scripts, fencing tokens)
    │   ├── authn/           # argon2id password hashing, JWT access tokens
    │   ├── messaging/       # payment commands → outbox, payment events ← Kafka (proto JSON)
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

Dependency rule: `adapter → app → domain`. `domain` imports no infrastructure; `app` only knows the interfaces in `app/ports.go`.

| Layer | Owns | Example |
|---|---|---|
| domain | Invariants and state machines | An event can be published only as a draft with ≥ 1 seat and before it starts |
| app | Orchestration, authorization, transactions | `PublishEvent` locks the event row, counts seats, calls `Event.Publish`, saves; `PlaceOrder` runs the configured `SeatHolder` inside the order transaction |
| adapters | Translation to/from the outside world | `postgres.mapErr` turns a unique violation into a domain conflict → HTTP 409 |

### Errors

Domain and app code return `*domain.Error` with a kind (`validation`, `not_found`, `conflict`, `unauthenticated`, `forbidden`,
`unprocessable`). booking's HTTP adapter maps the kind to a status code and renders an RFC 9457 problem;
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
```

| Table | Notes |
|---|---|
| `users` | Lower-cased unique email, argon2id hash, role `user`/`admin` |
| `refresh_tokens` | SHA-256 of the token only; `family_id` = one login session; `replaced_by` links rotations |
| `venues` | Name, address |
| `events` | `draft`/`published`/`cancelled`, ISO 4217 currency, `CHECK (ends_at > starts_at)`, index `(status, starts_at, id)` for keyset pagination |
| `seats` | Price in minor units, status `available`/`held`/`sold`, unique `(event_id, section, row_label, number)`; `order_id` + `held_until` = current holder/owner |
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

### Event lifecycle

```
draft ──(add seats, edit)──▶ draft ──publish──▶ published ──cancel──▶ cancelled
  └────────────────────────────cancel──────────────────────────────▲
```

Non-admins only ever see `published` events; anything else returns 404 so drafts do not leak.

### Request handling

`requestID → traceRequests → accessLog → recoverer → securityHeaders → authenticate → router → handler`

Every log line written with the request context includes `request_id` (also returned in the `X-Request-ID` header and in error bodies)
and `trace_id`/`span_id`. `traceRequests` starts an OpenTelemetry server span (continuing an incoming W3C `traceparent`) and returns its
trace ID in `X-Trace-ID`.

**Tracing across Kafka**: the outbox stores `traceparent` and `x-request-id` with each message; the relay sends them as Kafka headers;
the consumer starts a child span from them and passes the request ID on. One trace ID follows a checkout from the HTTP request through
`ChargeRequested`, payment's handling, `PaymentSucceeded` and booking's saga step. (Spans are not exported yet — Phase 6 adds the
OTel Collector; the IDs are already in every log line.)

gRPC calls go through `RequestID → Logging → Metrics → Recovery → Auth → handler` (`pkg/grpcx`); the request ID travels from booking to payment
in metadata `x-request-id`.

### Graceful shutdown

booking, on `SIGTERM`/`SIGINT`: `/readyz` starts returning 503 → wait `HTTP_SHUTDOWN_DELAY` (lets a load balancer stop routing) → `Server.Shutdown` waits for in-flight requests up to `HTTP_SHUTDOWN_TIMEOUT` → DB pool closes.

payment: the gRPC health service reports `NOT_SERVING` → wait `SHUTDOWN_DELAY` → `GracefulStop` (in-flight calls finish) bounded by `SHUTDOWN_TIMEOUT`, then `Stop`.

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
