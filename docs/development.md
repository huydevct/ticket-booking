# Development

Working conventions for this repo. For setup and running, see [getting-started.md](getting-started.md).

## Repository layout

```
ticket-booking/
├── go.work                     # Go workspace — lists every module
├── services/
│   ├── booking/                # booking service module
│   │   ├── cmd/api/            # HTTP API entrypoint
│   │   ├── cmd/worker/         # background worker entrypoint
│   │   ├── api/openapi.yaml    # HTTP contract
│   │   ├── internal/           # domain, app, adapters, ... (see architecture.md)
│   │   ├── migrations/         # goose SQL migrations
│   │   ├── sqlc.yaml           # sqlc configuration
│   │   ├── api.http            # manual requests (REST Client)
│   │   └── .env.example        # service config template
│   ├── payment/                # payment service module
│   │   ├── cmd/{api,worker,mockbank}/
│   │   ├── internal/           # domain, app, adapters, resilience, mockbank, ...
│   │   ├── migrations/, sqlc.yaml, .env.example
│   └── realtime/               # realtime service module (WebSocket seat map, no database)
│       ├── cmd/api/
│       ├── internal/           # feed (Kafka), hub (fan-out), ws (connections), server, e2e
│       └── .env.example
├── proto/                      # Protobuf contracts (payment/v1: payment.proto = gRPC, messages.proto = Kafka commands/events;
│                               #   booking/v1/seat_events.proto = seat events for realtime)
├── gen/go/                     # module: Go code generated from proto/ (committed, do not edit)
├── pkg/                        # module: shared infrastructure (logx, clock, svcauth, grpcx, tracing, admin, migrate, dbx, kafkax, outbox, testkit)
├── buf.yaml, buf.gen.yaml      # buf lint/breaking rules, code generation
├── compose/postgres/initdb.d/  # SQL run on a fresh Postgres volume (creates the payment database)
├── compose/observability/      # Prometheus (scrape config, SLO + ops alert rules + promtool tests), Tempo, Grafana (datasources, dashboards)
├── .github/                    # workflows (ci.yml, release.yml), scripts (change detection), setup (ruleset, github-setup.sh), dependabot
├── Dockerfile, .dockerignore   # one image per service (all its commands), distroless nonroot (docs/docker.md)
├── Tiltfile                    # local Kubernetes dev loop (make tilt-up)
├── deploy/                     # kind + Calico, k3s (prod host), Argo CD apps, platform, Helm values, Kustomize base/overlays/data, scripts (docs/kubernetes.md)
├── docs/                       # documentation + ADRs; assets/demo.gif (make demo-gif)
├── scripts/                    # demo.sh (make demo), demo.tape + demo-recorder.Dockerfile (make demo-gif)
├── loadtest/                   # k6: seat contention test (seed, script, verification), prod.js (make loadtest-prod)
│   ├── sagachaos/              # module: chaos test of the checkout saga (make chaos-saga) + checkout latency (make checkout-latency)
│   ├── wsfanout/               # module: memory per WebSocket + fan-out latency (make ws-fanout)
│   ├── rollout/                # module: zero-downtime rollout check on Kubernetes (make k8s-rollout-test)
│   └── k8schaos/               # module: delete pods mid-traffic in a cluster, check what users saw and the data (make k8s-chaos)
├── compose.yaml                # local infrastructure; profiles obs (observability) and app (everything in containers)
├── Makefile                    # all dev commands
├── .golangci.yml               # lint/format configuration
├── .env.example                # infrastructure config template
├── bin/                        # installed tools (git-ignored)
└── dist/                       # built binaries (git-ignored)
```

## Make targets

Run `make` (or `make help`) for the full list.

