# Ticket Booking (Go) — Roadmap

> Pet project rèn kỹ năng Go tầm **middle → senior**: xử lý tranh chấp ghế, payment/ledger, saga/outbox, realtime, observability, Docker/K8s, CI/CD GitOps, deploy **$0** sau domain Cloudflare.
>
> Documentation chia theo **chủ đề** (`README.md`, `docs/*.md`), không theo phase — mỗi phase cập nhật vào file chủ đề tương ứng (xem [development.md](development.md#documentation)).
>
> Cách dùng: tick `[x]` khi xong. Mỗi phase chỉ coi là xong khi đạt **"Xong khi"** và tự trả lời được **"Tự hỏi"**. Mỗi quyết định kiến trúc quan trọng ghi 1 ADR trong `docs/adr/`.

**Tiến độ:** Phase 0 ☑ · 1 ☑ · 2 ☑ · 3 ☑ · 4 ☑ · 5 ☑ · 6 ☑ · 7 ☑ · 8 ◐ · 9 ◐ · 10 ◐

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
- [x] VS Code: cài extension Go, chạy `Go: Install/Update Tools`
- [x] Tạo repo GitHub (public)
- [x] Bật **secret scanning + push protection** (Settings → Code security)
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
- [x] Server với timeouts (`ReadHeaderTimeout`, `ReadTimeout`, `WriteTimeout`, `IdleTimeout`)
- [x] Graceful shutdown (`signal.NotifyContext` + `Server.Shutdown`, readiness chuyển 503 trước, `HTTP_SHUTDOWN_DELAY`)
- [x] `/healthz` (liveness) và `/readyz` (readiness — ping DB)
- [x] Config từ env, fail-fast khi thiếu (`caarlos0/env`, `required,notEmpty`)
- [x] `slog` JSON log (tự gắn `request_id`), request ID middleware, recover middleware

**Domain & dữ liệu**
- [x] Domain: Venue, Event, Seat, Order (không import `pgx`/`net/http`) — Order mới có model + state machine, lưu DB ở Phase 2
- [x] Migration bằng goose, query bằng sqlc (`make generate`)
- [x] Repository interface ở tầng app, implement ở adapter + `UnitOfWork` cho transaction
- [x] Cursor (keyset) pagination cho venues và events
- [x] Error model chuẩn RFC 9457 (Problem Details) + validation trả về đủ mọi field lỗi

**Auth**
- [x] Đăng ký / đăng nhập, hash password **argon2id** (chống dò email bằng timing)
- [x] JWT access token ngắn hạn + refresh token có **rotation & phát hiện reuse**
- [x] Phân quyền `user` / `admin` (kiểm tra ở tầng app; `make promote-admin`)

**API docs**
- [x] OpenAPI 3.0 viết tay (`services/booking/api/openapi.yaml`), Swagger UI tại `/docs`
- [x] Contract test: e2e test kiểm tra mọi response khớp spec

**Test**
- [x] Unit test domain (table-driven)
- [x] Integration test repository với testcontainers (Postgres 18 thật)
- [x] E2E test toàn bộ API qua HTTP
- [x] `Clock` interface thay vì gọi thẳng `time.Now()` (e2e dùng `clock.Manual` để test hết hạn token)
- [x] Cập nhật documentation (`README.md`, `docs/`) theo thay đổi của phase

**Xong khi:** domain thuần Go, test xanh, API CRUD event/seat chạy được qua file `.http`. ✅ (`make check` xanh, coverage ~80%, `services/booking/api.http` chạy được với server thật)

**Tự hỏi:**

- **`context` truyền từ đâu đến đâu? Vì sao không lưu context vào struct?**

  > Trong project này: `http.Server` tạo context cho mỗi request → middleware gắn thêm `request_id` và `Principal` (`r.WithContext`) → handler truyền `r.Context()` xuống service ở tầng app → repository → pgx. Khi client ngắt kết nối hoặc server shutdown, context bị huỷ và **query đang chạy trong Postgres cũng bị huỷ theo**, không tốn tài nguyên cho người đã bỏ đi.
  >
  > Quy tắc: context là **tham số đầu tiên** của mọi hàm có I/O, đi theo **lời gọi** (call chain), không đi theo **đối tượng**.
  >
  > Không lưu context vào struct vì:
  > - Context gắn với **một lần gọi** (một request), còn struct như `CatalogService` sống suốt vòng đời app và phục vụ hàng nghìn request song song. Lưu vào struct thì request này sẽ dùng nhầm deadline/cancel/giá trị của request khác.
  > - Người gọi không còn kiểm soát được timeout/cancel cho từng lời gọi.
  > - Ngoại lệ hợp lý duy nhất là struct đại diện cho đúng một thao tác ngắn hạn (ví dụ `http.Request` chứa context của chính nó).
  >
  > Lưu ý thêm (có trong code): `Readiness` dùng `context.WithTimeout(r.Context(), 2s)` để ping DB không treo probe; `main` dùng `context.Background()` cho `Shutdown` vì context của tín hiệu đã bị huỷ.

- **Refresh token bị lộ thì phát hiện và xử lý ra sao?**

  > Thiết kế ([ADR-0003](adr/0003-refresh-token-rotation.md)):
  > 1. Refresh token là chuỗi ngẫu nhiên 256-bit; DB chỉ lưu **SHA-256** → lộ DB cũng không dùng được token.
  > 2. Mỗi lần login tạo một **family** (phiên). Mỗi lần refresh: token cũ bị đánh dấu `revoked_at` + `replaced_by`, token mới cùng family được cấp (**rotation**).
  > 3. **Phát hiện reuse:** nếu ai đó gửi lại một token **đã bị rotate**, nghĩa là có hai bên cùng giữ token đó (kẻ trộm và người dùng thật). Server không biết ai là ai, nên **thu hồi toàn bộ family** → cả hai phải đăng nhập lại. Kẻ trộm mất quyền truy cập ngay khi một trong hai bên refresh.
  > 4. Hàng token bị khoá `SELECT ... FOR UPDATE` trong transaction để hai request refresh đồng thời không cùng "thắng".
  > 5. Việc thu hồi được **commit trước** khi trả 401 (callback của transaction trả `nil`, lỗi trả sau) — nếu rollback thì thu hồi vô nghĩa.
  > 6. Access token (JWT 15 phút) không thu hồi được → giới hạn thiệt hại bằng thời gian sống ngắn.
  >
  > Đánh đổi: client gửi refresh hai lần liên tiếp (mạng chập chờn, hai tab) sẽ bị đăng xuất. Có thể thêm "grace period" vài giây cho token vừa rotate nếu cần.

- **Vì sao keyset pagination tốt hơn OFFSET?**

  > - **Hiệu năng:** `OFFSET 100000` buộc Postgres đọc rồi bỏ 100.000 dòng → càng về sau càng chậm (O(n)). Keyset `WHERE (starts_at, id) > ($1, $2) ORDER BY starts_at, id LIMIT 21` nhảy thẳng tới vị trí qua index `events_status_starts_at_id_idx` → mọi trang nhanh như nhau.
  > - **Đúng dữ liệu:** với OFFSET, nếu có dòng được thêm/xoá giữa hai lần gọi, client sẽ **thấy trùng hoặc bị sót** dòng. Keyset neo theo giá trị của dòng cuối nên ổn định.
  > - **Tie-breaker:** nhiều event có thể trùng `starts_at`, nên phải sắp theo cặp `(starts_at, id)` — chỉ theo `starts_at` sẽ mất dữ liệu ở ranh giới trang (có test `TestEventKeysetPagination` cho đúng trường hợp này).
  > - **Mẹo:** lấy `limit + 1` dòng để biết còn trang sau không, khỏi cần `COUNT(*)`.
  > - **Đánh đổi:** không nhảy thẳng tới "trang 57" được, và cursor phải opaque (base64) để client không phụ thuộc cấu trúc bên trong.

---

## Phase 2 — Tranh chấp ghế ⭐ (~2 tuần)

- [x] API giữ ghế (hold) có TTL 10 phút — `POST /v1/orders` tạo order `pending` giữ ghế; `confirm` (thanh toán giả lập) / `cancel`
- [x] Cách 1: conditional update (`UPDATE ... WHERE status='available' ... RETURNING`) + kiểm tra số dòng
- [x] Cách 2: pessimistic lock `SELECT ... ORDER BY id FOR UPDATE` (`SKIP LOCKED` dùng cho worker)
- [x] Cách 3: Redis lock (Lua: khoá nhiều ghế tất-cả-hoặc-không, `SET … PX`) + Lua release theo owner + **fencing token** ghi vào DB
- [x] Worker giải phóng hold hết hạn (`cmd/worker`, `FOR UPDATE SKIP LOCKED`, an toàn khi chạy nhiều replica) + thu hồi lười (lazy reclaim)
- [x] **Idempotency-Key** cho `POST /v1/orders` — lưu trong bảng `orders`, cùng transaction ([ADR-0006](adr/0006-idempotency-in-orders-table.md))
- [x] Script k6: 5.000 VU tranh 100 ghế (`make loadtest strategy=…`)
- [x] Kiểm chứng **0 ghế bán trùng** bằng query đối chiếu (`loadtest/verify.sql`) + constraint trong DB + test e2e cho cả 3 chiến lược
- [x] ADR so sánh 3 cách kèm số liệu (p95/p99, throughput, tỉ lệ conflict) — [ADR-0005](adr/0005-seat-hold-strategy.md)
- [x] Cập nhật documentation (`README.md`, `docs/`) theo thay đổi của phase

**Xong khi:** có ADR + số liệu thật, chọn được 1 cách mặc định và giải thích được vì sao. ✅ Mặc định `conditional`; 3 chiến lược × 3 lần chạy với 5.000 người/100 ghế: 0 bán trùng, 0 lỗi 5xx; redis nhanh nhất khi tranh chấp cao (p99 ~400 ms so với ~580 ms), nhưng thêm hạ tầng.

**Tự hỏi:**

- **Isolation level mặc định của Postgres? Write skew là gì?**

  > Mặc định là **READ COMMITTED**: mỗi câu lệnh nhìn thấy dữ liệu đã commit tại thời điểm câu lệnh đó bắt đầu (không phải lúc transaction bắt đầu).
  > Điểm quan trọng cho bài toán ghế: với `UPDATE`/`DELETE`/`SELECT … FOR UPDATE`, nếu hàng đang bị transaction khác sửa, Postgres **chờ** transaction đó kết thúc rồi **đánh giá lại `WHERE` trên phiên bản mới** của hàng (EvalPlanQual). Nhờ vậy `UPDATE seats … WHERE status='available'` an toàn: người đến sau thấy ghế đã `held` và cập nhật 0 hàng.
  >
  > **Write skew** là bất thường khi hai transaction cùng **đọc** một tập dữ liệu, mỗi bên kiểm tra điều kiện và **ghi vào hàng khác nhau**, nên không ai chặn ai, nhưng kết quả chung vi phạm luật. Ví dụ kinh điển: luật "phải còn ít nhất 1 bác sĩ trực"; hai bác sĩ cùng đọc thấy có 2 người trực, mỗi người tự xin nghỉ (sửa hàng của chính mình) → không còn ai trực.
  > Trong vé: luật "mỗi người tối đa 4 vé/sự kiện" nếu kiểm tra bằng `SELECT count(*)` rồi `INSERT` order mới — hai request song song của cùng một người đều đếm được 3 và cùng thêm → 5 vé. READ COMMITTED **và cả REPEATABLE READ** (snapshot isolation) đều không chặn được write skew; chỉ **SERIALIZABLE** (SSI) phát hiện được (lỗi `40001`, client phải retry), hoặc phải tự khoá một hàng chung (ví dụ `SELECT … FROM users WHERE id=$1 FOR UPDATE`), hoặc biến luật thành constraint.
  > Thiết kế hiện tại tránh write skew cho ghế vì mọi bên cùng **ghi vào chính hàng ghế** (xung đột ghi thật sự, không phải chỉ đọc), và mỗi ghế chỉ có một cột `order_id`.

- **Vì sao Redlock bị chỉ trích? Fencing token giải quyết gì?**

  > Redlock (khoá trên đa số N node Redis độc lập) bị Martin Kleppmann phân tích ("How to do distributed locking", 2016) vì nó dựa vào **giả định thời gian**: thời gian sống của khoá (TTL) giả định rằng client không bị dừng lâu và đồng hồ các node không lệch nhiều. Thực tế client có thể bị **GC pause, swap, mạng chậm** lâu hơn TTL: khoá hết hạn, client khác lấy khoá, rồi client cũ "tỉnh lại" và vẫn tin mình giữ khoá → **hai bên cùng ghi**. Redlock không có cách nào ngăn client cũ ghi vào storage. Ngoài ra đồng hồ nhảy (NTP) trên node Redis có thể làm khoá hết hạn sớm. Kết luận của bài: nếu khoá chỉ để **tránh làm việc trùng** (efficiency) thì một Redis đơn là đủ; nếu khoá để **đảm bảo đúng** (correctness) thì cần fencing hoặc một hệ thống đồng thuận thật (ZooKeeper/etcd).
  >
  > **Fencing token**: mỗi lần lấy khoá thành công nhận một số **tăng dần** (`INCR`). Mọi lần ghi vào storage mang token theo, và **storage từ chối** token nhỏ hơn token lớn nhất nó đã thấy. Client cũ (token 33) tỉnh lại sau khi client mới (token 34) đã ghi → lần ghi của token 33 bị từ chối. Trong project: cột `seats.fence_token`, câu `UPDATE … WHERE fence_token < $fence` — có test `TestMarkHeldFencing`. Tính đúng chuyển từ "khoá" sang **storage**, nên TTL chỉ còn quyết định hiệu năng, không quyết định đúng/sai.

- **Worker hết hạn hold chết giữa chừng thì sao?**

  > Không mất tính đúng, chỉ chậm dọn dẹp:
  > 1. **Mỗi batch là một transaction**: worker chết giữa batch → Postgres rollback (kết nối đứt), các order trong batch vẫn `pending` và được batch sau (hoặc replica khác) xử lý lại. Không có trạng thái nửa vời.
  > 2. **Khoá hàng tự nhả** khi transaction kết thúc/kết nối đứt, nên không có khoá "mồ côi" như khoá Redis.
  > 3. **Nhiều replica**: `FOR UPDATE SKIP LOCKED` cho mỗi worker một tập order khác nhau, không chờ nhau; có test `TestExpiryWorkersDoNotOverlap` chạy 4 worker song song.
  > 4. **Thu hồi lười**: ngay cả khi *không có* worker nào chạy, ghế có `held_until` đã qua vẫn **giữ được bởi người khác** (điều kiện trong `HoldSeatsConditional` / `Seat.IsHoldable`), và order cũ không thể `confirm` vì đã quá hạn. Worker chỉ còn nhiệm vụ đổi trạng thái order sang `expired` và trả ghế chưa ai lấy.
  > 5. Thao tác của worker là **idempotent**: chạy lại trên order đã `expired` thì không làm gì (query chỉ lấy `pending`), và chỉ trả những ghế **vẫn trỏ về order đó** (`WHERE order_id = $1 AND status = 'held'`), không đụng ghế đã bị người khác giữ lại.

---

## Phase 3 — Payment service + gRPC (~2 tuần)

- [x] Tách `services/payment`, DB riêng (`payment` trên cùng instance Postgres) — [ADR-0007](adr/0007-payment-service-grpc.md)
- [x] Proto + `buf lint` / `buf breaking` (`proto/payment/v1/payment.proto`, code sinh ở module `gen/go`, `make proto`, `make proto-breaking`)
- [x] **Double-entry ledger** (`accounts`, `transactions`, `entries`; tổng entries = 0; không UPDATE số dư trực tiếp) — DB tự cưỡng chế bằng deferred constraint trigger, FK ghép tiền tệ, trigger append-only — [ADR-0008](adr/0008-double-entry-ledger.md)
- [x] Mock bank: latency ngẫu nhiên + ~20% lỗi (10% lỗi trước khi xử lý, 5% lỗi *sau* khi xử lý, 5% treo *sau* khi xử lý); đổi lỗi lúc đang chạy qua `PUT /admin/faults`
- [x] Deadline propagation qua `context` (HTTP → gRPC `grpc-timeout` → HTTP tới bank; có test chứng minh bank không xử lý request đã quá hạn)
- [x] Retry exponential backoff + jitter (chỉ với lỗi retryable) — full jitter, không ngủ quá deadline, retry ở **một** tầng (pushback `-1`)
- [x] Circuit breaker (closed → open → half-open, một probe, bỏ qua kết quả cũ theo generation)
- [x] Reconciliation job đối soát với mock bank (`cmd/worker`: settle `pending`, chữa trạng thái theo bank, báo orphan/mismatch, kiểm ledger) — [ADR-0009](adr/0009-payment-resilience.md)
- [x] gRPC interceptors: logging, metrics (Prometheus `/metrics`), recovery, auth nội bộ (JWT service token, `pkg/grpcx`, `pkg/svcauth`)
- [x] Cập nhật documentation (`README.md`, `docs/`) theo thay đổi của phase

**Xong khi:** số dư luôn tính lại đúng từ ledger; test được kịch bản bank timeout. ✅
- `TestLedgerStaysConsistentUnderChaos`: 60 order đồng thời, bank lỗi ngẫu nhiên, có refund → `bank_clearing` = số tiền bank thực giữ, ledger tổng = 0, đối soát không có phát hiện nào cần người xử lý.
- `TestBankTimeout`: bank trừ tiền rồi treo → `Charge` timeout, payment `pending` → đối soát (hoặc gọi lại `Charge`) settle đúng một lần.
- Chạy thật 4 process (mock bank, payment API, worker, booking API): confirm 200 / declined 402 / bank treo 503 rồi worker settle → confirm lại 200 / bank chết → breaker mở, 503 sau ~8ms.

**Tự hỏi:**
- **Gọi bank timeout — tiền đã trừ chưa? Làm sao biết chắc?**

  > **Không biết** — và không được đoán. Timeout chỉ nói "tôi không nhận được câu trả lời", không nói "bank không làm". Bank có thể (a) chưa nhận request, (b) đang xử lý, (c) đã trừ tiền nhưng câu trả lời bị mất. Mock bank mô phỏng đúng (c) (`hang_rate`, `fail_after_rate`).
  >
  > Cách biết chắc:
  > 1. **Ghi lại ý định trước khi gọi**: bản ghi payment `pending` được tạo *trước* lời gọi bank, nên dù process chết vẫn còn dấu vết để kiểm tra.
  > 2. **Idempotency key** (= `payment.id`) cho mọi lời gọi: gửi lại cùng key thì bank trả lại *đúng charge cũ* thay vì trừ lần hai. Vì thế cách đơn giản nhất để biết là **hỏi lại bằng cùng key** — retry `Charge` (booking: gọi lại confirm) hoặc `GET /v1/charges/{key}`.
  > 3. Trong lúc chưa biết: payment giữ **`pending`**, API trả `UNAVAILABLE` → booking trả **503 + Retry-After**, order vẫn `pending` (không giao vé, không huỷ).
  > 4. **Đối soát** (`cmd/worker`) là lưới an toàn cuối: hỏi bank về mọi payment `pending` cũ, và so *toàn bộ* danh sách charge của bank với bảng payments. Bank là nguồn sự thật về việc tiền đã đi hay chưa: thấy charge thì settle (kể cả payment đã bị đánh `failed/abandoned` → sửa thành `succeeded`); không thấy sau `RECONCILE_ABANDON_AFTER` mới coi là thất bại.
  > 5. Ghi kết quả bằng context **tách khỏi việc huỷ** của bên gọi: nếu bank trả lời "đã trừ" đúng lúc client timeout, vẫn phải ghi vào DB.
  >
  > Có test cho cả hai đường: `TestBankTimeout/reconciliation…` và `TestBankTimeout/retrying…` (bank chỉ có đúng 1 charge).

- **Lỗi nào được retry, lỗi nào không? Vì sao cần jitter?**

  > Nguyên tắc: retry khi lỗi **tạm thời** *và* thao tác **an toàn để lặp lại** (idempotent). Nhờ idempotency key, mọi lời gọi bank đều an toàn để lặp, nên chỉ còn câu hỏi "lỗi có tạm thời không":
  >
  > | Retry | Không retry |
  > |---|---|
  > | 5xx, lỗi mạng, timeout của một attempt, 409 "đang xử lý cùng key", 429 | 2xx, **402 declined** (đã có kết quả — retry cũng bị từ chối), 404, 4xx khác (request của mình sai → retry vô ích), **deadline của bên gọi đã hết**, circuit breaker đang mở |
  >
  > Thêm hai quy tắc: (1) **không ngủ quá deadline** — nếu lần chờ tiếp theo vượt quá thời gian còn lại thì trả lỗi ngay; (2) **retry ở một tầng**: payment đã retry bank nên trả `UNAVAILABLE` kèm `grpc-retry-pushback-ms: -1` để client gRPC của booking không retry chồng lên (nếu không: 3 × 4 = 12 lời gọi tới bank đang quá tải). Booking chỉ tự retry lỗi transport (pod payment restart), có `retryThrottling`.
  >
  > **Jitter**: khi bank sập, hàng trăm request lỗi *cùng lúc*. Backoff thuần (100ms, 200ms, 400ms…) khiến tất cả retry lại *cùng lúc* → các đợt tải dồn dập đúng lúc bank đang hồi phục (thundering herd), có thể đánh sập nó lần nữa. Full jitter chọn thời gian chờ ngẫu nhiên trong `[0, min(max, base·2^n))` → các retry trải đều theo thời gian. Test `TestBackoffFullJitter` kiểm tra cận trên, cận dưới và độ phân tán. Circuit breaker bổ sung: khi lỗi liên tiếp vượt ngưỡng thì ngừng gọi hẳn một lúc, rồi thăm dò bằng đúng một request.

---

## Phase 4 — Event-driven & Saga ⭐ (~2 tuần)

- [x] **Transactional outbox** + relay đẩy sang Redpanda (`pkg/outbox`; một relay active nhờ advisory lock; CloudEvents headers; payload protobuf JSON từ `proto/payment/v1/messages.proto`) — [ADR-0010](adr/0010-transactional-outbox.md)
- [x] Consumer **idempotent** (booking: inbox table `inbox_messages`; payment: dedupe theo `order_id` + tombstone) — [ADR-0012](adr/0012-kafka-consumer-delivery.md)
- [x] Retry topic + **DLQ** (`<topic>.<group>.retry` / `.dlq`, `kafkax.Permanent` → DLQ ngay, panic được bắt)
- [x] **Saga orchestration**: Hold → Payment → Confirm; lỗi → Release + Refund — booking điều phối, `confirm` trả **202** — [ADR-0011](adr/0011-checkout-saga-orchestration.md)
- [x] Bảng trạng thái saga (`order_sagas`), xử lý timeout từng bước (hỏi payment qua gRPC `GetPayment` → gửi lại command → bù trừ)
- [x] Truyền trace context qua Kafka headers (W3C `traceparent`: HTTP → outbox → Kafka → payment → outbox → Kafka → booking; `trace_id` trong log, `X-Trace-ID` trong response)
- [x] Chọn partition key đúng để giữ thứ tự theo order (key = `order_id`)
- [x] Cập nhật documentation (`README.md`, `docs/`) theo thay đổi của phase

**Xong khi:** kill payment giữa saga → hệ thống tự hồi phục về trạng thái nhất quán. ✅
- `make chaos-saga` chạy 5 binary thật (mock bank lỗi ~18%, payment API + worker, booking API + worker) trên DB riêng
  (`booking_chaos`, `payment_chaos`), 30 checkout, **kill -9 payment** ngay giữa saga rồi bật lại, chờ mọi saga kết thúc và kiểm tra
  bất biến trên cả hai DB: order `confirmed` ⇔ payment `succeeded`; order `failed` ⇒ không bị trừ tiền hoặc đã refund; ghế `sold` ⇔ order
  confirmed; không ghế nào bị giữ bởi order đã xong; ledger cân; không message nào kẹt trong outbox.
  - Outage ngắn (5s): saga gửi lại charge → **30/30 confirmed**.
  - Outage dài (40s, quá "độ kiên nhẫn" 20s của saga): 15 order đã xử lý trước khi kill → confirmed; 15 order còn lại → `failed/payment_timeout`,
    payment khi sống lại xử lý backlog theo thứ tự (charge rồi refund) → **15 refunded**, ledger cân.
- Test: `saga_test.go`, `pipeline_test.go` (Redpanda thật), `commands_test.go`, `pkg/kafkax`, `pkg/outbox`.

**Tự hỏi:**
- **Vì sao "ghi DB rồi publish" là sai (dual-write)?**

  > Vì đó là hai thao tác trên **hai hệ thống không có transaction chung**, và giữa chúng luôn có một khoảnh khắc mà crash sẽ làm hai bên lệch nhau:
  >
  > | Thứ tự | Crash ở giữa | Hậu quả |
  > |---|---|---|
  > | commit DB → publish | process chết / Kafka sập / network partition | order `confirming` mãi mãi, payment không bao giờ biết → mất message |
  > | publish → commit DB | commit lỗi (deadlock, constraint, DB failover) | payment trừ tiền cho một order *không tồn tại* → message "ma" |
  >
  > Retry không cứu được: process đã chết thì không còn ai để retry, và message nằm trong RAM đã mất. "Publish trong transaction, rollback nếu
  > publish lỗi" cũng sai: publish thành công rồi `COMMIT` mới lỗi thì message đã đi.
  >
  > Cách sửa là biến hai thao tác thành **một**: ghi message vào bảng `outbox_messages` **trong cùng transaction** với thay đổi trạng thái.
  > Postgres bảo đảm có cả hai hoặc không có gì. Relay publish sau đó và có thể publish lại khi crash → chuyển bài toán "mất message" thành
  > "message lặp", mà message lặp thì xử lý được bằng consumer idempotent. Trong code: `RequestCharge`/`Publish` chỉ dùng được trong
  > `UnitOfWork.Do`, ngoài transaction chúng trả lỗi — không thể vô tình dual-write.

- **Kafka "exactly-once" thực chất bảo đảm tới đâu?**

  > Chỉ **trong phạm vi Kafka**. Gồm hai phần:
  > 1. **Idempotent producer** (`enable.idempotence`, franz-go bật mặc định): broker dedupe theo `(producer id, sequence)` → retry của producer
  >    không ghi trùng *trong một phiên producer*. Producer restart (ID mới) hoặc relay publish lại sau crash thì vẫn trùng.
  > 2. **Transactions** + consumer `isolation.level=read_committed`: một chu trình *consume → produce → commit offset* là nguyên tử —
  >    đúng cho stream processing Kafka → Kafka (Kafka Streams).
  >
  > Nó **không** bao trùm side effect bên ngoài: ghi Postgres, gọi bank, gửi email. Consumer có thể ghi DB xong rồi chết trước khi commit offset
  > → message được giao lại → side effect chạy lần hai. Không có cơ chế nào của Kafka ngăn được điều đó.
  >
  > Thứ thực sự đạt được là **effectively-once = at-least-once delivery + xử lý idempotent**:
  > - booking: inbox `(consumer, message_id)` được claim **trong cùng transaction** với thay đổi trạng thái → message lặp bị bỏ qua nguyên tử;
  > - payment: idempotent theo `order_id` (một payment/order), bank idempotent theo `payment.id`, state machine bỏ qua transition đã làm;
  > - saga bỏ qua event không hợp lệ với trạng thái hiện tại (event lặp, đến muộn, ngược thứ tự qua retry topic).

- **Orchestration vs choreography — chọn cái nào, khi nào?**

  > | | Orchestration | Choreography |
  > |---|---|---|
  > | Luồng nằm ở | một service (orchestrator) — ở đây `SagaService` của booking + bảng `order_sagas` | rải rác trong các consumer, mỗi service phản ứng với event |
  > | "Order X đang ở đâu, chờ gì?" | một câu SQL | phải ghép log/trace của nhiều service |
  > | Timeout, bù trừ | orchestrator có deadline từng bước, quyết định bù | khó: ai phát hiện "không ai trả lời"? |
  > | Coupling | orchestrator biết contract của các participant | lỏng hơn: chỉ biết event |
  > | Hợp khi | luồng nghiệp vụ có thứ tự, cần bù trừ, nhiều bước (checkout, booking du lịch) | phản ứng độc lập, không cần kết quả chung (gửi email, cập nhật search index, analytics) |
  >
  > Chọn **orchestration** cho checkout vì nó cần đúng những thứ choreography làm kém: deadline từng bước, retry, bù trừ có điều kiện
  > (refund chỉ khi đã trừ tiền, `seats_lost` khi thanh toán xong mà ghế đã mất), và một nơi để xem trạng thái.
  > Payment vẫn là participant "ngốc" và idempotent — không biết gì về ghế hay order.
  > Hai cách thường **đi cùng nhau**: những việc *sau* khi order confirmed (vé điện tử, email, cập nhật realtime ở Phase 5) sẽ là
  > choreography — service đó tự nghe `payment.events`/event của booking, không cần booking điều phối.

---

## Phase 5 — Realtime & Flash sale (~1–2 tuần)

- [x] `services/realtime`: WebSocket (`coder/websocket`), `GET /v1/events/{id}/seats/live` — service riêng, không cần DB — [ADR-0013](adr/0013-realtime-seat-map.md)
- [x] Heartbeat/ping, xử lý disconnect (ping mỗi `WS_PING_INTERVAL`, không pong trong `WS_PING_TIMEOUT` → ngắt; client gửi data → 1008; shutdown → 1001 để client nối replica khác)
- [x] **Backpressure**: buffer có giới hạn cho mỗi client (`WS_CLIENT_BUFFER`), `Publish` không bao giờ chặn — đầy thì ngắt client đó; write timeout; `WS_MAX_CONNECTIONS` → 503
- [x] Fan-out khi chạy nhiều replica: mỗi replica đọc **toàn bộ** topic `booking.seat-events` bằng Kafka tail reader (không consumer group). Booking ghi `SeatsChanged` vào outbox trong cùng transaction đổi ghế; `seats.version` để client merge snapshot + stream
- [x] **Waiting room** ảo bằng Redis sorted set + token vào cửa (Valkey; Lua mở cửa `WAITING_ROOM_BATCH` người mỗi `WAITING_ROOM_INTERVAL`, không job nền; admission token HS256, `PlaceOrder` chỉ verify chữ ký) — [ADR-0014](adr/0014-flash-sale-waiting-room-rate-limit.md)
- [x] Rate limit per-user (token bucket Lua trên Valkey; 429 + `Retry-After` + `RateLimit-*`; Valkey lỗi → fail open)
- [x] Test `-race` + `goleak` (`hub`, `ws` của realtime; `make test` luôn chạy `-race`)
- [x] Cập nhật documentation (`README.md`, `docs/`) theo thay đổi của phase

**Xong khi:** 2 replica realtime, client ở replica nào cũng nhận đúng cập nhật ghế. ✅
- `services/realtime/internal/e2e`: 2 replica (wiring y như `cmd/api`) + Redpanda thật; client nối replica 1 và client nối replica 2 cùng nhận
  `held v1` rồi `sold v2` theo đúng thứ tự; client xem event khác chỉ nhận update của event mình.
- Đầu bên kia của đường ống: `booking/internal/e2e/pipeline_test.go` — đặt vé + thanh toán thật qua worker → relay đẩy `SeatsChanged`
  (`held v1`, `sold v2`, key = event) lên Kafka.
- `make ws-fanout` (binary thật, 10 000 kết nối): một update tới đủ 10k client trong p50 **52 ms**, p99 **88 ms**.

**Tự hỏi:**
- **Một goroutine/connection có ổn ở 10k connections không? Bộ nhớ bao nhiêu?**

  > **Ổn**, và đã đo chứ không đoán (`make ws-fanout`, binary thật, client ở process khác):
  >
  > | | idle | 10 000 kết nối | mỗi kết nối |
  > |---|---|---|---|
  > | goroutines | 17 | 20 017 | **2** (một ghi, một đọc) |
  > | heap in use | 3.5 MiB | 190 MiB | **~19 KiB** |
  > | RSS | 15 MiB | 349 MiB | **~34 KiB** |
  >
  > Goroutine rẻ: stack khởi đầu 2–8 KiB và chỉ lớn khi cần; goroutine đang chờ channel/socket không tốn CPU — netpoller (epoll) của runtime
  > đánh thức đúng goroutine có dữ liệu, nên mô hình "goroutine/connection" thực chất vẫn là epoll bên dưới. Phần lớn ~19 KiB heap là buffer
  > `bufio` đọc/ghi của mỗi kết nối HTTP/WebSocket và buffer channel 64 message của hub, không phải goroutine.
  >
  > 10k kết nối ≈ 350 MiB RSS → vừa một pod 512 MiB. Thứ cần để ý ở quy mô này **không phải goroutine** mà là: giới hạn file descriptor
  > (`ulimit -n`), bộ nhớ buffer, và client chậm (backpressure — nếu buffer không giới hạn, một client 3G có thể giữ hàng MB).
  > Đến khoảng 100k+ kết nối/replica thì 2 goroutine + 2 bufio/kết nối mới thành chi phí chính; khi đó mới đáng đổi sang thư viện epoll
  > zero-copy (gobwas/ws + netpoll) — đánh đổi lấy code khó đọc hơn nhiều. Trước đó, scale ngang thêm replica rẻ hơn.

- **WebSocket vs SSE — khi nào chọn cái nào?**

  > | | SSE | WebSocket |
  > |---|---|---|
  > | Hướng | server → client | hai chiều |
  > | Giao thức | HTTP thường (`text/event-stream`), qua mọi proxy/CDN | Upgrade riêng, proxy phải hỗ trợ |
  > | Reconnect | trình duyệt tự làm (`EventSource`), có `Last-Event-ID` để resume | tự viết (backoff + jitter) |
  > | Phát hiện peer chết | chỉ khi ghi lỗi (TCP có thể mất vài phút) | ping/pong ở tầng giao thức |
  > | Header auth | `EventSource` không gửi được `Authorization` | gửi được lúc handshake (hoặc token trong message đầu) |
  > | Giới hạn | HTTP/1.1: 6 kết nối/domain/trình duyệt (HTTP/2 hết vấn đề) | không |
  > | Binary | không (text) | có |
  >
  > **Chọn SSE** khi chỉ cần đẩy một chiều, muốn đơn giản tối đa, cần đi qua proxy "khó tính", và tận dụng reconnect + resume sẵn có của
  > trình duyệt (feed thông báo, tiến độ job, giá cổ phiếu cho dashboard).
  > **Chọn WebSocket** khi cần hai chiều (chat, game, collaborative editing), cần binary, hoặc cần phát hiện kết nối chết nhanh để giải phóng
  > tài nguyên ở số lượng kết nối lớn.
  >
  > Seat map thực ra là một chiều — SSE cũng làm được. Ở đây chọn WebSocket vì: ping/pong phát hiện client chết trong ~30s (quan trọng khi
  > giữ 10k kết nối), close code nói rõ lý do (1001 → nối replica khác), và để mở đường cho việc client đăng ký nhiều event / nhận trạng thái
  > order trên cùng một kết nối. Cái giá là tự làm reconnect; giao thức "chờ `subscribed` → tải snapshot → merge theo `version`" thay cho
  > `Last-Event-ID` (vốn khó làm đúng khi có nhiều replica, mỗi replica đọc Kafka từ một vị trí khác nhau).

---

## Phase 6 — Observability & Performance (~1 tuần)

- [x] OTel SDK: traces (OTLP/HTTP → Tempo khi có `OTEL_EXPORTER_OTLP_ENDPOINT`, sampler/resource bằng biến `OTEL_*` chuẩn), metrics (giữ Prometheus client, thêm **exemplar** `trace_id`), logs JSON có `trace_id`/`span_id` — [ADR-0015](adr/0015-observability-otel-traces-prometheus-slo.md)
- [x] Trace xuyên suốt HTTP → Kafka → gRPC: span HTTP (tên theo route), SQL (`pg <tên query sqlc>`, `pg pool.acquire`), Valkey, outbox `publish` (dài bằng thời gian chờ trong outbox), Kafka consume, gRPC client/server (`otelgrpc`), bank (`otelhttp`, cả mockbank), realtime `fanout`
- [x] RED metrics cho mỗi service: booking-api `http_server_requests_total{method,route,code}` + `http_server_request_duration_seconds` (mới, admin port `:9095`); payment gRPC; worker (Kafka, outbox, saga); realtime
- [x] Định nghĩa **SLO** + alert theo burn rate: 3 SLO (booking availability 99,9 %, booking latency 99 % < 500 ms, payment availability 99,9 %), multi-window multi-burn-rate (14,4/6 → page, 3/1 → ticket), unit test bằng `promtool` (`make rules-test`)
- [x] Dashboard Grafana "Ticket booking — RED" (provision sẵn: SLO burn rate, error budget, RED từng service, exemplar → Tempo, async, Go runtime) + service graph từ Tempo — `make obs-up`
- [x] `pprof` endpoint (chỉ trên admin port, `pkg/admin` dùng chung cho mọi process) + `go test -bench` (`make bench`, `make benchstat`)
- [x] Tối ưu 1 điểm nóng, ghi số trước/sau vào ADR: relay outbox thức dậy bằng **LISTEN/NOTIFY** thay vì chờ poll — checkout p50 **204 → 35 ms**, p99 **418 → 60 ms**, tải DB lúc rảnh của relay booking giảm 3 lần — [ADR-0016](adr/0016-outbox-relay-listen-notify.md)
- [x] Cập nhật documentation (`README.md`, `docs/`) theo thay đổi của phase — mới: [`docs/observability.md`](observability.md)

**Xong khi:** từ 1 request chậm, lần ra được span gây chậm trong Grafana. ✅
- Chạy thật (`make obs-up`, đủ 6 process gửi span tới Tempo): một transaction khác giữ khoá dòng của một ghế 3 s → `POST /v1/orders`
  cho ghế đó mất **2,33 s**. Exemplar trên `http_server_request_duration_seconds{route="/v1/orders"}` mang `trace_id=fc336a…` →
  trace trong Tempo: `POST /v1/orders` 2331 ms, trong đó **`pg HoldSeatsConditional` 2323 ms** — span gây chậm thấy ngay
  (từng bước: [observability.md › From a slow request to the slow span](observability.md#from-a-slow-request-to-the-slow-span)).
- Tự động: `TestRequestIsTracedAndMeasured` (booking e2e) — histogram có exemplar mang đúng trace ID của request, trace có span request
  đặt tên theo route và các span SQL là con của nó; `TestCheckoutThroughKafka` — span consume là con của span publish;
  `TestTraceCrossesGRPCAndBank` (payment e2e) — client → server gRPC → bank → mockbank trong một trace.

**Tự hỏi:**
- **Vì sao không gắn `user_id` làm label metric?**

  > Vì mỗi tổ hợp giá trị label là **một time series riêng**, sống trong RAM của Prometheus (index + chunk đang ghi, cỡ vài KB/series)
  > và trong mọi truy vấn. `http_server_request_duration_seconds` có 11 bucket + `_sum` + `_count` = 13 series cho mỗi tổ hợp
  > `{method, route}`. Thêm `user_id` với 100 000 người dùng: 13 × số route × 100 000 → hàng chục triệu series. Prometheus hết bộ nhớ,
  > query chậm, Grafana Cloud free (10k series) vượt hạn mức ngay. Đó là "cardinality explosion"; nó xảy ra âm thầm khi lượng người
  > dùng tăng, nghĩa là đúng lúc hệ thống đang bận nhất.
  >
  > Quy tắc đang áp dụng trong code: label chỉ lấy từ **tập nhỏ, cố định, biết trước** — method, route *pattern* (`/v1/orders/{id}`,
  > không phải path thật; route lạ → `unmatched`), status code, topic, outcome. Test `TestRequestIsTracedAndMeasured` khẳng định
  > path parameter không bao giờ thành label.
  >
  > Câu hỏi "user X gặp chuyện gì?" thuộc về **trace và log**, nơi giá trị nhiều/không giới hạn là bình thường: span có attribute,
  > log có `user_id` + `trace_id`, và exemplar nối từ metric (tổng hợp) xuống đúng một request (chi tiết). Metrics trả lời "có vấn đề
  > không, ở đâu, lớn cỡ nào"; trace/log trả lời "vì sao, với ai". Nếu thật cần số liệu theo khách hàng (billing, top tenant), dùng
  > label có số giá trị *chặn trên* (plan: free/pro) hoặc đưa vào hệ phân tích (ClickHouse/BigQuery), không phải Prometheus.

- **Head sampling vs tail sampling?**

  > **Head sampling**: quyết định giữ/bỏ trace **ngay khi bắt đầu** (ở span gốc), rồi truyền quyết định đó trong `traceparent`
  > (cờ `sampled`) để mọi service làm theo. Đây là thứ đang dùng: `OTEL_TRACES_SAMPLER=parentbased_traceidratio`,
  > `OTEL_TRACES_SAMPLER_ARG=0.1` → giữ 10 %, service con theo quyết định của cha nên trace không bao giờ bị cụt giữa chừng.
  > ✅ Rẻ: trace bị bỏ thì gần như không tốn gì (span không ghi, không gửi); không cần thành phần thêm.
  > ❌ Mù: lúc bắt đầu chưa biết request sẽ lỗi hay chậm — 10 % giữ lại chủ yếu là request bình thường, còn **trace của request
  > chậm hiếm gặp (p99.9) hay lỗi thì 90 % bị vứt**, đúng loại cần nhất khi điều tra.
  >
  > **Tail sampling**: giữ **mọi** span tới khi trace kết thúc, *rồi* mới quyết định dựa trên toàn bộ trace — giữ 100 % trace có lỗi,
  > 100 % trace chậm hơn 500 ms, 1 % phần còn lại. Làm ở OTel Collector (`tailsamplingprocessor`), không làm được trong app vì một
  > trace trải qua nhiều process.
  > ✅ Giữ đúng thứ đáng giữ, bỏ được 95 %+ dung lượng mà không mất trace quan trọng.
  > ❌ Tốn: Collector phải đệm mọi span trong cửa sổ chờ (vài chục giây) → RAM; mọi span của một trace phải tới **cùng một** Collector
  > (cần load-balancing exporter theo trace ID); "trace kết thúc" chỉ là đoán bằng timeout — span đến muộn (consumer Kafka chạy sau
  > vài giây, như saga ở đây) có thể lỡ quyết định.
  >
  > Thực tế thường **kết hợp**: head sampling ở mức vừa phải để chặn chi phí ngay tại app, tail sampling ở Collector để chắc chắn giữ
  > lỗi/chậm. Với dự án này: local giữ 100 % (`parentbased_always_on`); trên k8s/Grafana Cloud free (giới hạn GB trace/tháng) dự kiến
  > head 10–20 % + Collector tail policy "lỗi hoặc > 500 ms thì giữ". Exemplar vẫn trỏ tới trace thật vì `tracing.Observe` chỉ gắn
  > exemplar khi span **được sample** — đồ thị không có chấm dẫn tới trace đã bị bỏ.

---

## Phase 7 — Docker & Kubernetes local (~1–2 tuần)

- [x] Dockerfile multi-stage, `CGO_ENABLED=0`, distroless/static, **nonroot**, read-only FS — một image/service chứa mọi command (`/app/api|worker|migrate|mockbank`), base image pin theo digest; realtime 24 MB, payment 79 MB, booking 82 MB — [ADR-0017](adr/0017-kubernetes-local-platform.md)
- [x] Build bằng buildx cho `linux/amd64` (`make k8s-images`); Dockerfile cross-compile từ `$BUILDPLATFORM` nên `--platform linux/arm64` build được không cần QEMU
- [x] Cluster local bằng **kind** (3 node, **Calico** — kindnet để lọt egress) + **Tilt** (`make tilt-up`; `make k8s-deploy` làm y hệt không cần Tilt)
- [x] Kustomize `base` + `overlays/local` (+ `data/local` cho dịch vụ dữ liệu); `configMapGenerator` → đổi config là pod tự roll
- [x] Probes (startup/liveness `/healthz`, readiness `/readyz` **gắn với schema**), requests/limits (không limit CPU, `GOMEMLIMIT` từ memory limit), HPA (booking-api CPU, realtime memory+CPU), PDB, **NetworkPolicy** default-deny ingress+egress (`make k8s-netpol-check` 13/13), securityContext + Pod Security `restricted`
- [x] Migration chạy bằng Job (`/app/migrate`: goose + advisory lock, chờ DB); pod mới không Ready tới khi schema đủ version
- [x] Graceful shutdown khớp `terminationGracePeriodSeconds` + `preStop` (`sleep` native 5s → `Connection: close` 2s → `Shutdown` 20s ≤ 30s); gRPC qua headless Service + round_robin
- [x] Postgres bằng **CloudNativePG** (operator 1.30, role + database riêng mỗi service, TLS), Redpanda bằng Helm chart 26.3.1
- [x] Cập nhật documentation (`README.md`, `docs/`) theo thay đổi của phase — mới: [`docs/kubernetes.md`](kubernetes.md) (thiết kế), [`docs/deployment.md`](deployment.md) (runbook từng bước, gồm cả compose và observability)

**Xong khi:** `tilt up` dựng toàn bộ hệ thống trong kind, rolling update không rớt request. ✅ (kèm một điểm mở — xem dưới)
- `tilt ci` từ cluster trống tới mọi workload healthy: **3 phút 33 giây** (operator, Redpanda, PostgreSQL, 3 image, 2 migration,
  6 Deployment). Smoke test qua NodePort 30080: đăng ký → đặt vé → confirm → Kafka → payment → mockbank → `confirmed`.
- `make k8s-rollout-test` (20 client keep-alive ~2 000 req/s, tắt retry tự động của Go để không che lỗi):
  không preStop → **38 và 23** request lỗi mỗi lần rollout (`connection reset`, `EOF`); preStop + `Connection: close` → **0 lỗi do
  shutdown** qua 20+ lần chạy. Còn timeout 2s hiếm (~1/40 000, khoảng nửa số lần chạy) đúng lúc rollout kết thúc — đã loại trừ
  NetworkPolicy, conntrack, pool DB lạnh; nguyên nhân chưa rõ, đo lại trên cluster thật ở Phase 9
  ([kubernetes.md › Zero-downtime rollouts](kubernetes.md#zero-downtime-rollouts--measured)).

**Tự hỏi:**
- **Liveness khác readiness? Vì sao liveness không nên check DB?**

  > Hai probe trả lời hai câu hỏi khác nhau và kubelet phản ứng khác nhau:
  >
  > | | Câu hỏi | Fail thì |
  > |---|---|---|
  > | **liveness** | "Process có bị treo không, khởi động lại có giúp gì không?" | kubelet **giết container** và khởi động lại |
  > | **readiness** | "Lúc này có nên gửi traffic vào không?" | pod bị **rút khỏi endpoints** của Service, không bị giết |
  > | startup | "Đã khởi động xong chưa?" | chặn liveness tới khi pass (app khởi động chậm không bị giết oan) |
  >
  > Liveness check DB thì một sự cố DB (hay chỉ một lần failover 10 giây) làm **mọi** pod fail liveness cùng lúc → kubelet restart tất
  > cả → pod mới khởi động lại vẫn không thấy DB → restart tiếp (CrashLoopBackOff với back-off tới 5 phút). Khi DB trở lại, hệ thống vẫn
  > đang nằm trong back-off — sự cố 10 giây thành sự cố vài phút, và mất luôn những gì không phụ thuộc DB (ví dụ realtime phục vụ
  > WebSocket, health endpoint, metrics để debug). Restart không chữa được DB hỏng; nó chỉ nhân sự cố lên. Đó là cascading failure.
  >
  > Vì thế ở đây: liveness = `/healthz` chỉ trả 204 nếu goroutine HTTP còn chạy (process không deadlock); readiness = `/readyz` kiểm
  > tra DB **và schema**, Kafka, Valkey (khi là dependency cứng) — DB chết thì pod thôi nhận traffic nhưng vẫn sống, DB trở lại là
  > Ready ngay. Readiness còn dùng cho shutdown (`/readyz` 503 khi đang tắt) và cho rollout (pod mới không Ready tới khi migration
  > chạy xong). Một lưu ý ngược lại: readiness phụ thuộc DB nghĩa là DB chết thì *mọi* pod unready → Service không còn endpoint →
  > client nhận connection refused thay vì 503 có nội dung. Chấp nhận được ở đây; nơi nào cần trả lỗi đẹp (ví dụ trang bảo trì) thì
  > để readiness chỉ kiểm tra thứ của riêng pod.

- **Vì sao pod nhận SIGTERM nhưng vẫn nhận traffic vài giây?**

  > Vì xoá một pod là **hai việc song song, không có thứ tự**:
  > 1. kubelet trên node chạy `preStop` rồi gửi SIGTERM cho container;
  > 2. EndpointSlice controller gỡ pod khỏi endpoints của Service → **mỗi** kube-proxy trên **mỗi** node nhận thay đổi qua watch rồi viết
  >    lại iptables/IPVS; ingress controller, load balancer của cloud, CoreDNS (headless)… cũng cập nhật theo nhịp riêng của chúng.
  >
  > Việc (2) mất từ vài trăm ms tới vài giây (cluster lớn, kube-proxy bận, LB ngoài cluster còn lâu hơn). Trong khoảng đó các node khác
  > vẫn gửi kết nối **mới** tới pod đã nhận SIGTERM. Nếu app đóng listener ngay khi nhận SIGTERM → `connection refused`/reset. Ngoài
  > ra kết nối keep-alive **đã có** không bị kube-proxy cân bằng lại: client vẫn dùng chúng tới khi chúng bị đóng.
  >
  > Cách xử lý ở đây (đo được: 38/23 lỗi → 0):
  > - `preStop: sleep 5s` — trì hoãn SIGTERM để việc (2) kịp lan ra mọi nơi; app vẫn phục vụ bình thường.
  > - Sau SIGTERM, booking-api giữ `HTTP_SHUTDOWN_DELAY` 2s, `/readyz` trả 503 và **mọi response kèm `Connection: close`** — client đang
  >   giữ kết nối keep-alive tự đóng và mở kết nối mới tới pod khác (nếu để `Shutdown` đóng kết nối rảnh từ phía server thì client nào
  >   vừa gửi request trên đó sẽ nhận `EOF`).
  > - `Shutdown` chờ request đang chạy (tối đa 20s), rồi thoát.
  > - `terminationGracePeriodSeconds: 30` ≥ 5 + 2 + 20, nếu không kubelet SIGKILL giữa chừng.
  > - gRPC: `GracefulStop` gửi GOAWAY, client chuyển sang pod khác; WebSocket: close 1001, client nối lại replica khác.

---

## Phase 8 — CI với GitHub Actions (~1 tuần)

Mọi bước gọi `make` (tool pin trong `./bin`) → `make ci` ở local = đúng những gì PR chạy. Thiết kế: [`docs/ci-cd.md`](ci-cd.md),
quyết định: [ADR-0018](adr/0018-ci-cd-supply-chain.md), các bước làm lại: [`docs/deployment.md` › H](deployment.md#h-cicd-github-actions).

**`ci.yml` — Pull Request**
- [x] Path filter: chỉ chạy job cho service thay đổi — `.github/scripts/changes.sh` (script trong repo, không dùng action bên thứ ba), tự thêm module **phụ thuộc** (đổi `pkg` → test lại mọi service); đổi Makefile/workflow/go.work → chạy tất cả
- [x] `golangci-lint` (+ `mod-check`: `go.mod` phải tidy khi build ngoài workspace)
- [x] `go test -race -coverprofile` (artifact `coverage-<module>`; integration/e2e dùng testcontainers trên runner)
- [x] `govulncheck` — chạy với `GOWORK=off` (kiểm tra đúng phiên bản được ship; ở chế độ workspace nó **bỏ sót** lỗ hổng — tìm ra khi test cổng)
- [x] `buf lint` + `buf breaking` so với `main` (+ code sinh trong `gen/go` phải khớp)
- [x] `hadolint` + `kubeconform` (`-strict`, mọi kustomization, kèm schema CRD CloudNativePG; + actionlint/shellcheck cho chính workflow)
- [x] Build image (không push) + **Trivy** scan (chặn HIGH/CRITICAL đã có bản vá)

**`release.yml` — merge vào `main`**
- [x] Build image `linux/amd64`, push GHCR, tag = **git SHA** — chạy sau khi `ci` xanh trên chính commit đó (`workflow_run`); chỉ service thay đổi **so với commit production đang chạy** (lần release bị huỷ/chưa duyệt được gom vào lần sau)
- [x] SBOM (syft, SPDX) — gắn vào image dưới dạng attestation đã ký
- [x] Ký image bằng **cosign keyless** (GitHub OIDC), ký theo digest
- [x] Cập nhật image tag trong `deploy/k8s/overlays/prod` và commit — `kustomize edit set image` (tag + digest), sau `cosign verify`, qua environment `prod`, bằng deploy key; không bao giờ promote lùi

**Hygiene**
- [x] `permissions:` tối thiểu cho từng workflow (`{}` ở đầu file, từng job xin riêng)
- [x] Pin action theo commit SHA (+ Dependabot cập nhật hàng tuần)
- [x] Cache Go modules / build cache (+ `./bin`, layer Docker `type=gha`, DB Trivy)
- [ ] Branch protection: bắt buộc CI xanh mới merge — **đã chuẩn bị**, cần chạy `.github/setup/github-setup.sh` trên GitHub. Hai chế độ: `MODE=direct` (mặc định — vẫn push thẳng vào `main`, CI chạy mỗi lần push, **chỉ commit có CI xanh mới được release**) hoặc `MODE=pr` (bắt buộc PR + `ci-ok`) — [ci-cd.md › Two ways to protect main](ci-cd.md#two-ways-to-protect-main)
- [ ] GitHub Environment `prod` có required reviewer — **đã chuẩn bị** trong cùng script
- [x] Cập nhật documentation (`README.md`, `docs/`) theo thay đổi của phase — mới: [`docs/ci-cd.md`](ci-cd.md), runbook phần H

**Xong khi:** PR đỏ khi lint/test/vuln fail; merge vào main tự tạo image đã ký. ⏳ Kiểm chứng ở local, chờ chạy lần đầu trên GitHub.
- Local: `make ci` xanh từ đầu đến cuối. Từng cổng được cố tình làm hỏng trong worktree tạm và đều đỏ: lint, test, govulncheck
  (GO-2021-0113), mod-check, buf breaking, Trivy (`alpine:3.10` → CRITICAL), kubeconform (`readinesProbe`, CRD sai kiểu).
- Logic release mô phỏng trong worktree: không đổi → không build; release bị huỷ → lần sau gom lại; đổi `pkg` → cả 3 service;
  lần chạy cũ không ghi đè prod mới hơn.
- Còn lại (cần GitHub): push, chạy `github-setup.sh`, release đầu tiên, PR thử đỏ — [deployment.md › H1](deployment.md#h1-one-time-setup).

**Tự hỏi:**
- **Vì sao CI không giữ kubeconfig (push vs pull GitOps)?**

  > **Push** (CI chạy `kubectl apply`) nghĩa là CI phải giữ credential có quyền ghi vào cluster. Khi đó mọi thứ chạy trong CI đều có
  > thể dùng credential đó: mọi action bên thứ ba (chỉ cần một action bị chiếm tag, như vụ `tj-actions/changed-files` năm 2025), mọi
  > dependency được tải trong lúc build, mọi người sửa được workflow. Lộ CI = lộ cluster. Cluster còn phải mở API server ra internet cho
  > runner của GitHub gọi vào — với cluster ở nhà (Phase 9) là điều không muốn.
  >
  > **Pull** (GitOps): CI chỉ ghi *trạng thái mong muốn* vào git (`overlays/prod`: image nào, digest nào). Một agent **trong** cluster
  > (Argo CD) kéo repo về và tự áp dụng. Credential của cluster không bao giờ rời cluster; agent chỉ cần quyền *đọc* repo; API server
  > không cần mở ra ngoài.
  >
  > Lợi ích kèm theo:
  > - git là nguồn sự thật: `git log deploy/k8s/overlays/prod` là lịch sử deploy, rollback = `git revert`;
  > - agent liên tục so cluster với git, nên ai `kubectl edit` tay sẽ bị phát hiện (drift) và đưa về đúng;
  > - quyền deploy = quyền merge vào `main` (có review, có CI xanh).
  >
  > Ở đây còn thêm một lớp: commit promote chỉ được ghi sau khi `cosign verify` xác nhận image do đúng workflow này ký, và sau khi người
  > duyệt bấm approve environment `prod`.

- **Vì sao không dùng tag `latest`?**

  > `latest` không phải "bản mới nhất". Nó chỉ là tên mặc định khi không ghi tag, và có thể trỏ sang image khác bất cứ lúc nào. Hậu quả:
  > - **Không biết đang chạy gì.** Hai pod cùng `image: x:latest` có thể chạy hai bản khác nhau (node A pull hôm qua, node B pull hôm
  >   nay). Không truy được về commit nào, nên không debug, không đối chiếu được.
  > - **Không có deploy.** Đổi nội dung `latest` không làm thay đổi manifest, nên Kubernetes không rollout và Argo CD không thấy khác biệt.
  >   Phải restart tay mới chạy bản mới.
  > - **Không rollback được.** "Bản trước" của `latest` không còn tên để quay về.
  > - **Không bảo mật.** Ai push được vào registry là thay được code đang chạy mà không để lại dấu vết trong git. Chữ ký gắn với
  >   digest, không gắn với cái tên có thể dời đi.
  > - `imagePullPolicy` mặc định là `Always` với `latest`: mỗi lần pod khởi động đều phụ thuộc registry.
  >
  > Ở đây: tag = **git SHA đầy đủ** (người đọc biết commit nào) và manifest ghi thêm **digest** (`…:<sha>@sha256:…`). Digest là
  > hash nội dung, nên không ai đổi được bytes mà giữ nguyên digest. Cluster kéo theo digest; chữ ký cosign cũng ký theo digest. Base
  > image trong Dockerfile cũng pin theo digest vì cùng lý do.

---

## Phase 9 — Hạ tầng & CD lên k3s máy nhà (~2 tuần)

Thiết kế: [`docs/kubernetes.md` › Production](kubernetes.md#production-k3s--argo-cd), quyết định:
[ADR-0019](adr/0019-production-gitops-home-k3s.md), các bước làm (kể cả **mọi bước Cloudflare làm tay** và cách tắt hết):
[`docs/deployment.md` › I](deployment.md#i-production-k3s-at-home-argo-cd-cloudflare-tunnel) và [› F](deployment.md#f-shut-everything-down-by-phase).

Quy ước: **[x]** = đã có trong repo và đã chạy được trong buổi tập dượt trên kind (Argo CD + S3 thay R2, 2026-12-03); **[ ] 🖐** = đã
sẵn script/docs, chờ bạn làm trên máy thật hoặc trong dashboard (bước runbook ghi kèm).

**Chuẩn bị máy host**
- [ ] 🖐 Tắt suspend/hibernate, tự bật lại sau mất điện — `deploy/k3s/host-setup.sh` (mask sleep targets) + BIOS/GNOME (I1)
- [ ] 🖐 `ufw`: deny incoming mặc định, SSH chỉ từ LAN, cho phép mạng pod/service của k3s — `host-setup.sh` (I1)
- [x] Kiểm tra xung đột port 80/443/6443 — đã khảo sát (chỉ đọc): nginx giữ 80, k3s có sẵn bật ServiceLB (sẽ tranh 80/443), API nghe
  mọi interface; một `cloudflared.service` của việc khác. Xử lý: tắt ServiceLB, Traefik ClusterIP, ufw chặn 6443 từ ngoài; không đụng tới
  nginx và tunnel kia

**IaC (OpenTofu — chỉ phần Cloudflare)** → **đổi thành làm tay theo docs** (bạn chọn: không tự động gì trên tài khoản Cloudflare thật)
- [ ] 🖐 Cloudflare Tunnel + DNS records `api`, `ws`, `argocd` — I3 (DNS tự tạo theo public hostname của tunnel)
- [ ] 🖐 Cloudflare Access policy cho `argocd.` — I7.1
- [ ] 🖐 R2 bucket `ticket-booking-backups` + token chỉ cho bucket đó — I4
- [x] ~~State backend trên R2~~ — không cần: không có OpenTofu

**Cluster**
- [ ] 🖐 k3s single node pin `v1.37.3+k3s1` — `deploy/k3s/config.yaml` (`disable: servicelb`, `write-kubeconfig-mode: 0600`,
  `system-reserved` 2 CPU/6 GiB, `kube-reserved` 0.5 CPU/1 GiB, eviction, `secrets-encryption`) + `install.sh` (I2)
- [ ] 🖐 API server không public — không port-forward trên router + ufw chặn 6443 từ ngoài máy (I1)
- [x] Namespace + ResourceQuota/LimitRange: `infra` (`deploy/platform/namespaces`), `ticket-booking` (`overlays/prod/limits.yaml`),
  `ticket-booking-data` (`data/prod/limits.yaml`). Không làm `staging`: một máy, quota đã tính cho prod + desktop
- [x] Tách kubeconfig k3s/kind: context `k3s-home` (install.sh gộp vào `~/.kube/config`, giữ `kind-*`); mọi target production truyền
  `--context k3s-home`, không dùng context hiện hành
- [x] Bootstrap **Argo CD** v3.6.4 (`make argocd-bootstrap`), app-of-apps `deploy/argocd/root.yaml` → `deploy/argocd/apps`, Argo CD tự
  quản lý chính nó; sync wave + health Lua cho `Application`
- [x] `ApplicationSet` `workloads` → `data` (`deploy/k8s/data/prod`) và `services` (`deploy/k8s/overlays/prod`)
- [x] **Sealed Secrets** 0.41.2 — `make seal-secrets` (sinh ngẫu nhiên mật khẩu/khoá, hỏi token bên ngoài), `make sealed-secrets-key-backup`;
  tập dượt: 7 secret seal → controller giải mã → service chạy; dựng lại cluster bằng key backup → giải mã được secret cũ trong git
- [x] CloudNativePG + backup lên R2 (plugin barman-cloud v0.16.0 + cert-manager v1.21.3; WAL liên tục + base backup 03:00, giữ 14 ngày)
  → **restore thử**: `make pg-restore-test` PASS, 54 s, mọi bảng khớp. Trên R2 thật: 🖐 I8
- [x] Redpanda (chart 26.3.1), Valkey, OTel Collector contrib 0.166.0 → Grafana Cloud (collector: 🖐 cần token Grafana Cloud, I5)

**Expose ra internet**
- [x] `cloudflared` Deployment 2 replica + PDB, namespace `infra`, token từ SealedSecret — 🖐 tạo tunnel I3, chưa chạy thật
- [x] `api.<domain>` → Traefik → booking-api; `ws.<domain>` → realtime (`overlays/prod/ingress.yaml`; `make prod-config DOMAIN=…`)
- [ ] 🖐 `argocd.<domain>` → Cloudflare Access (Ingress đã có trong `deploy/argocd/bootstrap`; policy làm tay I7.1)
- [ ] 🖐 WAF custom rule (chỉ path của API) + rate limit `/v1/auth/` — I7.3–4
- [ ] (Tuỳ chọn) Frontend trên Cloudflare Pages — chưa có frontend; origin `app.<domain>` đã nằm trong `WS_ALLOWED_ORIGINS`
- [x] Cập nhật documentation: runbook phần I (production) + phần F viết lại (**tắt hết hạ tầng theo từng phase**, kể cả GitHub,
  Cloudflare, Grafana Cloud, host), `kubernetes.md` › Production, ADR-0019

**Xong khi:** merge PR → vài phút sau prod tự cập nhật, không thao tác tay; đã restore DB thành công 1 lần.
- Tập dượt: commit kiểu job promote → pod mới sau **3 phút 32 giây**, không thao tác tay ✅; restore DB thành công (restore test + dựng lại
  toàn bộ) ✅.
- Trên production thật: chờ bạn làm I1–I8 — đánh dấu Phase 9 ☑ khi `make prod-status` xanh và `make pg-restore-test` PASS với R2.

**Tự hỏi:**
- **Nếu ổ cứng máy nhà hỏng, dựng lại toàn bộ hệ thống từ Git + R2 mất bao lâu? (đo thật)**

  > Đo trên kind (2026-12-03), mô phỏng đúng thứ tự runbook I9:
  >
  > - Xoá hẳn cluster. Kho S3 nằm **ngoài** cluster như R2.
  > - Bật component `disaster-recovery` trong git, tạo cluster mới, khôi phục key Sealed Secrets từ file backup, `make argocd-bootstrap`.
  >
  > | Mốc | Thời điểm |
  > |---|---|
  > | cluster tạo xong | 11 s |
  > | image nạp xong | 36 s |
  > | Argo CD chạy | 1 phút 59 s |
  > | **mọi Application Synced/Healthy** | **7 phút 51 s** |
  >
  > Postgres được khôi phục từ base backup + WAL, **kể cả một dòng ghi sau base backup cuối**. 2000 ghế, 2 venue đều khớp.
  >
  > Trên máy thật còn phải cộng:
  > - cài lại OS: ~30 phút;
  > - `host-setup.sh` + `install.sh`: ~10 phút;
  > - kéo image từ GHCR thay cho `kind load`: vài phút.
  >
  > Tổng cộng **khoảng 1 giờ**, phần lớn là cài OS. Phần cluster gần như không cần nghĩ, vì mọi thứ nằm trong git.
  >
  > Hai thứ quyết định con số này:
  > - **File key Sealed Secrets**: thiếu nó, phải seal lại mọi secret và tạo lại token.
  > - **Bản ghi bước I9 trong runbook**: lúc hoảng loạn không phải tự nghĩ ra thứ tự.
  >
  > Dữ liệu mất tối đa ~5 phút: WAL chưa kịp archive (`archive_timeout`).

- **Secret nằm ở đâu, ai giải mã được? Mất private key của Sealed Secrets thì sao?**

  > | Nơi | Dạng | Ai đọc được |
  > |---|---|---|
  > | git (`*/secrets/*.yaml`) | SealedSecret: mã hoá bằng public key của cluster, gắn với tên + namespace | chỉ controller có private key |
  > | etcd/SQLite của k3s | Secret thường, **mã hoá lúc lưu** (`secrets-encryption`, khoá trên đĩa máy) | API server; ai có quyền `get secrets` |
  > | trong pod | biến môi trường | process trong container (và ai `exec` được vào pod) |
  > | password manager của bạn | token Cloudflare/R2/Grafana gốc + file private key backup | bạn |
  >
  > Vì vậy repo public vẫn an toàn: thứ duy nhất giải mã được file trong git là private key. Key đó nằm trong cluster và trong bản
  > backup offline của bạn. Mật khẩu DB và khoá JWT được sinh ngẫu nhiên lúc seal, không ai nhìn thấy, kể cả bạn.
  >
  > Mất private key (và không có backup):
  > - Mọi SealedSecret trong git thành rác.
  > - Cluster mới sinh key mới, nên các secret không giải mã được. Pod đứng ở `CreateContainerConfigError`.
  >
  > Cách cứu: `make seal-secrets` lại từ đầu.
  > - Token bên ngoài: lấy lại từ password manager, hoặc tạo mới trong dashboard.
  > - Mật khẩu DB mới: CNPG đặt lại cho role (managed role), nên service vẫn đăng nhập được vào DB khôi phục từ R2.
  > - Khoá JWT mới: mọi người phải đăng nhập lại.
  >
  > Tức là **không mất dữ liệu**, chỉ mất thời gian. Ngược lại, lộ private key nghĩa là mọi secret từng nằm trong lịch sử git đều đọc
  > được. Khi đó phải xoay **toàn bộ** token và mật khẩu, không chỉ đổi key. Do đó:
  > - backup key **offline**, không bao giờ để trong git hay cloud drive dạng rõ;
  > - làm lại hằng tháng, vì controller thêm key mới mỗi 30 ngày.

- **Vì sao Tunnel an toàn hơn port-forward trên router?**

  > Port-forward mở **inbound** 80/443 từ internet thẳng vào máy nhà:
  > - IP nhà lộ trong DNS.
  > - Mọi máy quét trên internet chạm được tới Traefik/nginx và kernel của máy.
  > - Một lỗi trong bất kỳ thứ gì đang nghe port đó là đường vào mạng LAN.
  > - DDoS đánh thẳng vào đường truyền nhà.
  > - IP động thì phải tự lo DDNS; chứng chỉ TLS cũng phải tự gia hạn.
  >
  > Với Tunnel, `cloudflared` **gọi ra** Cloudflare (outbound 7844), router không mở gì, ufw deny incoming vẫn giữ nguyên:
  > - Không ai biết IP nhà.
  > - Mọi request phải đi qua edge của Cloudflare trước: TLS, WAF, rate limit, chống DDoS, và **Access** (đăng nhập trước khi request
  >   chạm tới Argo CD).
  > - Chỉ những hostname đã khai báo trong tunnel mới tới được cluster.
  > - Ngắt bằng một nút: xoá public hostname hoặc tunnel.
  >
  > Cái giá:
  > - Tin Cloudflare: họ thấy plaintext vì TLS kết thúc ở edge.
  > - Phụ thuộc vào dịch vụ của họ.
  > - Token tunnel là bí mật quan trọng: ai có nó thì chạy được connector thay bạn. Vì vậy nó được seal, và xoay bằng *Refresh token*.

---

## Phase 10 — Hardening & Showcase (~1 tuần)

Kết quả và lý do: [`docs/kubernetes.md` › Chaos and load](kubernetes.md#chaos-and-load-in-the-cluster),
[`docs/runbooks.md`](runbooks.md), [`docs/docker.md`](docker.md), quyết định: [ADR-0020](adr/0020-hardening-from-chaos.md). Các bước:
[`docs/deployment.md` › J](deployment.md#j-everything-in-containers-demo-chaos-and-load-tests), tắt: [› F10](deployment.md#f10-containers-demo-and-tests-phase-10).

Quy ước như Phase 9: **[x]** = có trong repo và đã chạy (cluster kind riêng `tb-chaos`, 2026-12-03); **[ ] 🖐** = chờ production thật.

- [x] k6 nhắm prod: `loadtest/prod.js` + `make loadtest-prod` (đọc 20 req/s + đặt/huỷ đơn 2/s, ngưỡng p95, setup chậm để không dính
  rate limit của Cloudflare). Tập dượt trên kind: 7.951 request, 0 lỗi, p95 ≤ 17 ms
- [ ] 🖐 Chạy `make loadtest-prod` vào `https://api.<domain>` sau khi production chạy (J3)
- [x] Chaos: `loadtest/k8schaos` + `make k8s-chaos` — xoá pod payment giữa saga (40/40 confirmed, settle 35 s, ledger cân); xoá pod
  Postgres primary dưới tải (1 instance: Ready sau ~11 s, 0 write đã xác nhận bị mất). Tìm ra **2 bug thật**, đã sửa và kiểm lại:
  - 20 lượt đăng ký đồng thời làm booking-api **OOMKilled** (argon2id 19 MiB mỗi lần) → semaphore + 503
    (`PASSWORD_HASH_CONCURRENCY`); sau khi sửa: 150 lượt đồng thời, không restart
  - Sau failover, outbox relay **đứng nhiều phút** (pool ping và `LISTEN` treo trên TCP tới IP của pod đã chết) → `pkg/dbx`
    (ping timeout, keepalive, `TCP_USER_TIMEOUT`); trước: 2/4 lần đứng, sau: 0/7
- [ ] 🖐 (Tuỳ chọn) Chạy `make k8s-chaos` trên production (J3)
- [x] Runbooks: `docs/runbooks.md` — DB đầy, Kafka consumer lag/dead letter, cert/tunnel down, outbox kẹt, Postgres primary down, backup
  hỏng; alert mới `OutboxStuck`, `KafkaDeadLetters`, `KafkaConsumerRetrying` (có unit test promtool) trỏ `runbook_url` về đó.
  🖐 Đưa rule lên Grafana Cloud (J4)
- [x] README: sơ đồ (mermaid), bảng kết quả đo kèm lệnh tái hiện, link ADR, demo GIF (`docs/assets/demo.gif`, `make demo-gif` bằng VHS
  trong Docker), chạy local bằng một lệnh (`make up && make app-up && make demo`, compose profile `app`)
- [x] Viết bài blog tổng kết: [`docs/blog/2026-12-tong-ket-ticket-booking.md`](blog/2026-12-tong-ket-ticket-booking.md) (tiếng Việt)
- [x] Cập nhật documentation: `docker.md` (mới), `runbooks.md` (mới), `kubernetes.md`, `deployment.md` (J, F10), `observability.md`,
  `configuration.md`, `development.md`, `getting-started.md`, `api.md` + OpenAPI (503 khi login quá tải), ADR-0020, bài blog

**Xong khi:** người lạ đọc README hiểu hệ thống trong 5 phút và chạy được local.
- Kiểm chứng: bản copy sạch của repo (không `bin/`, không `.env`, không Go) → `make up && make app-up && make demo` chạy trọn: một người
  mua 201, người kia 409, đơn `confirmed` sau ~0,3–0,5 s. README mở đầu bằng GIF đó, sơ đồ, 3 lệnh, bảng kết quả đo.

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
