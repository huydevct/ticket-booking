# Getting started

How to set up the local development environment, run the code and run the tests.

## Just want to see it run?

No Go needed, only Docker, `make` and `curl`:

```bash
make up && make app-up && make demo     # then http://localhost:8000/docs
```

Everything runs in containers ([docker.md › Profile app](docker.md#profile-app-the-whole-system-in-one-command)). The rest of this
page sets up the development environment, where the services run as processes on your machine.

## Requirements

| Tool | Version | Check |
|---|---|---|
| Go | 1.27+ | `go version` |
| Docker + Compose v2 | Docker 24+, Compose v2 | `docker compose version` |
| GNU Make | 4+ | `make --version` |
| curl, git | any | |

Go must be on your `PATH` (e.g. add `export PATH=$PATH:/usr/local/go/bin:$HOME/go/bin` to `~/.zshrc`).
Docker is needed both for the local infrastructure and for the integration/e2e tests.

**Editor (VS Code):** install the official Go extension (`golang.go`), then run **Go: Install/Update Tools** from the command palette and select all (gopls, dlv, …). Optional: REST Client (`humao.rest-client`) for [`api.http`](../services/booking/api.http).

## First-time setup

```bash
git clone https://github.com/huydevct/ticket-booking.git
cd ticket-booking

cp .env.example .env                                       # optional — infra ports/credentials
cp services/booking/.env.example services/booking/.env     # booking service config (required for make run)
cp services/payment/.env.example services/payment/.env     # payment service, worker and mock bank config
cp services/realtime/.env.example services/realtime/.env   # realtime (live seat map) config
make tools                                                 # install golangci-lint, goose, sqlc, buf (pinned) into ./bin
make up                                                    # start local infrastructure and wait until healthy
make db-create SERVICE=payment                             # only needed if your Postgres volume predates the payment service
make migrate-up                                            # booking schema (re-run after pulling: new migrations)
make migrate-up SERVICE=payment                            # payment schema
```

`INTERNAL_AUTH_SECRET` must be identical in both `.env` files (the templates already match).
Coming from an older checkout? Re-copy the `.env.example` files (Phase 4 added `SAGA_*`, `KAFKA_*`, `OUTBOX_*` and removed `PAYMENT_TIMEOUT`;
Phase 5 added `WAITING_ROOM_*`, `ADMISSION_TOKEN_TTL`, `RATE_LIMIT_*` and `services/realtime/.env`) and run `make migrate-up`.

After `make up`:

| Component | Address from the host |
|---|---|
| PostgreSQL | `localhost:5432` (user/password: `booking`; databases `booking`, `payment`) |
| Valkey | `localhost:16379` |
| Redpanda (Kafka API) | `localhost:19092` |
| Redpanda Console | http://localhost:8080 |

To change ports or settings, see [configuration.md](configuration.md).

## Running the API

A checkout goes booking API → booking worker → Kafka → payment worker → bank → … → booking worker. Run each process in its own terminal:

```bash
make run-mockbank                 # mock bank on :9200 (~20% random failures)
make run SERVICE=payment          # payment gRPC on :9090 (admin :9091) — booking's worker asks it about late payments
make run-worker SERVICE=payment   # payment worker: charges/refunds from Kafka, outbox relay, reconciliation (admin :9092)
make run-worker                   # booking worker: outbox relay, checkout saga, expiring holds (admin :9093)
make run                          # booking API on http://localhost:8000 (loads services/booking/.env)
make run SERVICE=realtime         # optional: live seat map on ws://localhost:8085 (admin :9094)
```

The API alone is enough for everything except paying: confirm then returns `202` and the order stays `confirming` until the workers run
(then the saga catches up — or, after `SAGA_STEP_TIMEOUT × (SAGA_MAX_ATTEMPTS + 1)`, fails the order).

| URL | What |
|---|---|
| http://localhost:8000/docs | Swagger UI — try every endpoint from the browser |
| http://localhost:8000/openapi.yaml | OpenAPI spec |
| http://localhost:8000/readyz | Readiness (checks the database) |
| http://localhost:9095/metrics | booking API metrics (requests per route, latency with exemplars); `/debug/pprof/` for profiles |
| http://localhost:9093/metrics | booking worker metrics (outbox, consumer, saga) |
| http://localhost:8080 | Redpanda Console — topics `payment.commands`, `payment.events`, `booking.seat-events`, consumer groups |
| ws://localhost:8085/v1/events/{id}/seats/live | Live seat map ([realtime.md](realtime.md#protocol)) |
| http://localhost:9094/metrics | realtime metrics (connections, drops, fan-out delay) |

### Everything on Kubernetes instead (optional)

`make k8s-tools && make tilt-up` runs the whole system in a local kind cluster (http://localhost:30080/docs, Tilt UI
http://localhost:10350). Step by step, checks and troubleshooting: [deployment.md › D](deployment.md#d-local-kubernetes-kind--tilt).

### Traces, metrics and dashboards (optional)

```bash
make obs-up      # adds Prometheus :19090, Tempo :4318, Grafana :3000
```

Uncomment `OTEL_EXPORTER_OTLP_ENDPOINT=http://localhost:4318` in each `services/*/.env` and restart the processes. Grafana
(http://localhost:3000, no login) has the **Ticket booking — RED** dashboard; Explore → Tempo finds traces, or paste the `X-Trace-ID`
of any response. Walkthrough: [observability.md › From a slow request to the slow span](observability.md#from-a-slow-request-to-the-slow-span).

Stop with `Ctrl+C` — the server shuts down gracefully (in-flight requests finish). Press `Ctrl+C` twice to force quit.

### Running the workers

`make run-worker` (booking) runs four jobs: expire pending orders past their hold time (every 5 s — correctness does not depend on it,
expired holds can be taken over anyway), relay the outbox to Kafka, consume payment events into the saga, and act on saga steps that time out.
`make run-worker SERVICE=payment` consumes the commands, relays payment's outbox and reconciles with the bank every 30 s.
Both create their Kafka topics on start-up and keep running (and retrying) if Kafka is not reachable yet.

### Trying the API

1. Open [`services/booking/api.http`](../services/booking/api.http) in VS Code (REST Client extension) or use Swagger UI.
2. Register `admin@example.com`, then grant it the admin role:
   ```bash
   make promote-admin email=admin@example.com
   ```
3. Log in (again) to get a token that carries the admin role, then create a venue, an event, seats, and publish.
4. Register a second (regular) user, log in, and place an order with `POST /v1/orders` (send an `Idempotency-Key` header), then confirm
   (`202`, status `confirming`) and poll `GET /v1/orders/{id}` until it is `confirmed` — or cancel it instead.
   Follow one checkout through both services: take `X-Trace-ID` from the confirm response and `grep` it in the four processes' logs.
5. Break the bank and watch what happens ([payments.md › Mock bank](payments.md#mock-bank)):
   ```bash
   curl -s -X PUT localhost:9200/admin/faults -d '{"hang_rate": 1}'        # charge outcome unknown → command retried; reconciliation settles it
   curl -s -X PUT localhost:9200/admin/faults -d '{"fail_before_rate": 1}' # bank down → breaker opens → saga re-sends, then fails + refunds
   curl -s -X PUT localhost:9200/admin/faults -d '{"latency_max": "300ms"}'  # healthy again
   curl -s localhost:9092/metrics | grep -E '^(bank_|kafka_consumer|outbox_)'
   curl -s localhost:9093/metrics | grep checkout_saga
   make psql SERVICE=payment     # SELECT * FROM ledger_account_balances;
   ```
6. Kill the payment worker (`Ctrl+C` or `kill -9`) in the middle of a checkout and start it again: the order still ends `confirmed` or
   `failed` + refunded. `make chaos-saga` automates exactly this.
7. Watch the seat map live while you place / confirm / cancel orders (any WebSocket client, e.g. `websocat`):
   ```bash
   websocat ws://localhost:8085/v1/events/<event-id>/seats/live
   ```
8. Flash sale: create an event with `"waiting_room": true`, then as a buyer `POST /v1/events/{id}/queue` → poll `GET …/queue` until
   `admitted` → place the order with header `Admission-Token: <admission_token>` ([api.md › Flash sales](api.md#flash-sales-waiting-room)).
   Hammer `POST /v1/orders` to see the rate limit answer `429`.

Swagger UI: click **Authorize** and paste the `access_token` from the login response.

### Building a binary

```bash
make build        # compile every module (checks only, no output)
make build-bin    # dist/booking-api, dist/booking-worker (static, stripped)
make build-bin SERVICE=payment   # dist/payment-api, dist/payment-worker, dist/payment-mockbank
```

**Debugging in VS Code:** open `services/booking/cmd/api/main.go`, set a breakpoint, press **F5** → *Go: Launch Package*.
Set `"envFile": "${workspaceFolder}/services/booking/.env"` in the launch configuration so the service gets its config.

## Running tests

```bash
make test        # all tests: unit + integration + e2e (needs Docker), with -race
make test-unit   # unit tests only (-short skips everything that needs Docker) — fast
make cover       # all tests with coverage → coverage/<module>.out
make lint        # golangci-lint
make fmt         # auto-format (gofumpt + goimports)
make check       # lint + test — same as CI
```

Integration and e2e tests start their own PostgreSQL and Valkey containers (testcontainers); they do **not** touch the databases from `make up`.

Load tests (`make loadtest`) are different: they run against the `make up` database and **wipe it** — see [development.md › Load testing](development.md#load-testing).

Running a subset (from inside the module directory):

```bash
cd services/booking
go test -race -count=1 -v -run 'TestAuthFlow/refresh' ./internal/e2e/
```

| Flag | Meaning |
|---|---|
| `-race` | Detect data races |
| `-count=1` | Bypass the test result cache |
| `-short` | Skip tests that need Docker |
| `-v` | Verbose output |
| `-run <regex>` | Only run tests whose name matches (`Parent/Subtest` works) |

View coverage as HTML: `go tool cover -html=coverage/booking.out`.

## Cleaning up

```bash
make down    # stop containers, keep data
make nuke    # stop containers and delete all local data (then run make migrate-up again)
make clean   # remove coverage/, dist/
```

## Troubleshooting

| Symptom | Cause / fix |
|---|---|
| `missing services/booking/.env` | `cp services/booking/.env.example services/booking/.env` |
| `invalid configuration: JWT_SECRET must be at least 32 bytes` | Set a longer `JWT_SECRET` in `services/booking/.env` (`openssl rand -base64 48`) |
| `ping database: ... connection refused` | Infrastructure is not running → `make up` |
| `relation "users" does not exist` | Schema not created → `make migrate-up` |
| `Bind for 0.0.0.0:<port> failed: port is already allocated` | The port is in use → change it in `.env` / `services/booking/.env` and restart |
| 403 `admin role required` right after `make promote-admin` | The role is inside the access token — log in again |
| `400 Idempotency-Key: header is required` | Add an `Idempotency-Key` header to `POST /v1/orders` |
| `422 Idempotency-Key was already used with a different request` | Use a new key for a new purchase attempt; reuse a key only to retry the same request |
| `HOLD_STRATEGY=redis requires VALKEY_URL` / `ping valkey: … refused` | Set `VALKEY_URL` in `services/booking/.env` and make sure `make up` is running |
| Data gone after `make loadtest` | Expected — the load test wipes the local DB. Recreate data via the API |
| Order stuck in `confirming` | The workers are not running (`make run-worker`, `make run-worker SERVICE=payment`) or cannot reach Kafka (`KAFKA_BROKERS`, `make up`). Check `localhost:9093/readyz` and the `saga` / `outbox` log lines |
| `relation "order_sagas" does not exist` / `outbox_messages` / `column "version" does not exist` | New migrations → `make migrate-up` and `make migrate-up SERVICE=payment` |
| `503 waiting room is not available` | `VALKEY_URL` is not set in `services/booking/.env` (or Valkey is down) |
| `403 … join the queue` on `POST /v1/orders` | The event has a waiting room: get an admission token first (`POST /v1/events/{id}/queue`) |
| `429 Too Many Requests` | Per-user rate limit — wait `Retry-After`; raise or disable (`RATE_LIMIT_BURST=0`) for local experiments |
| No live seat updates | The booking worker must run (its relay publishes the seat events) and realtime must reach Kafka (`localhost:9094/readyz`). A WebSocket from a browser page on another origin needs `WS_ALLOWED_ORIGINS` |
| `KAFKA_BROKERS: required environment variable` | Old `.env` → copy the new keys from `.env.example` |
| `admin server: listen tcp :9095: bind: address already in use` | Another booking API is running, or set `ADMIN_ADDR` in `services/booking/.env` |
| No traces in Grafana / Tempo | `OTEL_EXPORTER_OTLP_ENDPOINT` is not set in the process's `.env` (the booking API logs `trace_export=false` at start-up), or `make obs-up` is not running |
| Prometheus target `DOWN` (http://localhost:19090/targets) | That process is not running locally; Prometheus reaches the host as `host.docker.internal` |
| Exemplar dots missing on the dashboard | Traces are not sampled (`OTEL_TRACES_SAMPLER`), or the panel's *Exemplars* toggle is off |
| Tests fail with `Cannot connect to the Docker daemon` | Start Docker, or run `make test-unit` |
| `go: command not found` when running `make` | Go is not on your shell's `PATH` |
| `permission denied ... docker.sock` | `sudo usermod -aG docker $USER`, then log in again |
| A container never becomes `healthy` | `make logs s=<service>`; reset with `make nuke && make up` |
| Lint reports formatting issues | `make fmt` |
