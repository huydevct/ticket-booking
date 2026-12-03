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
| `PROMETHEUS_PORT` | `19090` | Prometheus on the host (`make obs-up`) |
| `GRAFANA_PORT` | `3000` | Grafana on the host (`make obs-up`) |
| `BOOKING_HTTP_PORT` | `8000` | Booking API on the host (`make app-up`, `make demo`) |
| `REALTIME_PORT` | `8085` | Realtime WebSocket on the host (`make app-up`) |
| `COMPOSE_PROJECT_NAME` | `ticket-booking` | Prefix of containers and volumes: another value runs a second, separate copy of the stack (with other ports) |

Other fixed Redpanda ports: `18081` (schema registry), `18082` (HTTP proxy), `19644` (admin API). Tempo: `4318` (OTLP/HTTP in), `3200` (API).

## Makefile

| Variable | Default | Description |
|---|---|---|
| `SERVICE` | `booking` | Service targeted by `run`, `run-worker`, `generate`, `build-bin`, `db-create`, `psql` and `migrate-*` |
| `DB_NAME` | `$(SERVICE)` | Database of that service (`booking`, `payment`) |
| `DB_URL` | built from the `POSTGRES_*` variables and `DB_NAME` | Connection string used by goose for migrations |
| `against` | `main` | Git branch `make proto-breaking` compares the protos with |
| `BENCH`, `COUNT` | `.`, `1` | Benchmark regex and repetitions for `make bench` |
| `old`, `new` | — | Benchmark outputs compared by `make benchstat` |