| Group | Target | Description |
|---|---|---|
| Tools | `tools` | Install pinned tools into `./bin` |
| Infrastructure | `up` / `down` / `nuke` | Start / stop / stop and delete data |
| | `app-up` / `app-down` | The whole system in containers (compose profile `app`, [docker.md](docker.md#profile-app-the-whole-system-in-one-command)) / remove those containers |
| | `demo`, `demo-gif` | Scripted purchase through the API (needs `app-up`) / record it as `docs/assets/demo.gif` with VHS |
| | `ps`, `logs s=<svc>`, `psql [SERVICE=<svc>]` | Status, logs, open a psql shell on the service's database |
| | `db-create SERVICE=<svc>` | Create the service's database if it does not exist (needed for `payment` on a volume created before Phase 3) |
| Dev | `run SERVICE=<svc>` | Run a service's API with `services/<svc>/.env` (`booking`, `payment`, `realtime`) |
| | `run-worker SERVICE=<svc>` | Run the background worker with `services/<svc>/.env` (booking: expiry, outbox relay, saga; payment: commands, outbox relay, reconciliation) |
| | `run-mockbank` | Run the mock bank with `services/payment/.env` |
| Proto | `proto` | `buf lint` + regenerate `gen/go` |
| | `proto-breaking [against=<branch>]` | Fail on backwards-incompatible proto changes compared with `main` |
| | `generate SERVICE=<svc>` | Regenerate sqlc code |
| | `promote-admin email=<x>` | Give a registered user the admin role |
| | `build`, `build-bin SERVICE=<svc>`, `tidy` | Compile all / build every `cmd/*` of a service into `dist/<svc>-<cmd>` / `go mod tidy` all |
| Quality | `fmt`, `lint`, `test`, `test-unit`, `cover`, `check` | Format, lint, all tests, unit tests only, coverage, lint + test |
| Migrations | `migrate-create name=<x>`, `migrate-up`, `migrate-down`, `migrate-status` | Manage migrations (goose) |
| Load test | `loadtest strategy=<s>`, `loadtest-all` | k6 seat contention test (**wipes the local DB**) |
| | `loadtest-prod BASE_URL=… ADMIN_EMAIL=… ADMIN_PASSWORD=…` | Moderate k6 traffic against a deployment ([kubernetes.md › Chaos and load](kubernetes.md#chaos-and-load-in-the-cluster)) |
| Chaos | `chaos-saga [ARGS="…"]` | Kill payment in the middle of checkouts, restart it, verify both databases are consistent (own DBs, see below) |
| Realtime | `ws-fanout [ARGS="-conns 10000"]` | Open N WebSocket connections to a real realtime binary: memory per connection, fan-out latency (see below) |
| Observability | `obs-up` / `obs-down` | Start / stop Prometheus, Tempo and Grafana (with the infrastructure) — [observability.md](observability.md) |
| | `obs-reload` | Reload Prometheus after editing its config or rules |
| | `rules-test` | `promtool check config` + unit tests of the SLO and ops alert rules |
| Performance | `bench [BENCH=<regex>] [COUNT=n]` | Go benchmarks of every module (`-short`: Docker tests are skipped) |
| | `benchstat old=<f> new=<f>` | Compare two `make bench` outputs with significance testing |
| | `checkout-latency [ARGS="…"]` | Sequential checkouts against real binaries: confirm → confirmed p50/p90/p99 + idle DB load (see below) |
| CI | `ci` | Everything a pull request runs (lint, mod-check, vuln, cover, proto-check, lint-docker, lint-k8s, lint-actions, images, scan) |
| | `ci-tools` | Install govulncheck, actionlint, hadolint, kubeconform, kustomize, trivy |
| | `vuln`, `mod-check` | govulncheck / `go mod tidy -diff`, per module, outside the workspace (`GOWORK=off`, as the image is built) |
| | `proto-check`, `proto-breaking against=<ref>` | buf lint + generated code up to date / breaking changes vs a git ref |
| | `lint-docker`, `lint-k8s`, `lint-actions` | hadolint / kustomize + kubeconform on every kustomization / actionlint |
| | `images`, `scan` | Build the images (`IMAGES=`, `IMAGE_TAG=`) / Trivy them |
| Kubernetes | `k8s-tools` | Install kind, kubectl, tilt, helm, kubeseal (pinned) into `./bin` |
| | `k8s-up` / `k8s-down` | Create (with Calico) / delete the kind cluster |
| | `tilt-up` / `tilt-down` | Cluster + Tilt (UI :10350) / remove what Tilt deployed |
| | `k8s-deploy` | Everything without Tilt: add-ons, data services, images, migrations, services |
| | `k8s-addons`, `k8s-images`, `k8s-validate` | Helm add-ons / build + `kind load` the images / server-side dry run of every kustomization |
| | `k8s-seed [SEATS=n]`, `k8s-psql [SERVICE=]` | Demo event in the cluster (empties booking tables) / psql into the cluster database |
| | `k8s-netpol-check`, `k8s-rollout-test [ARGS=…]` | NetworkPolicy allow/deny matrix / dropped requests during a rolling update |
| | `k8s-chaos SCENARIO=payment\|postgres [CONTEXT= API=]` | Delete payment pods / the PostgreSQL primary under traffic, check what users saw and the data |
| Production (context `k3s-home`, [deployment.md › I](deployment.md#i-production-k3s-at-home-argo-cd-cloudflare-tunnel)) | `prod-config DOMAIN= R2_ACCOUNT_ID=` | Put the domain and Cloudflare account ID into the prod manifests (once) |
| | `argocd-bootstrap`, `argocd-password`, `argocd-ui` | Install Argo CD + the root app (once) / initial admin password / UI on :8080 by port-forward |
| | `seal-secrets [NAMES=…]`, `sealed-secrets-key-backup` | Create/rotate SealedSecrets / export the controller's private key for offline storage |
| | `prod-status`, `pg-backup-now`, `pg-restore-test` | Applications, pods, backups / base backup now / restore into a throw-away cluster and compare |
| Cleanup | `clean` | Remove `coverage/`, `dist/` |

`build`, `tidy`, `fmt`, `lint`, `test`, `test-unit` and `cover` loop over **every module** in `go.work`.

## Tooling

| Tool | Version | Used for |
|---|---|---|
| golangci-lint | v2.15.0 | Linting + formatting |
| goose | v3.30.2 | Database migrations (CLI via Make, library in tests) |
| sqlc | v1.31.1 | Generating type-safe Go code from SQL |
| buf | v1.75.0 | Protobuf lint, breaking-change detection, code generation |
| protoc-gen-go / protoc-gen-go-grpc | v1.36.12 / v1.6.2 | buf plugins (run locally from `./bin`, no remote plugins) |
| govulncheck | v1.10.0 | Known vulnerabilities reachable from our code (`make vuln`) |
| hadolint, kubeconform, kustomize, actionlint | v2.15.1, v0.8.0, v5.8.3, v1.7.12 | Dockerfile, manifests, workflows (`make lint-docker lint-k8s lint-actions`) |
| trivy | 0.77.0 | Image vulnerability scan (`make scan`) |

Versions are pinned in the `Makefile`. `make ci-tools` installs the CI ones (CI uses the same). To upgrade, change the `*_VERSION` variable and run `make tools` — the tool reinstalls automatically thanks to the `bin/.<tool>-<version>` stamp file.

Key libraries of the booking service: `pgx/v5` (Postgres driver), `go-redis/v9` (Valkey), `golang-jwt/jwt/v5`, `x/crypto/argon2`, `google/uuid` (UUIDv7), `caarlos0/env` (config), `testcontainers-go` and `kin-openapi` (tests only). Load tests use k6 in Docker (`grafana/k6`).
The payment service adds `google.golang.org/grpc`, `google.golang.org/protobuf` and `prometheus/client_golang`; `go.uber.org/goleak` checks tests leak no goroutines.

## Protobuf and gRPC

Contracts live in `proto/<service>/v<N>/*.proto`; the generated Go code is in the `gen/go` module and is **committed**, so building
never needs buf.

```bash
make proto                    # buf lint (STANDARD rules) + buf generate → gen/go
make proto-breaking           # compare with the main branch (FILE rules)
make proto-breaking against=my-branch
```

Rules:

- Never change the type or number of an existing field, never reuse a removed number — mark it `reserved`. Renames also break JSON clients.
- New fields are fine; old clients ignore them.
- A breaking change means a new package version (`payment.v2`) served next to `v1` until every caller has moved.
- `make proto-breaking` needs the protos to exist on the branch it compares with: on the first commit that adds `proto/` it fails with
  "had no .proto files" — expected; it works from then on.

Kafka messages use the same rules: their contract is `proto/payment/v1/messages.proto` and `make proto-breaking` checks it too.
They travel as protobuf **JSON** with proto field names, so a renamed field is a breaking change even if its number stays.

Services share infrastructure code through the `pkg` module (`pkg/grpcx` interceptors and metrics, `pkg/svcauth` service tokens,
`pkg/logx`, `pkg/clock`, `pkg/tracing`, `pkg/kafkax`, `pkg/outbox`). Business logic never goes into `pkg`.

## Messaging (Kafka)

- Never produce to Kafka directly from a use case: write the message to the outbox **in the transaction of the state change**
  (`Repositories.PaymentCommands` / `Events`, backed by `pkg/outbox.Writer`). The worker's relay publishes it ([ADR-0010](adr/0010-transactional-outbox.md)).
- Key every message by the entity whose order matters (`order_id` for payment messages, `event_id` for seat events).
- Seat status changes are published by the seat repository itself (`booking.seat-events`); any new query that changes `seats.status`
  must also do `version = version + 1 … RETURNING id, event_id, status, version` and publish through `seatRepo.events`.
- Handlers must be idempotent: claim the message in the inbox (`outbox.Claim`) in the same transaction, or deduplicate by a business key.
  Return `kafkax.Permanent(err)` for errors that retrying cannot fix (they go to the DLQ at once) ([ADR-0012](adr/0012-kafka-consumer-delivery.md)).
- Ignore unknown message types; add fields instead of changing them.
- Look at topics and consumer groups in Redpanda Console (http://localhost:8080) or with `rpk`:

```bash
docker compose exec redpanda rpk topic list
docker compose exec redpanda rpk topic consume payment.commands -n 5 -f '%k %h{ce_type} %v\n'
docker compose exec redpanda rpk group describe booking-checkout-saga      # lag per partition
docker compose exec redpanda rpk topic consume payment.events.booking-checkout-saga.dlq   # dead letters (x-error header says why)
docker compose exec redpanda rpk topic consume booking.seat-events -o end -f '%k %v\n'    # live seat changes
```

Two ways to consume, pick by intent:

| | `kafkax.NewConsumer` (consumer group) | `kafkax.NewTailReader` (no group) |
|---|---|---|
| Each record goes to | **one** replica of the group | **every** reader |
| Offsets | committed after handling (at least once) | not committed; starts at the end |
| Use for | work that must be done (saga steps, charges) | notifications every replica needs (realtime fan-out) |

## Repository security

GitHub **secret scanning** and **push protection** are enabled (Settings → Code security): a push containing a recognised secret (API key, token, …) is rejected before it reaches the repository. This is a safety net, not a substitute for discipline — real secrets live only in git-ignored `.env` files (see [configuration.md](configuration.md)). If a push is blocked, remove the secret from the commit (amend/rebase) instead of bypassing the block, and rotate the secret if it was ever pushed.

## Continuous integration

Every pull request and every push to main runs `.github/workflows/ci.yml`; a release happens only after it passes on main. Depending
on how main is protected ([ci-cd.md › Two ways to protect main](ci-cd.md#two-ways-to-protect-main)) you push straight to main
(`MODE=direct`, default) or merge pull requests that require the `ci-ok` check (`MODE=pr`). All steps are Make targets, so:

- before pushing: `make check` (fast), or `make ci` when you touched the Dockerfile, manifests, workflows or dependencies;
- a single module as CI checks it: `make lint mod-check cover vuln MODULES=services/booking`;
- what CI will select for your branch: `.github/scripts/changes.sh main`.

Details: [ci-cd.md](ci-cd.md); setup and releases: [deployment.md › H](deployment.md#h-cicd-github-actions).

## Adding a new module / service

```bash
mkdir -p services/<name>/cmd/api
cd services/<name> && go mod init github.com/huydevct/ticket-booking/services/<name> && cd -
go work use ./services/<name>
```

The new module is picked up by `make lint/test/build` automatically.

To use the shared modules, require them with a `replace` so the module also builds outside the workspace:

```
require github.com/huydevct/ticket-booking/pkg v0.0.0
replace github.com/huydevct/ticket-booking/pkg => ../../pkg
```

A service with its own database: add `CREATE DATABASE <name>;` to `compose/postgres/initdb.d/` and run `make db-create SERVICE=<name>`.

Check it really builds outside the workspace — the Docker build does (`GOWORK=off`), and the workspace hides an untidy `go.mod`:
`(cd services/<name> && GOWORK=off go mod tidy && GOWORK=off go build ./...)`. Do the same in every module after changing `pkg`'s
dependencies.

On Kubernetes: add the service to `IMAGES` in the Makefile and to the loop in the `Tiltfile`, a directory under `deploy/k8s/base/`
(Deployment, Service, `<name>.env`, `migrate.yaml` if it has a database), its NetworkPolicy rules, a role + `Database` in
`deploy/k8s/data/base/postgres.yaml`, and its Secrets in `overlays/local`. A database migration Job runs `/app/migrate` —
copy `services/booking/cmd/migrate` and wire `migrate.SchemaCheck` into its readiness. Production: the `services` Application picks
up the new base directory by itself; add its image to the `images` block of `overlays/prod` (name `ticket-booking/<name>`, tag
`unreleased` until the first release), a unit for its Secrets in `deploy/scripts/seal-secrets.sh`, and an Ingress rule only if it is
public.

## Code style

- Formatting: **gofumpt** + **goimports** (`make fmt`). Internal imports (`github.com/huydevct/ticket-booking/...`) go in their own group.
- Linting: see `.golangci.yml`. Notable rules:
  - `errorlint` — use `errors.Is`/`errors.As` and `%w`.
  - `noctx`, `contextcheck` — every I/O call takes a `context.Context`.
  - `sqlclosecheck`, `rowserrcheck`, `bodyclose` — close your resources.
  - `gosec` — common security issues. Suppress only with a reason: `//nolint:gosec // why`.
- Logging: `log/slog` through `logx.New`; log with the `*Context` methods so `request_id` is attached.
- Errors: domain/app code returns `domain.NotFound/Conflict/Invalid/...` with a **client-safe** message. Wrap unexpected errors with `fmt.Errorf("doing x: %w", err)`; they become a 500 and are logged.
- Time: never call `time.Now()` in domain/app code — take `now` as a parameter or use the injected `Clock`.

## Adding an endpoint (checklist)

1. Domain rule (if any) + unit test in `internal/domain`.
2. Use case in `internal/app` (authorization + transaction if it reads-then-writes).
3. SQL in `internal/adapter/postgres/queries/*.sql` → `make generate` → repository method.
4. Handler + DTOs in `internal/adapter/httpapi`, route in `handler.go`.
5. Describe it in `api/openapi.yaml` — **every status code it can return**.
6. E2E test in `internal/e2e` — responses are validated against the spec automatically.
7. Add a request to `api.http`; update `docs/api.md` and `docs/api-flows.md` (and `docs/database.md` if the schema or queries changed).

## Testing

| Kind | Where | Needs Docker | What it covers |
|---|---|---|---|
| Unit | `internal/domain`, `internal/adapter/authn`, `internal/config`; payment `internal/resilience`, `internal/mockbank`, `internal/adapter/bank`; `pkg/*` | No | Business rules, crypto, config parsing, retry/backoff/breaker (fake clock), bank client against the mock bank, interceptors — table-driven |
| Integration | `internal/adapter/postgres` | Yes | Repositories against a real PostgreSQL (constraints, locking, pagination, rollback, fencing) |
| Integration | `internal/adapter/valkey` | Yes | Lua scripts against a real Valkey: seat lock (all-or-nothing, fencing tokens, stale unlock, 50 concurrent lockers), waiting room (order, rate, no banking, 50 concurrent joins), token bucket (burst, refill, cap, 100 concurrent requests) |
| Integration | payment `internal/adapter/postgres` | Yes | Ledger constraints enforced by the database (unbalanced, single entry, currency mix, append-only), idempotent payment creation |
| Integration | `pkg/kafkax`, `pkg/outbox` | Yes | Consumer against a real Redpanda (order per key, retry topic, DLQ, redelivery after shutdown mid-batch, trace continuation); outbox relay and inbox against a real PostgreSQL (ordering, rollback, Kafka down, single active relay) |
| End-to-end + contract | booking `internal/e2e` | Yes | The whole app over HTTP; every response is validated against `api/openapi.yaml`. Includes concurrent seat contention for **all three hold strategies**, parallel expiry workers, the checkout saga driven step by step (`saga_test.go`: success, decline, timeouts, compensation, late and duplicate events, seats lost), the real worker against Redpanda (`pipeline_test.go`, incl. seat events), waiting room and rate limit over HTTP (`flashsale_test.go`) |
| End-to-end | payment `internal/e2e` | Yes | Real gRPC server + mock bank: charge/replay/refund, bank timeout + reconciliation, deadline propagation, circuit breaker, service auth, ledger consistency under random failures; saga commands (`commands_test.go`: re-sent commands, tombstones, deferred refunds, permanent errors, trace continuation) |
| Unit (concurrency) | realtime `internal/hub`, `internal/ws` | No | Fan-out, slow/stuck clients dropped, ping timeout, connection limit, origin check, shutdown 1001 — under `-race` with **goleak** (`goleak.VerifyTestMain`: a test fails if it leaves a goroutine behind) |
| End-to-end | realtime `internal/e2e` | Yes | **Two replicas** + Redpanda: a client on either replica receives its event's seat updates, in order, and nothing else |
| Tracing + metrics | booking `internal/e2e/observability_test.go`, `pipeline_test.go`; payment `internal/e2e/tracing_test.go` | Yes | Spans recorded in memory (`tracetest.SpanRecorder`): request span named after the route with SQL spans as children, exemplar = request's trace ID, path parameters never become labels, Kafka consume is a child of the outbox publish, gRPC client → server → bank → mock bank in one trace |
| Outbox wake-up | `pkg/outbox/notify_test.go` | Yes | Relay with a 1-hour poll still publishes within a second of commit (`NOTIFY`), nothing after rollback, `LISTEN` again after its connection is killed |
| Alert rules | `compose/observability/prometheus/tests/slo_test.yml` | Yes (`prom/prometheus` image) | `make rules-test`: burn-rate alerts page at 9 % errors, only ticket at 3 % slow requests, stay silent when healthy |
| Benchmarks | `*_test.go` `Benchmark*` (httpapi, hub, feed) | No | `make bench` — [observability.md › Benchmarks](observability.md#benchmarks) |
| Chaos | `loadtest/sagachaos` | Yes | Every real binary, payment killed mid-saga (see below) |
| Kubernetes | `make k8s-validate`, `k8s-netpol-check`, `k8s-rollout-test`; `tilt ci` | kind | Manifests accepted by the API (Pod Security included), network isolation, zero-downtime rollouts ([kubernetes.md](kubernetes.md)) |
| Load | `loadtest/` | Yes | k6: thousands of simultaneous buyers; correctness verified with SQL afterwards (see below) |

- E2E packages install an in-memory span recorder as the global tracer provider **once** in `TestMain` (the OTel global delegates to the
  first provider set only); tests find their spans by trace ID.
- Always run with `-race`. `make test-unit` (`-short`) skips the Docker-based packages.
- Integration/e2e packages start **one** PostgreSQL (and, where needed, Valkey) container per package in `TestMain` (`internal/testutil/pgtest`, `internal/testutil/vktest`), apply the embedded migrations, and truncate tables / flush Valkey before each test.
- Concurrency tests: start goroutines behind a closed channel so they fire together, never call `t.Fatal` from them, and run them repeatedly (`-count=10 -race`) before trusting them.
- E2E tests use `clock.Manual` to move time forward (token expiry, saga deadlines) and cheap argon2 parameters for speed.
- Saga tests call `SagaService.HandlePaymentEvent` / `HandleTimeouts` directly (the worker's outbox rows are read from the table), so every
  interleaving is deterministic; one pipeline test covers the Kafka plumbing end to end. booking's e2e package also starts Redpanda.
- Prefer **table-driven tests** with `t.Run`; mark independent tests `t.Parallel()` (not when using `t.Setenv` or a shared database).
- `make cover` uses `-coverpkg=./...`, so code exercised through e2e tests counts towards each package's coverage.

## Load testing

```bash
make up && make migrate-up                    # local infrastructure + schema
make loadtest strategy=conditional            # or pessimistic | redis; USERS=5000 SEATS=100 by default
make loadtest-all                             # all three strategies
```

**It wipes the local database.** `loadtest/run.sh`:

1. seeds `USERS` buyers and `SEATS` seats (`loadtest/seed.sql`, deterministic user IDs);
2. starts `dist/booking-api` with the strategy and a test-only JWT secret;
3. runs `loadtest/seat-contention.js` in the `grafana/k6` container: every buyer sends one `POST /v1/orders` at the same moment, with a token minted by the script (no logins — 5000 concurrent argon2 hashes would need ~95 GB of RAM);
4. prints throughput and p50/p95/p99, saves the full k6 summary to `loadtest/results/` (git-ignored);
5. runs `loadtest/verify.sql`: no seat in two active orders, every held seat matches its order, every order holds all its seats.

Record notable results in the relevant ADR (see [ADR-0005](adr/0005-seat-hold-strategy.md)).

## Chaos test (checkout saga)

```bash
make up && make tools          # Postgres + Redpanda, goose in ./bin
make chaos-saga                # builds the binaries, runs two scenarios (~2 min)
```

`loadtest/sagachaos` (its own module) creates fresh databases `booking_chaos` and `payment_chaos` (your dev data is untouched), applies the
migrations, seeds 30 seats and starts mockbank (~18% faults), payment API + worker and booking API (port 18000) + worker with short saga
timeouts. Then:

1. wave 1: 15 users register, place and confirm an order; **`kill -9` payment API and worker** one second later;
2. wave 2: 15 more checkouts while payment is down; payment stays down for `-down`;
3. payment restarts and works through the backlog;
4. it waits until no saga is running, no payment is pending and no outbox row is unpublished, and checks across both databases:
   `confirmed` ⇔ payment `succeeded`; `failed` ⇒ payment `failed`/`refunded`; sold seats ⇔ confirmed orders; no seat held by a finished order;
   balanced ledger with a refund for every refunded payment.

Scenario 1 (`-down 5s`) ends with every order confirmed (the saga re-sends the charge); scenario 2 (`-down 40s`, longer than the saga waits)
ends with the late orders `failed/payment_timeout` and refunded. Process logs are in `loadtest/results/chaos-*.log`.
Stop locally running workers first: they share Redpanda's consumer groups.

## Checkout latency

```bash
make up && make tools
make checkout-latency                    # 5 warm-up + 50 measured checkouts; ARGS="-orders 100 -outbox-poll 200ms"
```

Same program and isolated databases as the chaos test (`-scenario latency`), but the bank is fast and healthy (10 ms, no faults). Checkouts
run one after the other; each is timed from the `202` of confirm until `GET /v1/orders/{id}` says `confirmed`. Afterwards the system idles
15 s (PostgreSQL reports an idle backend's counters up to ~10 s late), then the committed transactions of both databases are counted over 20 s:

```
confirm → confirmed: p50 35ms  p90 52ms  p99 60ms  max 63ms
booking_chaos 4.1 tx/s, payment_chaos 33.1 tx/s
```

Before/after numbers of the outbox change are in [ADR-0016](adr/0016-outbox-relay-listen-notify.md).

## Realtime fan-out test

```bash
make up                                  # Redpanda
make ws-fanout                           # 10 000 connections by default; ARGS="-conns 20000 -dialers 500"
```

`loadtest/wsfanout` builds and starts `dist/realtime-api` (port 18085, its own topic), reads the server's `/metrics` while idle, opens N
WebSocket connections watching one event from a separate process, reads `/metrics` again, then produces one `SeatsChanged` to Kafka and
records when each client receives it:

```
server idle:            goroutines     17  heap in use     3.5 MiB  RSS    15.1 MiB
server with 10000 conns: goroutines  20017  heap in use   190.4 MiB  RSS   349.1 MiB  (dialled in 549ms)
per connection:         goroutines   2.00  heap    19.1 KiB  RSS    34.2 KiB
fan-out of 1 update:    p50 52.307ms  p99 87.907ms  max 88.039ms  (Kafka produce → every client)
```

Client and server share the machine, so the numbers are an upper bound for latency. Above ~28k connections from one client IP to one
port you run out of ephemeral ports; raise `ulimit -n` if dials fail with "too many open files".

## Database migrations

- Each service has its own `migrations/` directory; pick the service with `SERVICE=<svc>`.
- Create one: `make migrate-create name=create_orders` → `NNNNN_create_orders.sql` (sequential numbering).
- Every file contains both `-- +goose Up` and `-- +goose Down`; check the Down works with `make migrate-down && make migrate-up`.
- Never edit a merged migration — add a new one instead.
- Name constraints explicitly (`CONSTRAINT users_email_key UNIQUE (email)`): `postgres.mapErr` uses the name to return a friendly conflict message.
- After changing the schema or queries run `make generate` and commit the generated `sqlcgen/` code.

## API documentation (OpenAPI / Swagger)

- The contract lives in `services/booking/api/openapi.yaml` (OpenAPI 3.0.3), written by hand ([ADR-0004](adr/0004-openapi-contract-first.md)).
- It is embedded in the binary and served at `/openapi.yaml`; Swagger UI is at `/docs` (`DOCS_ENABLED=false` turns both off).
- E2E tests fail when a response does not match the spec or returns an undocumented status code — update the spec in the same change as the code.

## Architecture Decision Records

- Record significant architecture decisions in `docs/adr/NNNN-<title>.md` using the [template](adr/0000-template.md).
- Do not edit an `Accepted` ADR; to change a decision, write a new ADR and mark the old one `Superseded`.
- Add new ADRs to the table in [architecture.md](architecture.md#architecture-decisions).
- ADRs (and `ROADMAP.md`) are written in Vietnamese; all other documentation is in English.

## Documentation

Docs are organized **by topic**, not by phase. When code changes, update the matching topic file in the same PR:

| Change | Update |
|---|---|
| New/changed endpoint, auth or error behaviour | `api.md`, `api-flows.md`, `services/<svc>/api/openapi.yaml` |
| New/changed table, column, constraint, index or query | `database.md` |
| Payment flow, gRPC contract, ledger, bank behaviour | `payments.md`, `proto/` (+ `make proto`) |
| Realtime protocol, seat events, waiting room, rate limit | `realtime.md`, `proto/booking/` (+ `make proto`) |
| New service, infrastructure component, layer or data flow | `architecture.md` |
| New/changed environment variable or port | `configuration.md` (+ `.env.example`) |
| New Make target, tool or convention | `development.md` |
| Changed setup/run steps | `getting-started.md`, `README.md` |
| New metric, span, SLO, alert or dashboard panel | `observability.md` (+ `compose/observability/`) |
| Dockerfile, compose service or profile | `docker.md` |
| Manifest, probe, resource, network policy, Helm value | `kubernetes.md` (+ `deploy/`) |
| A failure mode found, an alert added | `runbooks.md` (+ `runbook_url` of the alert) |
| Workflow, CI check, scanner policy, release step | `ci-cd.md` (+ `.github/`), and the steps in `deployment.md` › H |
| Any step to install, deploy, operate or tear down infrastructure | `deployment.md` — the step-by-step runbook, with the plain commands and a check per step |
| Architecture decision | New ADR + table in `architecture.md` |

When a new topic appears, create a new file in `docs/` and link it from the table in `README.md` .
