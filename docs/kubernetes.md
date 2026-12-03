# Kubernetes

How the system runs on Kubernetes and why it is set up this way. Step-by-step commands to bring it up, check it and tear it
down are in [deployment.md](deployment.md). Decisions: [ADR-0017](adr/0017-kubernetes-local-platform.md) (local),
[ADR-0019](adr/0019-production-gitops-home-k3s.md) (production). The diagram shows the local cluster; production:
[Production](#production-k3s--argo-cd).

```
 host ─── 127.0.0.1:30080 ──┐  127.0.0.1:30085 ──┐         kind cluster "ticket-booking" (1 control plane + 2 workers, Calico)
                            ▼                     ▼
 ┌─ namespace ticket-booking (Pod Security "restricted", default-deny NetworkPolicy) ───────────────────────────────┐
 │  booking-api ×2–6 (HPA, PDB) ─┬────────────▶ valkey                                                             │
 │     NodePort 30080            │                                                                                 │
 │  booking-worker ──────────────┼── gRPC (headless svc, round_robin) ──▶ payment-api ×2 (PDB) ──▶ mockbank        │
 │  payment-worker ──────────────┼──────────────────────────────────────────────────────────────▶ mockbank        │
 │  realtime ×2–6 (HPA, PDB)     │                                                                                 │
 │     NodePort 30085            │       Jobs: booking-migrate, payment-migrate (before each rollout)              │
 └───────────────────────────────┼─────────────────────────────────────────────────────────────────────────────────┘
 ┌─ namespace ticket-booking-data ▼ ───────────────────────────────────────────────────────────────────────────────┐
 │  pg (CloudNativePG Cluster: databases booking + payment, one role each) · redpanda (Helm, 1 broker) · valkey    │
 └─────────────────────────────────────────────────────────────────────────────────────────────────────────────────┘
   cnpg-system: CloudNativePG operator        kube-system: metrics-server (for HPA), Calico, CoreDNS, kube-proxy
```

## Layout

```
Dockerfile, .dockerignore         one image per service (all its commands), distroless, nonroot
Tiltfile                          `make tilt-up`: add-ons, data services, images, services, in dependency order
deploy/
├── kind/cluster.yaml             nodes, node image (pinned), port mappings, CNI disabled (Calico instead)
├── kind/calico/                  Calico manifest (pinned) + pod CIDR patch
├── helm/                         values: cnpg.yaml (operator), redpanda.yaml, metrics-server.yaml, otel-collector.yaml (prod)
├── k3s/                          production host: config.yaml (→ /etc/rancher/k3s), install.sh, host-setup.sh (run with sudo)
├── argocd/
│   ├── bootstrap/                Argo CD (pinned upstream install + settings + argocd.<domain> Ingress) — applied once by hand
│   ├── root.yaml                 the app of apps → apps/
│   └── apps/                     one Application per component, sync waves; workloads.yaml = ApplicationSet (data, services)
├── platform/                     cluster components synced by Argo CD: namespaces (infra), sealed-secrets, barman-cloud,
│                                 traefik (HelmChartConfig: ClusterIP), cloudflared (Deployment ×2 + SealedSecrets)
├── scripts/                      seal-secrets.sh, pg-restore-test.sh, netpol-check.sh
└── k8s/
    ├── base/                     the application, environment-neutral (no secrets, no node ports)
    │   ├── namespace.yaml        Pod Security Admission: enforce restricted
    │   ├── network-policies.yaml default deny + one allow rule per connection the app makes
    │   ├── booking/              api.yaml (Deployment, Service, HPA, PDB), worker.yaml, migrate.yaml (Job), booking.env
    │   ├── payment/              api.yaml (+ headless Service), worker.yaml, migrate.yaml, mockbank.yaml, payment.env
    │   └── realtime/             realtime.yaml (Deployment, Service, HPA, PDB), realtime.env
    ├── overlays/local/           base + dev Secrets, NodePorts, image tag, LOG_LEVEL=debug
    ├── overlays/prod/            base + Ingress (api./ws.) + quota/limits + OTel policies + secrets/ (SealedSecrets) + patches/;
    │                             image references (tag + digest) written by the release pipeline
    ├── data/base/                namespace, CloudNativePG Cluster + Database, Valkey, NetworkPolicies (shared)
    ├── data/local/               base + dev Secrets
    └── data/prod/                base + sizes + secrets/ + backup/ (R2, component) + disaster-recovery/ (component, off) +
                                  restore-test/ (applied by `make pg-restore-test`, not by Argo CD)
```

Kustomize (built into `kubectl`): the **base** describes what every environment shares; an **overlay** adds what only one environment
has. `kubectl kustomize deploy/k8s/overlays/local` prints the final YAML. `overlays/prod/kustomization.yaml` is rewritten by the release
pipeline (`kustomize edit set image`, [ci-cd.md](ci-cd.md)), which reformats the file: its patches live in `patches/*.yaml`, where
their comments survive.

`*.env` files become ConfigMaps through `configMapGenerator`. The generated name carries a hash of the content
(`booking-config-7f9c…`), so changing a value changes the pod template and **rolls the pods** — a plain ConfigMap would be ignored by
running pods until someone restarts them.

## Images

`Dockerfile` at the root, one image per service (`--build-arg SERVICE=booking|payment|realtime`) holding every command of that service
under `/app/` (`api`, `worker`, `migrate`, `mockbank`); a Deployment picks one with `command: ["/app/worker"]`.

| Property | How |
|---|---|
| Multi-stage | `golang:…-alpine` builds, `gcr.io/distroless/static-debian13:nonroot` runs: no shell, no package manager, CA certificates + tzdata only |
| Static binary | `CGO_ENABLED=0`, `-trimpath`, `-ldflags "-s -w"` |
| Non-root | distroless `nonroot` user, uid **65532**; `USER 65532:65532` |
| Read-only FS | the binaries never write to disk; `readOnlyRootFilesystem: true` in every pod |
| Reproducible base | both base images pinned **by digest** (a tag can be moved) |
| Cross-compilation | `FROM --platform=$BUILDPLATFORM` + `GOOS/GOARCH=$TARGETOS/$TARGETARCH`: `docker buildx build --platform linux/arm64` builds natively, no QEMU |
| Cache | dependency download in its own layer (only `go.mod`/`go.sum` copied first); BuildKit cache mounts for the module and build caches |
| Version | `--build-arg VERSION=<git sha>` → linker flag `pkg/tracing.Version` → `service.version` on every span (no `.git` in the build context) |
| Small context | `.dockerignore` allows only `pkg/`, `gen/go/`, `services/` (minus `.env`, tests) |

Sizes: realtime **24 MB**, payment **79 MB**, booking **82 MB** (3–4 static binaries of ~20 MB each).

The build uses `GOWORK=off`: each service builds from its own `go.mod`, whose `replace` directives point at `pkg` and `gen/go`. This
caught a real bug — `services/realtime/go.mod` was not tidy outside the workspace (the workspace hid it); run
`GOWORK=off go mod tidy` in a module after changing `pkg`'s dependencies.

## Workloads

| Workload | Kind | Replicas | Ports (name) | Requests / memory limit |
|---|---|---|---|---|
| booking-api | Deployment + HPA (CPU 70 %) | 2–6 | 8000 `http`, 9095 `admin` | 100m / 256Mi |
| booking-worker | Deployment | 1 | 9093 `admin` | 50m / 96Mi |
| booking-migrate | Job | — | — | 50m / 64Mi |
| payment-api | Deployment | 2 | 9090 `grpc`, 9091 `admin` | 50m / 96Mi |
| payment-worker | Deployment | 1 | 9092 `admin` | 50m / 96Mi |
| payment-migrate | Job | — | — | 50m / 64Mi |
| mockbank | Deployment (Recreate) | 1 | 9200 `http` | 20m / 64Mi |
| realtime | Deployment + HPA (memory and CPU 70 %) | 2–6 | 8085 `ws`, 9094 `admin` | 50m / 512Mi |

- **No CPU limits.** A CPU limit throttles the process even when the node is idle, which shows up as latency spikes; the request
  reserves the CPU the pod needs and is what the HPA measures against. **Memory limit = request**: no overcommit, so a pod is never
  OOM-killed because a neighbour grew. `GOMEMLIMIT` is set from the limit (downward API), so the Go GC works harder before the kernel kills.
- booking-api needs 256Mi because each concurrent login/registration hashes with argon2id (19 MiB). Many simultaneous logins can still
  exceed it; a semaphore around hashing would bound it (not done yet).
- realtime: ~34 KiB per WebSocket ([realtime.md › Capacity](realtime.md#capacity)) → 512Mi holds `WS_MAX_CONNECTIONS` (10 000). It scales on
  memory too; scale-down is slow (one pod per 5 minutes) because removing a pod disconnects its clients.
- Workers run 1 replica: more are safe (advisory lock for the relay, `SKIP LOCKED` for expiry, consumer groups) but unnecessary.
- `topologySpreadConstraints` spread replicas over nodes (soft); `PodDisruptionBudget minAvailable: 1` keeps `kubectl drain` from taking
  the last API pod.
- The HPA owns `replicas` of booking-api and realtime: the Deployments do not set it, or every apply would reset the count.

## Probes

| Probe | Endpoint | Question | Checks |
|---|---|---|---|
| startup | admin `/healthz` every 1s, 30 tries | Has the process started? | Nothing else; liveness waits until it passes |
| liveness | admin `/healthz` every 10s, 3 failures | Is the process stuck? (restart it) | **No dependencies** — a database outage must not make the kubelet restart every pod |
| readiness | admin `/readyz` every 5s, 2 failures | Should it receive traffic? | Database reachable **and schema migrated**, Valkey (redis strategy), Kafka (workers, realtime); fails during shutdown |

**Schema-gated readiness.** `/readyz` of every process that owns a database runs `migrate.SchemaCheck`: the highest version in
`goose_db_version` must be ≥ the newest migration embedded in the binary. The migration Job and the new pods start together; until the
Job has run, the new pods stay unready, so the rolling update waits and the old pods keep serving. A database *ahead* of the code is
fine — migrations follow expand/contract, so the old version works with the new schema during a rollout.

## Migrations

`/app/migrate` (`pkg/migrate`): applies the migrations embedded in the binary with goose, under a PostgreSQL **session advisory lock**
(two Jobs at once: the second waits, then finds nothing to do), after waiting up to `MIGRATE_WAIT` (Job: 5m) for the database. The
integration tests apply migrations through the same function.

A Job's pod template is immutable: deploying a new image means deleting and recreating the Job. Tilt does this on every image change;
`make k8s-deploy` deletes the Jobs before applying; Argo CD (Phase 9) runs them as a `PreSync` hook. `restartPolicy: Never` with
`backoffLimit: 4` keeps the logs of failed attempts.

## Graceful shutdown

```
pod marked Terminating ──▶ removed from Service endpoints (kube-proxy on every node updates its rules, ~1–2 s)
        │
        ├─ preStop: sleep 5s        the app does not know yet; it keeps serving whatever still arrives
        ├─ SIGTERM
        ├─ HTTP_SHUTDOWN_DELAY 2s   /readyz 503; every response says "Connection: close" (booking-api)
        ├─ Shutdown(20s)            stop accepting, finish in-flight requests
        └─ exit                     terminationGracePeriodSeconds 30 ≥ 5 + 2 + 20 (+ margin) — then SIGKILL
```

- **preStop sleep** uses the native `sleep` action (Kubernetes ≥ 1.30): distroless images have no `sleep` binary for an `exec` hook.
- **Connection: close while draining.** During preStop, clients with a kept-alive connection to the old pod keep using it (established
  connections are not re-balanced). When `Shutdown` then closes idle connections from the server side, a client that sends a request at
  that moment gets `EOF` or a reset. Answering `Connection: close` for 2 s makes the clients close the connection themselves and open a
  new one — to another pod.
- payment-api: `GracefulStop` sends HTTP/2 `GOAWAY`; gRPC clients move to other pods. booking-worker reaches payment through a
  **headless** Service (`payment-api-headless`): DNS returns every pod IP and the client's `round_robin` policy spreads calls. Through a
  ClusterIP, one HTTP/2 connection would pin every call to a single pod.
- realtime: WebSocket clients get close code 1001 and reconnect (to another replica).
- Workers: no traffic to drain; they finish the current batch/message and exit.

### Zero-downtime rollouts — measured

`make k8s-rollout-test`: 20 clients, each sending `GET /v1/events` every 10 ms on its own keep-alive connection through the NodePort,
while `kubectl rollout restart deployment/booking-api` replaces every pod. Go's silent retry of idempotent requests is disabled, so every
failure is counted.

| Configuration | Runs | Failed requests per rollout (of ~36 000) |
|---|---|---|
| No preStop, no drain | 2 | **38, 23** — `connection reset`, `EOF` |
| preStop 5s | 5 | 0, 0, 1, 1 (`EOF`), 9 (`EOF`, four deployments in a row) |
| preStop 5s + `Connection: close` drain 2s (current) | 20+ | `EOF`/reset: **0**. Occasionally 1–2 client **timeouts** (2 s) |

The remaining timeouts (about 1 in 40 000 requests, in roughly half the runs, also seen from a client inside the cluster) cluster at the
moment a rollout completes. They are **not** caused by the shutdown sequence (no resets/EOF), and the following were ruled out by
experiment: NetworkPolicy programming (same with all policies removed), stale conntrack `TIME_WAIT` NAT entries on the nodes (same with
a 30 s timeout), a cold database pool on new pods (same with a pre-warmed pool). Steady traffic with new connections per request and no
rollout shows none (48 000 requests). Root cause is open; Phase 9 re-measures on the real cluster behind an ingress (which retries
idempotent requests on another upstream).

## Security

- **Pod Security Admission** `restricted` on `ticket-booking`: every pod runs as non-root (uid 65532), `allowPrivilegeEscalation: false`,
  all capabilities dropped, `seccompProfile: RuntimeDefault`. The API server rejects a pod that does not comply. `ticket-booking-data`
  (third-party charts) enforces `baseline` and warns on `restricted`.
- `automountServiceAccountToken: false`: the apps never call the Kubernetes API, so no token is mounted for an attacker to use.
- Read-only root filesystem everywhere (Valkey gets an `emptyDir` for `/data`).
- **NetworkPolicy** (`network-policies.yaml`, `data/base/network-policies.yaml`): default deny ingress and egress, then one rule per
  connection. Verified with probe pods carrying each workload's label:

| From | To | Result |
|---|---|---|
| booking-api | PostgreSQL 5432, Valkey 6379 | open |
| booking-api | payment-api 9090, Redpanda 9093, mockbank 9200, 1.1.1.1:443, API server | **blocked** |
| booking-worker | payment-api 9090 | open |
| realtime | Redpanda 9093 | open |
| realtime | PostgreSQL 5432 | **blocked** |
| payment-api | Valkey 6379 | **blocked** |
| payment-worker | mockbank 9200 | open |

  kind's default CNI (kindnet) enforced policies only between pods — `default-deny` still let pods reach the internet and the API server.
  The cluster therefore uses **Calico**, which enforces them for every destination (ADR-0017). Kubelet probes come from the node and
  are always allowed.
- Secrets: the local overlay's Secrets are dev values committed on purpose (like `.env.example`). Real environments get them from a
  secret manager (Phase 9), never from git. `DATABASE_URL` is assembled in the pod spec from the `booking-db`/`payment-db` Secrets; each
  service has its own database role and can only reach its own database.

## Data services (local)

| Service | How | Notes |
|---|---|---|
| PostgreSQL 18.7 | CloudNativePG operator 1.30 (chart 0.29.2) → `Cluster pg` (1 instance, 2Gi) + `Database payment` | Services `pg-rw` (primary), `pg-ro`, `pg-r`. TLS on (apps use `sslmode=require`). Roles `booking` (owner of `booking`, from `initdb`) and `payment` (managed role); passwords from Secrets in `ticket-booking-data`. 3 instances = automatic failover |
| Redpanda 26.3.1 | Helm chart `redpanda/redpanda` 26.3.1, 1 broker, no TLS/SASL, console off | Kafka API `redpanda.ticket-booking-data.svc:9093`. Topics created by the workers (replication factor 1) |
| Valkey 9.2.1 | plain Deployment, no persistence | Queues/buckets are short-lived; PostgreSQL is the source of truth |
| metrics-server | Helm chart 3.14.0, `--kubelet-insecure-tls` | Feeds the HPAs and `kubectl top` |

## Tilt

`Tiltfile` (`make tilt-up`, UI http://localhost:10350):

1. `addons` — `make k8s-addons` (Helm, idempotent, waits until ready).
2. `postgres`, `valkey` — data services (after `addons`: the `Cluster` kind exists once the operator is installed).
3. Images — `docker_build` per service; `only` limits rebuilds to the files that service compiles. Tilt loads them into kind and rewrites
   the image references. No `live_update`: distroless has no shell, and a cached Go rebuild takes seconds.
4. `booking-migrate`, `payment-migrate` — after `postgres`; recreated on each image change.
5. Services — after their migration (and `valkey`/`addons` where needed).

`tilt ci` does the same and exits when everything is healthy (or fails) — used to verify the setup: **3 min 33 s** from an empty cluster
to all workloads healthy (add-ons included), ~1 min for later runs.

## Known gaps

- Occasional 2 s timeouts during rollouts (see above), root cause open.
- One PostgreSQL instance and one Redpanda broker locally: no failover is exercised.
- Locally: no Ingress (NodePorts through kind's port mappings), and the observability stack (Phase 6) runs in compose — local pods set
  no `OTEL_EXPORTER_OTLP_ENDPOINT`. Production has both (below).
- Production is one node: a hardware failure is downtime until the rebuild (I9 of the runbook, ~1 h). No standby PostgreSQL, one Redpanda
  broker. The home internet line is a single point of failure too.
- argon2id memory per login is not bounded (see Workloads).
- Images are built for `linux/amd64` only by default; `docker buildx build --platform linux/arm64` works (cross-compiled) but no
  multi-arch manifest is pushed (release builds `linux/amd64` only).

## Production (k3s + Argo CD)

One machine at home runs k3s (single node). The runbook is [deployment.md › I](deployment.md#i-production-k3s-at-home-argo-cd-cloudflare-tunnel);
why: [ADR-0019](adr/0019-production-gitops-home-k3s.md).

```
 Cloudflare: DNS · TLS · WAF · rate limit · Access(argocd.)  ◀── outbound tunnel ──┐            GitHub (main) ◀── poll 2 min ──┐
                                                                                  │                                             │
 ┌─ k3s "home" ───────────────────────────────────────────────────────────────────┼─────────────────────────────────────────────┼──┐
 │ infra: cloudflared ×2 (PDB) ──▶ kube-system: traefik (ClusterIP, no host port) ─▶ Ingress api./ws./argocd.     argocd: Argo CD ┘ │
 │ infra: otel-collector ──OTLP──▶ Grafana Cloud                                                                                    │
 │ ticket-booking: same workloads as locally (+ ResourceQuota, LimitRange)                                                          │
 │ ticket-booking-data: pg (WAL + daily base backup ──▶ R2), redpanda, valkey                                                       │
 │ kube-system: sealed-secrets, metrics-server (k3s)   cert-manager · cnpg-system (operator + barman-cloud plugin)                  │
 └──────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────┘
```

**GitOps.** After `make argocd-bootstrap`, the cluster's state is whatever `main` says. `root` (app of apps) creates one Application per
component (`deploy/argocd/apps`); an ApplicationSet creates `data` and `services`. Everything has `automated: {prune, selfHeal}`: a
manual `kubectl edit` is reverted within minutes, a file deleted from git is deleted from the cluster. Argo CD manages its own
installation (`argocd` Application → `deploy/argocd/bootstrap`); `root` itself is outside that kustomization, otherwise each would wait
for the other to become healthy.

**Ordering** is by sync waves; an Application's health includes its resources (a Lua health check in `argocd-cm`, which Argo CD ≥ 1.8
no longer ships), so a wave starts only when the previous one is healthy: Argo CD → namespaces → sealed-secrets + cert-manager → CNPG
operator → backup plugin → everything else. Inside `services`: SealedSecrets (-1) → migration Jobs as `Sync` hooks (1) → Deployments (2)
→ HPAs (3). An HPA created before its Deployment is *Degraded* and would fail the sync.

**Secrets.** `kubeseal` encrypts each Secret with the cluster's public key into a SealedSecret committed to git; only the controller
in the cluster has the private key. The private key is exported once and kept offline (`make sealed-secrets-key-backup`): with it the
cluster can be rebuilt from git; without it every secret must be recreated. Secrets are also encrypted at rest in k3s's datastore
(`secrets-encryption`).

**Exposure.** No inbound port anywhere: cloudflared (2 replicas, PDB) dials out to Cloudflare and forwards to Traefik. k3s's ServiceLB is
off and Traefik's Service is ClusterIP (nginx keeps port 80 on the host). The Kubernetes API listens on 6443 but ufw denies it from
outside the machine. `argocd.<domain>` is behind Cloudflare Access (e-mail one-time PIN) *and* Argo CD's own login. TLS ends at
Cloudflare; Argo CD runs with `server.insecure` (plain HTTP inside the cluster), which is why it must never get a host port.

**Backups.** CloudNativePG's barman-cloud plugin (the in-tree `barmanObjectStore` is deprecated) streams each WAL segment to R2 and takes
a daily base backup (retention 14 days). Recovery point ≤ 5 min (`archive_timeout`). `make pg-restore-test` restores into a throw-away
cluster and compares every table. A disaster recovery creates `pg` from R2 (component `disaster-recovery`), archiving into a **new**
folder so the history it came from stays intact.

**Measured** (rehearsal on kind, 2026-12-03, images preloaded): empty cluster → every Application healthy with the database restored
from the object store, including a row written after the last base backup: **7 min 51 s**. Restore test: **54 s**. Commit to the
prod overlay → new pods: **3 min 32 s** (Argo CD polls every 2 min).

| Component | Version | Installed by |
|---|---|---|
| k3s | v1.37.3+k3s1 | `deploy/k3s/install.sh` |
| Argo CD | v3.6.4 | `make argocd-bootstrap`, then itself |
| Sealed Secrets | 0.41.2 (kubeseal 0.41.2) | Argo CD |
| cert-manager | v1.21.3 | Argo CD (chart) |
| CloudNativePG | chart 0.29.2 (operator 1.30), barman-cloud plugin v0.16.0 | Argo CD |
| Redpanda | chart 26.3.1 | Argo CD (chart) |
| cloudflared | 2026.11.2 | Argo CD |
| OTel Collector (contrib) | 0.166.0 (chart 0.184.1) | Argo CD (chart) |

Resource budget: `ticket-booking` quota 3 CPU / 6 GiB requested, 8 GiB limits, 30 pods; `infra` 1 CPU / 1 GiB, 2 GiB, 10 pods;
the kubelet reserves 2.5 CPU / 7 GiB for the desktop and system.
