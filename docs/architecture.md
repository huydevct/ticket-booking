# Architecture

This document describes the **current** architecture of the system. For the target architecture and plan, see [ROADMAP.md](ROADMAP.md).
For the reasoning behind each decision, see [adr/](adr/).

## Overview

A monorepo of multiple Go modules, tied together by a Go workspace (`go.work`).
The system starts as a **modular monolith** and splits into separate services only when there is a clear reason to ([ADR-0001](adr/0001-modular-monolith-first.md)).

```
┌────────────────────────── Developer machine ────────────────────┐
│                                                                 │
│   booking-api (go run)                                          │
│        │                                                        │
│        ▼              docker compose                            │
│   ┌──────────┐  ┌──────────┐  ┌──────────┐  ┌──────────────────┐ │
│   │ Postgres │  │  Valkey  │  │ Redpanda │◄─│ Redpanda Console │ │
│   │   :5432  │  │  :16379  │  │  :19092  │  │      :8080       │ │
│   └──────────┘  └──────────┘  └──────────┘  └──────────────────┘ │
└─────────────────────────────────────────────────────────────────┘
```

## Components

### Services

| Service | Module | Status | Responsibility |
|---|---|---|---|
| booking | `github.com/huydevct/ticket-booking/services/booking` | Scaffold | Events, venues, seats, seat holds, orders |

### Data infrastructure

| Component | Version | Role |
|---|---|---|
| PostgreSQL | 18 | Primary data store (source of truth) |
| Valkey | 9.2 | Cache, distributed locks, rate limiting (open-source Redis fork) |
| Redpanda | 26.3 | Event streaming, Kafka API compatible |

## Service internals

Each service follows a **hexagonal (ports & adapters)** layout:

```
services/<name>/
├── cmd/<binary>/      # entrypoint: load config, wire dependencies, run
├── internal/
│   ├── domain/        # entities, value objects, business rules — pure Go, no infrastructure imports
│   ├── app/           # use cases; defines the interfaces (ports) it needs
│   └── adapter/       # port implementations: http, postgres, redis, kafka, grpc
└── migrations/        # SQL migrations (goose)
```

Dependency rule: `adapter → app → domain`. `domain` never imports infrastructure packages.

## Architecture decisions

| ADR | Title | Status |
|---|---|---|
| [0001](adr/0001-modular-monolith-first.md) | Start with a modular monolith, split services later | Accepted |
