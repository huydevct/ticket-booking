# ADR-0011: Checkout là saga do booking điều phối (orchestration), giao tiếp với payment qua Kafka

- **Status:** Accepted
- **Date:** 2026-12-02
- **Deciders:** huydevct
- **Supersedes:** phần "confirm gọi gRPC `Charge` đồng bộ" của [ADR-0007](0007-payment-service-grpc.md)

## Context

Phase 3: `POST /v1/orders/{id}/confirm` gọi gRPC `Charge` **đồng bộ** rồi bán ghế. Vấn đề:

- Payment chậm hoặc chết → request HTTP treo tới timeout, trả 503, order vẫn `pending`, người dùng phải tự bấm lại. Hold có thể hết hạn
  trong lúc đó → phải refund thủ công ngay trong request.
- Booking crash **sau** khi payment trừ tiền nhưng **trước** khi bán ghế → khách mất tiền mà không có vé, không ai sửa.
- Hai service gắn chặt về availability: payment down = không ai thanh toán được.

Checkout là một **transaction phân tán qua 2 DB** (booking, payment). Không có 2PC (ADR-0010), nên dùng **saga**: chuỗi bước local,
mỗi bước có bước bù (compensation) để quay lại khi bước sau thất bại.

## Options considered

### Option A — Giữ gRPC đồng bộ, thêm retry
- ✅ Đơn giản, người dùng biết kết quả ngay.
- ❌ Không giải quyết crash giữa hai DB; availability vẫn dính nhau.

### Option B — Choreography: mỗi service phản ứng với sự kiện của service kia
- ✅ Không có điểm điều phối trung tâm, service lỏng lẻo hơn.
- ❌ Luồng nghiệp vụ nằm rải rác ở các consumer; khó trả lời "order X đang ở bước nào, chờ gì, quá hạn chưa?".
- ❌ Timeout và compensation khó: ai phát hiện "payment im lặng quá lâu"? Thêm service thứ ba (ticket, notification) thì số cạnh tăng nhanh.

### Option C — Orchestration: booking giữ state machine của saga, gửi command, nhận event
- ✅ Một chỗ duy nhất biết trạng thái (`order_sagas`), deadline của từng bước, và quyết định bù trừ.
- ✅ Payment chỉ là "người làm theo lệnh" idempotent, không cần biết về order/ghế.
- ❌ Booking gắn với contract của payment (command/event). Orchestrator phức tạp hơn.

## Decision

Chọn **Option C**. Contract: `proto/payment/v1/messages.proto`.
Topic `payment.commands` (booking → payment) và `payment.events` (payment → booking), **key = order_id**.

```
confirm (1 tx): order pending→confirming, gia hạn hold, saga awaiting_payment (deadline = now + STEP_TIMEOUT),
                outbox ChargeRequested                                              → 202 Accepted
PaymentSucceeded: order→confirmed, ghế→sold, saga completed
                  (nếu ghế đã mất vì hold hết hạn → order failed "seats_lost", saga compensating, RefundRequested)
PaymentFailed:    order→failed "payment_declined:<lý do>", nhả ghế, saga aborted
Quá deadline:     hỏi payment qua gRPC GetPayment (nếu có) → biết kết quả thì áp dụng như event;
                  chưa biết và còn lượt → gửi lại ChargeRequested (idempotent), deadline mới;
                  hết lượt → order failed "payment_timeout", nhả ghế, RefundRequested, saga compensating
compensating:     chờ PaymentRefunded / PaymentFailed → compensated; quá hạn → gửi lại RefundRequested (giãn dần), log ERROR khi quá nhiều lần
```

Các quyết định chi tiết:

- **Một transaction cho mỗi bước**, theo thứ tự khoá cố định: khoá order trước, saga sau (tránh deadlock giữa consumer và timeout job).
  Event được dedupe bằng inbox (ADR-0012) trong cùng transaction.
- **Event trễ không hồi sinh order**: saga đã `compensating` mà nhận `PaymentSucceeded` thì bỏ qua — refund đã được yêu cầu và
  payment sẽ refund. Mọi transition ngoài bảng trên đều bị bỏ qua (an toàn với event lặp/đến muộn).
- **Hold được gia hạn** tới `now + STEP_TIMEOUT × (MAX_ATTEMPTS + 1)` khi bắt đầu saga, để ghế không bị người khác lấy trong lúc chờ.
  Worker chết lâu hơn thế vẫn đúng: thanh toán thành công nhưng ghế đã mất → `seats_lost` + refund.
- **Payment idempotent theo order_id**: `ChargeRequested` lặp → công bố lại kết quả cũ, không trừ tiền lần hai. `RefundRequested` khi
  **chưa có payment** (command charge còn kẹt trong retry topic) → tạo payment *tombstone* `failed/cancelled` → charge đến muộn
  thấy tombstone và không trừ tiền. `RefundRequested` khi payment còn `pending` → bỏ qua; đối soát settle nó, saga hỏi lại sau.
- **Payment phát event trong transaction đổi trạng thái** (`settle`, `abandon`) qua outbox → không thể đổi trạng thái mà không báo.
- HTTP `confirm` trả **202** + `Location` + `Retry-After`; client poll `GET /v1/orders/{id}`. Trạng thái mới: `confirming`, `failed` (+ `failure_reason`).
- gRPC giữ lại cho **truy vấn** (`GetPayment`) — dùng khi một bước quá hạn để không gửi lại command vô ích.

## Evidence

- `services/booking/internal/e2e/saga_test.go`: thành công, bị từ chối, timeout → gửi lại → bù trừ, event lặp, event trễ sau bù trừ,
  thanh toán xong nhưng mất ghế, hỏi payment trước khi gửi lại.
- `services/payment/internal/e2e/commands_test.go`: charge lặp, bank sập (lỗi tạm thời), tombstone chặn charge đến muộn, refund khi `pending`.
- `pipeline_test.go`: đường đi thật qua Redpanda (relay → Kafka → consumer → saga), message lặp, message độc vào DLQ.
- `make chaos-saga` (5 binary thật, kill -9 payment): outage ngắn → 30/30 order confirmed; outage dài → order chờ quá hạn bị failed và
  **được refund**, confirmed ⇔ payment succeeded, ledger cân.

## Consequences

- Người dùng không còn bị treo khi payment chậm; payment down chỉ làm chậm việc xác nhận, không làm hỏng dữ liệu.
- API đổi hành vi (confirm bất đồng bộ, 202): client phải poll (Phase 5 có thể đẩy qua WebSocket/SSE).
- Outage dài hơn "độ kiên nhẫn" của saga (`STEP_TIMEOUT × (MAX_ATTEMPTS+1)`, mặc định 2 phút) → order failed dù khách có thể đã bị trừ tiền
  rồi được hoàn. Đánh đổi có chủ đích: không giữ ghế vô thời hạn. Cải tiến sau: command mang `expires_at` để payment bỏ qua charge
  đã quá hạn thay vì trừ rồi hoàn (tốn phí giao dịch ở bank thật).
- Thêm một service vào luồng (vé điện tử, email) → thêm bước vào state machine của booking, không cần sửa payment.
