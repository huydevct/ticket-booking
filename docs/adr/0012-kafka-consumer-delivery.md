# ADR-0012: Consumer Kafka at-least-once + idempotent, retry topic + DLQ, partition key = order_id

- **Status:** Accepted
- **Date:** 2026-12-02
- **Deciders:** huydevct

## Context

Outbox (ADR-0010) và Kafka chỉ bảo đảm **at-least-once**: message có thể đến hai lần (relay publish lại, consumer chết trước khi commit
offset, rebalance). Message cũng có thể lỗi: DB tạm thời không truy cập được, bank sập, hoặc message hỏng (không bao giờ xử lý được).
Và thứ tự quan trọng: `ChargeRequested` rồi `RefundRequested` của cùng một order phải được xử lý theo đúng thứ tự đó.

"Exactly-once" của Kafka (idempotent producer + transactions + `read_committed`) chỉ đúng **bên trong Kafka**
(đọc từ topic A, ghi sang topic B, commit offset — nguyên tử). Ở đây side effect nằm ở **Postgres** và **bank**, ngoài transaction của Kafka,
nên nó không giúp được. Thứ thật sự cần là: *at-least-once delivery + xử lý idempotent = effectively-once*.

## Options considered

### Retry khi lỗi
- **Retry tại chỗ** (sleep rồi thử lại): ❌ một message lỗi chặn cả partition (head-of-line blocking).
- **Bỏ qua và commit**: ❌ mất message.
- **Retry topic + DLQ** (chọn): message lỗi được chuyển sang `<topic>.<group>.retry` kèm `x-retry-attempt` / `x-retry-not-before`,
  partition gốc đi tiếp; hết lượt hoặc lỗi vĩnh viễn → `<topic>.<group>.dlq` để người xử lý.
  ❌ Mất thứ tự cho message được retry (xem Consequences).

### Dedupe
- **Inbox table** `(consumer, message_id)`, `INSERT … ON CONFLICT DO NOTHING` trong transaction xử lý (booking dùng):
  ✅ tổng quát, đúng cho mọi loại message.
- **Dedupe theo khoá nghiệp vụ** (payment dùng): một payment cho mỗi `order_id` (`UNIQUE`), state machine bỏ qua transition đã làm.
  ✅ Không cần bảng thêm, và chặn được cả command *khác ID* nhưng cùng ý nghĩa (saga gửi lại `ChargeRequested` sau timeout).

## Decision

Package `pkg/kafkax` (franz-go):

- **At-least-once**: tắt auto-commit, `BlockRebalanceOnPoll`; commit offset **sau khi** cả batch đã xử lý xong.
  Shutdown giữa batch → không commit, phần còn lại được giao lại cho consumer khác. `SessionTimeout` 10s (mặc định Kafka 45s)
  để consumer chết đột ngột được thay nhanh.
- **Song song theo partition, tuần tự trong partition** → thứ tự theo key được giữ.
- **Partition key = `order_id`** cho mọi command/event → mọi message của một order nằm trong một partition, theo đúng thứ tự outbox.
  Key theo order (không theo user/event) vì đó là đơn vị nhất quán của saga và phân bố tải đều.
- Handler trả `kafkax.Permanent(err)` cho lỗi không thể sửa bằng retry (payload hỏng, validation, conflict) → **DLQ ngay**.
  Lỗi khác → retry topic, chờ `KAFKA_CONSUMER_RETRY_DELAY` (cố định, nên retry consumer chỉ cần chờ message đầu partition),
  tối đa `KAFKA_CONSUMER_MAX_ATTEMPTS` lần rồi vào DLQ. Panic trong handler được bắt và tính là lỗi.
- Message type không biết → bỏ qua (tương thích về sau khi producer thêm loại mới).
- Handler chạy với context tách khỏi shutdown (`WithoutCancel` + `HandlerTimeout`), có span con của trace trong header, có request ID.
- Metrics: `kafka_consumer_messages_total{topic,outcome}` (`ok`, `retried`, `dead_lettered`), `kafka_consumer_handle_seconds`.

## Evidence

`pkg/kafkax/kafkax_test.go` trên Redpanda thật: giữ thứ tự theo key, retry rồi thành công, lỗi vĩnh viễn và hết lượt vào DLQ,
shutdown giữa batch → giao lại, trace được nối tiếp. `pipeline_test.go`: event lặp chỉ ghi inbox một lần, message độc vào DLQ.

## Consequences

- Mọi handler phải idempotent — đã có test cho từng loại message lặp.
- Message đi qua retry topic **mất thứ tự** so với message sau nó của cùng order. Thiết kế chịu được điều này thay vì cấm:
  saga bỏ qua transition không hợp lệ, payment dùng tombstone (ADR-0011) để `ChargeRequested` đến muộn sau `RefundRequested` không trừ tiền.
- DLQ cần người xem: cảnh báo khi `kafka_consumer_messages_total{outcome="dead_lettered"}` tăng (Phase 6). Saga vẫn tự gửi lại command
  khi quá hạn, nên một command rơi vào DLQ không làm order kẹt mãi.
- Inbox lớn dần: cần job dọn theo `processed_at` (chưa làm — ghi trong Known gaps của `docs/database.md`).
