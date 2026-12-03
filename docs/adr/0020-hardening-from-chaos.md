# ADR-0020: Hardening dựa trên chaos test — giới hạn argon2id, phát hiện kết nối DB chết trong vài giây, giữ PostgreSQL 1 instance

- **Status:** Accepted
- **Date:** 2026-12-03
- **Deciders:** huydevct

## Context

Phase 10 yêu cầu chaos trên Kubernetes: xoá pod payment giữa saga, xoá pod primary của PostgreSQL. Trước đó chaos chỉ có ở mức
process (`make chaos-saga`, Phase 4). Kubernetes có những kiểu lỗi mà process không có: pod biến mất kéo theo IP của nó, Service
đổi endpoint, readiness kéo pod ra khỏi Service, có memory limit.

Công cụ `loadtest/k8schaos` (`make k8s-chaos`) chạy trên một cluster kind riêng (`tb-chaos`, cùng manifest với local). Nó tạo
traffic qua API công khai, xoá pod bằng `--grace-period=0 --force`, rồi kiểm tra hai thứ: client thấy gì, và dữ liệu còn nhất quán
không. Có ba quyết định cần đưa ra, từ ba thứ test tìm ra.

## Options considered

### 1. Burst đăng ký/đăng nhập làm booking-api bị OOMKilled
Bước setup của chính tool chaos đã làm pod chết: 20 lượt đăng ký đồng thời, mỗi lượt argon2id cấp phát 19 MiB, vượt limit 256 Mi.

- **Tăng memory limit**: ❌ chỉ dời ngưỡng; N người dùng đồng thời vẫn cần N × 19 MiB.
- **Giảm tham số argon2id**: ❌ yếu hơn trước brute-force offline. OWASP khuyên tối thiểu m=19 MiB.
- **Dựa vào rate limit của Cloudflare** (20 req/10 s mỗi IP): ❌ giới hạn theo IP, nhiều IP vẫn vượt qua được.
- **Semaphore quanh việc hash, đợi có hạn rồi trả 503** (chọn): bộ nhớ dành cho hash bị chặn trên ở `PASSWORD_HASH_CONCURRENCY`
  × 19 MiB. Quá tải thì request nhận 503 nhanh (load shedding) thay vì kéo sập pod.

### 2. Outbox relay đứng nhiều phút sau failover PostgreSQL
Khi xoá primary (cluster có standby), có 2 trên 4 lần relay của booking-worker không publish nữa: 448 message chờ, message cũ
nhất 90 s và tiếp tục tăng. Database thì đã Ready từ lâu.

Goroutine dump cho thấy relay và vòng timeout của saga cùng đứng trong `pgxpool.Acquire`. Pool đang ping các kết nối idle, và các
lệnh ping đó treo trên TCP tới **IP của pod đã bị xoá**; kết nối `LISTEN` cũng treo như vậy. IP biến mất thì gói tin bị drop chứ
không bị từ chối (không có RST), nên kernel cứ retransmit khoảng 15 phút (`tcp_retries2`). Các vòng lặp của worker lại không có
deadline.

- **Deadline cho mọi context của worker**: ✅ đúng hướng. ❌ phải sửa nhiều vòng lặp, và vẫn không xử lý được kết nối `LISTEN`
  (nó chờ vô hạn một cách hợp lệ).
- **Restart worker bằng liveness probe khi outbox già**: ❌ chữa triệu chứng; một probe phụ thuộc DB lại có thể restart cả fleet
  khi DB chậm.
- **Cấu hình kết nối ở một chỗ, `pkg/dbx.Harden`** (chọn): `PingTimeout` 2 s (pool huỷ kết nối chết rồi lấy kết nối khác),
  TCP keepalive 10 s + 3 × 5 s (mặc định của Go khoảng 150 s), `TCP_USER_TIMEOUT` 15 s. Áp dụng cho mọi pool của cả hai service.

### 3. PostgreSQL 1 instance hay có standby
Theo trực giác, thêm standby thì khôi phục nhanh hơn. Số đo nói ngược lại (bảng bên dưới).

