# Architecture

This document describes the **current** architecture of the system. For the target architecture and plan, see [ROADMAP.md](ROADMAP.md).
For the reasoning behind each decision, see [adr/](adr/).

## Overview

A monorepo of multiple Go modules, tied together by a Go workspace (`go.work`).
The system starts as a **modular monolith** and splits into separate services only when there is a clear reason to ([ADR-0001](adr/0001-modular-monolith-first.md)).

```
┌────────────────────────── Developer machine ────────────────────┐
│                                                                 │
│   client ──HTTP/JSON──▶ booking-api :8000  (/v1, /docs)          │
│                              │      booking-worker (expire holds)│
│                              ▼            docker compose        │
│   ┌──────────┐  ┌──────────┐  ┌──────────┐  ┌──────────────────┐ │
│   │ Postgres │  │  Valkey  │  │ Redpanda │◄─│ Redpanda Console │ │
│   │   :5432  │  │  :16379  │  │  :19092  │  │      :8080       │ │
│   └──────────┘  └──────────┘  └──────────┘  └──────────────────┘ │
└─────────────────────────────────────────────────────────────────┘
```

Valkey is used for seat locks when `HOLD_STRATEGY=redis`; Redpanda is provisioned but not used yet.

## Components

### Services

| Service | Module | Status | Responsibility |
|---|---|---|---|
| booking | `github.com/huydevct/ticket-booking/services/booking` | Core + seat holds | Accounts & auth, venues, events, seat maps, orders (seat holds) |

The booking module builds two binaries: `cmd/api` (HTTP API) and `cmd/worker` (background jobs: expiring holds).

### Data infrastructure

| Component | Version | Role |
|---|---|---|
| PostgreSQL | 18 | Primary data store (source of truth) |
| Valkey | 9.2 | Distributed seat locks (redis hold strategy); later cache and rate limiting (open-source Redis fork) |
| Redpanda | 26.3 | Event streaming, Kafka API compatible — planned |

## Service internals

The booking service follows a **hexagonal (ports & adapters)** layout:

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
    │   └── authn/           # argon2id password hashing, JWT access tokens
    ├── config/              # environment configuration
    ├── server/              # wires adapters + use cases (shared by main and e2e tests)
    └── platform/            # clock, logging helpers
```

Dependency rule: `adapter → app → domain`. `domain` imports no infrastructure; `app` only knows the interfaces in `app/ports.go`.

| Layer | Owns | Example |
|---|---|---|
| domain | Invariants and state machines | An event can be published only as a draft with ≥ 1 seat and before it starts |
| app | Orchestration, authorization, transactions | `PublishEvent` locks the event row, counts seats, calls `Event.Publish`, saves; `PlaceOrder` runs the configured `SeatHolder` inside the order transaction |
| adapters | Translation to/from the outside world | `postgres.mapErr` turns a unique violation into a domain conflict → HTTP 409 |

### Errors

Domain and app code return `*domain.Error` with a kind (`validation`, `not_found`, `conflict`, `unauthenticated`, `forbidden`).
The HTTP adapter maps the kind to a status code and renders an RFC 9457 problem. Any other error becomes a generic 500 and is logged with the request ID — internal details never reach clients.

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

### Event lifecycle

```
draft ──(add seats, edit)──▶ draft ──publish──▶ published ──cancel──▶ cancelled
  └────────────────────────────cancel──────────────────────────────▲
```

Non-admins only ever see `published` events; anything else returns 404 so drafts do not leak.

### Request handling

`requestID → accessLog → recoverer → securityHeaders → authenticate → router → handler`

Every log line written with the request context includes `request_id`, which is also returned in the `X-Request-ID` header and in error bodies.

### Graceful shutdown

On `SIGTERM`/`SIGINT`: `/readyz` starts returning 503 → wait `HTTP_SHUTDOWN_DELAY` (lets a load balancer stop routing) → `Server.Shutdown` waits for in-flight requests up to `HTTP_SHUTDOWN_TIMEOUT` → DB pool closes.

## Architecture decisions

| ADR | Title | Status |
|---|---|---|
| [0001](adr/0001-modular-monolith-first.md) | Start with a modular monolith, split services later | Accepted |
| [0002](adr/0002-sqlc-pgx-instead-of-orm.md) | Use sqlc + pgx instead of an ORM | Accepted |
| [0003](adr/0003-refresh-token-rotation.md) | Short-lived JWT + rotating refresh tokens with reuse detection | Accepted |
| [0004](adr/0004-openapi-contract-first.md) | Hand-written OpenAPI spec enforced by contract tests | Accepted |
| [0005](adr/0005-seat-hold-strategy.md) | Seat hold strategy under contention — conditional UPDATE by default | Accepted |
| [0006](adr/0006-idempotency-in-orders-table.md) | Idempotency for placing orders, stored in the `orders` table | Accepted |
