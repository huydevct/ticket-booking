# Ticket Booking

An event ticket booking system written in **Go**, focused on the hard problems of real-world ticketing:
many users competing for the same seat, consistent payments, asynchronous event processing and realtime updates.

> 🚧 Work in progress — see [docs/ROADMAP.md](docs/ROADMAP.md) for progress.

## Tech stack

Go · PostgreSQL · Valkey · Redpanda (Kafka API) · Docker · Kubernetes (k3s) · GitHub Actions · Cloudflare

## Quick start

Requirements: Go 1.27+, Docker (Compose v2), make.

```bash
make tools   # install pinned dev tools into ./bin
make up      # start Postgres, Valkey, Redpanda
make check   # lint + test
make run     # run the booking API
```

Details: [docs/getting-started.md](docs/getting-started.md).

## Documentation

| Document | Contents |
|---|---|
| [Getting started](docs/getting-started.md) | Setup, running the code, running tests, troubleshooting |
| [Architecture](docs/architecture.md) | Architecture overview, components, data flow |
| [Development](docs/development.md) | Repo layout, Make targets, code/test/migration/ADR conventions |
| [Configuration](docs/configuration.md) | Environment variables and ports |
| [ADRs](docs/adr/) | Architecture decisions and their rationale |
| [Roadmap](docs/ROADMAP.md) | Phased development plan |
