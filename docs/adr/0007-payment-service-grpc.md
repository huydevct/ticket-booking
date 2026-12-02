# ADR-0007: Tách `payment` thành service riêng, giao tiếp bằng gRPC

- **Status:** Accepted
- **Date:** 2026-12-02
- **Deciders:** huydevct

## Context

ADR-0001 chọn modular monolith, chỉ tách service khi có lý do rõ ràng. Payment có những lý do đó:

- **Ranh giới dữ liệu khác hẳn:** tiền phải nằm trong một ledger chỉ ghi thêm (append-only) và có quy tắc kế toán riêng. Không service nào khác được sửa trực tiếp.
- **Yêu cầu vận hành khác:** payment gọi ra bên ngoài (bank) với độ trễ và lỗi khó lường. Nó cần timeout, retry, circuit breaker và đối soát riêng.
  Một bank chậm không được làm nghẽn connection pool của booking.
- **Bảo mật:** bề mặt tấn công nhỏ, không public ra Internet, chỉ booking được gọi.

Cần chọn: cách giao tiếp, cách chia DB, cách xác thực giữa các service, và chỗ đặt code sinh ra từ proto.

## Options considered

### Giao tiếp

- **REST/JSON nội bộ:** đơn giản, nhưng không có schema chặt. Deadline không tự truyền qua các service. Retry/back-off phải tự viết ở client.
- **gRPC (`grpc-go`):** schema protobuf và code sinh tự động. Deadline tự truyền qua header `grpc-timeout`. Có sẵn retry policy, health check chuẩn, interceptor, reflection.
  Được dùng rộng rãi trong Kubernetes (probe gRPC native).
- **Connect (`connect-go`):** tương thích gRPC và chạy được qua HTTP/1.1, dễ gọi bằng curl. Nhưng retry, health và load balancing không có sẵn như `grpc-go`.
- **Message queue (Kafka):** bất đồng bộ, hợp với saga. Đó là Phase 4. Charge cần câu trả lời đồng bộ để báo cho user ngay.

### DB

- **Chung DB, khác schema:** dễ, nhưng rất dễ "lỡ tay" JOIN chéo, và migration bị khoá chung.
- **DB riêng (`payment`) trên cùng instance Postgres:** tách quyền sở hữu dữ liệu, không JOIN chéo được. Chi phí không đổi (vẫn một container).

### Xác thực service-to-service

- **Không xác thực ("mạng nội bộ là an toàn"):** bất kỳ pod nào trong cluster cũng gọi được Charge/Refund. Không chấp nhận.
- **Static API key:** đơn giản, nhưng key sống mãi và không biết bên gọi là ai.
- **mTLS (service mesh):** chuẩn production, nhưng nặng so với k3s một node. Để Phase sau.
- **JWT ngắn hạn ký bằng secret chung:** bên gọi tự ký (`iss/sub` = tên mình, `aud` = `payment`, sống 5 phút, cache tới 80% thời hạn).
  Bên nhận kiểm chữ ký, `aud`, hạn dùng và allowlist bên gọi.

## Decision

1. **gRPC với `grpc-go`.** Contract nằm ở `proto/payment/v1/payment.proto`.
   - `buf lint` dùng bộ luật STANDARD; `buf breaking` dùng bộ luật FILE, so với nhánh `main`.
   - Code sinh ra nằm ở module `gen/go` và được commit, để build không cần cài `buf`.
2. **DB riêng `payment`**, migration riêng (`services/payment/migrations`). Booking chỉ biết payment qua gRPC.
3. **Service token** (`pkg/svcauth`). Nó được gắn vào mỗi lời gọi bằng `grpc.WithPerRPCCredentials` và kiểm tra trong interceptor `grpcx.UnaryServerAuth`.
   - Thiếu hoặc sai token → `UNAUTHENTICATED`.
   - Bên gọi không nằm trong allowlist → `PERMISSION_DENIED`.
   - Health check và reflection được miễn.
4. **Module dùng chung `pkg/`** (logx, clock, svcauth, grpcx) — chỉ chứa code hạ tầng thực sự dùng chung, không có logic nghiệp vụ.
   Các module tham chiếu nhau bằng `replace` trong `go.mod`, ngoài `go.work`, để `go mod tidy` và Docker build (sau này) vẫn chạy được.
5. Chuỗi interceptor ở server: `RequestID → Logging → Metrics → Recovery → Auth → handler`.
   - Panic và lỗi auth vẫn được log và đếm với đúng status code.
   - Request ID của user đi xuyên từ HTTP qua gRPC (metadata `x-request-id`).

## Consequences

- ✅ Deadline của request HTTP truyền xuống payment rồi tới lời gọi bank. Khi client bỏ đi, mọi tầng dừng việc (có test chứng minh).
- ✅ Booking khởi động được khi payment chưa chạy: kết nối gRPC là lazy, readiness của booking không phụ thuộc payment (tránh lỗi dây chuyền).
- ✅ Hợp đồng API được kiểm tra tự động: `buf breaking` chặn việc đổi kiểu, đổi số field, đổi tên field.
- ❌ Thêm một process (cùng mock bank và worker) phải chạy khi dev. `getting-started.md` liệt kê 4 lệnh.
- ❌ Plaintext trong cluster: token chứng minh danh tính bên gọi nhưng không mã hoá đường truyền. Sẽ xử lý ở tầng nền tảng (mTLS) khi lên k8s.
- ❌ Lời gọi đồng bộ booking → payment tạo khoảng hở: tiền đã trừ nhưng order hết hạn hoặc bị huỷ trong lúc chờ. Phase 3 bù bằng refund ngay ([ADR-0009](0009-payment-resilience.md)).
  Phase 4 thay bằng saga + outbox để không phụ thuộc vào việc refund thành công ngay lập tức.
