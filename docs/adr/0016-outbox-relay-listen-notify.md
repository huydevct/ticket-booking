# ADR-0016: Relay outbox thức dậy bằng LISTEN/NOTIFY, poll chỉ là lưới an toàn

- **Status:** Accepted (bổ sung ADR-0010, không thay thế)
- **Date:** 2026-12-02
- **Deciders:** huydevct

## Context

ADR-0010 chọn outbox + relay **poll** (mặc định 200 ms) và ghi rõ nhược điểm: "latency thêm ~poll interval". Phase 6 có trace,
và trace của một lần confirm (ADR-0015) cho thấy cái giá đó cụ thể:

```
  0.0ms +  14.8ms  booking-api     POST /v1/orders/{id}/confirm
 11.6ms + 124.4ms  booking-worker  publish payment.v1.ChargeRequested     ← nằm chờ trong outbox
134.7ms +  67.8ms  payment-worker  consume payment.v1.ChargeRequested     (bank 52 ms)
199.7ms +  58.4ms  payment-worker  publish payment.v1.PaymentSucceeded    ← nằm chờ trong outbox
257.9ms +   5.2ms  booking-worker  consume payment.v1.PaymentSucceeded
261.0ms +  79.5ms  booking-worker  publish booking.v1.SeatsChanged        ← nằm chờ trong outbox
340.4ms            realtime        fanout
```

Ba lần chờ outbox (124 + 58 + 79 ms) chiếm **~3/4** thời gian từ confirm tới lúc seat map đổi màu. Bank thật còn chậm hơn bank giả,
nhưng phần chờ outbox là phần *của mình*, và nó tỉ lệ với số chặng: thêm một service là thêm trung bình nửa poll interval.

Đây là "điểm nóng" của Phase 6: không phải CPU, mà là **độ trễ chờ** — thứ profile CPU không bao giờ thấy, chỉ trace mới thấy.

## Options considered

### Option A — Giảm poll interval (200 ms → 20 ms)
- ✅ Một dòng config.
- ❌ Đo được: p50 còn 65 ms nhưng DB rảnh phải gánh **96 + 120 tx/s** (gấp 8 lần booking, 3 lần payment) chỉ để hỏi "có gì mới
  không?" — nhân với số replica worker và số service. Vẫn còn trung bình 10 ms chờ mỗi chặng.

### Option B — Đẩy thẳng lên Kafka sau commit, outbox làm dự phòng
- ✅ Gần như không trễ.
- ❌ Hai đường publish → trùng lặp nhiều hơn và **mất thứ tự theo key** (message đẩy thẳng có thể vượt message cũ hơn còn trong
  outbox) — đúng điều ADR-0010 tránh.

### Option C — CDC (Debezium đọc WAL)
- ✅ Không poll, không trễ, chuẩn ở quy mô lớn.
- ❌ Kafka Connect + Debezium + replication slot: quá nặng cho dự án này (đã loại ở ADR-0010).

### Option D — PostgreSQL LISTEN/NOTIFY để đánh thức relay
- ✅ `Enqueue` thêm `SELECT pg_notify('outbox_messages', '')` **trong cùng transaction**. Postgres chỉ phát notification khi
  transaction commit (rollback thì không), và gộp các notify giống nhau trong một transaction thành một.
- ✅ Relay giữ một connection riêng `LISTEN outbox_messages`; có notification là chạy batch ngay. Vẫn một đường publish, vẫn
  advisory lock, vẫn đúng thứ tự — chỉ đổi *lúc nào* relay thức dậy.
- ✅ Poll vẫn còn, làm lưới an toàn (notification có thể lỡ khi connection LISTEN đang nối lại) → giãn được ra 1 s.
- ❌ Một connection DB giữ riêng cho mỗi relay.
- ❌ NOTIFY làm các transaction có notify **commit tuần tự** qua một hàng đợi toàn cục. Ở hàng nghìn commit/giây có thể thành
  nút cổ chai; khi đó cân nhắc CDC (Option C).
