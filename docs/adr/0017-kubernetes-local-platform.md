# ADR-0017: Nền tảng Kubernetes local — kind + Calico + Tilt, Kustomize base/overlay, operator cho dữ liệu, rollout không rớt request

- **Status:** Accepted
- **Date:** 2026-12-03
- **Deciders:** huydevct

## Context

Tới Phase 6 hệ thống có 6 process và 3 dịch vụ dữ liệu, chạy bằng `make run` + docker compose. Phase 9 sẽ deploy lên một cluster
Kubernetes thật (free tier). Phase 7 cần:

- Một cluster local giống production đủ để các vấn đề của Kubernetes lộ ra **trên laptop** chứ không phải lúc deploy: thứ tự
  migration ↔ rollout, probe, graceful shutdown khi pod bị thay, NetworkPolicy, Pod Security, autoscaling.
- Manifest viết một lần, dùng cho cả local lẫn production.
- Vòng lặp dev nhanh: sửa code → pod mới trong vài giây.

## Options considered

### Cluster local
- **minikube**: ✅ nhiều addon. ❌ một VM/node, nặng hơn; nhiều node phức tạp hơn.
- **k3d** (k3s trong Docker): ✅ nhẹ, gần với k3s (ứng viên Phase 9). ❌ k3s thay một số thành phần chuẩn (Traefik, ServiceLB), dễ
  phụ thuộc vào thứ không có ở cluster khác.
- **kind**: ✅ Kubernetes "nguyên bản" (kubeadm), nhiều node trong Docker, pin được node image theo digest, là thứ dự án Kubernetes
  dùng để test chính nó; chạy được trong CI (Phase 8). ❌ Không có LoadBalancer/Ingress sẵn; CNI mặc định (kindnet) hạn chế (xem dưới).

### CNI: kindnet hay Calico?
Đã đo (probe pod mang label của từng workload): với kindnet, policy `default-deny` chặn đúng giữa các pod **nhưng pod vẫn ra được
internet (1.1.1.1:443) và API server (10.96.0.1:443)** — kindnet chỉ thực thi policy khi đích là pod. Một bài demo NetworkPolicy "trông
như chặn mà không chặn" còn tệ hơn không có. **Calico** thực thi cho mọi đích, giống CNI của cluster thật. Cái giá: thêm ~3 pod, node
`NotReady` tới khi Calico được cài (`make k8s-up` lo).

### Công cụ dev loop
- **Skaffold**: ✅ YAML, đơn giản. ❌ UI/thứ tự phụ thuộc giữa resource yếu hơn.
- **Tilt**: ✅ `resource_deps` diễn đạt đúng thứ tự (operator → database → migration → service), UI gom log theo resource, `tilt ci`
  dùng để kiểm tra tự động. ❌ Tiltfile là Starlark (thêm một ngôn ngữ).
- **Chỉ `kubectl apply`**: vẫn giữ (`make k8s-deploy`) — Tilt không được là cách duy nhất deploy.

### Đóng gói manifest
- **Helm chart riêng**: ✅ tham số hoá mạnh. ❌ template Go trong YAML khó đọc/khó review cho app của chính mình.
- **Kustomize base + overlays**: ✅ YAML thuần, `base` = điều mọi môi trường chung, `overlays/local|prod` = khác biệt; có sẵn trong kubectl;
  `configMapGenerator` gắn hash vào tên ConfigMap → đổi config là pod tự roll. Helm vẫn dùng cho **phần mềm của người khác**
  (CloudNativePG, Redpanda, metrics-server) — nơi chart do chính tác giả bảo trì.

### PostgreSQL
- **StatefulSet tự viết**: ❌ tự lo failover, backup, TLS, user/role — đúng thứ không nên tự làm.
- **Bitnami chart**: ❌ chỉ dựng pod, không quản lý vòng đời.
- **CloudNativePG** (operator): ✅ `Cluster` CR → pod, service `-rw/-ro`, TLS, role/database khai báo (`managed.roles`, `Database` CR),
  failover tự động, backup (sau này). Cùng manifest chạy local (1 instance) và production (3 instance).

### Redpanda
- **Helm chart chính thức** (chọn): 1 broker, tắt TLS/SASL/console cho local. Operator Redpanda mạnh hơn nhưng thừa cho 1 broker.

## Decision

1. **kind** 3 node (1 control plane + 2 worker, node image v1.35.8 pin theo digest), **Calico** thay kindnet, NodePort 30080/30085 qua
   `extraPortMappings` (đi qua kube-proxy như load balancer thật, khác `port-forward` chỉ gắn vào một pod).
2. **Image**: một image/service chứa mọi command (`/app/api|worker|migrate|mockbank`), multi-stage, `CGO_ENABLED=0`, distroless static
   **nonroot** (uid 65532), base image pin theo digest, buildx cross-compile (`$BUILDPLATFORM`), version qua `-ldflags`.
