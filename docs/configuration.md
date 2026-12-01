# Configuration

Configuration is read from **environment variables** (12-factor). Two local files hold them, both git-ignored:

| File | Template | Read by |
|---|---|---|
| `.env` | `.env.example` | `docker compose` and the `Makefile` (infrastructure ports/credentials) |
| `services/<svc>/.env` | `services/<svc>/.env.example` | `make run SERVICE=<svc>` |

Never commit real secrets. Invalid or missing required values make the service **refuse to start** with a clear error.

## Local infrastructure (docker compose)

| Variable | Default | Description |
|---|---|---|
| `POSTGRES_USER` | `booking` | Postgres user |
| `POSTGRES_PASSWORD` | `booking` | Postgres password (local only) |
| `POSTGRES_DB` | `booking` | Default database |
| `POSTGRES_PORT` | `5432` | Postgres port on the host |
| `VALKEY_PORT` | `16379` | Valkey port on the host (avoids clashing with a local Redis on 6379) |
| `REDPANDA_KAFKA_PORT` | `19092` | Kafka API port on the host |
| `REDPANDA_CONSOLE_PORT` | `8080` | Redpanda Console port |

Other fixed Redpanda ports: `18081` (schema registry), `18082` (HTTP proxy), `19644` (admin API).

## Makefile

| Variable | Default | Description |
|---|---|---|
| `SERVICE` | `booking` | Service targeted by `run`, `generate`, `build-bin` and `migrate-*` |
| `DB_URL` | built from the `POSTGRES_*` variables | Connection string used by goose for migrations |

Override on the command line: `make migrate-up SERVICE=booking DB_URL=postgres://...`.

## Services

### booking

| Variable | Default | Required | Description |
|---|---|---|---|
| `DATABASE_URL` | — | ✅ | PostgreSQL connection string. Removed from the environment after reading |
| `DATABASE_MAX_CONNS` | `10` | | Max connections in the pool |
| `JWT_SECRET` | — | ✅ | HMAC key for access tokens, **≥ 32 bytes** (`openssl rand -base64 48`). Removed from the environment after reading |
| `JWT_ISSUER` | `ticket-booking` | | `iss` claim |
| `JWT_AUDIENCE` | `ticket-booking-api` | | `aud` claim |
| `ACCESS_TOKEN_TTL` | `15m` | | Access token lifetime (Go duration) |
| `REFRESH_TOKEN_TTL` | `720h` | | Refresh token lifetime; must be longer than the access token TTL |
| `HTTP_ADDR` | `:8000` | | Listen address |
| `HTTP_READ_HEADER_TIMEOUT` | `5s` | | Max time to read request headers (Slowloris protection) |
| `HTTP_READ_TIMEOUT` | `15s` | | Max time to read the whole request |
| `HTTP_WRITE_TIMEOUT` | `15s` | | Max time to write the response |
| `HTTP_IDLE_TIMEOUT` | `60s` | | Keep-alive idle timeout |
| `HTTP_SHUTDOWN_DELAY` | `0s` | | After SIGTERM, keep serving this long while `/readyz` returns 503 (set ~5–10s on Kubernetes) |
| `HTTP_SHUTDOWN_TIMEOUT` | `20s` | | Max time to wait for in-flight requests during shutdown |
| `LOG_LEVEL` | `info` | | `debug`, `info`, `warn`, `error` |
| `DOCS_ENABLED` | `true` | | Serve Swagger UI at `/docs` and the spec at `/openapi.yaml` |
| `HOLD_STRATEGY` | `conditional` | | How concurrent holds on a seat are serialized: `conditional`, `pessimistic` or `redis` ([ADR-0005](adr/0005-seat-hold-strategy.md)) |
| `ORDER_HOLD_TTL` | `10m` | | How long placed orders hold their seats |
| `VALKEY_URL` | — | for `redis` | `redis://host:port/db`. When set, the API connects at start-up and `/readyz` also pings Valkey. Removed from the environment after reading |
| `SEAT_LOCK_TTL` | `5s` | | Lifetime of a Valkey seat lock (`redis` strategy); only bounds how long a crashed client blocks seats |

### booking worker (`cmd/worker`)

Reads the same `services/booking/.env` with `make run-worker`.

| Variable | Default | Required | Description |
|---|---|---|---|
| `DATABASE_URL` | — | ✅ | Same database as the API |
| `DATABASE_MAX_CONNS` | `10` | | Pool size |
| `WORKER_INTERVAL` | `5s` | | Time between expiry rounds |
| `WORKER_BATCH_SIZE` | `100` | | Orders expired per transaction (1–10000) |
| `LOG_LEVEL` | `info` | | |

Durations use Go syntax: `300ms`, `15s`, `10m`, `720h`.

## Load test

`loadtest/run.sh` (used by `make loadtest`) reads `USERS` (default 5000), `SEATS` (100), `DB_CONNS` (20) and `K6_IMAGE` (`grafana/k6:1.8.3`).
