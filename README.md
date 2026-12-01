# Ticket Booking

An event ticket booking system written in **Go**, focused on the hard problems of real-world ticketing:
many users competing for the same seat, consistent payments, asynchronous event processing and realtime updates.

> 🚧 Work in progress — see [docs/ROADMAP.md](docs/ROADMAP.md) for progress.

## Features

- Accounts with argon2id passwords, short-lived JWT access tokens and rotating refresh tokens with reuse detection
- Venues, events (draft → published → cancelled) and seat maps, with role-based access (user / admin)
- **Seat holds under contention**: all-or-nothing orders held for 10 minutes, three interchangeable locking strategies (conditional UPDATE, `SELECT … FOR UPDATE`, Valkey lock + fencing token), idempotent `POST /v1/orders`, expiry worker with `SKIP LOCKED`
- **Load tested**: 5,000 simultaneous buyers for 100 seats — 0 double-sold seats for every strategy ([ADR-0005](docs/adr/0005-seat-hold-strategy.md))
- RFC 9457 error responses, cursor pagination, request IDs, structured logging, graceful shutdown
- OpenAPI 3 spec with Swagger UI, enforced by contract tests

## Tech stack

Go · PostgreSQL · Valkey · Redpanda (Kafka API) · Docker · Kubernetes (k3s) · GitHub Actions · Cloudflare

## Quick start

Requirements: Go 1.27+, Docker (Compose v2), make.

```bash
make tools                                                   # install pinned dev tools into ./bin
make up                                                      # start Postgres, Valkey, Redpanda
cp services/booking/.env.example services/booking/.env       # local service config
make migrate-up                                              # create the schema
make run                                                     # booking API on http://localhost:8000
```

Then open **http://localhost:8000/docs** (Swagger UI). Run the tests with `make check`.

Details: [docs/getting-started.md](docs/getting-started.md).

## Documentation

| Document | Contents |
|---|---|
| [Getting started](docs/getting-started.md) | Setup, running the code, running tests, troubleshooting |
| [API](docs/api.md) | Endpoints, authentication, errors, pagination, Swagger |
| [API flows](docs/api-flows.md) | Step by step: what each endpoint does inside (layers, SQL, transactions, errors) |
| [Database](docs/database.md) | ER diagram, tables, constraints, indexes, queries, locking |
| [Architecture](docs/architecture.md) | Components, layers, data model, key flows |
| [Development](docs/development.md) | Repo layout, Make targets, code/test/migration/API/ADR conventions |
| [Configuration](docs/configuration.md) | Environment variables and ports |
| [ADRs](docs/adr/) | Architecture decisions and their rationale |
| [Roadmap](docs/ROADMAP.md) | Phased development plan |
