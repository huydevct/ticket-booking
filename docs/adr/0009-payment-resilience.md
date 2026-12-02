# ADR-0009: Gọi bank an toàn — idempotency key, retry một tầng, circuit breaker, đối soát

- **Status:** Accepted
- **Date:** 2026-12-02
- **Deciders:** huydevct

## Context

Mock bank mô phỏng đúng những gì làm thanh toán khó (mặc định khoảng 20% lỗi):

| Lỗi | Tỉ lệ | Tiền đã bị trừ chưa? |
|---|---|---|
| 503 trước khi xử lý | 10% | Chưa |
| 500 sau khi xử lý | 5% | **Rồi** — nhưng client thấy lỗi |
| Treo sau khi xử lý (client timeout) | 5% | **Rồi** — nhưng client không nhận được trả lời |

Hai dòng cuối là kết quả **mơ hồ**: client không thể biết tiền đã đi hay chưa. Nếu coi là "thất bại" rồi gửi lại một charge mới, khách bị trừ hai lần.
Nếu coi là "thành công" thì có thể giao vé khi chưa thu tiền.

## Decision

### 1. Idempotency key cho mọi lời gọi bank
- Key = `payment.id`. Một payment cho mỗi order (`UNIQUE (order_id)`), nên `Charge` của payment service cũng idempotent theo order.
- Bank trả lại **cùng** charge khi gặp lại key. Nhờ đó, retry sau một lỗi mơ hồ trở nên an toàn: lỗi mơ hồ được biến thành lỗi **có thể retry**.
- Bản ghi payment (`pending`) được tạo **trước** khi gọi bank. Process chết giữa chừng vẫn để lại dấu vết cho job đối soát.

### 2. Phân loại lỗi

| Kết quả | Retry? | Circuit breaker |
|---|---|---|
| 2xx, 402 (declined) | Không — đã có kết quả | Thành công |
| 404 | Không | Thành công |
| 409 (đang xử lý cùng key), 429 | Có | Thành công (bank vẫn sống) |
| 5xx, lỗi mạng, attempt timeout | Có | **Thất bại** |
| 4xx khác (request của mình sai) | Không — retry vô ích | Thành công |
| Deadline của **bên gọi** hết | Không | **Bỏ qua** (không phải lỗi của bank) |

### 3. Exponential backoff + full jitter, tôn trọng deadline
- Thời gian chờ = `random[0, min(max, initial·2^(n-1)))`.
- Không bắt đầu một lần chờ nếu nó vượt quá deadline còn lại. Khi đó trả lỗi ngay thay vì ngủ vô ích.
- Mỗi attempt có timeout riêng (`BANK_ATTEMPT_TIMEOUT`), và timeout này luôn nằm trong deadline của bên gọi.

### 4. Retry ở **một** tầng duy nhất
- Payment đã retry bank (tối đa 4 lần). Nếu booking cũng retry 3 lần khi nhận `UNAVAILABLE`, bank bị gọi tới 12 lần đúng lúc nó đang quá tải (retry amplification).
- Vì vậy payment trả `UNAVAILABLE` kèm trailer **`grpc-retry-pushback-ms: -1`**. Đây là tín hiệu chuẩn của gRPC bảo client "đừng tự retry".
- Retry policy của booking vẫn bật cho lỗi tầng transport, ví dụ pod payment đang restart. Kèm theo đó là `retryThrottling` (token bucket) để không retry khi lỗi tràn lan.
- Test chứng minh cả hai trường hợp: có pushback → 1 lần gọi; lỗi transport → được retry trong suốt.

