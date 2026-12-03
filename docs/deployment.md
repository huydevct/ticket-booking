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
| [H](#h-cicd-github-actions) | CI/CD on GitHub Actions: one-time setup, daily flow, release, rollback, troubleshooting | 8 |

Phase 9 adds the production cluster here.

## Prerequisites

| | Version | Check |
|---|---|---|
| Linux (or WSL2), x86_64 | — | `uname -m` → `x86_64` |
| Docker Engine + Compose v2 + buildx | Docker 24+ | `docker compose version`, `docker buildx version` |
| Go | 1.27.4 (`go.work`) | `go version` |
| make, git, curl, python3 | — | |
| Free RAM | ~4 GB for part A+B, ~8 GB for part D | `free -g` |
| GitHub CLI (part H only) | 2.x | `gh --version`; install: https://cli.github.com, then `gh auth login` |

Everything else (linters, goose, kind, kubectl, tilt, helm, CI scanners) is installed **into `./bin`** at pinned versions by `make tools` /
`make k8s-tools` / `make ci-tools`; the Makefile puts `./bin` first on `PATH`. Run Make targets from the repository root.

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

