# Configuration

Configuration is read from **environment variables** (12-factor). Locally, put them in a `.env` file (copied from `.env.example`);
`.env` is read by both `docker compose` and the `Makefile`, and must never be committed.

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
| `SERVICE` | `booking` | Service targeted by `run` and `migrate-*` |
| `DB_URL` | built from the `POSTGRES_*` variables | Connection string used by goose for migrations |

Override on the command line: `make migrate-up SERVICE=booking DB_URL=postgres://...`.

## Services

### booking

No configuration variables yet.
