# Architecture

This document describes the **current** architecture of the system. For the target architecture and plan, see [ROADMAP.md](ROADMAP.md).
For the reasoning behind each decision, see [adr/](adr/).

## Overview

A monorepo of multiple Go modules, tied together by a Go workspace (`go.work`).
The system started as a **modular monolith** and splits into separate services only when there is a clear reason to ([ADR-0001](adr/0001-modular-monolith-first.md)).
Payment is the first one split out ([ADR-0007](adr/0007-payment-service-grpc.md)).

```
┌──────────────────────────────── Developer machine ──────────────────────────────────┐
│                                                                                     │
│ client ──HTTP/JSON──▶ booking-api :8000 ──gRPC──▶ payment-api :9090 ──HTTP──▶ mockbank :9200
│                        (/v1, /docs)               (admin :9091)                ▲    │
│                        booking-worker              payment-worker (reconcile) ─┘    │
│                        (expire holds)              (admin :9092)                    │
│                              │                          │                           │
│                              ▼     docker compose       ▼                           │
│   ┌──────────────────────────────┐  ┌──────────┐  ┌──────────┐  ┌──────────────────┐ │
│   │ Postgres :5432               │  │  Valkey  │  │ Redpanda │◄─│ Redpanda Console │ │
│   │  databases: booking, payment │  │  :16379  │  │  :19092  │  │      :8080       │ │
│   └──────────────────────────────┘  └──────────┘  └──────────┘  └──────────────────┘ │
└─────────────────────────────────────────────────────────────────────────────────────┘
```

Valkey is used for seat locks when `HOLD_STRATEGY=redis`; Redpanda is provisioned but not used yet.

## Components

### Services

| Service | Module | API | Responsibility |
|---|---|---|---|
| booking | `services/booking` | Public REST (OpenAPI) | Accounts & auth, venues, events, seat maps, orders (seat holds, confirm = pay) |
| payment | `services/payment` | Internal gRPC (`payment.v1`) | Charges, refunds, double-entry ledger, bank client, reconciliation ([payments.md](payments.md)) |

| Binary | Purpose |
|---|---|
| `booking/cmd/api` | HTTP API |
| `booking/cmd/worker` | Expires seat holds |
| `payment/cmd/api` | gRPC API + admin port (`/metrics`, `/readyz`) |
| `payment/cmd/worker` | Reconciliation with the bank |
| `payment/cmd/mockbank` | Mock card acquirer (dev/test only) |

Shared modules (module paths are prefixed with `github.com/huydevct/ticket-booking/`):

| Module | Contents |
|---|---|
| `pkg` | Infrastructure shared by services — never business logic: `logx` (slog + request ID), `clock`, `svcauth` (service tokens), `grpcx` (interceptors, metrics) |
| `gen/go` | Code generated from `proto/` by `buf` (committed) |

Each service's `go.mod` points at `pkg` and `gen/go` with `replace` directives, so a module also builds outside the workspace (e.g. in a Docker build).

### Data infrastructure

| Component | Version | Role |
|---|---|---|
| PostgreSQL | 18 | Primary data store (source of truth) |
| Valkey | 9.2 | Distributed seat locks (redis hold strategy); later cache and rate limiting (open-source Redis fork) |
| Redpanda | 26.3 | Event streaming, Kafka API compatible — planned |

Each service owns its database (`booking`, `payment`) on the same Postgres instance; no service reads another's tables.

## Service internals

Both services follow a **hexagonal (ports & adapters)** layout. booking:

```
services/booking/
├── cmd/api/                 # entrypoint: config, wiring, HTTP server, graceful shutdown
├── cmd/worker/              # entrypoint: background jobs (expire orders)
├── api/openapi.yaml         # HTTP contract (embedded, served at /openapi.yaml)
├── migrations/              # goose SQL migrations (embedded for tests)
└── internal/
    ├── domain/              # entities + business rules — pure Go
    ├── app/                 # use cases + ports (interfaces they depend on)
    ├── adapter/
    │   ├── httpapi/         # HTTP handlers, middleware, RFC 9457 errors, Swagger UI
    │   ├── postgres/        # repositories (sqlc + pgx), unit of work, error mapping
    │   ├── valkey/          # distributed seat lock (Lua scripts, fencing tokens)
    │   ├── authn/           # argon2id password hashing, JWT access tokens
    │   └── paymentgrpc/     # gRPC client of the payment service (retry policy, service token)
    ├── config/              # environment configuration
    └── server/              # wires adapters + use cases (shared by main and e2e tests)
```

payment:

```
services/payment/
├── cmd/{api,worker,mockbank}/
├── migrations/              # payments, ledger (triggers enforce double entry)
└── internal/
    ├── domain/              # Money, Payment state machine, ledger transactions
    ├── app/                 # Charge / Refund / settle, Reconciler, ports (Bank, repositories)
    ├── adapter/
    │   ├── grpcapi/         # payment.v1 server, error → gRPC status (+ retry pushback)
    │   ├── postgres/        # repositories (sqlc + pgx)
    │   └── bank/            # HTTP bank client: attempt timeout, retry + jitter, circuit breaker, metrics
    ├── resilience/          # Retry policy and circuit breaker (no dependencies)
    ├── mockbank/            # the mock bank (HTTP handler + fault injection)
    ├── config/
    └── server/              # gRPC server wiring, admin handler
```

