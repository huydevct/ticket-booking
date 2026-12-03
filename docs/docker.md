# Docker

Everything this project does with Docker: the service images, the Compose stack (three profiles), Docker in tests, load tests,
CI and releases — how each piece works and why it is built that way. Step-by-step runbooks with checks are in
[deployment.md](deployment.md) (parts A–C); Kubernetes uses the same images ([kubernetes.md](kubernetes.md)).

- [Where Docker is used](#where-docker-is-used)
- [Images](#images)
- [Compose](#compose)
- [Docker in tests, load tests and tools](#docker-in-tests-load-tests-and-tools)
- [Docker in CI and releases](#docker-in-ci-and-releases)
- [Cheat sheet](#cheat-sheet)
- [Troubleshooting](#troubleshooting)

## Where Docker is used

| What | File | Command | Details |
|---|---|---|---|
| Local infrastructure: Postgres, Valkey, Redpanda (+ Console) | `compose.yaml` (no profile) | `make up` | [Compose](#compose) |
| Observability: Prometheus, Tempo, Grafana | `compose.yaml` profile `obs` | `make obs-up` | [observability.md](observability.md) |
| The whole system in containers (migrations, APIs, workers, mock bank, realtime) | `compose.yaml` profile `app` | `make app-up` | [Profile app](#profile-app-the-whole-system-in-one-command) |
| Service images | `Dockerfile`, `.dockerignore` | `make images` | [Images](#images) |
| Integration / e2e tests: throw-away Postgres, Valkey, Redpanda | `testcontainers-go` in `*test` packages | `make test` | [Tests](#docker-in-tests-load-tests-and-tools) |
| Load tests (k6), alert rule tests (promtool) | `loadtest/run.sh`, `Makefile` | `make loadtest`, `make loadtest-prod`, `make rules-test` | idem |
| Local Kubernetes: every kind node is a container | `deploy/kind/cluster.yaml` | `make k8s-up` | [kubernetes.md](kubernetes.md) |
| CI: Dockerfile lint, image scan; releases to GHCR, signed | `.github/workflows/*.yml` | `make lint-docker`, `make scan` | [CI and releases](#docker-in-ci-and-releases) |

Requirements: Docker 24+ with Compose v2 and BuildKit (`docker compose version`, `docker buildx version`).

## Images

One `Dockerfile` at the root builds **one image per service** (`--build-arg SERVICE=booking|payment|realtime`). Each image holds
every command of its service under `/app/`:

| Image | Binaries | Size |
|---|---|---|
| `ticket-booking/booking` | `api` (default), `worker`, `migrate` | ~82 MB |
| `ticket-booking/payment` | `api` (default), `worker`, `migrate`, `mockbank` | ~79 MB |
| `ticket-booking/realtime` | `api` | ~24 MB |

The entrypoint is `/app/api`. To run another binary, replace the **entrypoint**, not the arguments:

| Where | How |
|---|---|
| `docker run` | `docker run --entrypoint /app/worker ticket-booking/booking:dev` |
| Compose | `entrypoint: ["/app/worker"]` — `command:` would only pass `/app/worker` as an *argument* to `/app/api` |
| Kubernetes | `command: ["/app/worker"]` — in a pod spec `command` *is* the entrypoint (`args` are the arguments) |

One image per service (not one per binary) means one build and one scan per service. It also makes it certain that the migration
Job runs the schema that exact API version expects.

### How the Dockerfile is built

```
stage build   golang:1.27.4-alpine@sha256:…  (runs on the builder's platform)
  COPY go.mod/go.sum of pkg, gen/go, services/$SERVICE  →  go mod download      ← cached until a go.mod changes
  COPY sources                                          →  go build ./cmd/...   ← BuildKit cache mounts
stage runtime gcr.io/distroless/static-debian13:nonroot@sha256:…
  COPY /out/ → /app/      USER 65532:65532      ENTRYPOINT ["/app/api"]
```

| Property | How | Why |
|---|---|---|
| Multi-stage | build in `golang:…-alpine`, run in `distroless/static:nonroot` | The runtime has no shell, no package manager, no compiler: CA certificates and tzdata only. Much less to patch and to exploit |
| Static binaries | `CGO_ENABLED=0`, `-trimpath`, `-ldflags "-s -w"` | No libc needed; no local paths in the binary; smaller |
| Non-root | distroless `nonroot`, uid **65532** | Pod Security `restricted` requires it; a compromised process is not root |
| Read-only | the binaries never write to disk | `readOnlyRootFilesystem: true` in every pod |
| Base images pinned by **digest** | `ARG GO_IMAGE=golang:…@sha256:…` | A tag can be moved to other content; a digest cannot. Dependabot proposes updates |
| Cross-compilation | `FROM --platform=$BUILDPLATFORM`, `GOOS/GOARCH=$TARGETOS/$TARGETARCH` | `--platform linux/arm64` compiles natively on amd64, no QEMU emulation |
| Layer cache | `go.mod`/`go.sum` copied and downloaded before the sources | A code change does not download the modules again |
| Build cache | `RUN --mount=type=cache,target=/go/pkg/mod` and `/root/.cache/go-build` | Incremental Go builds inside Docker (seconds after the first build) |
| `GOWORK=off` | each service builds from its own `go.mod` (`replace` → `pkg`, `gen/go`) | The image needs only that service's modules. It also catches a `go.mod` that is only tidy inside the workspace |
| Version | `--build-arg VERSION=<git sha>` → linker flag `pkg/tracing.Version` | `service.version` on every span, without `.git` in the context |
| Small context | `.dockerignore` starts with `*`, then allows `pkg/`, `gen/go/`, `services/` (minus `.env`, tests) | Fast context upload; a local `.env` with secrets can never end up in an image |
| Labels | `org.opencontainers.image.source/title/revision` | GHCR links the package to the repository; `docker inspect` shows the commit |

### Build and check

```bash
make images                                   # the three images, linux/amd64, tag :dev (IMAGE_TAG=… to change)
make images IMAGES=booking IMAGE_TAG=test     # one service, another tag

# what `make images` runs:
docker buildx build --platform linux/amd64 --load \
  --build-arg SERVICE=booking --build-arg VERSION=$(git rev-parse --short=12 HEAD) \
  -t ticket-booking/booking:dev .
```

Checks:

```bash
docker images 'ticket-booking/*'                                          # sizes above
docker image inspect ticket-booking/booking:dev --format '{{.Config.User}}'   # 65532:65532
docker run --rm --entrypoint /app/migrate ticket-booking/booking:dev      # exits: DATABASE_URL required (the binary runs)
make lint-docker                                                           # hadolint
make scan                                                                  # Trivy: fixable HIGH/CRITICAL → fail
```

There is no shell in the image, so `docker exec -it … sh` does not work. Debug from outside instead: logs, the admin port
(`/metrics`, `/debug/pprof`), or in Kubernetes an ephemeral container (`kubectl debug`).

arm64: `--platform linux/arm64` works, cross-compiled. Building both platforms at once (`linux/amd64,linux/arm64`) needs `--push`
to a registry, because `--load` cannot hold a multi-platform image.

## Compose

`compose.yaml` holds three groups of services, selected with [profiles](https://docs.docker.com/compose/how-tos/profiles/):

| Profile | Services | Host ports | Volumes |
|---|---|---|---|
| *(none)* — `make up` | `postgres` 18.7, `valkey` 9.2, `redpanda` 26.3, `redpanda-console` | 5432, 16379, 19092 (+18081 schema registry, 18082 HTTP proxy, 19644 admin), 8080 | `postgres-data`, `valkey-data`, `redpanda-data` |
| `obs` — `make obs-up` | `prometheus`, `tempo`, `grafana` | 19090, 4318 + 3200, 3000 | `prometheus-data`, `tempo-data`, `grafana-data` |
| `app` — `make app-up` | `booking-migrate`, `booking-api`, `booking-worker`, `payment-migrate`, `payment-api`, `payment-worker`, `mockbank`, `realtime` | 8000 (API), 8085 (WebSocket) | — |

Ports and credentials come from `.env` (copy `.env.example`; [configuration.md](configuration.md#local-infrastructure-docker-compose)).
The project name is `ticket-booking`, so containers are `ticket-booking-<service>-1` and volumes `ticket-booking_<name>`.
`COMPOSE_PROJECT_NAME` in `.env` changes that, for example to run a second copy of the stack next to the first.

### Infrastructure (no profile)

- **Healthchecks** on every infrastructure service (`pg_isready`, `valkey-cli ping`, `rpk cluster health`). `make up` runs
  `docker compose up -d --wait`, which returns only when they pass, so a following `make migrate-up` does not race Postgres.
- **Postgres**: the Postgres 18 image keeps its data under `/var/lib/postgresql/<major>/docker`, so the volume is mounted on
  `/var/lib/postgresql` (not `…/data`). `compose/postgres/initdb.d/` creates the `payment` database, but only when the volume is
  created. For an older volume, run `make db-create SERVICE=payment`.
- **Redpanda has two listeners**: containers use `redpanda:9092` (`internal`), programs on the host use `localhost:19092`
  (`external`). Each listener *advertises* its own address. A Kafka client first asks a broker for the cluster metadata, then
  connects to the advertised address. With one listener, either the host or the containers would be sent to an address they
  cannot reach.
- Valkey uses 16379 on the host, because 6379 is often taken by a local Redis.

### Profile `obs`

Prometheus scrapes the services' admin ports and Grafana is provisioned with the dashboard. The services run as host processes
(`make run …`), so Prometheus reaches them through `host.docker.internal` (`extra_hosts: host-gateway`, needed on Linux). The
services send traces to Tempo on `localhost:4318`. Details: [observability.md](observability.md).

### Profile `app`: the whole system in one command

```bash
make up          # infrastructure (if not running)
make app-up      # builds the three images (tag :compose), runs the migrations, starts everything, waits for /readyz
make demo        # a scripted purchase through the API: event, two buyers race for one seat, checkout saga, sold seat
make app-down    # remove the app containers; infrastructure and data stay
```

The same images as Kubernetes, built from your working tree. Use it to try the system or show it. For development, the host
processes (part A of the runbook) are faster: a code change is a restart, not an image build.

How it is put together:

- **YAML anchors** (`x-booking`, `x-booking-env`, `x-payment`, `x-payment-env` at the top of the file) hold the image, build, profile
  and shared environment. Each service merges them with `<<: *booking` and adds its own entrypoint and variables.
- **Ordering with `depends_on` conditions**:
  1. Each `*-migrate` one-shot container waits for `postgres` to be `service_healthy`.
  2. The APIs and workers wait for their migration to be `service_completed_successfully`, and for Valkey/Redpanda to be healthy.
  3. Result: a service never starts against an old schema, the same guarantee the migration Jobs give in Kubernetes.
- **Images are built once per service**: the services that share `ticket-booking/booking:compose` also share its build cache.
  `make app-up` passes `--build`, so a code change is picked up the next time.
- **Restart policy** `unless-stopped`: a crashed worker comes back, as a Deployment would bring it back. The migrations use
  `restart: "no"`.
- **Secrets** in the anchors are fixed, local-only values (`compose-only-…`). Production uses Sealed Secrets
  ([kubernetes.md › Production](kubernetes.md#production-k3s--argo-cd)).
- **Not together with `make run …`**: both use port 8000/8085 and the same Kafka consumer groups. The workers would split the
  partitions between them.

The mock bank keeps its defaults: 10 % failures before processing, 5 % after, and 5 % of calls that hang for 30 s. That is on
purpose, so a checkout may take a few seconds while the payment service retries.

Measured from a clean copy of the repository (no `bin/`, no `.env`): `make up && make app-up && make demo` works. The purchase is
`confirmed` in about 0.5 s. Building the three images the first time takes a few minutes; later builds are cached.

## Docker in tests, load tests and tools

| Use | How | Notes |
|---|---|---|
| Integration and e2e tests | [testcontainers-go](https://golang.testcontainers.org/) starts `postgres:18.7-alpine`, `valkey/valkey:9.2.1-alpine`, `redpandadata/redpanda:v26.3.1` per test package and removes them afterwards | Same versions as `compose.yaml`. `make test-unit` (`-short`) skips them when Docker is not available |
| Seat contention load test | `loadtest/run.sh` runs `grafana/k6` with `--network host` against the API on the host | `make loadtest` (wipes the local booking DB) |
| Load test against a deployment | `make loadtest-prod` runs `loadtest/prod.js` in `grafana/k6` | [kubernetes.md › Chaos and load](kubernetes.md#chaos-and-load-in-the-cluster) |
| Alert rules | `make rules-test` runs `promtool` from the `prom/prometheus` image | No local Prometheus install needed |
| Local Kubernetes | kind runs each node as a container (`kindest/node`); `make k8s-images` copies the images into the nodes with `kind load` | The nodes cannot pull `ticket-booking/*:dev` from anywhere |

Tools run from images use `--user "$(id -u):$(id -g)"`, so the files they write (k6 summaries) belong to you, not root.

## Docker in CI and releases

| Step | Where | What |
|---|---|---|
| Dockerfile lint | `ci.yml` › `make lint-docker` | hadolint |
| Build | `ci.yml` › `docker/build-push-action` | One job per service (matrix), `load: true` into the runner's Docker, layer cache in the GitHub Actions cache (one scope per service) |
| Scan | `ci.yml` › `make scan` | Trivy on that image, fails on **fixable** HIGH/CRITICAL vulnerabilities (unfixable ones would block every PR without a remedy) |
| Release | `release.yml` | `docker/build-push-action` pushes `ghcr.io/<owner>/ticket-booking/<svc>:<git sha>`, same layer cache |
| Supply chain | `release.yml` | SBOM (SPDX, syft), cosign keyless signature and SBOM attestation, verified before the promotion |
| Promotion | `release.yml` › promote | Writes the image **digest** (not the tag) into `deploy/k8s/overlays/prod`; Argo CD deploys it |

Details and reasons: [ci-cd.md](ci-cd.md). `make ci` runs the same checks locally.

## Cheat sheet

| Task | Command |
|---|---|
| Start / stop the infrastructure | `make up` / `make down` (keeps data) / `make nuke` (deletes the volumes) |
| Everything in containers | `make app-up`, `make demo`, `make app-down` |
| Status, logs | `make ps`, `make logs s=redpanda`, `docker compose --profile app logs -f booking-worker` |
| psql | `make psql`, `make psql SERVICE=payment` |
| Kafka | `docker compose exec redpanda rpk topic list`, `… rpk group describe <group>`; UI http://localhost:8080 |
| Valkey | `docker compose exec valkey valkey-cli` |
| Restart one app service | `docker compose --profile app restart booking-worker` |
| Rebuild after a code change | `make app-up` (builds again, recreates what changed) |
| Images | `make images`, `make scan`, `make lint-docker` |
| Disk used | `docker system df`; build cache: `docker builder prune` |
| Remove everything of the project | [deployment.md › F0](deployment.md#f0-processes-and-compose-phases-05) |

## Troubleshooting

| Symptom | Cause / fix |
|---|---|
| `Bind for 0.0.0.0:5432 failed: port is already allocated` | Another Postgres (or a second copy of this stack) uses the port: change `POSTGRES_PORT` etc. in `.env`, or stop the other one (`docker ps`) |
| `make up` hangs, `redpanda` `unhealthy` | Not enough memory (Redpanda reserves 1 GB): `docker compose logs redpanda`; give Docker more memory |
| An app container prints the **API's** errors (`JWT_SECRET is not set`) instead of the worker's | It runs `/app/api`: the binary was set with `command:` instead of `entrypoint:` ([Images](#images)) |
| `service "payment-migrate" didn't complete successfully` | `docker compose logs payment-migrate`. On an old volume the `payment` database may be missing: `make db-create SERVICE=payment` |
| `database "payment" does not exist` with `make run` | Same: the init script runs only on a new volume |
| Containers cannot reach `localhost:19092` | Inside a container `localhost` is the container itself. Containers use `redpanda:9092`, `postgres:5432`, `valkey:6379` |
| Prometheus target `DOWN` | That process does not run on the host. Prometheus reaches the host through `host.docker.internal` |
| `go: updates to go.mod needed` during the image build | The module's `go.mod` is only tidy inside the workspace: `(cd services/<svc> && GOWORK=off go mod tidy)` |
| `exec /app/api: exec format error` | The image was built for another CPU architecture: rebuild with `--platform linux/amd64` (or your platform) |
| `docker exec … sh`: `executable file not found` | Distroless has no shell, on purpose: use logs, the admin port, or `kubectl debug` |
| Tests fail with `Cannot connect to the Docker daemon` | Start Docker, or run `make test-unit` |
| `permission denied … docker.sock` | `sudo usermod -aG docker $USER`, then log in again |
| Disk full | `docker system df`; `docker builder prune` (build cache), `docker image prune` (unused images), `make nuke` (project data) |
