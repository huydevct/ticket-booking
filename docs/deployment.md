# Deployment runbook

Every way to bring the system up, step by step, with a check after each step and the plain commands behind every `make` target — so
it can be redone from scratch without this repository's history. Why things are set up this way:
[kubernetes.md](kubernetes.md), [observability.md](observability.md), [architecture.md](architecture.md).

| Part | What | Phase |
|---|---|---|
| [A](#a-processes-on-the-host-infrastructure-in-docker-compose) | Services as host processes, infrastructure in Docker Compose | 0–5 |
| [B](#b-observability-stack-prometheus-tempo-grafana) | Prometheus, Tempo, Grafana next to part A | 6 |
| [C](#c-images) | Container images | 7 |
| [D](#d-local-kubernetes-kind--tilt) | Everything in a local Kubernetes cluster (kind), with or without Tilt | 7 |
| [E](#e-day-2-operations-on-the-cluster) | Day-2: deploy a change, logs, database, scaling, node drain, upgrades | 7 |
| [F](#f-teardown) | Teardown | — |
| [G](#g-troubleshooting) | Troubleshooting | — |

Later phases add CI/CD (Phase 8) and the production cluster (Phase 9) here.

## Prerequisites

| | Version | Check |
|---|---|---|
| Linux (or WSL2), x86_64 | — | `uname -m` → `x86_64` |
| Docker Engine + Compose v2 + buildx | Docker 24+ | `docker compose version`, `docker buildx version` |
| Go | 1.27.4 (`go.work`) | `go version` |
| make, git, curl, python3 | — | |
| Free RAM | ~4 GB for part A+B, ~8 GB for part D | `free -g` |

Everything else (linters, goose, kind, kubectl, tilt, helm) is installed **into `./bin`** at pinned versions by `make tools` /
`make k8s-tools`; the Makefile puts `./bin` first on `PATH`. Run Make targets from the repository root.

Ports used on the host: 5432 (Postgres), 16379 (Valkey), 19092/18081/18082/19644 (Redpanda), 8080 (Redpanda Console), 8000, 8085,
9090–9095, 9200 (services, part A), 19090/3000/3200/4318 (part B), 30080/30085 (part D). Change the compose ones in `.env`.

---

## A. Processes on the host, infrastructure in Docker Compose

The everyday development setup: Postgres, Valkey and Redpanda in containers; the Go services run as processes (`go run`), so a code
change is a restart away.

**A1. Tools and configuration**

```bash
make tools                                   # golangci-lint, goose, sqlc, buf, protoc plugins → ./bin
cp .env.example .env                         # compose ports/credentials (optional: defaults are fine)
for s in booking payment realtime; do cp services/$s/.env.example services/$s/.env; done
```

✔ `ls bin/` lists the tools. After a `git pull`, compare your `.env` files with the `.env.example` files: new variables appear there.

**A2. Infrastructure**

```bash
make up          # = docker compose up -d --wait   (Postgres 18, Valkey 9.2, Redpanda 26.3, Redpanda Console)
```

✔ `make ps` shows every container `healthy`. Redpanda Console: http://localhost:8080.

**A3. Databases and schema**

```bash
make migrate-up                              # booking database (created by the Postgres image)
make db-create SERVICE=payment               # payment database (only needed on a volume created before Phase 3)
make migrate-up SERVICE=payment
```

Plain commands: `bin/goose -dir services/booking/migrations postgres "postgres://booking:booking@localhost:5432/booking?sslmode=disable" up`.
✔ `make migrate-status` and `make migrate-status SERVICE=payment` show every migration `Applied`.

**A4. Run the services** (one terminal each)

```bash
make run-mockbank                 # :9200
make run SERVICE=payment          # gRPC :9090, admin :9091
make run-worker SERVICE=payment   # admin :9092
make run-worker                   # booking worker, admin :9093
make run                          # booking API :8000, admin :9095
make run SERVICE=realtime         # WebSocket :8085, admin :9094
```

Plain command: `set -a && . services/booking/.env && set +a && go run ./services/booking/cmd/api`.
✔ `curl -s localhost:8000/readyz` → `{"status":"ok"}`; `curl -s localhost:9093/readyz` → 200; Swagger UI http://localhost:8000/docs.
A full purchase by hand: [getting-started.md](getting-started.md#running-the-api).

**A5. Stop**: `Ctrl+C` in each terminal (graceful), then `make down` (keeps data) or `make nuke` (deletes volumes).

---

## B. Observability stack (Prometheus, Tempo, Grafana)

Runs next to part A (compose profile `obs`); the host processes export to it.

**B1. Start**

```bash
make obs-up      # = docker compose --profile obs up -d --wait
```

✔ http://localhost:19090/targets lists the jobs (the ones whose process is not running are `DOWN` — normal).
✔ http://localhost:3000 (no login) → Dashboards → *Ticket booking — RED*.

**B2. Send traces**: in each `services/*/.env` uncomment `OTEL_EXPORTER_OTLP_ENDPOINT=http://localhost:4318`, restart the processes.
✔ The booking API's start-up log says `"trace_export":true`; Grafana → Explore → Tempo → *Search* finds traces of `booking-api`.

**B3. Check the alert rules** (after editing `compose/observability/prometheus/rules/*.yml`):

```bash
make rules-test  # promtool check config + promtool test rules (in the prom/prometheus image)
make obs-reload  # = curl -X POST localhost:19090/-/reload
```

**B4. Stop**: `make obs-down` (keeps data) — `make down` / `make nuke` include it.

What to look at and how: [observability.md](observability.md).

---

## C. Images

One image per service, holding all its commands ([kubernetes.md › Images](kubernetes.md#images)).

```bash
docker buildx build --platform linux/amd64 --load \
  --build-arg SERVICE=booking --build-arg VERSION=$(git rev-parse --short=12 HEAD) \
  -t ticket-booking/booking:dev .
# same with SERVICE=payment and SERVICE=realtime
```

✔ `docker images 'ticket-booking/*'` → booking ~82 MB, payment ~79 MB, realtime ~24 MB.
✔ `docker run --rm --entrypoint /app/migrate ticket-booking/booking:dev` → exits 2 with `DATABASE_URL: required…` (the binary runs).
✔ `docker image inspect ticket-booking/booking:dev --format '{{.Config.User}}'` → `65532:65532`.

arm64 (e.g. a future ARM node): `--platform linux/arm64` cross-compiles without emulation; `--platform linux/amd64,linux/arm64` builds
both but needs `--push` to a registry (Phase 8) instead of `--load`.

If the build fails with `go: updates to go.mod needed`, that module's `go.mod` is not tidy outside the workspace:
`(cd services/<svc> && GOWORK=off go mod tidy)`.

---

## D. Local Kubernetes (kind + Tilt)

The whole system — services, PostgreSQL (CloudNativePG), Redpanda, Valkey — in a 3-node kind cluster. Independent of parts A/B (they can
run at the same time; nothing is shared). Time: ~5 minutes the first time (image downloads), ~1 minute afterwards.

**D1. Tools**

```bash
make k8s-tools   # kind v0.33.0, kubectl v1.35.8, tilt 0.37.9, helm v3.22.1 → ./bin
```

Plain: kind `GOBIN=$PWD/bin go install sigs.k8s.io/kind@v0.33.0`; kubectl `curl -Lo bin/kubectl https://dl.k8s.io/release/v1.35.8/bin/linux/amd64/kubectl && chmod +x bin/kubectl`;
tilt and helm are release tarballs (URLs in the Makefile). kubectl must stay within one minor version of the cluster (1.35).
✔ `bin/kind version`, `bin/kubectl version --client`, `bin/tilt version`, `bin/helm version`.

**D2. Host settings (once per boot)** — many pods watch files (logs, config) through inotify; the default limits are too low for a
3-node kind cluster (symptom: `too many open files`):

```bash
sudo sysctl fs.inotify.max_user_watches=524288 fs.inotify.max_user_instances=512
# permanent: put both lines in /etc/sysctl.d/99-kind.conf, then sudo sysctl --system
```

**D3. Cluster**

```bash
make k8s-up
```

What it does:

```bash
bin/kind create cluster --config deploy/kind/cluster.yaml          # 1 control plane + 2 workers, node image v1.35.8 (pinned), no CNI
bin/kubectl --context kind-ticket-booking apply --server-side -k deploy/kind/calico   # Calico CNI (pinned) with pod CIDR 10.244.0.0/16
bin/kubectl --context kind-ticket-booking wait nodes --all --for=condition=Ready --timeout=5m
```

✔ `bin/kubectl --context kind-ticket-booking get nodes` → 3 nodes `Ready`.
The context `kind-ticket-booking` is added to `~/.kube/config`; every command here names it explicitly, so another current context is never touched.

**D4a. Deploy with Tilt** (development: rebuilds and redeploys on every save)

```bash
make tilt-up     # = make k8s-up + tilt up --context kind-ticket-booking
```

Open http://localhost:10350. Resources come up in this order (Tiltfile): `addons` (Helm) → `postgres`, `valkey` → images →
`booking-migrate`, `payment-migrate` → services. All green = done. `tilt ci` does the same non-interactively and exits 0 when
everything is healthy.

**D4b. Deploy without Tilt** (what a CI job or a person would do)

```bash
make k8s-deploy
```

Step by step, with the plain commands (`K="bin/kubectl --context kind-ticket-booking"`, `H="bin/helm --kube-context kind-ticket-booking"`):

1. Add-ons — `make k8s-addons`:
   ```bash
   $H repo add metrics-server https://kubernetes-sigs.github.io/metrics-server/
   $H repo add cnpg https://cloudnative-pg.github.io/charts
   $H repo add redpanda https://charts.redpanda.com
   $H upgrade --install metrics-server metrics-server/metrics-server --version 3.14.0 -n kube-system -f deploy/helm/metrics-server.yaml --wait
   $H upgrade --install cnpg cnpg/cloudnative-pg --version 0.29.2 -n cnpg-system --create-namespace -f deploy/helm/cnpg.yaml --wait
   $K apply -f deploy/k8s/data/local/namespace.yaml
   $H upgrade --install redpanda redpanda/redpanda --version 26.3.1 -n ticket-booking-data -f deploy/helm/redpanda.yaml --wait --timeout 10m
   ```
   ✔ `$K get pods -n cnpg-system` and `-n ticket-booking-data` → operator and `redpanda-0` Running.
2. Images into the cluster — `make k8s-images`: part C for each service, then
   `bin/kind load docker-image --name ticket-booking ticket-booking/booking:dev` (and payment, realtime). kind nodes have no access to your
   local Docker images; `kind load` copies them in (the manifests use `imagePullPolicy: IfNotPresent` with the `:dev` tag).
3. Data services: `$K apply -k deploy/k8s/data/local`, then `$K -n ticket-booking-data wait cluster/pg --for=condition=Ready --timeout=5m`.
   ✔ `$K -n ticket-booking-data get cluster,database` → `Cluster in healthy state`, database `payment` `APPLIED true`.
4. Migration Jobs are immutable: `$K -n ticket-booking delete job booking-migrate payment-migrate --ignore-not-found`.
5. Services: `$K apply -k deploy/k8s/overlays/local`.
6. Wait: `$K -n ticket-booking wait job/booking-migrate job/payment-migrate --for=condition=Complete --timeout=5m`, then
   `$K -n ticket-booking rollout status deployment/<name>` for each Deployment.

`make k8s-validate` renders the three kustomizations and validates them against the cluster's API (server-side dry run, Pod Security
included) without changing anything.

**D5. Verify**

| Check | Command | Expected |
|---|---|---|
| Pods | `$K -n ticket-booking get pods -o wide` | api/realtime ×2 on different nodes, workers, mockbank `Running 1/1`; migrate Jobs `Completed` |
| Autoscaling | `$K -n ticket-booking get hpa` | `cpu: N%/70%` (not `<unknown>` — that means metrics-server is not ready yet) |
| Disruption budgets | `$K -n ticket-booking get pdb` | `ALLOWED DISRUPTIONS 1` |
| Database | `$K -n ticket-booking-data get cluster` | `Cluster in healthy state` |
| API | `curl -s localhost:30080/readyz` | `{"status":"ok"}` — Swagger http://localhost:30080/docs |
| Demo data | `make k8s-seed SEATS=20` | a published event `00000000-0000-4000-9000-000000000002` with 20 seats (**empties the booking tables**) |
| Purchase | register, log in, `POST /v1/orders`, `POST …/confirm`, poll `GET /v1/orders/{id}` on port 30080 | `confirmed` within seconds |
| Network policies | `make k8s-netpol-check` | 13 × `ok` |
| Zero-downtime rollout | `make k8s-rollout-test` | `PASS` — or at most 1–2 `Client.Timeout` ([known issue](kubernetes.md#zero-downtime-rollouts--measured)); never `EOF`/`connection reset` |

`k8s-rollout-test` options: `ARGS="-deployments booking-api,payment-api,booking-worker"`, `ARGS="-url http://localhost:30085/healthz
-deployments realtime"`, `ARGS="-v"` (time of each failure), `ARGS="-deployments= -settle 30s"` (baseline, no rollout).

---

## E. Day-2 operations on the cluster

`K="bin/kubectl --context kind-ticket-booking"`.

| Task | How |
|---|---|
| Deploy a code change | Tilt: save the file. Without Tilt: `make k8s-deploy` (rebuilds, reloads, recreates the Jobs, applies; the `:dev` tag is reused, so also `$K -n ticket-booking rollout restart deployment/<name>`) |
| Change configuration | Edit `deploy/k8s/base/<svc>/<svc>.env` (or a patch in the overlay) and apply / let Tilt apply: the ConfigMap name changes, the pods roll |
| Logs | Tilt UI, or `$K -n ticket-booking logs deploy/booking-api -f` (one pod), `$K -n ticket-booking logs -l app.kubernetes.io/name=booking-api --prefix -f` (all) |
| Events (scheduling, probes, OOM) | `$K -n ticket-booking get events --sort-by=.lastTimestamp` |
| psql | `make k8s-psql` / `make k8s-psql SERVICE=payment` (superuser, through the PostgreSQL pod) |
| Metrics, pprof of one pod | `$K -n ticket-booking port-forward deploy/booking-api 9095:9095`, then `curl localhost:9095/metrics`, `go tool pprof http://localhost:9095/debug/pprof/heap` (admin ports are never exposed) |
| Resource usage | `$K top pods -n ticket-booking`, `$K top nodes` |
| Scale | APIs: change `minReplicas` of the HPA. Workers: `$K -n ticket-booking scale deploy/booking-worker --replicas=2` (safe: advisory lock, consumer groups) |
| Rolling restart | `$K -n ticket-booking rollout restart deployment/booking-api`; `rollout status` to wait; `rollout undo` to go back |
| Node maintenance | `$K drain ticket-booking-worker --ignore-daemonsets --delete-emptydir-data` — the PDBs keep one API pod of each up; the evicted pods start on the other worker. `$K uncordon ticket-booking-worker` afterwards |
| Run a migration again | Tilt: trigger `booking-migrate` in the UI. Otherwise delete the Job and apply the overlay again (step D4b.4–5) |
| Bump a version | Tools: the `*_VERSION` variables at the top of the Makefile. Charts: `*_CHART_VERSION` in the Kubernetes section. Node image: `deploy/kind/cluster.yaml` (keep `KUBECTL_VERSION` within one minor). Calico: `deploy/kind/calico/kustomization.yaml`. Base images: the digests in `Dockerfile` (`docker pull <image>:<tag>` then `docker inspect --format '{{index .RepoDigests 0}}'`) |

---

## F. Teardown

| What | Command | Data |
|---|---|---|
| Stop the services Tilt deployed | `make tilt-down` | the cluster and the add-ons stay; PostgreSQL's volume is deleted with the `Cluster` |
| Delete the cluster | `make k8s-down` (= `kind delete cluster --name ticket-booking`) | everything in it |
| Compose infrastructure | `make down` / `make nuke` | `nuke` deletes the volumes |
| Built images | `docker image rm ticket-booking/booking:dev ticket-booking/payment:dev ticket-booking/realtime:dev` | |
| Tools | `rm -rf bin/` (reinstall with `make tools k8s-tools`) | |

---

## G. Troubleshooting

| Symptom | Cause / fix |
|---|---|
| `too many open files`, `failed to create fsnotify watcher` (Tilt logs, kubelet) | inotify limits — step D2 |
| Nodes `NotReady` after `kind create cluster` | No CNI yet: `make k8s-up` installs Calico; `$K -n kube-system get pods -l k8s-app=calico-node` |
| `ImagePullBackOff` for `ticket-booking/*` | The image is not in the nodes: `make k8s-images` (without Tilt) — the cluster cannot pull it from anywhere |
| Pods `Running 0/1`, readiness `database schema at version N, this build needs M` | The migration Job has not run or failed: `$K -n ticket-booking logs job/booking-migrate`; then D4b.4–5 |
| Migration Job `waiting for the database` | PostgreSQL not ready yet (fresh cluster) — it waits up to 5 minutes; `$K -n ticket-booking-data get cluster,pods` |
| `pods "…" is forbidden: violates PodSecurity "restricted"` | A pod spec misses a field of the security context: see any Deployment in `deploy/k8s/base` |
| Service A cannot reach B (timeouts) | A NetworkPolicy does not allow it: `make k8s-netpol-check`, then add a rule to `deploy/k8s/base/network-policies.yaml` (and the data side) |
| HPA `<unknown>/70%` | metrics-server is still starting (1–2 min) or not installed: `make k8s-addons` |
| `Error: … cannot re-use a name that is still in use` (Helm) | A previous install failed half-way: `$H -n <ns> uninstall <release>` and retry `make k8s-addons` |
| `field is immutable` when applying a Job | Delete the Job first (D4b.4) |
| Port 30080/30085 already allocated | Something else uses it: change `hostPort` in `deploy/kind/cluster.yaml` and recreate the cluster |
| Order stays `confirming` in the cluster | Workers or Redpanda: `$K -n ticket-booking logs deploy/booking-worker`, `$K -n ticket-booking-data exec redpanda-0 -c redpanda -- rpk cluster info` |