Override on the command line: `make migrate-up SERVICE=payment DB_URL=postgres://...`.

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
| `PASSWORD_HASH_CONCURRENCY` | `4` | | Password hashes (argon2id, 19 MiB each) computed at once per process; others wait. Size it to the pod's memory limit: 4 × 19 MiB fits in 256 Mi |
| `PASSWORD_HASH_MAX_WAIT` | `3s` | | How long a login/registration waits for a hashing slot before `503` (load shedding instead of an OOM kill) |
| `HTTP_ADDR` | `:8000` | | Listen address |
| `ADMIN_ADDR` | `:9095` | | Internal admin port: `/metrics` (OpenMetrics, exemplars), `/healthz`, `/readyz`, `/debug/pprof/`. Never expose it publicly |
| `HTTP_READ_HEADER_TIMEOUT` | `5s` | | Max time to read request headers (Slowloris protection) |
| `HTTP_READ_TIMEOUT` | `15s` | | Max time to read the whole request |
| `HTTP_WRITE_TIMEOUT` | `15s` | | Max time to write the response |
| `HTTP_IDLE_TIMEOUT` | `60s` | | Keep-alive idle timeout |
| `HTTP_SHUTDOWN_DELAY` | `0s` | | After SIGTERM, keep serving this long while `/readyz` returns 503 and every response carries `Connection: close` (clients drop their kept-alive connections). Kubernetes: `2s`, after a 5s `preStop` ([kubernetes.md › Graceful shutdown](kubernetes.md#graceful-shutdown)) |
| `HTTP_SHUTDOWN_TIMEOUT` | `20s` | | Max time to wait for in-flight requests during shutdown |
| `LOG_LEVEL` | `info` | | `debug`, `info`, `warn`, `error` |
| `DOCS_ENABLED` | `true` | | Serve Swagger UI at `/docs` and the spec at `/openapi.yaml` |
| `HOLD_STRATEGY` | `conditional` | | How concurrent holds on a seat are serialized: `conditional`, `pessimistic` or `redis` ([ADR-0005](adr/0005-seat-hold-strategy.md)) |
| `ORDER_HOLD_TTL` | `10m` | | How long placed orders hold their seats |
| `VALKEY_URL` | — | for `redis` | `redis://host:port/db`. Needed for `HOLD_STRATEGY=redis`, waiting rooms and rate limiting; without it waiting rooms answer 503 and nothing is rate limited (a WARN at start-up). `/readyz` pings Valkey only with the `redis` strategy. Removed from the environment after reading |
| `SEAT_LOCK_TTL` | `5s` | | Lifetime of a Valkey seat lock (`redis` strategy); only bounds how long a crashed client blocks seats |
| `SAGA_STEP_TIMEOUT` | `30s` | | How long a checkout saga step waits for payment before acting (ask payment, re-send, compensate). Also used by the worker |
| `SAGA_MAX_ATTEMPTS` | `3` | | Charge attempts before the saga gives up (1–20). Confirm extends the hold to `SAGA_STEP_TIMEOUT × (SAGA_MAX_ATTEMPTS + 1)`. Must match the worker |
| `WAITING_ROOM_BATCH` | `50` | | Flash sales: buyers admitted per window ([realtime.md › Flash sales](realtime.md#flash-sales)) |
| `WAITING_ROOM_INTERVAL` | `1s` | | Length of an admission window (so the default admits 50 buyers/s per event) |
| `ADMISSION_TOKEN_TTL` | `10m` | | Validity of an admission token; an admitted buyer gets a new one by asking the queue again |
| `RATE_LIMIT_PER_SECOND` | `2` | | Per-user token bucket refill rate for place order, confirm, cancel, join queue |
| `RATE_LIMIT_BURST` | `10` | | Bucket size (requests allowed at once). `0` disables rate limiting |

The API no longer talks to the payment service: confirm writes a command to the outbox and the worker does the rest.

### booking worker (`cmd/worker`)

Reads the same `services/booking/.env` with `make run-worker`. Jobs: expire holds, outbox relay, saga consumer, saga timeouts.

| Variable | Default | Required | Description |
|---|---|---|---|
| `DATABASE_URL` | — | ✅ | Same database as the API |
| `DATABASE_MAX_CONNS` | `10` | | Pool size |
| `WORKER_INTERVAL` | `5s` | | Time between expiry rounds (saga timeouts are checked every `min(WORKER_INTERVAL, SAGA_STEP_TIMEOUT/5)`) |
| `WORKER_BATCH_SIZE` | `100` | | Orders expired / sagas handled per round (1–10000) |
| `WORKER_ADMIN_ADDR` | `:9093` | | HTTP `/metrics`, `/healthz`, `/readyz` (database + Kafka reachable) |
| `SAGA_STEP_TIMEOUT`, `SAGA_MAX_ATTEMPTS` | `30s`, `3` | | As for the API — keep them equal |
| `KAFKA_BROKERS` | — | ✅ | Comma-separated seed brokers, e.g. `localhost:19092` |
| `KAFKA_TOPIC_PARTITIONS` | `3` | | Partitions of topics the worker creates at start-up (`payment.commands`, `payment.events`, `booking.seat-events`, retry/DLQ topics) |
| `KAFKA_CONSUMER_MAX_ATTEMPTS` | `5` | | Deliveries of a failing message (first + retries) before the dead-letter topic |
| `KAFKA_CONSUMER_RETRY_DELAY` | `5s` | | How long a failed message waits in the retry topic |
| `OUTBOX_POLL_INTERVAL` | `1s` | | Safety-net poll of the relay. Normally it wakes up on `NOTIFY` at commit ([ADR-0016](adr/0016-outbox-relay-listen-notify.md)); the poll only catches notifications lost while the `LISTEN` connection reconnects |
| `OUTBOX_BATCH_SIZE` | `100` | | Rows published per relay transaction (1–10000) |
| `PAYMENT_ADDR` | — | | Optional gRPC address of payment (`localhost:9090`). When set, a timed-out saga step first asks `GetPayment` instead of blindly re-sending |
| `INTERNAL_AUTH_SECRET` | — | with `PAYMENT_ADDR` | HMAC key for service tokens, **≥ 32 bytes**, same value as in the payment service. Removed from the environment after reading |
| `LOG_LEVEL` | `info` | | |

### realtime service

`services/realtime/.env` (copy from `.env.example`), `make run SERVICE=realtime`. No database.

| Variable | Default | Required | Description |
|---|---|---|---|
| `KAFKA_BROKERS` | — | ✅ | Comma-separated seed brokers, e.g. `localhost:19092` |
| `SEAT_EVENTS_TOPIC` | `booking.seat-events` | | Topic to fan out (created at start-up if missing) |
| `HTTP_ADDR` | `:8085` | | WebSocket endpoint `GET /v1/events/{id}/seats/live` (+ `/healthz`) |
| `ADMIN_ADDR` | `:9094` | | `/metrics`, `/healthz`, `/readyz` (Kafka reachable) |
| `WS_CLIENT_BUFFER` | `64` | | Messages queued per client; a client further behind is disconnected (backpressure) |
| `WS_PING_INTERVAL` | `20s` | | Ping period |
| `WS_PING_TIMEOUT` | `10s` | | A pong must arrive within this (shorter than the interval), or the connection is closed |
| `WS_WRITE_TIMEOUT` | `5s` | | Max time to write one message |
| `WS_MAX_CONNECTIONS` | `10000` | | Above this, new connections get 503 (≈ 34 KiB RSS per connection, [realtime.md](realtime.md#capacity)) |
| `WS_ALLOWED_ORIGINS` | — | | Browser origins (host patterns, comma-separated, e.g. `tickets.example.com,localhost:*`) allowed besides the service's own. Clients without `Origin` (not browsers) are always allowed |
| `SHUTDOWN_TIMEOUT` | `10s` | | After SIGTERM: time for clients to receive 1001 and disconnect |
| `LOG_LEVEL` | `info` | | |

### payment API (`cmd/api`)

`services/payment/.env`, `make run SERVICE=payment`.

| Variable | Default | Required | Description |
|---|---|---|---|
| `DATABASE_URL` | — | ✅ | The `payment` database. Removed from the environment after reading |
| `DATABASE_MAX_CONNS` | `10` | | Pool size |
| `INTERNAL_AUTH_SECRET` | — | ✅ | Verifies service tokens, **≥ 32 bytes**, shared with callers. Removed from the environment after reading |
| `ALLOWED_CALLERS` | `booking` | | Comma-separated services allowed to call (`PERMISSION_DENIED` otherwise) |
| `GRPC_ADDR` | `:9090` | | gRPC listen address |
| `ADMIN_ADDR` | `:9091` | | HTTP `/metrics`, `/healthz`, `/readyz` |
| `GRPC_REFLECTION` | `false` | | Enable gRPC server reflection (for `grpcurl`); `true` in `.env.example` |
| `PAYMENT_MAX_CALL_DURATION` | `10s` | | Upper bound for one call when the caller sent no deadline (or a longer one) |
| `SHUTDOWN_DELAY` | `0s` | | After SIGTERM, report `NOT_SERVING` this long before stopping |
| `SHUTDOWN_TIMEOUT` | `20s` | | Max time for in-flight calls during `GracefulStop` |
| `LOG_LEVEL` | `info` | | |
| `BANK_URL` | — | ✅ | Base URL of the bank (`http://localhost:9200` for the mock bank) |
| `BANK_ATTEMPT_TIMEOUT` | `2s` | | Timeout of one HTTP attempt |
| `BANK_MAX_ATTEMPTS` | `4` | | Attempts per bank call (1 = no retry) |
| `BANK_BACKOFF_INITIAL` | `100ms` | | First backoff cap; doubles per attempt, full jitter |
| `BANK_BACKOFF_MAX` | `1s` | | Backoff cap |
| `BANK_BREAKER_THRESHOLD` | `5` | | Consecutive failures that open the circuit |
| `BANK_BREAKER_OPEN_TIMEOUT` | `10s` | | How long the circuit stays open before one probe |

### payment worker (`cmd/worker`)

Same `.env`, `make run-worker SERVICE=payment`. Jobs: commands consumer, outbox relay, reconciliation.
Uses `DATABASE_*`, `BANK_*`, `PAYMENT_MAX_CALL_DURATION` and `LOG_LEVEL` as above, plus:

| Variable | Default | Description |
|---|---|---|
| `WORKER_ADMIN_ADDR` | `:9092` | HTTP `/metrics`, `/healthz`, `/readyz` (database + Kafka reachable) |
| `KAFKA_BROKERS` | — (required) | Comma-separated seed brokers |
| `KAFKA_TOPIC_PARTITIONS`, `KAFKA_CONSUMER_MAX_ATTEMPTS`, `KAFKA_CONSUMER_RETRY_DELAY` | `3`, `5`, `5s` | As for the booking worker |
| `OUTBOX_POLL_INTERVAL`, `OUTBOX_BATCH_SIZE` | `1s`, `100` | As for the booking worker |
| `RECONCILE_INTERVAL` | `30s` | Time between reconciliation runs |
| `RECONCILE_PENDING_GRACE` | `30s` | A pending payment untouched this long is looked up at the bank |
| `RECONCILE_ABANDON_AFTER` | `1h` | A pending payment the bank does not know after this long becomes `failed/abandoned` |
| `RECONCILE_WINDOW` | `24h` | How far back bank charges are compared |
| `RECONCILE_BATCH_SIZE` | `100` | Stale pending payments handled per run |

### mock bank (`cmd/mockbank`)

Same `.env`, `make run-mockbank`. Faults can also be changed at runtime with `PUT /admin/faults` ([payments.md › Mock bank](payments.md#mock-bank)).

| Variable | Default | Description |
|---|---|---|
| `MOCKBANK_ADDR` | `:9200` | Listen address |
| `MOCKBANK_LATENCY_MIN`, `MOCKBANK_LATENCY_MAX` | `20ms`, `300ms` | Random processing delay |
| `MOCKBANK_FAIL_BEFORE_RATE` | `0.10` | 503 without charging |
| `MOCKBANK_FAIL_AFTER_RATE` | `0.05` | 500 **after** charging |
| `MOCKBANK_HANG_RATE`, `MOCKBANK_HANG_DURATION` | `0.05`, `30s` | No answer **after** charging |
| `MOCKBANK_DECLINE_ABOVE` | `50000000` | Larger amounts are declined (0 = never) |

### Tracing (every process)

Standard OpenTelemetry variables, read by the SDK ([observability.md](observability.md#traces)). Commented out in each `.env.example`.

| Variable | Default | Description |
|---|---|---|
| `OTEL_EXPORTER_OTLP_ENDPOINT` | — | OTLP/HTTP endpoint, e.g. `http://localhost:4318` (Tempo from `make obs-up`). Unset: spans are created but not exported |
| `OTEL_TRACES_SAMPLER` | `parentbased_always_on` | `parentbased_traceidratio` in production |
| `OTEL_TRACES_SAMPLER_ARG` | — | Ratio for `traceidratio`, e.g. `0.1` |
| `OTEL_SERVICE_NAME` | name of the binary | `booking-api`, `booking-worker`, `payment-api`, `payment-worker`, `mockbank`, `realtime` |
| `OTEL_RESOURCE_ATTRIBUTES` | — | Extra attributes, e.g. `deployment.environment=local` |
| `OTEL_TRACES_EXPORTER` | `otlp` | `none` disables export |

### migrate (`cmd/migrate`, booking and payment)

Applies the migrations embedded in the binary, then exits (a Kubernetes Job; `make migrate-up` with goose stays the local way).

| Variable | Default | Description |
|---|---|---|
| `DATABASE_URL` | — (required) | The service's database |
| `MIGRATE_WAIT` | `60s` | How long to wait for the database to accept connections (Job: `5m`) |
| `LOG_LEVEL` | `info` | |

## Kubernetes

Values live in `deploy/k8s/base/<svc>/<svc>.env` (ConfigMaps, rolled out on change) and in the overlay's Secrets
(`deploy/k8s/overlays/local/secrets/*.env`, dev values); `DATABASE_URL` is assembled in each pod spec from the `booking-db` /
`payment-db` Secrets (`postgres://$(DB_USER):$(DB_PASSWORD)@pg-rw.ticket-booking-data.svc.cluster.local:5432/<db>?sslmode=require`).
Differences from local development:

| Variable | Kubernetes value | Why |
|---|---|---|
| `VALKEY_URL`, `KAFKA_BROKERS`, `BANK_URL` | `*.ticket-booking-data.svc.cluster.local`, `mockbank.ticket-booking.svc…` | Service DNS names |
| `PAYMENT_ADDR` | `payment-api-headless.ticket-booking.svc.cluster.local:9090` | Headless Service: the gRPC client balances over every pod |
| `HTTP_SHUTDOWN_DELAY` / `SHUTDOWN_DELAY` | `2s` / `0s` | After `preStop` (5s) — see [kubernetes.md](kubernetes.md#graceful-shutdown) |
| `GOMEMLIMIT` | the container's memory limit (downward API) | Go GC works harder before the kernel would OOM-kill |
| `GRPC_REFLECTION` | `false` | |
| `LOG_LEVEL` | `info` (`debug` for booking in `overlays/local`) | |
| `OTEL_EXPORTER_OTLP_ENDPOINT` | unset locally; production: `http://otel-collector.infra.svc.cluster.local:4318` | Production sends traces to the OTel Collector → Grafana Cloud |
| `WS_ALLOWED_ORIGINS` (realtime) | production: `<domain>,app.<domain>` (`overlays/prod/patches/realtime-origins.yaml`) | Browsers may open the WebSocket only from the site's pages |

Makefile variables: `KIND_CLUSTER` (`ticket-booking`), `IMAGE_TAG` (`dev`), `SEATS` (`k8s-seed`, 100), and the pinned versions
(`KIND_VERSION`, `KUBECTL_VERSION`, `TILT_VERSION`, `HELM_VERSION`, `*_CHART_VERSION`). Image build arguments: `SERVICE`
(`booking`, `payment`, `realtime`), `VERSION` (git SHA → `service.version`).

### Production (k3s)

Secrets are SealedSecrets in git, created by `make seal-secrets` ([deployment.md › I6](deployment.md#i6-argo-cd-and-the-secrets)):

| Secret | Namespace | Keys | Source |
|---|---|---|---|
| `booking-secrets` | `ticket-booking` | `JWT_SECRET`, `INTERNAL_AUTH_SECRET` | generated |
| `payment-secrets` | `ticket-booking` | `INTERNAL_AUTH_SECRET` (same value) | generated |
| `booking-db`, `payment-db` | `ticket-booking` and `ticket-booking-data` | `username`, `password` | generated, same password in both |
| `cloudflared` | `infra` | `TUNNEL_TOKEN` | Cloudflare tunnel |
| `grafana-cloud` | `infra` | `GRAFANA_CLOUD_OTLP_ENDPOINT`, `GRAFANA_CLOUD_INSTANCE_ID`, `GRAFANA_CLOUD_TOKEN` | Grafana Cloud |
| `r2-backup` | `ticket-booking-data` | `ACCESS_KEY_ID`, `SECRET_ACCESS_KEY`, `REGION` (`auto`) | Cloudflare R2 token |

Placeholders set once by `make prod-config DOMAIN=… R2_ACCOUNT_ID=…`: `example.com` (Argo CD URL and Ingress, API/WebSocket
Ingress, allowed origins) and `R2_ACCOUNT_ID` (R2 endpoint in `deploy/k8s/data/prod/backup/backup.yaml`). Makefile: `PROD_CONTEXT`
(`k3s-home`), `NAMES` (`seal-secrets`), `KUBESEAL_VERSION`; `deploy/k3s/install.sh`: `K3S_VERSION`; `host-setup.sh`: `LAN`.

## CI

Makefile variables for the CI targets: `MODULES=<dir>` (limit Go targets to one module), `IMAGES=<svc …>` and `IMAGE_TAG`
(`images`, `scan`), `TRIVY_SEVERITY` (`HIGH,CRITICAL`), `against=<git ref>` (`proto-breaking`). Versions: `GOVULNCHECK_VERSION`,
`ACTIONLINT_VERSION`, `HADOLINT_VERSION`, `KUBECONFORM_VERSION`, `KUSTOMIZE_VERSION`, `TRIVY_VERSION`.

GitHub (not in git; applied by `.github/setup/github-setup.sh`): environment `prod` with secret `DEPLOY_KEY`. Workflows use no other
secret — registry login and signing use the job's own `GITHUB_TOKEN` and OIDC token.

## Ports

| Port | Process |
|---|---|
| 8000 | booking API |
| 9095 | booking API admin (`/metrics`, `/healthz`, `/readyz`, `/debug/pprof/`) |
| 9090 | payment gRPC |
| 9091 | payment API admin (`/metrics`, `/healthz`, `/readyz`, `/debug/pprof/`) — every admin port serves pprof |
| 9092 | payment worker admin |
| 9093 | booking worker admin |
| 8085 | realtime WebSocket |
| 9094 | realtime admin |
| 9200 | mock bank |
| 5432, 16379, 19092, 8080 | Postgres, Valkey, Redpanda, Redpanda Console |
| 19090, 3000, 4318, 3200 | Prometheus, Grafana, Tempo OTLP/HTTP, Tempo API (`make obs-up`) |
| 30080, 30085 | booking API, realtime in the kind cluster (NodePorts, bound to 127.0.0.1) |
| 10350 | Tilt UI |

Durations use Go syntax: `300ms`, `15s`, `10m`, `720h`.

## Load test

`loadtest/run.sh` (used by `make loadtest`) reads `USERS` (default 5000), `SEATS` (100), `DB_CONNS` (20) and `K6_IMAGE` (`grafana/k6:1.8.3`).
The load test only places orders, so it needs neither the worker, Kafka nor the payment service. It runs the API with
`RATE_LIMIT_BURST=0` (rate limiting off): it measures the hold strategies, not the limiter.

## Realtime fan-out test

`make ws-fanout ARGS="-conns 10000"` ([development.md](development.md#realtime-fan-out-test)) starts `dist/realtime-api` on port **18085**
(admin 19085) against the local Redpanda with its own topic. Flags: `-conns` (10000), `-dialers` (200 concurrent dials), `-brokers`
(`localhost:19092`), `-port`.

## Chaos test

`make chaos-saga` ([development.md › Chaos test](development.md#chaos-test-checkout-saga)) runs every binary with its own settings
(short saga timeouts, fast reconciliation) against dedicated databases `booking_chaos` / `payment_chaos` and booking's API on port **18000**.
Flags (pass with `ARGS="..."`): `-orders` (per wave, 15), `-down` (outage length), `-step-timeout` (5s), `-settle-timeout` (3m),
`-outbox-poll` (relay safety-net poll; the chaos scenario uses `100ms`), `-scenario` (`chaos` or `latency`).

## Checkout latency

`make checkout-latency` is the same program with `-scenario latency -orders 50`: a healthy bank (10 ms, no faults), sequential checkouts,
then the idle transactions per second of both databases ([observability.md › Checkout latency](observability.md#checkout-latency)).
It needs the same free ports as the chaos test (18000, 9090–9093, 9095, 9200).
