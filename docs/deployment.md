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
| [F](#f-shut-everything-down-by-phase) | Shut everything down, phase by phase (local, GitHub, Cloudflare, host) | all |
| [G](#g-troubleshooting) | Troubleshooting | — |
| [H](#h-cicd-github-actions) | CI/CD on GitHub Actions: one-time setup, daily flow, release, rollback, troubleshooting | 8 |
| [I](#i-production-k3s-at-home-argo-cd-cloudflare-tunnel) | Production: k3s at home, Argo CD, Cloudflare Tunnel/Access/WAF/R2 (manual dashboard steps), backups, disaster recovery | 9 |
| [J](#j-everything-in-containers-demo-chaos-and-load-tests) | Everything in containers (one command), demo, chaos and load tests on a cluster, alerts | 10 |

## Prerequisites

| | Version | Check |
|---|---|---|
| Linux (or WSL2), x86_64 | — | `uname -m` → `x86_64` |
| Docker Engine + Compose v2 + buildx | Docker 24+ | `docker compose version`, `docker buildx version` |
| Go | 1.27.4 (`go.work`) | `go version` |
| make, git, curl, python3 | — | |
| Free RAM | ~4 GB for part A+B, ~8 GB for part D | `free -g` |
| GitHub CLI (part H only) | 2.x | `gh --version`; install: https://cli.github.com, then `gh auth login` |
| Part I only: a domain on Cloudflare, a Grafana Cloud account, `sudo` on the home machine | — | |

Everything else (linters, goose, kind, kubectl, tilt, helm, CI scanners) is installed **into `./bin`** at pinned versions by `make tools` /
`make k8s-tools` / `make ci-tools`; the Makefile puts `./bin` first on `PATH`. Run Make targets from the repository root.

Ports used on the host: 5432 (Postgres), 16379 (Valkey), 19092/18081/18082/19644 (Redpanda), 8080 (Redpanda Console), 8000, 8085,
9090–9095, 9200 (services, part A; `make app-up` publishes only 8000 and 8085), 19090/3000/3200/4318 (part B), 30080/30085 (part D). Change the compose ones in `.env`.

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

One image per service, holding all its commands ([docker.md › Images](docker.md#images)).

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
make k8s-tools   # kind v0.33.0, kubectl v1.36.7, tilt 0.37.9, helm v3.22.1, kubeseal 0.41.2 → ./bin
```

Plain: kind `GOBIN=$PWD/bin go install sigs.k8s.io/kind@v0.33.0`; kubectl `curl -Lo bin/kubectl https://dl.k8s.io/release/v1.36.7/bin/linux/amd64/kubectl && chmod +x bin/kubectl`;
tilt and helm are release tarballs (URLs in the Makefile). kubectl must stay within one minor version of every cluster it talks to (kind 1.35, k3s 1.37 in part I).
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
   $K apply -f deploy/k8s/data/base/namespace.yaml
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

## F. Shut everything down (by phase)

Everything this project starts, phase by phase, how to stop it and how to check that it is really gone. Go **from the last phase
to the first**: production first (it costs nothing, but it is public and holds credentials), the laptop-only parts last. Each block
stands alone — stop only what you want. 🖐 = by hand in a web dashboard.

| Phase | What runs | Block |
|---|---|---|
| 10 | App containers (compose profile `app`), demo/test images, test data from chaos and load tests | [F10](#f10-containers-demo-and-tests-phase-10) |
| 9 | k3s at home, Argo CD, tunnel, Cloudflare (DNS, Access, WAF, R2), Grafana Cloud, host settings | [F9](#f9-production-phase-9) |
| 8 | GitHub Actions, rulesets, environment, deploy key, GHCR images, Dependabot | [F8](#f8-cicd-phase-8) |
| 7 | kind cluster, Tilt, images, host sysctl | [F7](#f7-local-kubernetes-phase-7) |
| 6 | Prometheus, Tempo, Grafana (compose profile `obs`) | [F6](#f6-observability-stack-phase-6) |
| 0–5 | Go processes on the host, Postgres/Valkey/Redpanda in compose | [F0](#f0-processes-and-compose-phases-05) |

### F10. Containers, demo and tests (phase 10)

```bash
make app-down                                       # the app containers (infrastructure and data stay; `make down` also removes them)
docker image rm ticket-booking/booking:compose ticket-booking/payment:compose ticket-booking/realtime:compose
docker image rm ticket-booking/demo-recorder ghcr.io/charmbracelet/vhs:v0.10.0 grafana/k6:1.8.3 2>/dev/null   # make demo-gif / loadtest-prod
rm -f loadtest/results/prod-summary.json
```

Test data:
- `make demo`, `make k8s-chaos` and `make loadtest-prod` create users (`admin-…`, `alice-…`, `bob-…`, `k8schaos-…`, `k6-…@example.com`) and
  events (`Demo Night …`, `k8schaos …`, `k6 load test …`) through the API, and never delete anything.
- Locally, `make nuke` (F0) removes them with everything else.
- In production, take the test events off sale with the admin API: `POST /v1/events/{id}/cancel`.

Check: `docker compose --profile app ps -a` → empty; `docker images 'ticket-booking/*'` → no `:compose`, no `demo-recorder`.

### F9. Production (phase 9)

**1. Last backup (optional).** If you may want the data later: `make pg-backup-now` and keep the R2 bucket (skip step 4.6).

**2. The cluster — choose one.**

*a) Remove k3s entirely* (recommended: it also removes Argo CD, so nothing re-creates anything):

```bash
sudo /usr/local/bin/k3s-uninstall.sh          # stops k3s, deletes every pod/volume/image, /etc/rancher/k3s, /var/lib/rancher
kubectl config delete-context k3s-home; kubectl config delete-cluster k3s-home; kubectl config delete-user k3s-home
```

Check: `systemctl status k3s` → *could not be found*; `sudo ss -ltnp | grep -E ':(6443|10250) '` → nothing;
`ip -br link | grep -E 'cni0|flannel'` → nothing; `kubectl config get-contexts` → no `k3s-home`.

*b) Keep k3s, remove only this project* (not rehearsed — check each step's output). Argo CD re-creates whatever you delete while an
Application still manages it, so remove the Applications first, workloads before operators:

```bash
K="bin/kubectl --context k3s-home"
$K -n argocd delete application root                        # nothing re-creates the other Applications now
for a in services data cloudflared otel-collector redpanda traefik-config barman-cloud cnpg cert-manager sealed-secrets namespaces; do
  # the finalizer makes Argo CD delete the application's resources before the Application itself
  $K -n argocd patch application $a --type merge -p '{"metadata":{"finalizers":["resources-finalizer.argocd.argoproj.io"]}}'
done
$K -n argocd delete applicationset workloads                # deletes `services` and `data` → their resources
$K -n argocd delete application cloudflared otel-collector redpanda traefik-config --wait
$K -n argocd delete application barman-cloud cnpg cert-manager sealed-secrets namespaces --wait
$K -n argocd delete application argocd                      # no finalizer: Argo CD keeps running for the next line
$K delete -k deploy/argocd/bootstrap                        # Argo CD itself (CRDs included)
$K delete namespace ticket-booking ticket-booking-data infra cnpg-system cert-manager --ignore-not-found
$K -n kube-system delete helmchartconfig traefik --ignore-not-found   # Traefik back to k3s defaults
```

Check: `$K get ns` → none of the namespaces above; `$K get crd | grep -E 'argoproj|cnpg|cert-manager|bitnami|redpanda'` → nothing
(delete leftovers with `$K delete crd <name>`); `$K get pv` → no `ticket-booking-data/*` claims.

**3. Your kubeconfig backup files** from `install.sh`: `ls ~/.kube/config.bak-*` → delete the ones you do not need.

**4. Cloudflare 🖐** (https://dash.cloudflare.com). Delete **only** what this project created — the other tunnel on this machine
(`cloudflared.service`) and any other DNS records are not part of it.

1. *Zero Trust* › *Networks* › *Tunnels* › `ticket-booking` › *Configure* › *Public hostnames*: delete `api`, `ws`, `argocd`. Then
   back to the list › `ticket-booking` › **Delete** (if it refuses because connectors are still connected: the cluster still runs —
   step 2 first, or *Connectors* › disconnect).
2. *DNS* › *Records* of `<domain>`: delete any `api`, `ws`, `argocd` CNAME left pointing to `….cfargotunnel.com`.
3. *Zero Trust* › *Access* › *Applications* › `argocd` › **Delete** (its policy `owner` goes with it; a reusable policy under
   *Access* › *Policies* has to be deleted there).
4. Zone `<domain>` › *Security* › *WAF* › *Custom rules* › `only-api-paths` › Delete; *Rate limiting rules* › `auth` › Delete.
   Optional: *SSL/TLS* settings back to what they were (I7.5), *Bot Fight Mode* off.
5. *R2* › *Manage API tokens* › `ticket-booking-backup` › **Revoke/Delete** — do this even if you keep the bucket: the key is also in
   git (sealed) and in your password manager.
6. *R2* › `ticket-booking-backups`: a bucket must be empty before it can be deleted. Either *Settings* › *Object lifecycle rules* ›
   add a rule *delete objects 1 day after upload* (prefix empty) and come back the next day, or delete the objects from a terminal
   with any S3 client and a temporary token, e.g. `aws s3 rm s3://ticket-booking-backups --recursive --endpoint-url
   https://<account-id>.r2.cloudflarestorage.com`. Then the bucket › *Settings* › **Delete bucket**.

Check: `dig +short api.<domain> ws.<domain> argocd.<domain>` → nothing; `curl -sI https://api.<domain>` → fails to resolve;
Zero Trust › Tunnels → no `ticket-booking`; R2 → no bucket, no token named `ticket-booking-backup`.

**5. Grafana Cloud 🖐.** *My Account* › *Access Policies* (or *Security* › *Access policies*) › the policy holding `ticket-booking-otel`
› delete the token. Optional: delete the dashboards you imported, or the whole stack (*My Account* › stack › *Details* › *Delete
stack*). Check: the stack's *Explore* receives no new data from `service.name=booking`.

**6. Secrets you kept.** Delete the Sealed Secrets key backup and the tokens from your password manager. The SealedSecrets stay in git
history forever (encrypted); once the key backups are gone and the tokens above revoked, they protect nothing anyone can use.

**7. The machine (undo `deploy/k3s/host-setup.sh`):**

```bash
sudo systemctl unmask sleep.target suspend.target hibernate.target hybrid-sleep.target
sudo ufw disable                      # or keep it on, and remove only the rules it added:
# sudo ufw status numbered → sudo ufw delete <n> for 'SSH from LAN', 'k3s pods', 'k3s services'
```

🖐 GNOME › Settings › Power: *Automatic Suspend* back on, *Power Button* back to *Suspend/Power Off*. 🖐 BIOS: *Restore on AC Power
Loss* back to *Off*/*Last State* if you prefer.
Check: `systemctl is-enabled suspend.target` → `static` (not `masked`); `sudo ufw status` → `inactive` (or without the three rules).

**8. Local tools of this phase:** `rm -f bin/kubeseal bin/.kubeseal-*`.

### F8. CI/CD (phase 8)

Mostly 🖐 GitHub › the repository › *Settings*. With the GitHub CLI the same as commands (`R=<owner>/ticket-booking`):

| What | 🖐 Where | Command | Check |
|---|---|---|---|
| Workflows | *Actions* › `ci` / `release` › ⋯ › **Disable workflow** (or delete `.github/workflows/*.yml` in a commit) | `gh workflow disable ci -R $R; gh workflow disable release -R $R` | `gh workflow list -R $R --all` → *disabled_manually* |
| Ruleset on `main` | *Rules* › *Rulesets* › `main` › Delete | `gh api repos/$R/rulesets --jq '.[] \| "\(.id) \(.name)"'` → `gh api -X DELETE repos/$R/rulesets/<id>` | `gh api repos/$R/rulesets` → `[]` |
| Environment `prod` (its reviewer + secret `DEPLOY_KEY`) | *Environments* › `prod` › Delete | `gh api -X DELETE repos/$R/environments/prod` | `gh api repos/$R/environments --jq .total_count` → `0` |
| Deploy key `release-promote` | *Deploy keys* › Delete | `gh repo deploy-key list -R $R` → `gh repo deploy-key delete <id> -R $R` | list is empty |
| Actions permissions (default token read-only, SHA pinning) | *Actions* › *General* | — | back to your preference |
| Dependabot | delete `.github/dependabot.yml` in a commit; close its open PRs | `gh pr list -R $R --author app/dependabot` → `gh pr close <n>` | no new Dependabot PRs |
| Images in GHCR | your profile › *Packages* › `ticket-booking/booking` (and `payment`, `realtime`) › *Package settings* › **Delete this package** | — | `docker pull ghcr.io/<owner>/ticket-booking/booking:<sha>` → *not found* |
| Caches / artifacts | *Actions* › *Caches* (delete); artifacts expire by themselves (14 days for CI, 30 for release) | `gh cache delete --all -R $R` | `gh cache list -R $R` → empty |

Delete the GHCR packages only after F9: production pulls from them. Not removable: cosign signatures and SBOM attestations are
recorded in the public Sigstore transparency log (Rekor) for good — they contain the repository/workflow name and image digests,
nothing secret.

### F7. Local Kubernetes (phase 7)

```bash
make tilt-down                         # what Tilt deployed (if Tilt was used); stop `tilt up` with Ctrl-C first
make k8s-down                          # = kind delete cluster --name ticket-booking — everything in it
docker image rm ticket-booking/booking:dev ticket-booking/payment:dev ticket-booking/realtime:dev 2>/dev/null
docker image ls 'kindest/node'         # the node image (~1 GB): docker image rm kindest/node:<tag>
kubectl config get-contexts            # kind removes its context; delete leftovers: kubectl config delete-context kind-ticket-booking
```

If you made the inotify limits permanent (D2): `sudo rm /etc/sysctl.d/99-kind.conf && sudo sysctl --system` (the defaults come back
at the next boot otherwise). Optional: `make clean` (coverage, dist), `rm -rf bin/` (every tool of every phase; reinstall with
`make tools k8s-tools ci-tools`), `docker builder prune` (build cache).
Check: `bin/kind get clusters` → nothing (or no `ticket-booking`); `docker ps --filter name=ticket-booking` → empty;
`ss -ltn | grep -E ':(30080|30085) '` → nothing.

### F6. Observability stack (phase 6)

```bash
make obs-down                          # stop Prometheus, Tempo, Grafana (keeps their data)
docker compose --profile obs rm -f -v prometheus tempo grafana   # also remove the containers
```

Their data volumes go with `make nuke` (F0). Check: `docker compose --profile obs ps` → no `prometheus`/`tempo`/`grafana`;
`ss -ltn | grep -E ':(19090|3000|3200|4318) '` → nothing. If you set `OTEL_EXPORTER_OTLP_ENDPOINT` in `services/*/.env`, the services
log export errors without the stack — remove the variable.

### F0. Processes and compose (phases 0–5)

1. Stop the Go processes: Ctrl-C in each terminal running `make run …`, `make run-worker …`, `make run-mockbank`. Leftovers:
   `pgrep -af 'go-build|/exe/'` → `kill <pid>`.
2. Containers:

   ```bash
   make down                            # stop and remove the containers, keep the data volumes
   make nuke                            # … and delete the volumes (Postgres, Redpanda, Valkey, observability data) — irreversible
   ```

3. Check: `docker compose --profile obs ps -a` → empty; `docker volume ls | grep ticket-booking` → nothing after `nuke`;
   `ss -ltn | grep -E ':(5432|16379|19092|18081|18082|19644|8080|8000|8085|909[0-5]|9200) '` → nothing.
4. Optional: `docker image prune -a` removes the pulled images (Postgres, Redpanda, …) — and every other unused image on the machine.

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

---

## H. CI/CD (GitHub Actions)

Pipelines: `.github/workflows/ci.yml` (pull requests and pushes to main) and `release.yml` (green CI on main → signed images in GHCR
→ prod overlay). Main is protected in one of two modes — **`direct`** (default: push straight to main, CI gates the release) or **`pr`**
(pull requests only, CI gates the merge); comparison: [ci-cd.md › Two ways to protect main](ci-cd.md#two-ways-to-protect-main).
How they work and why: [ci-cd.md](ci-cd.md). Everything below assumes the repository is `huydevct/ticket-booking`; replace it if you
fork.

### H0. Before pushing workflow changes: run CI locally

```bash
make ci-tools                    # govulncheck, actionlint, hadolint, kubeconform, kustomize, trivy → ./bin
make ci                          # everything ci.yml runs: lint, mod-check, vuln, cover, proto-check, lint-docker, lint-k8s, lint-actions, images, scan
.github/scripts/changes.sh main  # which modules/services CI will check for your branch
```

✔ `make ci` ends without error. For `make lint-actions` to also check the shell in `run:` blocks (as GitHub does), install
shellcheck (`sudo apt install shellcheck`).

### H1. One-time setup

Order matters: the workflows must exist on GitHub before a ruleset can require their check (`MODE=pr`).

**1. Push the workflows:**

```bash
git push origin main
```

✔ GitHub › Actions: a `ci` run starts and should be green; when it finishes, a `release` run starts, builds and pushes the three images,
then its `promote` job fails or waits — the environment and deploy key do not exist yet. That is expected; it is redone in step 4.

**2. Settings, environment, deploy key, ruleset** — with the GitHub CLI logged in as the repository admin:

```bash
gh auth login                        # once: GitHub.com, HTTPS, browser
.github/setup/github-setup.sh        # MODE=direct (default): you keep pushing straight to main
MODE=pr .github/setup/github-setup.sh   # or: pull requests only (switch any time by re-running with the other mode)
# add SHA_PINNING=true to also make GitHub reject actions not pinned to a commit SHA
```

It does (each step is safe to re-run; the same by hand in the web UI is listed under each):

| Step | API call | By hand |
|---|---|---|
| `GITHUB_TOKEN` read-only by default | `PUT repos/…/actions/permissions/workflow` | Settings › Actions › General › Workflow permissions: *Read repository contents*; untick *Allow GitHub Actions to create and approve pull requests* |
| Environment `prod`, you as reviewer, only from `main` | `PUT repos/…/environments/prod` + branch policy `main` | Settings › Environments › New environment `prod` › *Required reviewers*: you › *Deployment branches*: Selected branches → `main` |
| Deploy key + secret | `ssh-keygen`, `gh repo deploy-key add --allow-write`, `gh secret set DEPLOY_KEY --env prod` | `ssh-keygen -t ed25519 -N "" -f key`; Settings › Deploy keys › Add: `key.pub`, *Allow write access*; Settings › Environments › prod › Add secret `DEPLOY_KEY` = content of `key`; delete both files |
| Ruleset on main, `MODE=direct` | `POST`/`PUT repos/…/rulesets` with `ruleset-main-direct.json` | Settings › Rules › Rulesets › New branch ruleset `main`: target default branch; *Restrict deletions*, *Block force pushes*; nothing else |
| Ruleset on main, `MODE=pr` | same with `ruleset-main.json` | as above, plus *Require a pull request* (0 approvals, resolve conversations), *Require status checks* → `ci-ok` (GitHub Actions), *Require branches to be up to date*; *Bypass list*: Deploy keys |

✔ Settings › Rules shows ruleset `main` *Active*; Environments › `prod` shows 1 reviewer and secret `DEPLOY_KEY`; Deploy keys shows
`release-promote` (read/write).

`MODE=direct`: you keep pushing to main as before; force-push and deleting main are refused.
⚠ `MODE=pr`: from now on **nobody pushes to main directly** — admins included. Work on a branch and merge through a pull request.

**3. Package visibility (optional).** The images are created private in GHCR, linked to the repository. Phase 9's cluster either gets
a pull secret or you make them public: GitHub › your profile › Packages › `ticket-booking/<service>` › Package settings › Change
visibility.

**4. First release.** GitHub › Actions › `release` › *Run workflow* (branch main) → builds all three services → `promote` waits →
*Review deployments* › tick `prod` › *Approve and deploy*.

✔ A commit `deploy(prod): booking,payment,realtime → <sha> [skip ci]` by github-actions[bot] appears on main;
`deploy/k8s/overlays/prod/kustomization.yaml` holds `newTag: <sha>` and `digest: sha256:…` for each service.
✔ Verify a signature yourself (install cosign: https://docs.sigstore.dev/cosign/system_config/installation/):

```bash
.github/scripts/prod-tag.sh booking            # the commit production runs for booking
DIGEST=$(awk '/digest:/{d=$3} /name: ticket-booking\/booking$/{print d; exit}' deploy/k8s/overlays/prod/kustomization.yaml)
cosign verify ghcr.io/huydevct/ticket-booking/booking@$DIGEST \
  --certificate-identity https://github.com/huydevct/ticket-booking/.github/workflows/release.yml@refs/heads/main \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com
```

(`awk` reads the kustomize entry, whose keys are sorted `digest, name, …`; with `yq` installed:
`yq '.images[] | select(.name == "ticket-booking/booking") | .digest' deploy/k8s/overlays/prod/kustomization.yaml`.)

**5. Prove the gate** (once, recommended). A pull request works in both modes and leaves main untouched:

```bash
git switch -c test/red-ci
echo 'package booking; func broken() { var unused int }' > services/booking/broken.go
git add -A && git commit -m "test: CI must fail" && git push -u origin test/red-ci
gh pr create --fill
```

✔ The PR shows `go (services/booking)` ✘ and `ci-ok` ✘ (`MODE=pr`: the *Merge* button is blocked). Close the PR and delete the branch:
`gh pr close --delete-branch`, `git switch main && git branch -D test/red-ci`.

`MODE=direct` — that a red commit on main is not released: push the same broken file to main, watch `ci` turn red and **no** `release`
run continue (Actions › release shows the run *skipped*), then `git revert HEAD && git push` — CI green again, and the release that
follows builds nothing (no service differs from production).

### H2. Daily flow

`MODE=direct`:

```bash
make check                         # or make ci before pushing workflow/Docker/manifest changes
git push origin main
gh run watch                       # follow the ci run (or the Actions tab)
```

Red CI: fix it and push again (or `git revert`). Nothing is released until main is green. Green: a `release` run starts; approve `prod`
when you want it deployed. `git pull` afterwards brings the bot's promote commit — **pull before your next push**, or your push is
rejected as non-fast-forward (`git pull --rebase` then push).

`MODE=pr`:

```bash
git switch -c feat/x               # work on a branch
make check                         # or make ci before pushing workflow/Docker/manifest changes
git push -u origin feat/x && gh pr create --fill
gh pr checks --watch               # wait for ci-ok
gh pr merge --squash --delete-branch
git switch main && git pull
```

After the merge (and green CI on main): Actions › `release` → approve `prod` when you want it deployed (or leave it waiting: the next release includes
everything not yet promoted). `git pull` afterwards brings the bot's promote commit.

### H3. Rollback

Production follows `deploy/k8s/overlays/prod`, so a rollback is a git revert of a promote commit, through a PR:

```bash
git log --oneline -- deploy/k8s/overlays/prod      # find the deploy(prod) commit to undo
git switch -c rollback/<sha> && git revert <commit> && git push -u origin rollback/<sha> && gh pr create --fill
```

The next release starts from what the overlay then says (it rebuilds the services whose code differs from it). To roll back the code
too, revert the code change itself in another PR.

### H4. Maintenance

| Task | How |
|---|---|
| Bump a tool/scanner | Its `*_VERSION` in the Makefile (the CI tool cache follows the Makefile hash) |
| Bump an action | Dependabot PRs (weekly, grouped). By hand: `git ls-remote https://github.com/<owner>/<action> refs/tags/vX.Y.Z` → put the commit SHA in `uses:` and the tag in the comment |
| A Trivy finding without a fix you accept | `.trivyignore` with the ID, the reason and a review date |
| A govulncheck finding | upgrade the module in every affected `go.mod` (`go get mod@fixed`, `make tidy`) |
| Rotate the deploy key | Settings › Deploy keys › delete `release-promote`, then `.github/setup/github-setup.sh` |
| Change the reviewers | Settings › Environments › prod |

### H5. Troubleshooting

| Symptom | Cause / fix |
|---|---|
| PR stuck on "Expected — Waiting for status to be reported" for `ci-ok` | The workflow did not start (ci.yml ignores no paths, so it always should): Actions tab shows a YAML/startup error — `make lint-actions` locally. Or the PR has a merge conflict (`pull_request` runs on the merge commit) |
| `go (…)` red but `make check` green locally | `make check` runs in workspace mode; CI's `mod-check` and `vuln` do not: run `make lint mod-check cover vuln MODULES=<module>`. Or a race only under CI's CPU count (`go test -race -count=5`) |
| `mod-check` red | `(cd <module> && GOWORK=off go mod tidy)` and commit `go.mod`/`go.sum` |
| `proto` red: `gen/go is out of date` | Run `make proto` and commit `gen/go` |
| `proto` red: breaking change | Intended? Add a new field/RPC instead of changing one (expand/contract); see [development.md › Protobuf & gRPC](development.md) |
| `image` red at `trivy` | A fixable HIGH/CRITICAL CVE: bump the base image digest (Dockerfile) or the Go module; `make images scan IMAGES=<svc>` locally |
| `release` › `image` 403 on push to ghcr.io | Settings › Actions › Workflow permissions must not block `packages: write` per job; for an existing package created elsewhere: package settings › *Manage Actions access* › add this repository with *Write* |
| `cosign sign` fails `getting OIDC token` | `id-token: write` missing on the job (it is set in release.yml — check a local edit) |
| `promote` fails `Permission denied (publickey)` | `DEPLOY_KEY` secret missing in environment `prod`, or the deploy key lacks write access — rerun `github-setup.sh` |
| `promote` push rejected by the ruleset | `MODE=pr`: the bypass list must contain *Deploy keys* (`ruleset-main.json`) |
| No `release` after a push to main | Expected if `ci` was red or cancelled (a newer push superseded it): release runs only after a green CI of a push to main. Check Actions › ci for that commit |
| `git push` to main rejected (`MODE=direct`) | non-fast-forward: the bot pushed a promote commit — `git pull --rebase && git push`. Never `--force` (blocked anyway) |
| `promote` fails at `cosign verify` | The image was not signed by `release.yml` on `main` (a run from another branch or workflow) — rerun release from main |
| Release built nothing | `changes` found every service unchanged since the commit production runs — expected after a docs-only merge |

---

## I. Production: k3s at home, Argo CD, Cloudflare Tunnel

The home machine runs a single-node k3s cluster. Nothing on it is reachable from the internet: `cloudflared` (two pods in the
cluster) opens **outbound** connections to Cloudflare, and Cloudflare sends `api.<domain>`, `ws.<domain>` and `argocd.<domain>`
through them to Traefik inside the cluster. Argo CD in the cluster pulls the desired state from git (`main`) every 2 minutes:
merging a change — or the release pipeline's promote commit (part H) — is a deployment. PostgreSQL archives every WAL segment and a
daily base backup to Cloudflare R2. Traces and metrics go to Grafana Cloud. Design and trade-offs:
[kubernetes.md › Production](kubernetes.md#production-k3s--argo-cd), [ADR-0019](adr/0019-production-gitops-home-k3s.md).

```
browser ──HTTPS──► Cloudflare (DNS, TLS, WAF, rate limit, Access for argocd.)
                        │  tunnel (outbound from home, no open port)
                        ▼
           k3s ─ infra/cloudflared ×2 ─► kube-system/traefik (ClusterIP) ─► Ingress ─► booking-api, realtime, argocd-server
            ▲                                         ticket-booking-data/pg ──WAL + daily base backup──► R2
            └── argocd pulls github.com/…/ticket-booking (main) every 2 min     infra/otel-collector ──OTLP──► Grafana Cloud
```

**🖐 = by hand in a web dashboard** (Cloudflare, Grafana Cloud, GitHub). Nothing in this repository calls the Cloudflare API: you
create and delete everything there yourself, with the steps below. `sudo` steps are yours to run too.

| Step | What | Where | Time (first time) |
|---|---|---|---|
| [I1](#i1-prepare-the-machine) | Never sleep, firewall, port check | `sudo` | 10 min |
| [I2](#i2-k3s) | k3s with the repo's config, kubeconfig context `k3s-home` | `sudo` | 5 min |
| [I3](#i3-cloudflare-tunnel-and-dns-) | Tunnel, its token, three public hostnames (DNS records follow) | 🖐 Cloudflare | 15 min |
| [I4](#i4-cloudflare-r2-bucket-and-token-) | Bucket for backups, S3 token, account ID | 🖐 Cloudflare | 10 min |
| [I5](#i5-grafana-cloud-) | OTLP endpoint and token | 🖐 Grafana Cloud | 10 min |
| [I6](#i6-argo-cd-and-the-secrets) | Domain into the manifests, Argo CD, SealedSecrets, first release | terminal | 30 min |
| [I7](#i7-cloudflare-access-waf-rate-limit-tls-) | Protect `argocd.`, WAF rule, rate limit, TLS settings | 🖐 Cloudflare | 20 min |
| [I8](#i8-backups-and-the-restore-test) | First backup, restore test | terminal | 10 min |
| [I9](#i9-disaster-recovery-the-disk-is-gone) | Rebuild everything from git + R2 (when the disk dies) | terminal | ~1 h incl. OS |
| [I10](#i10-day-2) | Deploy, roll back, rotate, upgrade | | |
| [I11](#i11-troubleshooting) | Troubleshooting | | |

Prerequisites: part H done (CI green, `release` can push to GHCR and promote); a domain whose DNS is on Cloudflare (any plan, Free is
enough); a Grafana Cloud account (Free tier). Shell shortcut used below: `K="bin/kubectl --context k3s-home"`.

### I1. Prepare the machine

1. Find your LAN range: `ip -4 route | grep -v default` (e.g. `192.168.31.0/24 dev wlp3s0 …`).
2. Run the script (never-sleep, ufw, port report):

   ```bash
   sudo LAN=192.168.31.0/24 deploy/k3s/host-setup.sh
   ```

   It masks `sleep/suspend/hibernate/hybrid-sleep.target`, sets ufw to *deny incoming / allow outgoing*, allows SSH (22) from the LAN
   only and allows the k3s pod (10.42.0.0/16) and service (10.43.0.0/16) networks, then lists what listens on 80/443/6443/10250.
3. 🖐 GNOME › Settings › Power: *Automatic Suspend* = Off, *Power Button* = Nothing (a stray press would shut the server down).
4. 🖐 BIOS/UEFI: *Restore on AC Power Loss* (or *AC Back*, *Power On After Power Fail*) = **Power On**, so the machine boots by itself
   after a power cut; k3s and every pod start with it.
5. Check:

   ```bash
   systemctl is-enabled sleep.target suspend.target   # masked, masked
   sudo ufw status verbose                            # Status: active, Default: deny (incoming), allow (outgoing)
   ```

   From another machine on the LAN: `nc -vz <this-ip> 6443` must **fail** (ufw), SSH must work. On the router: **no port forwarding**
   to this machine — none is needed.

Port notes: nginx (a system service on this machine) keeps port 80 — k3s will not use host ports at all (I2). The existing
`cloudflared.service` on the host belongs to something else: leave it alone; this project runs its own tunnel inside the cluster.
Docker-published ports (kind's 30080/30085) bypass ufw — harmless at home, but delete the kind cluster when you do not need it.

### I2. k3s

`deploy/k3s/config.yaml` becomes `/etc/rancher/k3s/config.yaml`: ServiceLB **off** (it would bind host ports 80/443 for every
LoadBalancer Service and fight nginx), secrets encrypted at rest, resources reserved for the desktop (`system-reserved` 2 CPU / 6 GiB,
`kube-reserved` 0.5 CPU / 1 GiB, eviction below 1 GiB free), kubeconfig readable by root only.

1. Install, or reconfigure/upgrade the k3s already on the machine (same command, pinned version):

   ```bash
   sudo deploy/k3s/install.sh                     # K3S_VERSION=v1.37.3+k3s1 by default
   ```

   It installs the config, runs the k3s installer **of that tag** (not the moving `get.k3s.io`), waits for the node, and merges a
   kubeconfig with context **`k3s-home`** into your `~/.kube/config` (a backup `config.bak-<date>` is written first; `kind-*`
   contexts stay).
2. Check:

   ```bash
   kubectl config get-contexts                    # k3s-home and kind-ticket-booking
   $K get nodes -o wide                           # Ready, v1.37.3+k3s1
   $K -n kube-system get pods | grep -c svclb     # 0 — ServiceLB is off
   sudo ss -ltnp | grep -E ':(80|443) '           # only nginx on :80, nothing from k3s
   ```

   Always pass `--context` (the Make targets do): kind and k3s are both in your kubeconfig, and a bare `kubectl` uses whichever is
   *current*.
3. Tools: `make k8s-tools` (kubectl 1.36 — talks to both kind 1.35 and k3s 1.37 — helm, **kubeseal**).

### I3. Cloudflare: Tunnel and DNS 🖐

Everything here is in the Cloudflare dashboard (https://dash.cloudflare.com). Names may move between dashboard versions; the search box
at the top finds pages by name.

1. **Tunnel.** *Zero Trust* › *Networks* › *Tunnels* (called *Connectors* in newer dashboards) › **Create a tunnel** › type
   **Cloudflared** › name `ticket-booking` › Save.
2. **Token.** On *Install and run connectors*, choose **Docker**. The command shown ends with `--token eyJ…`: copy **only the token**
   (the `eyJ…` part) into your password manager. Do **not** run the command — the connector runs in the cluster (step I6). Click
   *Next*. (The token is shown again later under the tunnel › *Configure* › *Install connector*.)
3. **Public hostnames** (*Published application routes* in newer dashboards). Add three, all with *Type* **HTTP** and the same
   *URL* `traefik.kube-system.svc.cluster.local:80`:

   | Subdomain | Domain | Service | Path |
   |---|---|---|---|
   | `api` | `<domain>` | HTTP `traefik.kube-system.svc.cluster.local:80` | (empty) |
   | `ws` | `<domain>` | HTTP `traefik.kube-system.svc.cluster.local:80` | (empty) |
   | `argocd` | `<domain>` | HTTP `traefik.kube-system.svc.cluster.local:80` | (empty) |

   Leave *Additional application settings* at their defaults (HTTP Host header = the public hostname, which is what the Ingresses
   match on). TLS ends at Cloudflare; the hop tunnel → Traefik is inside the cluster.
4. Check: *DNS* › *Records* of `<domain>` now has three **CNAME** records `api`, `ws`, `argocd` → `<tunnel-id>.cfargotunnel.com`,
   **Proxied** (orange cloud). They were created by step 3 — if one already existed with that name, delete the old record and add the
   hostname again. The tunnel shows **Inactive/Down** until its pods run (I6).
5. *Network* settings of the zone: **WebSockets** = On (default) — `ws.<domain>` needs it.

### I4. Cloudflare: R2 bucket and token 🖐

1. **Account ID.** *R2 Object Storage* › *Overview*: the right column shows *Account ID* (32 hex characters). The S3 endpoint is
   `https://<account-id>.r2.cloudflarestorage.com`. (R2 must be enabled once on the account: Free tier, 10 GB, a card may be asked.)
2. **Bucket.** **Create bucket** › name `ticket-booking-backups` › location *Automatic* › storage class *Standard* › Create. Leave it
   private (no public access, no custom domain).
3. **Token.** *R2* › *Manage API tokens* (*API* › *Manage API tokens* in newer dashboards) › **Create Account API token** › name
   `ticket-booking-backup` › *Permissions* **Object Read & Write** › *Specify bucket(s)* → **only** `ticket-booking-backups` › TTL
   *Forever* (or a date — then put renewing it in your calendar) › Create.
4. Copy **Access Key ID** and **Secret Access Key** into your password manager now: the secret is shown once. (The *Token value* and
   the endpoints on that page are not needed.)
5. No lifecycle rule: old backups are deleted by the backup tool itself (`retentionPolicy: 14d`, `deploy/k8s/data/prod/backup/backup.yaml`).

### I5. Grafana Cloud 🖐

1. https://grafana.com › *My Account* › your stack › **Details** next to *OpenTelemetry* (or, in the stack's Grafana: *Connections* ›
   *Add new connection* › **OpenTelemetry (OTLP)**).
2. Note the **OTLP endpoint** (`https://otlp-gateway-<region>.grafana.net/otlp`) and the **Instance ID** (a number).
3. **Generate a token** (an access policy token) named `ticket-booking-otel` with scopes `metrics:write`, `traces:write`,
   `logs:write`. Copy it into your password manager.

The collector (`deploy/helm/otel-collector.yaml`) sends traces from the services and the RED metrics it scrapes from them. The
dashboards of part B can be imported into Grafana Cloud (*Dashboards* › *New* › *Import*, `compose/observability/grafana/dashboards/ticket-booking-red.json`;
pick the Grafana Cloud Prometheus/Tempo data sources).

### I6. Argo CD and the secrets

1. **Your domain and account ID into the manifests** — replaces the `example.com` and `R2_ACCOUNT_ID` placeholders (Argo CD's URL
   and Ingress, the API/WebSocket Ingress, the allowed WebSocket origins, the R2 endpoint):

   ```bash
   make prod-config DOMAIN=<domain> R2_ACCOUNT_ID=<account-id>
   git add -A deploy && git commit -m "prod: domain and R2 account" && git push
   ```

   Check: `git grep -n 'example\.com\|R2_ACCOUNT_ID' deploy/argocd deploy/k8s` → nothing. The repository is public, and so is the
   domain and account ID (neither is a secret; the R2 *keys* are, and they are sealed below).
2. **Argo CD** (the only `kubectl apply` you ever run against production):

   ```bash
   make argocd-bootstrap
   ```

   It applies `deploy/argocd/bootstrap` (Argo CD v3.6.4 + its settings + the `argocd.<domain>` Ingress) twice — the first pass creates
   Argo CD's CRDs — then the `root` Application (`deploy/argocd/root.yaml`). From here Argo CD manages everything, **itself included**,
   from git. It syncs in waves, each waiting for the previous one to be healthy:

   | Wave | Application | What |
   |---|---|---|
   | -5 | `argocd` | Argo CD itself (`deploy/argocd/bootstrap`) |
   | -4 | `namespaces` | `infra` with its quota and limits |
   | -3 | `sealed-secrets`, `cert-manager` | Sealed Secrets controller; cert-manager (needed by the backup plugin) |
   | -2 | `cnpg` | CloudNativePG operator |
   | -1 | `barman-cloud` | CloudNativePG backup plugin |
   | 0 | `traefik-config`, `cloudflared`, `otel-collector`, `redpanda`, `workloads` → `data`, `services` | the rest |

   Check after ~3 minutes: `$K -n argocd get applications`. Everything up to wave -1 is *Synced/Healthy*. `cloudflared`,
   `otel-collector`, `data` and `services` stay *Progressing/Degraded*: their Secrets do not exist yet (next steps).
3. **Back up the Sealed Secrets key — now, before sealing anything.** Every SealedSecret in git can be decrypted only with this key;
   if the cluster dies without a copy, every secret has to be recreated (and the database passwords no longer match the backups'
   roles — see I9).

   ```bash
   make sealed-secrets-key-backup      # writes ~/sealed-secrets-key-<date>.yaml (mode 600)
   ```

   Store the file in your password manager (as an attachment) or on an encrypted USB stick, **not** in git or a cloud drive in clear
   text, then `shred -u ~/sealed-secrets-key-<date>.yaml`. The controller adds a new key every 30 days (old ones are kept to
   decrypt old secrets): repeat this backup monthly — it exports all keys.
4. **Seal the secrets** (asks for the values of I3–I5 without echoing them; generates the JWT, service-to-service and database
   passwords itself — they are never printed or written in clear text):

   ```bash
   make seal-secrets
   git status --short deploy            # new */secrets/*.yaml + their kustomization.yaml
   git add deploy && git commit -m "prod: sealed secrets" && git push
   ```

   | Unit | Secret(s) → namespace | Value |
   |---|---|---|
   | `app-secrets` | `booking-secrets`, `payment-secrets` → `ticket-booking` | generated (JWT key, shared internal-auth key) |
   | `booking-db`, `payment-db` | same name → `ticket-booking` **and** `ticket-booking-data` | generated (role password, same in both) |
   | `cloudflared` | `cloudflared` → `infra` | tunnel token (I3) |
   | `r2-backup` | `r2-backup` → `ticket-booking-data` | R2 access key ID + secret (I4) |
   | `grafana-cloud` | `grafana-cloud` → `infra` | OTLP endpoint, instance ID, token (I5) |

   The values can also come from the environment (e.g. `TUNNEL_TOKEN=… make seal-secrets NAMES=cloudflared`). A SealedSecret is bound
   to its name and namespace: renaming or moving it breaks decryption, by design.
5. **Within 2 minutes** Argo CD sees the commit. Check:

   ```bash
   make prod-status                                 # all applications Synced/Healthy except `services` (next step)
   $K -n kube-system get secrets -l sealedsecrets.bitnami.com/sealed-secrets-key   # ≥ 1
   $K -n infra get pods                             # cloudflared ×2 Running, otel-collector Running
   ```

   🖐 Cloudflare › the tunnel is now **Healthy** with 2 connectors (4 connections each).
6. **Images.** Until the first release, the prod overlay points at the tag `unreleased`, which does not exist: `services` shows
   `ImagePullBackOff` — expected. 🖐 GitHub › your profile › *Packages* › each of `ticket-booking/booking`, `…/payment`,
   `…/realtime` › *Package settings* › *Danger zone* › **Change visibility → Public** (the repository is public; a public package
   needs no pull secret in the cluster). Check while logged out: `docker logout ghcr.io; docker pull ghcr.io/<owner>/ticket-booking/booking:<sha>`.
   Then release: 🖐 GitHub › *Actions* › `release` › **Run workflow** (main) → approve `prod`. The promote commit lands on `main`;
   Argo CD rolls it out within ~2–4 minutes.
7. Check end to end:

   ```bash
   make prod-status                                 # every application Synced/Healthy
   curl -s https://api.<domain>/healthz             # ok
   curl -s https://api.<domain>/v1/events | head -c 200
   ```

   WebSocket: `websocat wss://ws.<domain>/v1/events/<id>/seats/live -H 'Origin: https://<domain>'` streams seat changes (an `Origin`
   not in `WS_ALLOWED_ORIGINS` is refused: `deploy/k8s/overlays/prod/patches/realtime-origins.yaml`).

### I7. Cloudflare: Access, WAF, rate limit, TLS 🖐

Do **Access first**: until then `argocd.<domain>` is protected only by Argo CD's password.

1. **Access for `argocd.<domain>`.** *Zero Trust* › *Settings* › *Authentication*: make sure **One-time PIN** is enabled (default).
   *Zero Trust* › *Access* › *Applications* › **Add an application** › **Self-hosted** › name `argocd` › *Session duration* 24h ›
   *Public hostname*: subdomain `argocd`, domain `<domain>` › add a **policy**: name `owner`, *Action* **Allow**, *Include* →
   *Emails* → your e-mail address › Save.
   Check (private window): `https://argocd.<domain>` shows the Cloudflare Access login, a PIN arrives by e-mail, then Argo CD's login.
   `curl -sI https://argocd.<domain>` → `302` to `<team>.cloudflareaccess.com` (never Argo CD's page).
2. **Argo CD admin password.** `make argocd-password` prints the initial one (user `admin`). Log in, *User Info* › **Update
   password**, then `$K -n argocd delete secret argocd-initial-admin-secret`. Without Cloudflare: `make argocd-ui` → http://localhost:8080.
3. **WAF custom rule** — only the API's paths reach the cluster. Zone `<domain>` › *Security* › *WAF* › *Custom rules* › **Create
   rule** › name `only-api-paths` › *Edit expression*:

   ```
   (http.host in {"api.<domain>" "ws.<domain>"} and not starts_with(http.request.uri.path, "/v1/")
    and not http.request.uri.path in {"/healthz" "/docs" "/openapi.yaml"})
   ```

   *Action* **Block** › Deploy. Check: `curl -s -o /dev/null -w '%{http_code}\n' https://api.<domain>/readyz` → `403`;
   `…/healthz` → `200`.
4. **Rate limit** (Free plan: one rule, 10-second window) — slows password guessing on login/registration; the per-user limit and the
   waiting room in the service handle the rest. *Security* › *WAF* › *Rate limiting rules* › **Create rule** › name `auth` ›
   expression `(http.host eq "api.<domain>" and starts_with(http.request.uri.path, "/v1/auth/"))` › *Characteristics* IP › **20
   requests per 10 seconds** › *Action* **Block** for 10 seconds › Deploy.
   Check: `for i in $(seq 30); do curl -s -o /dev/null -w '%{http_code} ' -X POST https://api.<domain>/v1/auth/login -d '{}'; done`
   → `400`s, then `429`s.
5. **TLS.** *SSL/TLS* › *Overview*: mode **Full** (the tunnel is encrypted anyway; Full avoids surprises if you ever add a normal
   origin). *SSL/TLS* › *Edge Certificates*: **Always Use HTTPS** On, **Minimum TLS Version** 1.2, **HSTS** only once you are sure
   every subdomain is HTTPS (it is hard to undo).
6. Optional: *Security* › *Bots* › **Bot Fight Mode** On. Optional and not needed now: **Cloudflare Pages** for a future front-end
   (*Workers & Pages* › *Create* › *Pages* › connect the repository), on `<domain>` / `app.<domain>` — already in
   `WS_ALLOWED_ORIGINS`.

### I8. Backups and the restore test

`pg` archives each WAL segment to `s3://ticket-booking-backups/pg/pg/wals` when it is full or after 5 minutes, and takes a base
backup every day at 03:00 (and once at creation). A restore = latest base backup + every archived WAL after it, so at most ~5 minutes
of writes can be lost.

```bash
$K -n ticket-booking-data get cluster pg -o jsonpath='{range .status.conditions[*]}{.type}={.status}{"\n"}{end}'
#   ContinuousArchiving=True, LastBackupSucceeded=True
make pg-backup-now                         # a base backup right now (then: $K -n ticket-booking-data get backups -w → completed)
make pg-restore-test                       # restore into a throw-away cluster, compare every table, delete it
```

`pg-restore-test` creates `pg-restore` from the backups (`deploy/k8s/data/prod/restore-test/cluster.yaml`), waits until it is
ready, prints the time it took and the row count of every table of `booking` and `payment` in both clusters, and deletes it
(`KEEP=1` to keep it). Expected (rehearsal): `restored in 54s … PASS: every table restored`. Counts may differ on tables written in the
last minutes (not archived yet). Run it **once a month** and after every change to the backup setup: a backup that was never restored is a
hope, not a backup. 🖐 Cloudflare › R2 › `ticket-booking-backups` shows `pg/pg/base/…` and `pg/pg/wals/…`.

### I9. Disaster recovery: the disk is gone

Everything comes back from three places: **git** (all manifests and SealedSecrets), **R2** (the database), your **password manager**
(the Sealed Secrets key backup). Rehearsed on kind (2026-12-03, images already local): from an empty cluster to every application
*Synced/Healthy* with the database restored — including a row written *after* the last base backup — **7 min 51 s**. Add the OS
install (~30 min), I1–I2 (~10 min) and image pulls: about **1 hour**, most of it the OS.

1. Install the OS, `git clone` the repository, do **I1** and **I2**.
2. **Restore the Sealed Secrets key before anything else** (otherwise the controller generates a new key and the SealedSecrets in git
   cannot be decrypted):

   ```bash
   $K apply -f sealed-secrets-key-<date>.yaml        # from the password manager; then shred -u it
   ```

3. **Restore the database instead of creating an empty one.** In `deploy/k8s/data/prod/kustomization.yaml` uncomment
   `- disaster-recovery` under `components:`. In `deploy/k8s/data/prod/disaster-recovery/kustomization.yaml` set:
   - *RESTORE FROM* (`externalClusters` › `serverName`) = the folder the lost cluster archived into: `pg` the first time (check in
     🖐 R2 › `ticket-booking-backups/pg/`);
   - *ARCHIVE AS* (`/spec/plugins/0/parameters/serverName`) = a **new** folder, `pg-r1` (next time: from `pg-r1`, as `pg-r2`).
     CloudNativePG refuses to archive into a folder holding another cluster's history — and that history is what you restore from.

   Optional: `recoveryTarget: {targetTime: "…"}` to stop before a bad moment (e.g. a destructive migration).

   ```bash
   git commit -am "dr: restore pg from R2" && git push
   ```

4. `make argocd-bootstrap`. Argo CD rebuilds everything in waves; `pg` is created from R2 (the `data` application stays
   *Progressing* while it restores), the services start once it is ready.
5. Check: `make prod-status`; `make pg-restore-test` (it restores from the *current* folder, `pg-r1`); 🖐 Cloudflare › the tunnel is
   *Healthy* again (same token, nothing to change there); `curl https://api.<domain>/healthz`.
6. Leave the component enabled — `bootstrap` is read only when `pg` is created.

**Lost the Sealed Secrets key too?** Git's SealedSecrets are then useless: delete the `*/secrets/*.yaml` files (keep the
`kustomization.yaml`, with `resources: []`), run `make seal-secrets` against the new controller and commit. The tunnel token, R2
keys and Grafana token are the same values (or create new ones in the dashboards). The database role passwords become new random values:
CloudNativePG sets them on the restored roles (they are *managed roles*), so the services can log in again.

### I10. Day-2

| Task | How |
|---|---|
| Deploy | Part H: push/merge to `main` → green CI → `release` → approve `prod` → promote commit → Argo CD syncs (≤ 2 min poll + rollout; rehearsal: 3.5 min from the commit to the new pods). No `kubectl` |
| Roll back | `git revert` the promote commit (part H3). Argo CD's *History and rollback* also works, but auto-sync puts git's version back within 2 minutes — git is the truth |
| See what Argo CD would change | Argo CD UI › application › *App diff*, or `$K -n argocd get application <app> -o jsonpath='{.status.sync.status}'` |
| Force a sync now | UI › *Refresh* (hard) / *Sync*, or `$K -n argocd annotate application <app> argocd.argoproj.io/refresh=hard --overwrite` |
| Pause automation (e.g. during an incident) | UI › application › *Details* › disable *Auto-sync* (also on `root`, or it is switched back on) — re-enable after |
| Rotate the JWT/internal keys | `make seal-secrets NAMES=app-secrets`, commit (everyone is logged out); then `$K -n ticket-booking rollout restart deploy` |
| Rotate the tunnel token | 🖐 tunnel › *Configure* › *Refresh token*; `make seal-secrets NAMES=cloudflared`, commit |
| Rotate R2 / Grafana tokens | 🖐 create the new token; `make seal-secrets NAMES=r2-backup` (or `grafana-cloud`), commit; 🖐 delete the old token |
| Rotate a database password | Do **not** reseal `booking-db`/`payment-db` blindly: the app and the role must change together. Seal the new value for both namespaces in one commit (`NAMES=booking-db`); CloudNativePG updates the role, the pods pick it up on restart (`rollout restart`) |
| Upgrade Argo CD / cert-manager / CNPG / … | Bump the version in `deploy/argocd/bootstrap/kustomization.yaml` / `deploy/argocd/apps/*.yaml` / `deploy/platform/*`, read the upstream upgrade notes, commit |
| Upgrade k3s | `sudo K3S_VERSION=v1.37.x+k3s1 deploy/k3s/install.sh` (one minor version at a time), then bump the default in the script |
| Back up the Sealed Secrets key | Monthly: `make sealed-secrets-key-backup` (step I6.3) |
| Restore test | Monthly: `make pg-restore-test` (I8) |

### I11. Troubleshooting

| Symptom | Cause / fix |
|---|---|
| `make argocd-bootstrap`: `no matches for kind "Application"` | Older checkout: the target applies twice and waits for the CRDs — update the Makefile |
| Application `root` *Progressing* forever, others never appear | `root` must not be inside `deploy/argocd/bootstrap` (deadlock: root waits for `argocd`, which waits for root) — it is in `deploy/argocd/root.yaml` |
| An application with an Ingress stuck *Progressing* | No load balancer by design; Argo CD needs the Ingress health override in `argocd-cm` (`deploy/argocd/bootstrap/kustomization.yaml`) |
| `services` *Degraded* by `HorizontalPodAutoscaler` | Deployments missing (they are wave 2, HPAs wave 3 — check `patches/argocd-*.yaml`), or metrics-server not running: `$K -n kube-system get deploy metrics-server` (k3s ships it) |
| Pods *CreateContainerConfigError* `secret "…" not found` | SealedSecret missing or not decrypted: `$K -n <ns> get sealedsecrets`, `$K -n kube-system logs deploy/sealed-secrets-controller` (`no key could decrypt secret` = sealed for another cluster's key → reseal, or restore the key) |
| `ImagePullBackOff` `ghcr.io/…:unreleased` | No release yet (I6.6). With a real tag: the package is private — make it public |
| Tunnel *Down* in Cloudflare | `$K -n infra logs deploy/cloudflared` — `Unauthorized`: wrong token (reseal); `dial tcp … i/o timeout`: outbound blocked (ufw outgoing must be allowed, UDP 7844 / TCP 7844 to Cloudflare) |
| `https://api.<domain>` → Cloudflare error 1033 | Tunnel not connected (above). 502: tunnel up but Traefik unreachable — `$K -n kube-system get svc traefik` (ClusterIP, port 80), `$K -n infra logs deploy/cloudflared` |
| `404 page not found` (plain text) | Traefik got the request but no Ingress matches the Host: the `example.com` placeholder still there (`make prod-config`), or the public hostname's *HTTP Host header* was overridden |
| WebSocket closes immediately | `Origin` not allowed (`patches/realtime-origins.yaml`), or WebSockets off in the zone's *Network* settings |
| `pg` `ContinuousArchiving=False` | `$K -n ticket-booking-data logs pg-1 -c plugin-barman-cloud`: `AccessDenied` = token or bucket name; `Expected empty archive` = another cluster already archived into this `serverName` (I9.3) |
| `pg-restore` never ready | `$K -n ticket-booking-data logs -l cnpg.io/cluster=pg-restore --all-containers`; wrong `serverName`, or no base backup yet (`make pg-backup-now`) |
| Node *NotReady* / pods evicted | Memory pressure on the desktop: `$K describe node home` › *Conditions*; reduce workloads or raise `system-reserved` |
| Machine was off | It boots on power (BIOS, I1.4); k3s starts with it and Argo CD resyncs; check `make prod-status` |

---

## J. Everything in containers, demo, chaos and load tests

Phase 10. Why and what was found: [docker.md › Profile app](docker.md#profile-app-the-whole-system-in-one-command),
[kubernetes.md › Chaos and load](kubernetes.md#chaos-and-load-in-the-cluster), [runbooks.md](runbooks.md).

**J1. The whole system in containers** (instead of part A's six terminals; not both at once: same ports)

```bash
make up                         # infrastructure, as A2
make app-up                     # = docker compose --profile app up -d --build, then waits for /readyz
make demo                       # scripted purchase through the API
```

Behind the targets:
- `make app-up` builds `ticket-booking/<svc>:compose` from the working tree and runs `booking-migrate` and `payment-migrate`
  (one-shot). Then it starts both APIs and workers, the mock bank and realtime.
- `make demo` runs `scripts/demo.sh`, which needs only `curl`. It makes a user admin with `docker compose exec postgres psql`.

✔ `make app-up` ends with `ready: http://localhost:8000/docs`.
✔ `docker compose --profile app ps -a`: both `*-migrate` *Exited (0)*, the rest *Up*.
✔ `make demo`: one buyer `201`, the other `409`, the order `confirmed` within seconds, one seat `■ sold`.

Re-record the README's GIF after a visible change: `make demo-gif` (VHS in Docker, writes `docs/assets/demo.gif`).
Stop: `make app-down` (F10).

**J2. Chaos on the local cluster** (part D running)

```bash
make k8s-chaos SCENARIO=payment     # payment pods deleted mid-checkout
make k8s-chaos SCENARIO=postgres    # PostgreSQL primary deleted under writes
```

✔ Each ends with `PASS`. For `postgres`, also read the error window and the per-second line: production shape gives about 11 s until
`pg` is Ready, a few seconds of errors, and `0 missing`.
Plain command: `cd loadtest/k8schaos && go run . -kubectl ../../bin/kubectl -context kind-ticket-booking -api http://localhost:30080 -scenario postgres`.

To try a failover with a standby instead (local only):
1. `$K -n ticket-booking-data patch cluster pg --type merge -p '{"spec":{"instances":2}}'`.
2. Run the test.
3. Set the instances back to `1`.

**J3. Load and chaos against production** (after I8; you run these)

1. **Admin for the test event.**
   - Register on `https://api.<domain>/docs` (or with curl).
   - Then: `bin/kubectl --context k3s-home -n ticket-booking-data exec -i pg-1 -c postgres -- psql -d booking -c "UPDATE users SET role='admin' WHERE email='<you>'"`.
2. **Load:**
   `ADMIN_PASSWORD='…' make loadtest-prod BASE_URL=https://api.<domain> ADMIN_EMAIL=<you>` (3 min, 20 reads/s + 2 orders/s).
   - ✔ k6 ends with every threshold `✓`. The summary is in `loadtest/results/prod-summary.json`.
   - Many `403`: Cloudflare *Bot Fight Mode* challenges k6. 🖐 *Security* › *Bots* › off for the test, on again afterwards.
   - `429` during setup: the `auth` rate limit (I7). The script waits 1.1 s between auth calls, so another client must be logging in
     from your IP at the same time.
3. **Chaos** (outside busy hours; users see a few seconds of errors):
   `make k8s-chaos SCENARIO=postgres CONTEXT=k3s-home API=https://api.<domain>`, then `SCENARIO=payment`.
   - ✔ `PASS`.
   - Argo CD does not interfere: deleting pods changes nothing in git, and the controllers recreate them.
4. 🖐 Take the test events off sale afterwards (F10).

**J4. Alerts in Grafana Cloud** 🖐 (not rehearsed)

The alert rules are `compose/observability/prometheus/rules/slo.yml` and `ops.yml`. Either:

- **With `mimirtool`**, the stack's Prometheus details from *My Account* › stack › *Prometheus* › *Details*:
  `mimirtool rules load --address=<Prometheus URL without /api/prom> --id=<instance ID> --key=<token with rules:write> compose/observability/prometheus/rules/*.yml`.
- **By hand:** *Alerts & IRM* › *Alert rules* › *New alert rule*, one per alert, with the same expressions.

Then add a contact point (e-mail) and route `severity=page` to it.
✔ *Alert rules* lists `OutboxStuck`, `KafkaDeadLetters`, `KafkaConsumerRetrying`, `SLOBurnRateHigh`.
