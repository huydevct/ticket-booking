# ADR-0005: Chiến lược giữ ghế khi nhiều người tranh cùng lúc — chọn conditional UPDATE làm mặc định

- **Status:** Accepted
- **Date:** 2026-12-01
- **Deciders:** huydevct

## Context

Khi mở bán (flash sale), hàng nghìn người cùng bấm đặt một số ít ghế. Yêu cầu bắt buộc:

1. **Không bao giờ bán trùng** một ghế.
2. Một order nhiều ghế là **tất cả hoặc không** (không được giữ 1/2 ghế).
3. Người thua phải nhận câu trả lời nhanh, rõ (409), không phải 5xx.
4. Ghế giữ có hạn 10 phút; hết hạn phải được trả lại cho người khác.

Để so sánh có căn cứ, cả 3 cách đều được cài đặt sau cùng một interface `app.SeatHolder`, chọn bằng `HOLD_STRATEGY`, và đo bằng cùng một kịch bản k6.

## Options considered

### Option A — `conditional`: một câu UPDATE có điều kiện

```sql
UPDATE seats SET status='held', order_id=$order, held_until=$until
WHERE event_id=$event AND id = ANY($seat_ids)
  AND (status='available' OR (status='held' AND held_until <= $now))
RETURNING *;
```

Số dòng trả về < số ghế yêu cầu → rollback cả transaction → 409.
Với `READ COMMITTED`, nếu hai transaction cùng sửa một hàng, transaction sau **chờ khoá hàng rồi đánh giá lại `WHERE` trên phiên bản mới** của hàng (EvalPlanQual), nên chỉ một bên thắng.

- ✅ Ưu: một round-trip, không thêm hạ tầng, logic đúng nằm trong DB; khoá hàng chỉ giữ trong thời gian rất ngắn.
- ❌ Nhược: luật "ghế giữ được" nằm trong SQL (trùng với `Seat.IsHoldable` trong Go — phải giữ hai chỗ khớp nhau); mọi request kể cả người thua đều chạm DB.

### Option B — `pessimistic`: `SELECT … FOR UPDATE` rồi kiểm tra trong Go

```sql
SELECT * FROM seats WHERE event_id=$1 AND id = ANY($2) ORDER BY id FOR UPDATE;
-- kiểm tra Seat.IsHoldable trong Go, rồi
UPDATE seats SET status='held', … WHERE id = ANY($2);
```

- ✅ Ưu: luật nghiệp vụ nằm ở domain (Go), dễ đọc, dễ mở rộng (ví dụ kiểm tra hạng vé, giới hạn mỗi người).
- ❌ Nhược: 2 round-trip trong khi đang giữ khoá → hàng bị khoá lâu hơn; người thua phải **xếp hàng chờ khoá** rồi mới biết mình thua.
- Biến thể: `FOR UPDATE NOWAIT` (thua ngay, lỗi `55P03` → 409) hoặc `SKIP LOCKED` (phù hợp kiểu "cho tôi ghế bất kỳ còn trống", không phải ghế cụ thể). `SKIP LOCKED` được dùng cho worker hết hạn hold.

### Option C — `redis`: khoá phân tán trên Valkey + fencing token

1. Script Lua khoá **tất cả ghế hoặc không ghế nào** (`EXISTS` từng key, rồi `SET … PX`), trả về fencing token = `INCR` một bộ đếm tăng dần.
2. Trong transaction: đọc ghế (không khoá DB), kiểm tra trong Go, rồi
   `UPDATE … SET fence_token = $fence WHERE … AND fence_token < $fence`.
3. Mở khoá bằng script so sánh owner (không xoá nhầm khoá của người khác).

- ✅ Ưu: người thua bị loại **ở Valkey**, không mở transaction DB → DB nhẹ hơn khi tranh chấp cực cao.
- ❌ Nhược: thêm một hạ tầng phải sống (Valkey chết = không bán được); nhiều trạng thái lỗi hơn (khoá hết hạn giữa chừng, mạng chập chờn); cần fencing để đúng — **chỉ TTL thôi là không đủ**.

## Evidence

Kịch bản `loadtest/seat-contention.js`: N người mua bắn `POST /v1/orders` **cùng lúc** (`per-vu-iterations`, 1 request/người); 70% muốn 1 ghế ngẫu nhiên, 30% muốn 2 ghế liền nhau (để thử thứ tự khoá).
Máy: 12 core, 31 GB RAM, Ubuntu 22.04; Postgres 18 + Valkey 9.2 trong Docker cùng máy; API 1 instance, `DATABASE_MAX_CONNS=20`; k6 1.8.3 cùng máy.
Sau mỗi lần chạy, `loadtest/verify.sql` kiểm tra tính đúng.

