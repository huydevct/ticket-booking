# Ticket Booking (Go) — Roadmap

> Pet project rèn kỹ năng Go tầm **middle → senior**: xử lý tranh chấp ghế, payment/ledger, saga/outbox, realtime, observability, Docker/K8s, CI/CD GitOps, deploy **$0** sau domain Cloudflare.
>
> Documentation chia theo **chủ đề** (`README.md`, `docs/*.md`), không theo phase — mỗi phase cập nhật vào file chủ đề tương ứng (xem [development.md](development.md#documentation)).
>
> Cách dùng: tick `[x]` khi xong. Mỗi phase chỉ coi là xong khi đạt **"Xong khi"** và tự trả lời được **"Tự hỏi"**. Mỗi quyết định kiến trúc quan trọng ghi 1 ADR trong `docs/adr/`.

**Tiến độ:** Phase 0 ☐ · 1 ☐ · 2 ☐ · 3 ☐ · 4 ☐ · 5 ☐ · 6 ☐ · 7 ☐ · 8 ☐ · 9 ☐ · 10 ☐

---

## Kiến trúc mục tiêu

```
 User
  │
  ▼
 Cloudflare (DNS · TLS · WAF · DDoS) ─── Cloudflare Pages (frontend, tuỳ chọn)
  │  Cloudflare Tunnel (không mở port inbound)
  ▼
 ┌──────────── k3s cluster (single node, máy nhà Ubuntu amd64) ────────┐
 │ cloudflared → Traefik (Gateway API)                                  │
 │   ├── booking-svc   REST public + gRPC   (event, seat, hold, order)  │
 │   ├── payment-svc   gRPC                 (wallet, ledger, mock bank) │
 │   └── realtime-svc  WebSocket/SSE        (seat map realtime)         │
 │ workers: outbox relay · hold expiry · reconciliation                 │
 │ PostgreSQL (CloudNativePG) · Valkey · Redpanda (Kafka API)           │
 │ Argo CD · Sealed Secrets · OTel Collector                            │
 └──────────────────────────────────────────────────────────────────────┘
     │ DB backup → Cloudflare R2        │ telemetry → Grafana Cloud
```

Bắt đầu bằng **modular monolith**, chỉ tách `payment` thành service riêng ở Phase 3.

## Tech stack

| Mảng | Lựa chọn |
|---|---|
| HTTP | `net/http` (routing Go 1.22+) |
| DB | PostgreSQL · `pgx` · `sqlc` · `goose` |
| Cache / lock / queue | Valkey · `go-redis` |
| Messaging | Redpanda (Kafka API) · `franz-go` |
| RPC | gRPC (`grpc-go` hoặc `connect-go`) · `buf` |
| Config / log | env vars · `log/slog` |
| Test | `testing` · `testcontainers-go` · `goleak` · `k6` |
| Chất lượng / bảo mật | `golangci-lint` · `govulncheck` · Trivy · hadolint · kubeconform |
| Observability | OpenTelemetry → Grafana Cloud |
| Container / K8s | Docker buildx (multi-arch) · kind + Tilt · k3s · Kustomize/Helm |
| GitOps / IaC | Argo CD · Sealed Secrets · OpenTofu |

## Hạ tầng $0

| Thành phần | Dịch vụ free |
|---|---|
| Compute | **Máy nhà** — Ubuntu 22.04, amd64, 12 core / 31GB RAM, k3s single node |
| Public ingress | Cloudflare Tunnel (outbound-only, không cần IP tĩnh, không mở port router) |
| DNS / TLS / WAF | Cloudflare Free |
| Bảo vệ admin UI | Cloudflare Zero Trust Access |
| Container registry | GHCR |
| CI | GitHub Actions (repo public) |
| Backup / IaC state | Cloudflare R2 |
| Monitoring | Grafana Cloud Free |

> ⚠️ Chạy trên máy nhà — cần lưu ý:
> - Máy tắt/sleep = prod down → tắt suspend, đặt BIOS "power on after power loss", k3s + cloudflared tự khởi động theo systemd.
> - Máy vừa dev vừa chạy prod → giới hạn tài nguyên bằng ResourceQuota/LimitRange cho namespace prod và `--kube-reserved`/`--system-reserved` cho k3s.
> - Disk đã dùng ~70% → đặt size PVC rõ ràng, bật image GC, theo dõi disk bằng alert.
> - Single node = không có HA thật → **backup ra R2 là bắt buộc**, và phải tập restore.
> - Không mở port nào trên router/firewall (`ufw default deny incoming`); mọi traffic public đi qua Tunnel.
> - Hạn mức free của Cloudflare/Grafana Cloud có thể thay đổi — kiểm tra trang pricing.

## Cấu trúc repo

```
ticket-booking/
├── go.work
├── services/{booking,payment,realtime}/
│   ├── cmd/{api,worker}/
│   ├── internal/{domain,app,adapter/{http,postgres,redis,kafka,grpc}}/
│   └── migrations/
├── pkg/            # chỉ code dùng chung thật sự
├── proto/
├── deploy/{k8s/{base,overlays/{local,prod}},argocd}/
├── infra/tofu/     # Cloudflare: Tunnel, DNS, Access, R2 bucket
├── loadtest/
├── docs/{adr,runbooks}/
├── compose.yaml
└── Makefile
```

---

## Phase 0 — Nền móng (~1 tuần)

- [x] Cài Go (1.27.4)
- [ ] VS Code: cài extension Go, chạy `Go: Install/Update Tools`
- [x] Tạo repo GitHub (public)
- [ ] Bật **secret scanning + push protection** (Settings → Code security)
- [x] `go.work` + module `services/booking` (`github.com/huydevct/ticket-booking/services/booking`)
- [x] `Makefile`: `help`, `tools`, `up`, `down`, `nuke`, `lint`, `fmt`, `test`, `cover`, `build`, `run`, `migrate-*`
- [x] Tool pin version, cài vào `./bin` (golangci-lint v2.15.0, goose v3.30.2, sqlc v1.31.1)
- [x] `compose.yaml`: Postgres 18, Valkey 9.2, Redpanda 26.3 + Redpanda Console (có healthcheck)
- [x] `.env.example`, `.golangci.yml`, `.editorconfig`, `.gitignore`
- [x] Template ADR `docs/adr/0000-template.md`, ADR-0001 "Modular monolith trước"
- [x] Cập nhật documentation (`README.md`, `docs/`) theo thay đổi của phase

**Xong khi:** clone về máy sạch, `make up && make test` chạy được. ✅ (đã kiểm tra: 4 container healthy, `make lint` 0 issues, `make test` pass)

**Lệnh thường dùng:**

```bash
make            # xem tất cả lệnh
make tools      # cài tool pinned vào ./bin (lần đầu)
make up         # bật Postgres :5432, Valkey :16379, Redpanda :19092, Console http://localhost:8080
make check      # lint + test (giống CI)
make migrate-create name=create_events   # Phase 1
make down       # tắt (giữ data) — `make nuke` để xoá luôn data
```

**Tự hỏi:**

- **Vì sao commit `go.sum`?**

  > `go.sum` chứa **hash mật mã** (`h1:` = SHA-256) của nội dung từng phiên bản module và file `go.mod` của nó. Khi build, Go tải module về rồi so hash — lệch là dừng ngay. Nhờ vậy:
  > - **Chống tráo code (supply-chain attack):** ai đó sửa lại tag `v1.2.3` trên GitHub thì build của bạn sẽ fail thay vì âm thầm dùng code lạ.
  > - **Reproducible build:** máy bạn, máy người khác, CI đều build ra từ đúng cùng một mã nguồn.
  > - Không commit thì CI chạy ở chế độ `-mod=readonly` sẽ lỗi `missing go.sum entry`.
  >
  > Lưu ý: `go.sum` **không phải lockfile chọn version** (khác `package-lock.json`). Version do `go.mod` quyết định qua thuật toán MVS (Minimal Version Selection); `go.sum` chỉ để **kiểm tra toàn vẹn**. Vì vậy nó có thể chứa nhiều dòng hơn số dependency thực dùng — bình thường. Không sửa tay.

- **Có nên commit `go.work` không?**

  > **Tuỳ loại repo.** Go team khuyên *không* commit `go.work` cho repo một module / thư viện, vì workspace ghi đè cách resolve dependency (dùng code local thay vì version trong `go.mod`) → build trên máy bạn pass nhưng người dùng module của bạn fail.
  >
  > **Trong project này: CÓ commit `go.work` (và `go.work.sum`)**, vì:
  > - Đây là monorepo, các module (`booking`, `payment`, `realtime`, `pkg`) luôn được phát triển và deploy cùng nhau, không publish cho bên ngoài.
  > - `make lint/test`, gopls và VS Code cần nó để hiểu toàn bộ repo.
  >
  > **Đánh đổi:** workspace có thể che giấu lỗi `go.mod` của từng module (ví dụ thiếu `require`). Khi có module dùng chung `pkg/`, ở Phase 8 CI nên thêm bước build từng module với `GOWORK=off` (module đó cần `replace` trỏ tới `../../pkg`) để chắc mỗi module tự đứng được.

- **Khác nhau giữa `go mod tidy` và `go get`?**

  > | | `go get <module>@<version>` | `go mod tidy` |
  > |---|---|---|
  > | Mục đích | **Thay đổi có chủ đích** một dependency: thêm / nâng / hạ / xoá (`@none`) | **Đồng bộ** `go.mod`/`go.sum` với import thực tế trong code |
  > | Đầu vào | Tên module + version | Không nhận tham số — quét toàn bộ code (mọi OS/arch, cả file test) |
  > | Tác động | Sửa requirement, có thể kéo theo nâng dependency gián tiếp (MVS) | Thêm module còn thiếu, **xoá module không dùng**, đánh dấu `// indirect`, bổ sung hash thiếu |
  >
  > - Từ Go 1.17, `go get` **không còn build/cài binary** → cài tool dùng `go install pkg@version` (như `make tools`). Từ Go 1.24 có thêm `go get -tool` để khai báo tool trong `go.mod`.
  > - Quy trình chuẩn: `go get` để chọn version → viết code → `go mod tidy` để dọn.
  > - Trong CI nên kiểm tra `go mod tidy -diff` (Go 1.23+) không ra diff, tức là ai đó quên chạy tidy.

---

## Phase 1 — Booking core (middle) (~2–3 tuần)

**HTTP & vận hành**
- [ ] Server với timeouts (`ReadHeaderTimeout`, `ReadTimeout`, `WriteTimeout`, `IdleTimeout`)
- [ ] Graceful shutdown (`signal.NotifyContext` + `Server.Shutdown`)
- [ ] `/healthz` (liveness) và `/readyz` (readiness)
- [ ] Config từ env, fail-fast khi thiếu
- [ ] `slog` JSON log, request ID middleware, recover middleware

**Domain & dữ liệu**
- [ ] Domain: Venue, Event, Seat, Order (không import `pgx`/`net/http`)
- [ ] Migration bằng goose, query bằng sqlc
- [ ] Repository interface ở tầng app, implement ở adapter
- [ ] Cursor (keyset) pagination
- [ ] Error model chuẩn RFC 9457 (Problem Details) + validation

**Auth**
- [ ] Đăng ký / đăng nhập, hash password **argon2id**
- [ ] JWT access token ngắn hạn + refresh token có **rotation & phát hiện reuse**
- [ ] Phân quyền `user` / `admin`

**Test**
- [ ] Unit test domain (table-driven)
- [ ] Integration test repository với testcontainers
- [ ] `Clock` interface thay vì gọi thẳng `time.Now()`
- [ ] Cập nhật documentation (`README.md`, `docs/`) theo thay đổi của phase

**Xong khi:** domain thuần Go, test xanh, API CRUD event/seat chạy được qua file `.http`.

**Tự hỏi:**
- `context` truyền từ đâu đến đâu? Vì sao không lưu context vào struct?
- Refresh token bị lộ thì phát hiện và xử lý ra sao?
- Vì sao keyset pagination tốt hơn OFFSET?

---

## Phase 2 — Tranh chấp ghế ⭐ (~2 tuần)

- [ ] API giữ ghế (hold) có TTL 10 phút
- [ ] Cách 1: conditional update (`UPDATE ... WHERE status='available'`) + kiểm tra rows affected
- [ ] Cách 2: pessimistic lock `SELECT ... FOR UPDATE` (tìm hiểu `SKIP LOCKED`)
- [ ] Cách 3: Redis lock `SET NX PX` + Lua release + **fencing token**
- [ ] Worker giải phóng hold hết hạn (an toàn khi chạy nhiều replica)
- [ ] Middleware **Idempotency-Key** cho `POST /orders`
- [ ] Script k6: 5.000 VU tranh 100 ghế
- [ ] Kiểm chứng **0 ghế bán trùng** bằng query đối chiếu
- [ ] ADR so sánh 3 cách kèm số liệu (p95/p99, throughput, tỉ lệ conflict)
- [ ] Cập nhật documentation (`README.md`, `docs/`) theo thay đổi của phase

**Xong khi:** có ADR + số liệu thật, chọn được 1 cách mặc định và giải thích được vì sao.

**Tự hỏi:**
- Isolation level mặc định của Postgres? Write skew là gì?
- Vì sao Redlock bị chỉ trích? Fencing token giải quyết gì?
- Worker hết hạn hold chết giữa chừng thì sao?

---

## Phase 3 — Payment service + gRPC (~2 tuần)

- [ ] Tách `services/payment`, DB riêng
- [ ] Proto + `buf lint` / `buf breaking`
- [ ] **Double-entry ledger** (`accounts`, `transactions`, `entries`; tổng entries = 0; không UPDATE số dư trực tiếp)
- [ ] Mock bank: latency ngẫu nhiên + ~20% lỗi
- [ ] Deadline propagation qua `context`
- [ ] Retry exponential backoff + jitter (chỉ với lỗi retryable)
- [ ] Circuit breaker
- [ ] Reconciliation job đối soát với mock bank
- [ ] gRPC interceptors: logging, metrics, recovery, auth nội bộ
- [ ] Cập nhật documentation (`README.md`, `docs/`) theo thay đổi của phase

**Xong khi:** số dư luôn tính lại đúng từ ledger; test được kịch bản bank timeout.

**Tự hỏi:**
- Gọi bank timeout — tiền đã trừ chưa? Làm sao biết chắc?
- Lỗi nào được retry, lỗi nào không? Vì sao cần jitter?

---

## Phase 4 — Event-driven & Saga ⭐ (~2 tuần)

- [ ] **Transactional outbox** + relay đẩy sang Redpanda
- [ ] Consumer **idempotent** (inbox table / dedupe key)
- [ ] Retry topic + **DLQ**
- [ ] **Saga orchestration**: Hold → Payment → Confirm; lỗi → Release + Refund
- [ ] Bảng trạng thái saga, xử lý timeout từng bước
- [ ] Truyền trace context qua Kafka headers
- [ ] Chọn partition key đúng để giữ thứ tự theo order
- [ ] Cập nhật documentation (`README.md`, `docs/`) theo thay đổi của phase

**Xong khi:** kill payment giữa saga → hệ thống tự hồi phục về trạng thái nhất quán.

**Tự hỏi:**
- Vì sao "ghi DB rồi publish" là sai (dual-write)?
- Kafka "exactly-once" thực chất bảo đảm tới đâu?
- Orchestration vs choreography — chọn cái nào, khi nào?

---

## Phase 5 — Realtime & Flash sale (~1–2 tuần)

- [ ] `services/realtime`: WebSocket (`coder/websocket`) hoặc SSE
- [ ] Heartbeat/ping, xử lý disconnect
- [ ] **Backpressure**: buffer có giới hạn cho mỗi client, client chậm thì drop/ngắt
- [ ] Fan-out khi chạy nhiều replica (Kafka hoặc Redis pub/sub)
- [ ] **Waiting room** ảo bằng Redis sorted set + token vào cửa
- [ ] Rate limit per-user (token bucket trên Redis)
- [ ] Test `-race` + `goleak`
- [ ] Cập nhật documentation (`README.md`, `docs/`) theo thay đổi của phase

**Xong khi:** 2 replica realtime, client ở replica nào cũng nhận đúng cập nhật ghế.

**Tự hỏi:**
- Một goroutine/connection có ổn ở 10k connections không? Bộ nhớ bao nhiêu?
- WebSocket vs SSE — khi nào chọn cái nào?

---

## Phase 6 — Observability & Performance (~1 tuần)

- [ ] OTel SDK: traces, metrics, logs có `trace_id`
- [ ] Trace xuyên suốt HTTP → Kafka → gRPC
- [ ] RED metrics cho mỗi service
- [ ] Định nghĩa **SLO** + alert theo burn rate
- [ ] Dashboard Grafana
- [ ] `pprof` endpoint (chỉ nội bộ) + `go test -bench`
- [ ] Tối ưu 1 điểm nóng, ghi số trước/sau vào ADR
- [ ] Cập nhật documentation (`README.md`, `docs/`) theo thay đổi của phase

**Xong khi:** từ 1 request chậm, lần ra được span gây chậm trong Grafana.

**Tự hỏi:**
- Vì sao không gắn `user_id` làm label metric?
- Head sampling vs tail sampling?

---

## Phase 7 — Docker & Kubernetes local (~1–2 tuần)

- [ ] Dockerfile multi-stage, `CGO_ENABLED=0`, distroless/static, **nonroot**, read-only FS
- [ ] Build bằng buildx cho `linux/amd64` (multi-arch arm64 là tuỳ chọn — có ích nếu sau này chuyển sang cloud ARM)
- [ ] Cluster local bằng **kind** + **Tilt** (hoặc Skaffold)
- [ ] Kustomize `base` + `overlays/local`
- [ ] Probes, requests/limits, HPA, PDB, **NetworkPolicy**, securityContext
- [ ] Migration chạy bằng Job
- [ ] Graceful shutdown khớp `terminationGracePeriodSeconds` + `preStop`
- [ ] Postgres bằng **CloudNativePG**, Redpanda bằng Helm chart/operator
- [ ] Cập nhật documentation (`README.md`, `docs/`) theo thay đổi của phase

**Xong khi:** `tilt up` dựng toàn bộ hệ thống trong kind, rolling update không rớt request.

**Tự hỏi:**
- Liveness khác readiness? Vì sao liveness không nên check DB?
- Vì sao pod nhận SIGTERM nhưng vẫn nhận traffic vài giây?

---

## Phase 8 — CI với GitHub Actions (~1 tuần)

**`ci.yml` — Pull Request**
- [ ] Path filter: chỉ chạy job cho service thay đổi
- [ ] `golangci-lint`
- [ ] `go test -race -coverprofile`
- [ ] `govulncheck`
- [ ] `buf lint` + `buf breaking` so với `main`
- [ ] `hadolint` + `kubeconform`
- [ ] Build image (không push) + **Trivy** scan

**`release.yml` — merge vào `main`**
- [ ] Build image `linux/amd64`, push GHCR, tag = **git SHA**
- [ ] SBOM (syft)
- [ ] Ký image bằng **cosign keyless** (GitHub OIDC)
- [ ] Cập nhật image tag trong `deploy/k8s/overlays/prod` và commit

**Hygiene**
- [ ] `permissions:` tối thiểu cho từng workflow
- [ ] Pin action theo commit SHA
- [ ] Cache Go modules / build cache
- [ ] Branch protection: bắt buộc CI xanh mới merge
- [ ] GitHub Environment `prod` có required reviewer
- [ ] Cập nhật documentation (`README.md`, `docs/`) theo thay đổi của phase

**Xong khi:** PR đỏ khi lint/test/vuln fail; merge vào main tự tạo image đã ký.

**Tự hỏi:**
- Vì sao CI không giữ kubeconfig (push vs pull GitOps)?
- Vì sao không dùng tag `latest`?

---

## Phase 9 — Hạ tầng & CD lên k3s máy nhà (~2 tuần)

**Chuẩn bị máy host**
- [ ] Tắt suspend/hibernate, cấu hình tự bật lại sau mất điện
- [ ] `ufw`: deny incoming mặc định, chỉ cho SSH từ LAN (nếu cần)
- [ ] Kiểm tra xung đột port 80/443/6443 với Docker/dịch vụ đang chạy

**IaC (OpenTofu — chỉ phần Cloudflare)**
- [ ] Cloudflare Tunnel + DNS records (`api`, `ws`, `argocd`, `grafana`…)
- [ ] Cloudflare Access policy cho trang admin
- [ ] R2 bucket cho backup
- [ ] State backend trên R2

**Cluster**
- [ ] Cài k3s single node; tìm hiểu cờ `--disable servicelb`, `--write-kubeconfig-mode`, `--kube-reserved`/`--system-reserved`
- [ ] API server chỉ nghe localhost/LAN, **không** public
- [ ] Tách namespace: `infra`, `prod` (+ `staging` nếu muốn) với ResourceQuota/LimitRange
- [ ] Phân biệt rõ kubeconfig của k3s và kind (`kubectl config get-contexts`), tránh apply nhầm cluster
- [ ] Bootstrap **Argo CD**, app-of-apps cho hạ tầng
- [ ] `ApplicationSet` cho các service trong `deploy/`
- [ ] **Sealed Secrets** (hoặc SOPS + age)
- [ ] CloudNativePG + backup lên R2 → **thực hiện restore thử**
- [ ] Redpanda, Valkey, OTel Collector

**Expose ra internet**
- [ ] `cloudflared` Deployment (2 replicas)
- [ ] `api.<domain>` → Traefik → booking-svc
- [ ] `ws.<domain>` → realtime-svc
- [ ] `argocd.<domain>` → chặn bằng Cloudflare Access
- [ ] Cloudflare WAF + rate limit rule
- [ ] (Tuỳ chọn) Frontend trên Cloudflare Pages
- [ ] Cập nhật documentation (`README.md`, `docs/`) theo thay đổi của phase

**Xong khi:** merge PR → vài phút sau prod tự cập nhật, không thao tác tay; đã restore DB thành công 1 lần.

**Tự hỏi:**
- Nếu ổ cứng máy nhà hỏng, dựng lại toàn bộ hệ thống từ Git + R2 mất bao lâu? (đo thật)
- Secret nằm ở đâu, ai giải mã được? Mất private key của Sealed Secrets thì sao?
- Vì sao Tunnel an toàn hơn port-forward trên router?

---

## Phase 10 — Hardening & Showcase (~1 tuần)

- [ ] k6 chạy nhắm prod (tải vừa phải)
- [ ] Chaos: xoá pod payment giữa saga, xoá pod Postgres primary
- [ ] Runbooks: DB đầy, Kafka consumer lag, cert/tunnel down
- [ ] README: sơ đồ, link ADR, kết quả benchmark, demo GIF, hướng dẫn chạy local
- [ ] Viết bài blog tổng kết (tuỳ chọn)
- [ ] Cập nhật documentation (`README.md`, `docs/`) theo thay đổi của phase

**Xong khi:** người lạ đọc README hiểu hệ thống trong 5 phút và chạy được local.

---

## Bẫy hay gặp

- `kubectl apply` nhầm context (kind vs k3s) → luôn kiểm tra `kubectl config current-context`
- Dev nặng (build, IDE, kind) làm chậm prod chạy cùng máy → đặt limits cho namespace prod
- `time.Now()` trong domain → không test được
- Gọi network (bank) bên trong DB transaction → giữ lock lâu
- Goroutine không lắng nghe `ctx.Done()` → leak
- Label metric cardinality cao → vượt free tier Grafana Cloud
- Commit `.env` / token Cloudflare → bật push protection

## Tài liệu tham khảo

- Effective Go, Go blog: *context*, *pipelines and cancellation*
- *Designing Data-Intensive Applications* — Martin Kleppmann
- microservices.io — Saga, Transactional Outbox, Idempotent Consumer
- Tài liệu chính thức: pgx, sqlc, franz-go, OpenTelemetry Go, CloudNativePG, Argo CD, k3s, Cloudflare Tunnel