### 5. Circuit breaker
- Đếm lỗi liên tiếp (`BANK_BREAKER_THRESHOLD`). Khi mở, mọi lời gọi thất bại ngay (đo được khoảng 8ms thay vì khoảng 8s) và không chạm tới bank.
- Sau `BANK_BREAKER_OPEN_TIMEOUT` thì chuyển sang half-open: cho đúng một probe đi qua. Probe thành công thì đóng lại, thất bại thì mở lại.
- Kết quả của lời gọi bắt đầu trước khi breaker đổi trạng thái sẽ bị bỏ qua (dùng số thế hệ). Một lời gọi chậm không thể "đóng hộ" breaker.
- Tự viết thay vì dùng thư viện, vì chỉ khoảng 100 dòng, dễ test bằng clock giả, và đây là kỹ năng cần nắm.

### 6. Kết quả không xác định → `pending`, không bao giờ đoán
- `Charge` trả `UNAVAILABLE`/`DEADLINE_EXCEEDED` và payment **giữ `pending`**. Booking trả **503 + Retry-After**, order vẫn `pending`.
- Gọi lại confirm là an toàn: cùng order → cùng payment → cùng idempotency key.
- Câu trả lời của bank được ghi lại bằng context tách khỏi việc huỷ của bên gọi (`context.WithoutCancel` + timeout riêng).
  Tiền đã đi thì không được "quên" chỉ vì client vừa timeout.

### 7. Đối soát (`cmd/worker`): bank là nguồn sự thật về việc tiền đã di chuyển hay chưa
1. Payment `pending` quá `RECONCILE_PENDING_GRACE` → hỏi bank theo key.
   - Bank có charge → settle (`resolved`).
   - Bank không có và đã quá `RECONCILE_ABANDON_AFTER` → `failed/abandoned`.
     Câu `UPDATE` có điều kiện `updated_at <= cutoff` sẽ thua một lần charge đang chạy song song.
2. Lấy danh sách charge của bank trong `RECONCILE_WINDOW` rồi so từng cái:
   - Trạng thái của mình chậm hơn bank thì sửa theo bank (`healed`).
   - Bank có charge mà mình không có payment → `orphan_charge`.
   - Lệch số tiền → `amount_mismatch`.
   - Trạng thái mâu thuẫn → `status_conflict`.
   - Mình nghĩ đã thu nhưng bank không có → `missing_at_bank`.
3. Ledger: tổng = 0; `bank_clearing` = tổng các payment `succeeded`.

Các phát hiện cần người xử lý được log ở mức ERROR và đếm bằng `reconciliation_findings_total{kind}`.

### 8. Bù trừ (compensation) ở booking
- Charge thành công nhưng order đã hết hạn hoặc bị huỷ trong lúc chờ → booking gọi `Refund` và trả 409.
- Để thu hẹp khe hở này, confirm từ chối bắt đầu thanh toán khi hold còn ít hơn `PAYMENT_MIN_HOLD_LEFT`.
- Nếu refund cũng lỗi → log ERROR `REFUND FAILED` để người vận hành xử lý. Phase 4 thay bằng saga + outbox, tự retry cho tới khi xong.

## Consequences

- ✅ Không bao giờ trừ tiền hai lần. Có test cho: 500 sau xử lý, treo sau xử lý, 20 lời gọi đồng thời cùng một order, và kịch bản hỗn loạn có kèm refund.
- ✅ Bank chết thì booking vẫn nhanh (breaker) và không làm bank chết thêm (không retry chồng tầng).
- ❌ Thời gian chờ xấu nhất của confirm xấp xỉ `PAYMENT_TIMEOUT` (8s): số lần thử × attempt timeout của bank bị chặn bởi deadline đó.
  Muốn nhanh hơn thì giảm `BANK_ATTEMPT_TIMEOUT`/`BANK_MAX_ATTEMPTS`, đổi lại tỉ lệ `pending` sẽ cao hơn.
- ❌ Mock bank lưu trong bộ nhớ: restart là mất. Đối soát sau đó sẽ báo `missing_at_bank` — đúng hành vi, vì "bank" đã mất dữ liệu.
- ❌ Breaker nằm trong từng process. Nhiều replica thì mỗi replica tự học trạng thái bank. Chấp nhận được, vì không cần đồng bộ.
