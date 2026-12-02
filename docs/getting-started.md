# Getting started

How to set up the local development environment, run the code and run the tests.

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
make tools                                                 # install golangci-lint, goose, sqlc, buf (pinned) into ./bin
make up                                                    # start local infrastructure and wait until healthy
make db-create SERVICE=payment                             # only needed if your Postgres volume predates the payment service
make migrate-up                                            # booking schema
make migrate-up SERVICE=payment                            # payment schema
```

`INTERNAL_AUTH_SECRET` must be identical in both `.env` files (the templates already match).

After `make up`:

| Component | Address from the host |
|---|---|
| PostgreSQL | `localhost:5432` (user/password: `booking`; databases `booking`, `payment`) |
| Valkey | `localhost:16379` |
| Redpanda (Kafka API) | `localhost:19092` |
| Redpanda Console | http://localhost:8080 |

To change ports or settings, see [configuration.md](configuration.md).

## Running the API

Confirming an order calls the payment service, which calls the (mock) bank. Run each in its own terminal:

```bash
make run-mockbank             # mock bank on :9200 (~20% random failures)
make run SERVICE=payment      # payment gRPC on :9090, metrics on :9091
make run-worker SERVICE=payment   # optional: reconciliation every 30 s (admin :9092)
make run                      # booking API on http://localhost:8000 (loads services/booking/.env)
```

Booking starts even when payment is not running (the gRPC connection is lazy); only confirm then answers `503`.

| URL | What |
|---|---|
| http://localhost:8000/docs | Swagger UI — try every endpoint from the browser |
| http://localhost:8000/openapi.yaml | OpenAPI spec |
| http://localhost:8000/readyz | Readiness (checks the database) |

Stop with `Ctrl+C` — the server shuts down gracefully (in-flight requests finish). Press `Ctrl+C` twice to force quit.

### Running the worker

Expired seat holds are cleaned up by a separate process (correctness does not depend on it — expired holds can be taken over anyway):

```bash
make run-worker   # expires pending orders past their hold time every 5 s
```

### Trying the API

1. Open [`services/booking/api.http`](../services/booking/api.http) in VS Code (REST Client extension) or use Swagger UI.
2. Register `admin@example.com`, then grant it the admin role:
   ```bash
   make promote-admin email=admin@example.com
   ```
3. Log in (again) to get a token that carries the admin role, then create a venue, an event, seats, and publish.
4. Register a second (regular) user, log in, and place an order with `POST /v1/orders` (send an `Idempotency-Key` header), then confirm or cancel it.
5. Break the bank and watch what happens ([payments.md › Mock bank](payments.md#mock-bank)):
   ```bash
   curl -s -X PUT localhost:9200/admin/faults -d '{"hang_rate": 1}'        # confirm → 503 after ~8 s; the worker settles it later
   curl -s -X PUT localhost:9200/admin/faults -d '{"fail_before_rate": 1}' # bank down → breaker opens → fast 503
   curl -s -X PUT localhost:9200/admin/faults -d '{"latency_max": "300ms"}'  # healthy again
   curl -s localhost:9091/metrics | grep -E '^(bank_|grpc_server_handled)'
   make psql SERVICE=payment     # SELECT * FROM ledger_account_balances;
   ```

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
| Tests fail with `Cannot connect to the Docker daemon` | Start Docker, or run `make test-unit` |
| `go: command not found` when running `make` | Go is not on your shell's `PATH` |
| `permission denied ... docker.sock` | `sudo usermod -aG docker $USER`, then log in again |
| A container never becomes `healthy` | `make logs s=<service>`; reset with `make nuke && make up` |
| Lint reports formatting issues | `make fmt` |