- **2 instance**: ❌ trên một máy, hai instance dùng chung một đĩa, nên không bảo vệ được trước hỏng đĩa. Tốn thêm RAM. Khôi
  phục sau khi pod crash lại chậm hơn.
- **1 instance + backup liên tục lên R2** (giữ nguyên ADR-0019): pod crash thì CloudNativePG tạo lại pod trên cùng volume trong
  khoảng 11 s. Mất đĩa thì dùng disaster recovery từ R2 (đã đo 7 phút 51 giây).

## Decision

1. `internal/adapter/authn.Argon2id` có semaphore (`PASSWORD_HASH_CONCURRENCY=4`, `PASSWORD_HASH_MAX_WAIT=3s` → 503
   `Unavailable`). `Hash`/`Verify` nhận `context`: client huỷ request thì nó thôi chờ ngay.
2. `pkg/dbx.Harden` cho mọi `pgxpool` (booking, payment).
3. Giữ `pg` 1 instance ở production. `make k8s-chaos SCENARIO=postgres` trở thành phép thử hồi quy, gồm cả kiểm tra outbox rỗng
   trong vòng 1 phút.
4. Thêm alert `OutboxStuck`, `KafkaDeadLetters`, `KafkaConsumerRetrying` (có unit test) và `docs/runbooks.md`.

## Evidence

Cluster kind 3 node, cùng manifest với local; số liệu đầy đủ trong
[kubernetes.md › Chaos and load](../kubernetes.md#chaos-and-load-in-the-cluster).

| Thử nghiệm | Trước | Sau |
|---|---|---|
| 20 lượt đăng ký đồng thời | booking-api `OOMKilled` | 150 lượt đồng thời: 150 × 201, không restart |
| Xoá primary, có standby | relay đứng ở 2/4 lần (không tự hồi phục) | 0/4, outbox rỗng sau < 1 s |
| Xoá primary, 1 instance | `pg` Ready sau 10,7–11,2 s, lỗi 3–6 s | 0/3 lần đứng; client thấy lỗi 1–6 s; `pg` Ready sau 10,9–11,3 s |
| Xoá primary, 2 instance | client thấy lỗi khoảng 13 s, Ready sau 32–33 s | lỗi 16–19 s, Ready sau 32–43 s |
| Write đã được xác nhận bị mất | 0 | 0 (mọi lần chạy) |
| Xoá pod payment giữa 40 checkout | — | 40/40 `confirmed`, settle sau 35 s, ledger cân |

Sau khi sửa, cửa sổ lỗi với 2 instance nhìn thì dài hơn, nhưng thực ra là do request **fail nhanh** (khoảng +5–7 s) thay vì treo
tới timeout 10 s của client. Thời điểm hệ thống phục vụ lại không đổi (khoảng +24 s).

## Consequences

- ✅ Một đợt login dồn dập không còn làm sập API; quá tải thì thành 503 có thể retry.
- ✅ Sau failover hoặc khi pod DB bị xoá, service tự hồi phục trong vài giây thay vì cỡ 15 phút.
- ✅ Có phép thử lặp lại được (`make k8s-chaos`), chạy được cả trên production (`CONTEXT=k3s-home`).
- ❌ Dưới tải cao, login có thể nhận 503: client phải retry (Swagger/API doc ghi rõ 503).
- ❌ `TCP_USER_TIMEOUT` chỉ có trên Linux (môi trường dev macOS chỉ có keepalive; production chạy Linux).
- ❌ Lúc DB down, mọi pod API cùng không ready: client nhận connection reset hoặc 503 của Traefik, không phải problem JSON của API.
  Chấp nhận được, vì không có DB thì API cũng không phục vụ được gì.
- Xem lại khi:
  - Có node thứ hai: standby trên **đĩa khác** mới có ý nghĩa.
  - Login trở thành nút cổ chai: tăng replica hoặc dời việc hash sang một service riêng.
