# CI/CD

What runs on GitHub, why, and how the pieces fit. One-time setup, the release procedure, rollback and troubleshooting, step by
step: [deployment.md › H](deployment.md#h-cicd-github-actions). Decisions: [ADR-0018](adr/0018-ci-cd-supply-chain.md).

```
 pull request  ──▶ ci.yml ────────────────────────────────────────────────────────────▶ ci-ok ✔/✘ (required to merge in MODE=pr)
 push to main  ──▶ (same; diff since the last green commit on main)
                   changes ─▶ go (per changed module): golangci-lint · go.mod tidy · go test -race -cover · govulncheck
                           ─▶ proto (if .proto changed): buf lint · generated code up to date · buf breaking vs main
                           ─▶ image (per changed service): docker build (no push) · Trivy
                   static: hadolint · kubeconform (every kustomization) · actionlint (+ shellcheck)

 ci ✔ on main ──▶ release.yml (workflow_run: only for a push to main whose CI passed — a red commit is never built)
                   changes (since what production runs) ─▶ image (per service): build ─▶ push ghcr.io/…/<svc>:<git sha>
                                                                                  ─▶ SBOM (syft) ─▶ cosign sign + attest (keyless)
                   ─▶ promote [environment prod: waits for your approval]
                         cosign verify ─▶ kustomize edit set image (tag + digest) in deploy/k8s/overlays/prod ─▶ commit to main
                                                                                         │
 Phase 9: Argo CD in the cluster watches deploy/k8s/overlays/prod ◀────────────────────────┘ (pull; CI never holds cluster credentials)
```

## Principles

- **The workflow is a thin wrapper around `make`.** Every check is a Make target with pinned tool versions in `./bin`; `make ci` runs
  what a pull request runs. A red CI is reproducible locally, and switching CI vendors means rewriting YAML, not checks.
- **Only what changed is checked** — but everything that depends on it too (see [Change detection](#change-detection)).
- **Least privilege.** `permissions: {}` at the top of each workflow; every job asks for what it needs (`contents: read`; only the
  release image job gets `packages: write` and `id-token: write`). `persist-credentials: false` on checkout where nothing is pushed.
- **Every third-party action is pinned to a commit SHA** (`uses: actions/checkout@3d3c42e… # v7.0.1`). A tag can be moved to malicious
  code (it happened to `tj-actions/changed-files` in 2025); a SHA cannot. Dependabot proposes updates (SHA and comment together).
  No action from outside GitHub/Docker/Sigstore/Anchore is used: change detection is a shell script in the repository.
- **Immutable artifacts.** Images are tagged with the full git SHA and deployed **by digest**; the tag says which commit, the digest
  guarantees which bytes. `latest` is never used.
- **Push vs pull.** CI writes the desired state to git; the cluster pulls it (Phase 9). CI has no kubeconfig.

## ci.yml — pull requests (and pushes to main)

| Job | Runs when | Steps (Make target) | Fails on |
|---|---|---|---|
| `changes` | always | `.github/scripts/changes.sh origin/main` | — |
| `static` | always (seconds) | `lint-docker` (hadolint), `lint-k8s` (kustomize + kubeconform), `lint-actions` (actionlint + shellcheck) | Dockerfile smells, invalid manifests, workflow/script errors |
| `go (<module>)` | per changed module | `lint`, `mod-check` (`GOWORK=off go mod tidy -diff`), `cover` (`go test -race -covermode=atomic`, testcontainers), `vuln` (govulncheck, `GOWORK=off`) | lint finding, untidy `go.mod`, failing/racy test, **reachable** known vulnerability |
| `proto` | `.proto`/buf config changed | `proto-check` (buf lint + `buf generate` + `git diff --exit-code gen/go`), `proto-breaking against=origin/main` | style, stale generated code, wire/API-breaking change |
| `image (<svc>)` | per changed service | `docker build` (not pushed, gha layer cache), `scan` (Trivy) | build error, HIGH/CRITICAL vulnerability **with a fix available** |
| `ci-ok` | always, after all | checks every job is `success` or `skipped` | anything else |

`ci-ok` is the only required status check (in `MODE=pr`). Requiring the matrix jobs directly does not work: their names depend on the matrix, and a
skipped job never reports, so a PR that touches only docs would wait forever.

Coverage profiles are uploaded as artifacts (`coverage-<module>`, 14 days). Integration and e2e tests start PostgreSQL, Valkey and
Redpanda through testcontainers — the runner has Docker, nothing is mocked.

### Change detection

`.github/scripts/changes.sh <base>` lists the files changed since the merge base and outputs:

| Changed | Selected |
|---|---|
| a file in a module (`services/realtime/…`) | that module (+ its image if it is a service) |
| `pkg/…`, `gen/go/…` | that module **and every module that depends on it**, transitively (from the `go.mod` files) |
| `proto/…`, `buf.yaml` | `proto` checks + `gen/go` + its dependents |
| `Dockerfile`, `.dockerignore` | every service image |
| `go.work`, `Makefile`, `.golangci.yml`, `.github/…` | everything (a change to the build itself must prove it still builds everything) |
| `docs/…`, `deploy/…` only | no Go job, no image (the static job still validates the manifests) |

Run it locally: `.github/scripts/changes.sh main`.

### Scanner policies

- **govulncheck** reports a vulnerability only if the vulnerable *function* is reachable from our code — almost no false positives, so
  any finding fails the build. Fix: upgrade the module (`go get <module>@<fixed>` in every affected module, `make tidy`).
  It runs with **`GOWORK=off`**, i.e. on the versions each module's own `go.mod` pins — what the Dockerfile ships. In workspace mode Go
  selects the highest version any module requires, which hid a vulnerable `golang.org/x/text` pinned by one module behind a newer one
  required by another (found by the gate test below). Same reason for `mod-check`: the workspace hides an untidy `go.mod` that breaks
  the Docker build (it happened in Phase 7).
- **Trivy** (`TRIVY_SEVERITY=HIGH,CRITICAL`, `--ignore-unfixed`): scans the distroless base (Debian packages) and the Go binaries.
  Unfixed CVEs are ignored because nothing can be done about them yet; they show up as soon as a fix exists. To accept a specific
  finding, add its ID to a `.trivyignore` file with a comment saying why and until when.
- **hadolint**: Dockerfile best practices (e.g. `WORKDIR` instead of `cd` — it flagged two, fixed with `go -C <dir>`).
- **kubeconform** `-strict`: unknown fields are errors (a typo like `readinesProbe` is otherwise silently ignored by the API server
  for some clients), schemas for Kubernetes 1.35 and for the CloudNativePG CRDs (community catalog, pinned commit).

## Two ways to protect main

`.github/setup/github-setup.sh` applies one of two rulesets (`MODE=direct` is the default; re-run with the other mode to switch):

| | `MODE=direct` (`ruleset-main-direct.json`) | `MODE=pr` (`ruleset-main.json`) |
|---|---|---|
| Push straight to `main` | ✅ | ❌ — admins included; only the deploy key (promote) |
| Force-push / delete `main` | ❌ | ❌ |
| CI | runs after each push; red is visible on the commit but **does not block the push** | runs on the PR; red **blocks the merge** (`ci-ok` required, branch up to date) |
| A red commit on main | can exist; never released; fix forward with another push | cannot exist (except through the deploy key) |
| Release | after green CI on the pushed commit | after green CI on the merge commit |

What makes `direct` safe enough for a solo project:

- **Release is gated on CI, not on push.** `release.yml` is triggered by `workflow_run` when `ci` completes on a push to main and
  only continues if it succeeded, building the commit CI checked (`workflow_run.head_sha` — not `github.sha`, which is whatever main
  points to now).
- **CI on main diffs against the last green commit**, found through the Actions API, not against the previous push. After a red push
  to `booking`, a later push touching only `realtime` still re-tests `booking`; otherwise that push would pass and release the broken
  `booking` image.
- Two quick pushes: CI of the first is cancelled (`concurrency`), so it is not green; the second's CI covers both.

## release.yml — after green CI on main

1. **changes** — `.github/scripts/release-services.sh`: for each service, compare HEAD with the commit production currently runs
   (`newTag` in `overlays/prod`, read by `prod-tag.sh`). A release that was cancelled or never approved is included in the next one
   instead of being lost. `workflow_dispatch` (Actions › release › Run workflow) rebuilds everything.
2. **image (per service)** — build and push `ghcr.io/<owner>/<repo>/<service>:<git sha>` (linux/amd64), then:
   - **SBOM** with syft (SPDX JSON): every package and Go module in the image, so "are we affected by CVE-X?" is a query, not a rebuild;
   - **cosign keyless**: the job's GitHub OIDC token proves "workflow `release.yml` on `refs/heads/main` of this repository"; Sigstore's
     Fulcio issues a 10-minute certificate for that identity, cosign signs the **digest**, and the signature is recorded in the public
     Rekor transparency log. No private key exists to leak or rotate. The SBOM is attached as a signed attestation the same way.
3. **promote** — `environment: prod` makes the job wait for a required reviewer. Then:
   - `cosign verify` + `cosign verify-attestation` against the exact identity of this workflow on main — an image pushed by anything
     else (a leaked token, another workflow) is refused;
   - `kustomize edit set image ticket-booking/<svc>=ghcr.io/…:<sha>@sha256:…` for each built service — skipped for a service whose
     production commit already includes this one (an older release approved after a newer one never rolls back);
   - commit `deploy(prod): booking,payment → <sha12> [skip ci]` and push to main with the **deploy key** (rebasing if main moved
     while waiting for approval). `[skip ci]` keeps it from starting CI — and so from triggering another release.

Why a deploy key: in `MODE=pr`, `GITHUB_TOKEN` cannot bypass the ruleset that requires pull requests on main, and a PR opened by
`GITHUB_TOKEN` does not trigger workflows (so its required check would never run). The ruleset lets exactly that key push; its private
half is a secret of the `prod` environment, readable only by an approved job. In `MODE=direct` the key is not strictly needed, but
keeping it means switching modes changes only the ruleset — and pushing still requires an approved job.

### What gets verified downstream (Phase 9)

```bash
cosign verify ghcr.io/huydevct/ticket-booking/booking@sha256:… \
  --certificate-identity https://github.com/huydevct/ticket-booking/.github/workflows/release.yml@refs/heads/main \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com
cosign download attestation ghcr.io/huydevct/ticket-booking/booking@sha256:… | jq -r .payload | base64 -d | jq .predicate   # SBOM
```

The cluster can enforce the same check on every pod (Kyverno / Sigstore policy-controller) — Phase 9.

## Gate tests

Each gate was made to fail on purpose (in a throw-away worktree) to prove the PR would turn red:

| Gate | Injected | Result |
|---|---|---|
| golangci-lint | `x := 1` never used | `declared and not used: x` |
| go test | `t.Fatal("boom")` | `--- FAIL: TestBroken` |
| govulncheck | `golang.org/x/text v0.3.5` + a call to `language.Parse` | `GO-2021-0113` — **only after switching to `GOWORK=off`**; in workspace mode it passed |
| mod-check | `go get` of an older `x/text` without tidying | non-zero exit with the diff |
| buf breaking | a field renamed in `payment/v1/messages.proto` | `Field "1" … changed name` |
| Trivy | `alpine:3.10` scanned with the same policy | `CRITICAL: 1` |
| kubeconform | `readinesProbe` typo; `instances: "one"` in the CNPG `Cluster` | `additional properties 'readinesProbe' not allowed`; `got string, want integer` |

## Caching

| What | How | Key |
|---|---|---|
| Go modules + build cache | `actions/setup-go` | hash of every `go.sum`; saved by runs on main, restored by PRs |
| Tools in `./bin` (+ golangci-lint cache) | `actions/cache` | hash of the `Makefile` (versions live there) |
| Docker layers | BuildKit `type=gha`, one scope per service, `mode=max` | content-addressed |
| Trivy vulnerability DB | `actions/cache` | one entry per day (the DB is updated several times a day) |

Caches written by a PR branch are visible only to that branch; caches from `main` are visible to every PR — another reason `ci.yml` also
runs on pushes to main.

## Repository settings (not in git)

Applied once by `.github/setup/github-setup.sh` (see [deployment.md › H1](deployment.md#h1-one-time-setup)):

| Setting | Value | Why |
|---|---|---|
| Actions › Workflow permissions | read-only `GITHUB_TOKEN`, cannot approve PRs | workflows must ask for more per job |
| Environment `prod` | required reviewer: you; deployment branches: `main` | human gate before production changes |
| Environment secret `DEPLOY_KEY` | private half of a write deploy key | only the approved promote job can push to main |
| Ruleset `main` — `MODE=direct` (default, `ruleset-main-direct.json`) | no force-push, no deletion | push directly; CI gates the *release*, not the push |
| Ruleset `main` — `MODE=pr` (`ruleset-main.json`) | PR required (0 approvals — solo project), `ci-ok` must pass on an up-to-date branch, no force-push, no deletion; bypass: deploy keys | "red CI cannot be merged" — for admins too |
| Optional: require SHA-pinned actions | `SHA_PINNING=true` | GitHub then rejects any unpinned action |

## Local equivalents

| CI | Local |
|---|---|
| whole PR pipeline | `make ci` (needs Docker; ~10 min, mostly tests) |
| one module, as CI | `make lint mod-check cover vuln MODULES=services/booking` |
| what would run for my branch | `.github/scripts/changes.sh main` |
| a workflow edit | `make lint-actions` (install shellcheck to also check `run:` scripts) |
| release build of a service | `make images IMAGES=booking && make scan IMAGES=booking` |
