# ADR-0001: Bắt đầu bằng modular monolith, tách service sau

- **Status:** Accepted
- **Date:** 2026-12-01
- **Deciders:** huydevct

## Context

Hệ thống ticket-booking mục tiêu có 3 service (booking, payment, realtime) giao tiếp qua gRPC và Kafka.
Tuy nhiên ở giai đoạn đầu domain còn thay đổi liên tục, chỉ có 1 người phát triển, và chạy trên 1 máy (k3s single node).
Tách microservice quá sớm sẽ tốn công cho network call, distributed transaction, deploy nhiều thành phần — trước khi biết ranh giới domain có đúng hay không.

## Options considered

### Option A — Microservices ngay từ đầu
- ✅ Ưu: đúng kiến trúc đích, học distributed system sớm.
- ❌ Nhược: ranh giới service đoán sai thì rất đắt để sửa; debug khó; chậm ra tính năng cốt lõi.

### Option B — Modular monolith, tách dần khi có lý do
- ✅ Ưu: refactor ranh giới rẻ; một transaction DB; nhanh có MVP; vẫn giữ module độc lập qua package `internal/` và interface.
- ❌ Nhược: phải kỷ luật để module không gọi chéo vào nội bộ của nhau.

## Decision

Chọn **Option B**. `booking` bắt đầu là modular monolith (Phase 1–2).
Tách `payment` thành service riêng ở **Phase 3** — khi đã có lý do rõ ràng (vòng đời và yêu cầu nhất quán dữ liệu khác hẳn booking).
`realtime` tách ở **Phase 5** vì đặc tính tải (nhiều kết nối dài) khác API thường.

## Consequences

- Mỗi service là một Go module riêng trong monorepo, nối bằng `go.work`.
- Module chỉ giao tiếp qua interface công khai; không import `internal/` của module khác.
- Khi tách service, ghi lại chi phí thực tế (latency, độ phức tạp, lỗi mới phát sinh) vào ADR mới.