Dependency rule: `adapter → app → domain`. `domain` imports no infrastructure; `app` only knows the interfaces in `app/ports.go`.

| Layer | Owns | Example |
|---|---|---|
| domain | Invariants and state machines | An event can be published only as a draft with ≥ 1 seat and before it starts |
| app | Orchestration, authorization, transactions | `PublishEvent` locks the event row, counts seats, calls `Event.Publish`, saves; `PlaceOrder` runs the configured `SeatHolder` inside the order transaction |
| adapters | Translation to/from the outside world | `postgres.mapErr` turns a unique violation into a domain conflict → HTTP 409 |

### Errors

Domain and app code return `*domain.Error` with a kind (`validation`, `not_found`, `conflict`, `unauthenticated`, `forbidden`,
`unprocessable`, `payment_required`, `unavailable`). booking's HTTP adapter maps the kind to a status code and renders an RFC 9457 problem;
payment's gRPC adapter maps its kinds to gRPC codes. Any other error becomes a generic 500 / `INTERNAL` and is logged with the request ID —
internal details never reach clients.

### Transactions

`app.UnitOfWork` runs a function inside one database transaction and hands it transaction-bound repositories.
State changes that read-then-write (publish, cancel, update, add seats, refresh token rotation) lock the row with `SELECT ... FOR UPDATE` first so concurrent requests are serialized.

## Data model

Full reference (columns, constraints, indexes, queries, locking): [database.md](database.md).

```
users ─┬──< refresh_tokens            venues ──< events ──< seats ──┐ order_id (holder/owner)
       │     (family_id, replaced_by)              │                 │
       └──< orders >───────────────────────────────┘ (event)         │
              │ (idempotency_key, expires_at)                         │
              └──< order_items >── seat ─────────────────────────────┘
```

| Table | Notes |
|---|---|
| `users` | Lower-cased unique email, argon2id hash, role `user`/`admin` |
| `refresh_tokens` | SHA-256 of the token only; `family_id` = one login session; `replaced_by` links rotations |
| `venues` | Name, address |
| `events` | `draft`/`published`/`cancelled`, ISO 4217 currency, `CHECK (ends_at > starts_at)`, index `(status, starts_at, id)` for keyset pagination |
| `seats` | Price in minor units, status `available`/`held`/`sold`, unique `(event_id, section, row_label, number)`; `order_id` + `held_until` = current holder/owner |
| `orders` | `pending`/`confirmed`/`cancelled`/`expired`, `expires_at` (end of hold), unique `(user_id, idempotency_key)` |
| `order_items` | Seats of an order with the price captured at hold time |

The payment database (`payments`, `ledger_accounts`, `ledger_transactions`, `ledger_entries`) is described in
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

### Confirming (paying for) an order

```
POST /v1/orders/{id}/confirm ─▶ order pending & hold not about to end?
   ─▶ gRPC Charge (deadline 8s, service token, idempotent per order) ─▶ payment: pending row ─▶ bank (retry + jitter, breaker)
        ├─ declined ────────────▶ 402, order stays pending
        ├─ outcome unknown ─────▶ 503 + Retry-After, payment stays pending (retry / reconciliation settle it)
        └─ succeeded ─▶ BEGIN confirm order + sell seats COMMIT ─▶ 200
                              └─ order expired/cancelled meanwhile ─▶ Refund ─▶ 409
```

No database transaction is held open across the gRPC call. Details: [payments.md](payments.md), [ADR-0009](adr/0009-payment-resilience.md).

### Event lifecycle

```
draft ──(add seats, edit)──▶ draft ──publish──▶ published ──cancel──▶ cancelled
  └────────────────────────────cancel──────────────────────────────▲
```

Non-admins only ever see `published` events; anything else returns 404 so drafts do not leak.

### Request handling

`requestID → accessLog → recoverer → securityHeaders → authenticate → router → handler`

Every log line written with the request context includes `request_id`, which is also returned in the `X-Request-ID` header and in error bodies.

gRPC calls go through `RequestID → Logging → Metrics → Recovery → Auth → handler` (`pkg/grpcx`); the request ID travels from booking to payment
in metadata `x-request-id`.

### Graceful shutdown

booking, on `SIGTERM`/`SIGINT`: `/readyz` starts returning 503 → wait `HTTP_SHUTDOWN_DELAY` (lets a load balancer stop routing) → `Server.Shutdown` waits for in-flight requests up to `HTTP_SHUTDOWN_TIMEOUT` → DB pool closes.

payment: the gRPC health service reports `NOT_SERVING` → wait `SHUTDOWN_DELAY` → `GracefulStop` (in-flight calls finish) bounded by `SHUTDOWN_TIMEOUT`, then `Stop`.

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