3. **Kustomize** `deploy/k8s/base` + `overlays/local`; dữ liệu ở `deploy/k8s/data/local` (namespace riêng `ticket-booking-data`);
   Helm cho add-on. **Tilt** điều phối; `make k8s-deploy` làm y hệt không cần Tilt.
4. **Bảo mật pod**: namespace app enforce Pod Security `restricted`; mọi container non-root, read-only FS, drop ALL capabilities,
   seccomp RuntimeDefault, không mount service account token. **NetworkPolicy** default-deny ingress + egress, mỗi kết nối một rule;
   `make k8s-netpol-check` kiểm tra 13 trường hợp (được phép / bị chặn).
5. **Tài nguyên**: request CPU, **không** limit CPU (throttling = latency); memory limit = request; `GOMEMLIMIT` từ limit.
   HPA cho booking-api (CPU) và realtime (memory + CPU); PDB `minAvailable: 1`; topology spread theo node.
6. **Migration = Job** (`/app/migrate`, goose + advisory lock, chờ DB tối đa 5 phút). **Readiness gắn với schema**: `/readyz` chỉ OK khi
   `goose_db_version` ≥ migration mới nhất nhúng trong binary — pod mới tự chờ Job, rollout tự chờ, không cần sắp thứ tự bên ngoài.
7. **Probe**: startup + liveness = `/healthz` (không bao giờ kiểm tra dependency), readiness = `/readyz` (DB + schema, Kafka, …).
8. **Graceful shutdown**: `preStop: sleep 5s` (action `sleep` native, distroless không có shell) → SIGTERM → booking-api trả
   `Connection: close` trong `HTTP_SHUTDOWN_DELAY` 2s → `Shutdown` 20s; `terminationGracePeriodSeconds` 30 ≥ tổng. gRPC tới payment qua
   **headless Service** + `round_robin` (ClusterIP sẽ ghim mọi call của một kết nối HTTP/2 vào một pod).

## Evidence

- `tilt ci` từ cluster trống (chỉ có Calico) tới mọi workload healthy: **3 phút 33 giây**, gồm cài operator, Redpanda, PostgreSQL,
  build 3 image, 2 migration, 6 Deployment. Smoke test qua NodePort: đăng ký → đặt vé → confirm → Kafka → payment → mockbank →
  `confirmed`.
- **Rollout không rớt request** (`make k8s-rollout-test`, 20 client keep-alive, ~2 000 req/s qua NodePort, retry tự động của Go bị tắt):

  | Cấu hình | Lần chạy | Request lỗi mỗi lần rollout (trên ~36 000) |
  |---|---|---|
  | Không preStop | 2 | **38, 23** (`connection reset`, `EOF`) |
  | preStop 5s | 5 | 0, 0, 1, 1, 9 (`EOF`) |
  | preStop 5s + `Connection: close` 2s | 20+ | `EOF`/reset **0**; thỉnh thoảng 1–2 timeout 2s |

  `EOF` còn lại ở dòng 2 là race keep-alive kinh điển: client gửi request trên kết nối mà `Shutdown` đang đóng từ phía server. Trả
  `Connection: close` để client tự đóng loại bỏ hẳn nó.
- Timeout hiếm còn lại (~1/40 000 request, dồn lúc rollout kết thúc, có cả khi client chạy trong cluster): đã **loại trừ bằng thí
  nghiệm** NetworkPolicy (gỡ hết vẫn có), conntrack `TIME_WAIT` trên node (hạ 120s → 30s vẫn có), pool DB "lạnh" ở pod mới (warm-up
  vẫn có); traffic ổn định không rollout thì không có (48 000 kết nối mới). Nguyên nhân chưa xác định → đo lại trên cluster thật (Phase 9).
- NetworkPolicy: kindnet để lọt egress ra internet/API server; Calico chặn — `make k8s-netpol-check` 13/13.
- Docker build ngoài workspace (`GOWORK=off`) bắt được một lỗi thật: `services/realtime/go.mod` chưa tidy (workspace che mất).

## Consequences

- ✅ Một lệnh (`make tilt-up` hoặc `make k8s-deploy`) dựng toàn bộ hệ thống giống production; quy trình từng bước ở
  [deployment.md](../deployment.md).
- ✅ Thứ tự migration ↔ rollout được bảo vệ bởi chính app (readiness theo schema), không phụ thuộc công cụ deploy.
- ✅ Manifest `base` dùng lại nguyên cho Phase 9; chỉ thêm `overlays/prod`.
- ❌ Cluster local tốn ~4–5 GB RAM; cần nâng giới hạn inotify trên host.
- ❌ Secret local nằm trong git (giá trị dev); production phải có secret manager (Phase 9).
- ❌ Timeout hiếm khi rollout chưa giải thích được (xem trên).
- ❌ Job migration bất biến → phải xoá/tạo lại mỗi lần deploy (Tilt làm tự động; Argo CD dùng hook ở Phase 9).
- Xem lại khi: lên cluster thật (đổi NodePort → Ingress/Tunnel, 3 instance PostgreSQL, 3 broker), hoặc nếu Calico quá nặng cho máy dev.