- ❌ Không đi qua PgBouncer ở transaction pooling mode (LISTEN cần session) — relay phải nối thẳng Postgres.

## Decision

Chọn **Option D**, đồng thời đổi mặc định `OUTBOX_POLL_INTERVAL` từ 200 ms thành **1 s**.

- Connection LISTEN được `Hijack` khỏi pool: một session đang LISTEN không bao giờ được trả lại pool cho người khác dùng.
  Nó chạy không có context trace nên không tạo span.
- Mất connection → log WARN, thử lại sau 1 s; trong lúc đó relay vẫn poll.
- Sau khi LISTEN thành công, relay tự đánh thức một lần để bắt các row commit trước khi LISTEN có hiệu lực.
- Đang back-off vì Kafka lỗi thì notification không rút ngắn back-off.

## Evidence

`make checkout-latency` (`loadtest/sagachaos -scenario latency`): DB riêng, đủ 5 binary thật, bank giả 10 ms không lỗi, 5 lần
khởi động + 50 checkout **tuần tự**, đo từ lúc confirm trả 202 tới lúc `GET /v1/orders/{id}` thấy `confirmed` (poll 2 ms).
Sau đó để hệ thống rảnh 15 s (Postgres 15+ báo số liệu của backend rảnh trễ tới ~10 s), rồi đếm `xact_commit` trong 20 s.
Máy: i5-12400F, 12 luồng, Postgres + Redpanda trong Docker. Bản "trước" build từ commit trước phase (git worktree).

| Cấu hình | p50 | p90 | p99 | max | booking DB rảnh | payment DB rảnh |
|---|---|---|---|---|---|---|
| **Trước** — poll 200 ms | 204 ms | 398 ms | 418 ms | 420 ms | 12,1 tx/s | 40,0 tx/s |
| Option A — poll 20 ms | 65 ms | 80 ms | 91 ms | 100 ms | 96,5 tx/s | 120,5 tx/s |
| Option D — NOTIFY + poll 200 ms | 38 ms | 45 ms | 57 ms | 62 ms | 12,7 tx/s | 40,8 tx/s |
| **Sau** — NOTIFY + poll 1 s | 35 ms | 52 ms | 60 ms | 63 ms | **4,1 tx/s** | **33,1 tx/s** |

- Độ trễ checkout: p50 **204 → 35 ms (−83 %)**, p99 **418 → 60 ms (−86 %)**.
- Tải lúc rảnh của relay booking giảm 3 lần. Payment còn ~33 tx/s chủ yếu do job reconciliation (mỗi 2 s trong kịch bản đo), không
  phải relay.
- p90 "trước" ≈ 2 × 200 ms: hai chặng outbox, mỗi chặng chờ tới một poll interval — khớp với trace.
- Test: `TestRelayWakesUpOnCommit` (poll 1 giờ, message vẫn được publish < 1 s sau commit; rollback thì không),
  `TestRelayListensAgainAfterConnectionLoss` (`pg_terminate_backend` connection LISTEN → relay LISTEN lại và vẫn publish).

## Consequences

- ✅ Checkout và seat map nhanh hơn ~170 ms mà không tăng tải DB; số chặng outbox không còn nhân độ trễ lên.
- ✅ Metric `realtime_feed_delay_seconds` và span `publish …` là thước đo thường trực: nếu NOTIFY hỏng, chúng quay về ~1 s.
- ❌ Thêm một connection Postgres mỗi relay; không qua được PgBouncer transaction mode.
- ❌ Notification không bền (mất khi connection rớt) — chấp nhận được vì poll 1 s vẫn còn.
- Xem lại khi: lượng ghi outbox đủ lớn để hàng đợi NOTIFY thành nút cổ chai (đo `pg_notification_queue_usage()` và thời gian
  commit), hoặc khi cần nhiều consumer đọc thay đổi DB → chuyển sang CDC.
