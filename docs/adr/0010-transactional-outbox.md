# ADR-0010: Publish sự kiện bằng transactional outbox + relay, không publish thẳng lên Kafka

- **Status:** Accepted
- **Date:** 2026-12-02
- **Deciders:** huydevct

## Context

Từ Phase 4, booking và payment nói chuyện qua Kafka (Redpanda): booking gửi command `ChargeRequested` / `RefundRequested`,
payment trả lời bằng sự kiện `PaymentSucceeded` / `PaymentFailed` / `PaymentRefunded`.
Mỗi message đều đi kèm một thay đổi trạng thái trong DB: order `pending → confirming`, payment `pending → succeeded`, ...

Cách làm ngây thơ là **dual write** — ghi DB rồi publish (hoặc ngược lại):

```go
tx.Commit()                 // 1. order = confirming
producer.Produce(cmd)       // 2. process chết / Kafka sập ở đây → order kẹt "confirming" mãi mãi
```

Đổi thứ tự cũng không giúp: publish trước rồi commit lỗi → payment trừ tiền cho một order không tồn tại.
Hai hệ thống (Postgres, Kafka) không có transaction chung. Mọi thứ tự đều có khoảng hở mà một crash sẽ làm hai bên lệch nhau.

## Options considered

### Option A — Dual write + retry
- ✅ Đơn giản, latency thấp.
- ❌ Không đúng: crash giữa hai bước làm mất message hoặc sinh ra message "ma". Retry không cứu được khi process đã chết.

### Option B — Distributed transaction (XA / 2PC)
- ❌ Kafka không hỗ trợ XA. Kể cả khi có: chậm, coordinator thành điểm chết, và khoá tài nguyên lâu.

### Option C — Change Data Capture (Debezium đọc WAL)
- ✅ Đúng, không cần poll; chuẩn công nghiệp ở quy mô lớn.
- ❌ Thêm Kafka Connect + Debezium (JVM, ~1 GB RAM) cho một máy k3s ở nhà; vận hành replication slot. Quá nặng cho dự án này.

### Option D — Transactional outbox + relay polling
- ✅ Message được `INSERT` vào bảng `outbox_messages` **trong cùng transaction** với thay đổi trạng thái → có cả hai hoặc không có gì.
- ✅ Relay đọc bảng theo thứ tự `id`, publish, rồi đánh dấu `published_at`. Chỉ cần Postgres + Go.
- ❌ At-least-once: relay chết sau khi publish nhưng trước khi đánh dấu → publish lại. Consumer **phải** idempotent (ADR-0012).
- ❌ Latency thêm ~poll interval (mặc định 200ms); tải poll lên DB (nhỏ, nhờ partial index).

## Decision

Chọn **Option D**, viết thành package dùng chung `pkg/outbox`:

- `Writer.Enqueue(ctx, tx, msgs...)` ghi message vào transaction của use case. Header lưu kèm: `traceparent` và `x-request-id` lấy từ `ctx`,
  để consumer tiếp tục đúng trace của request HTTP gây ra message.
- Envelope theo **CloudEvents binary mode** (`ce_id`, `ce_type`, `ce_source`, `ce_time` trong Kafka headers). Payload là protobuf
  dạng JSON (`protojson`, tên field proto) — schema nằm ở `proto/payment/v1/messages.proto`, được `buf breaking` kiểm tra như gRPC.
- `Relay`: mỗi batch là một transaction giữ `pg_try_advisory_xact_lock(LockID)` → **chỉ một relay** publish tại một thời điểm,
  kể cả khi chạy nhiều replica worker (giữ được thứ tự `id`). Đọc `ORDER BY id LIMIT n`, `ProduceSync` cả batch
  (acks = all ISR, producer idempotent của franz-go), rồi `UPDATE published_at`. Lỗi Kafka → rollback, các dòng nằm lại, backoff tới 10s.
- Dọn các dòng đã publish sau 72h (để còn tra cứu khi debug).
- Metrics: `outbox_published_total`, `outbox_pending_messages`, `outbox_oldest_pending_age_seconds` (cảnh báo khi relay kẹt).
- Mỗi service có outbox **trong DB của chính nó** (booking, payment). Schema được copy vào migration của từng service.

## Evidence

- `pkg/outbox/outbox_test.go`: thứ tự publish, rollback transaction thì không có message, Kafka lỗi thì dòng vẫn còn,
  hai relay chạy song song chỉ một cái publish, header trace/request ID được lưu.
- `make chaos-saga`: kill -9 payment giữa saga, sau khi chạy lại không có message nào bị mất (`unpublished = 0`) và mọi order về trạng thái nhất quán.

## Consequences

- Không còn dual write ở bất kỳ chỗ nào: muốn publish thì phải đi qua outbox trong transaction (`Repositories.PaymentCommands` / `Events`
  chỉ dùng được bên trong `UnitOfWork.Do`; ngoài transaction chúng trả lỗi).
- Mọi consumer phải chịu được message lặp (ADR-0012).
- Một relay cho cả DB là giới hạn throughput (~vài nghìn msg/s với batch 100) — quá đủ ở đây. Khi cần hơn: shard relay theo hash của key,
  hoặc chuyển sang CDC (Option C); bảng outbox giữ nguyên nên chuyển đổi dễ.