### Tranh chấp cao — 5.000 người, 100 ghế (3 lần chạy mỗi chiến lược, lấy trung vị)

| Strategy | Throughput | p50 | p95 | p99 | Order thắng | 409 | Lỗi khác | Bán trùng |
|---|---|---|---|---|---|---|---|---|
| conditional | 4.473 req/s | 354 ms | 533 ms | 580 ms | 81–89 (luôn đủ 100 ghế) | 98,2 % | 0 | **0** |
| pessimistic | 4.515 req/s | 523 ms | 628 ms | 680 ms | 81–89 (luôn đủ 100 ghế) | 98,2 % | 0 | **0** |
| redis | **6.554 req/s** | **198 ms** | **360 ms** | **397 ms** | 85–90 (luôn đủ 100 ghế) | 98,2 % | 0 | **0** |

Giá trị từng lần chạy (p50/p95/p99, ms): conditional 420/533/580 · 354/635/680 · 296/506/511; pessimistic 523/628/680 · 526/656/713 · 372/495/499; redis 182/239/304 · 385/481/526 · 198/360/397. Dao động giữa các lần khá lớn vì mọi thứ chạy chung một máy — so sánh nên đọc theo xu hướng, không theo từng mili-giây.

### Tranh chấp thấp — 2.000 người, 2.000 ghế (1 lần chạy)

| Strategy | Throughput | p50 | p95 | p99 | Bán trùng |
|---|---|---|---|---|---|
| conditional | 2.443 req/s | 196 ms | 401 ms | 449 ms | 0 |
| pessimistic | 2.343 req/s | 174 ms | 437 ms | 487 ms | 0 |
| redis | 2.238 req/s | 254 ms | 381 ms | 394 ms | 0 |

### Đọc số liệu

- **Tính đúng:** cả 3 cách đều 0 ghế bán trùng, 0 order giữ thiếu ghế, 0 lỗi 5xx trong mọi lần chạy. Ngoài ra DB tự chặn trạng thái sai bằng constraint (`seats_owner_consistency`, `seats_hold_consistency`) và mỗi ghế chỉ có **một** cột `order_id`.
- **Tranh chấp cao:** redis nhanh nhất (p50 ~1,8× tốt hơn conditional) vì 98% người thua bị loại ở Valkey mà không mở transaction. Pessimistic chậm nhất vì người thua xếp hàng chờ khoá hàng.
- **Tranh chấp thấp:** ba cách ngang nhau; redis còn tốn thêm một round-trip tới Valkey cho mỗi request.
- **Nút cổ chai thật** là hàng đợi 5.000 kết nối dồn vào 20 kết nối DB: mỗi request còn tốn 2 query trước khi giữ ghế (kiểm tra idempotency, đọc event). Giảm số query này (cache event) hoặc chặn bớt người vào từ đầu (**waiting room — Phase 5**) có tác động lớn hơn việc đổi chiến lược khoá.

## Decision

- **Mặc định: `conditional`.** Đúng, đơn giản, không thêm hạ tầng, đủ nhanh cho mọi kịch bản đo được; một câu SQL là toàn bộ cơ chế chống bán trùng.
- **`redis`** giữ lại như một lựa chọn cho đợt mở bán cực nóng, bật bằng `HOLD_STRATEGY=redis` — đổi lại phải vận hành Valkey ở chế độ có độ sẵn sàng cao.
- **`pessimistic`** giữ lại để so sánh/học; không dùng mặc định vì không có lợi thế đo được mà giữ khoá lâu hơn.
- Ở mọi chiến lược: sắp xếp seat ID trước khi khoá (tránh deadlock giữa các order trùng ghế); lỗi deadlock/serialization từ Postgres (`40P01`, `40001`, `55P03`) trả về 409 để client thử lại.

## Consequences

- Luật "ghế giữ được" tồn tại ở hai nơi: `Seat.IsHoldable` (Go) và mệnh đề `WHERE` của `HoldSeatsConditional` (SQL). Test e2e chạy cả 3 chiến lược để phát hiện lệch.
- Hold hết hạn được thu hồi **lười** (người sau giữ đè được ngay khi `held_until` đã qua) và **dọn định kỳ** bởi `cmd/worker` (`FOR UPDATE SKIP LOCKED`, chạy nhiều bản song song an toàn).
- Load test là công cụ lặp lại được: `make loadtest strategy=…` — chạy lại khi đổi schema, query hay pool size.
- Rủi ro ghi nhận: đăng nhập bằng argon2id (19 MiB/lần) **không chịu được** hàng nghìn lần đăng nhập đồng thời (~95 GB RAM cho 5.000 lần). Load test tránh bằng cách tự ký token; ở production cần giới hạn số hash song song (semaphore) và rate-limit endpoint login (Phase 5).
