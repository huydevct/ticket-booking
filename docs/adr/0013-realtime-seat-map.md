# ADR-0013: Seat map realtime — service riêng, WebSocket, fan-out bằng Kafka tail reader, version theo ghế

- **Status:** Accepted
- **Date:** 2026-12-02
- **Deciders:** huydevct

## Context

Trong flash sale, hàng nghìn người cùng nhìn một seat map. Poll `GET /v1/events/{id}/seats` mỗi vài giây thì vừa chậm
(ghế đã bị giữ mà màn hình vẫn "trống" → người dùng bấm, nhận 409), vừa nặng: 10k client × 1 request/2s = 5k req/s vào Postgres
chỉ để đọc lại một bảng hầu như không đổi. Cần **đẩy** thay đổi trạng thái ghế tới trình duyệt.

Các ràng buộc:

- Booking API chạy nhiều replica; trình duyệt nối vào replica nào cũng phải nhận **mọi** thay đổi của event nó xem.
- Kết nối dài sống cả chục phút: không được để chúng chiếm tài nguyên của API (deploy, scale, timeout khác nhau).
- Client chậm (mạng 3G, tab nền) không được làm chậm người khác hay làm server phình bộ nhớ.
- Thay đổi ghế phải được công bố **không thể bị bỏ sót** khi transaction commit (không dual write — ADR-0010).

## Options considered

### Transport
- **Polling**: ❌ như trên.
- **SSE** (`text/event-stream`): ✅ một chiều đúng nhu cầu, chạy trên HTTP thường, trình duyệt tự reconnect (`EventSource`),
  qua Cloudflare dễ. ❌ Phát hiện client chết chỉ nhờ ghi lỗi (TCP có thể mất nhiều phút mới báo); `EventSource` không gửi được header
  `Authorization`; HTTP/1.1 giới hạn 6 kết nối/domain cho mỗi trình duyệt.
- **WebSocket** (`coder/websocket`) (chọn): ✅ ping/pong ở tầng giao thức → phát hiện peer chết trong `PING_INTERVAL + PING_TIMEOUT`;
  hai chiều nếu sau này cần (đăng ký nhiều event trên một kết nối); close code nói rõ lý do (1001 going away → nối replica khác).
  ❌ Phải tự làm reconnect phía client; proxy/CDN phải hỗ trợ Upgrade (Cloudflare Tunnel hỗ trợ).

### Fan-out giữa các replica
- **Redis pub/sub**: ✅ đơn giản, latency thấp. ❌ Thêm một đường đi dữ liệu thứ hai ngoài Kafka; fire-and-forget, không thứ tự
  theo key, không replay để debug.
- **Kafka consumer group**: ❌ mỗi partition chỉ đến **một** replica → client ở replica khác không nhận.
- **Kafka tail reader, không consumer group** (chọn): mỗi replica tự đọc **mọi** partition từ cuối topic, không commit offset.
  ✅ Dùng lại đúng đường outbox → Kafka đã có, giữ thứ tự theo `event_id`, xem được bằng Redpanda Console.
  ❌ Mỗi replica đọc toàn bộ topic (ổn: seat event nhỏ, vài trăm byte); replica khởi động lại bỏ qua những gì đã xảy ra lúc nó tắt —
  không sao vì client của nó cũng bị ngắt và sẽ tải lại snapshot.

### Đặt ở đâu
- **Trong booking API**: ❌ kết nối dài làm rolling deploy API chậm, và bộ nhớ của 10k kết nối dính vào service đang xử lý giao dịch.
- **Service riêng `services/realtime`** (chọn): không cần DB, chỉ cần Kafka; scale theo số kết nối, độc lập với lưu lượng đặt vé.

## Decision

```
booking (tx đổi ghế) ── outbox ──▶ booking.seat-events (key = event_id) ──▶ realtime replica 1 ─▶ hub ─▶ WebSocket clients
                                                                       └──▶ realtime replica 2 ─▶ hub ─▶ WebSocket clients
```

- **Phát hiện thay đổi**: `seatRepo` (adapter Postgres) là nơi duy nhất ghi trạng thái ghế. Mọi lệnh `UPDATE` đổi status (giữ, bán, nhả)
  đều `version = version + 1 … RETURNING` rồi ghi `SeatsChanged` vào outbox **trong cùng transaction** — use case không thể quên báo.
  Ghi trạng thái ghế ngoài transaction sẽ trả lỗi.
- **Version theo ghế** (`seats.version`, migration 00005) thay vì sequence theo event: dòng ghế đằng nào cũng đang bị update nên không thêm
  contention (một counter theo event sẽ thành hot row đúng lúc flash sale). Client chỉ áp dụng update có version **lớn hơn** cái nó đang có
  → an toàn với message lặp (at-least-once) và với việc snapshot REST chồng lên stream.
- **Giao thức client**: nối WS → chờ `{"type":"subscribed"}` → tải snapshot REST (có `version`) → áp dụng update theo version.
  Update đến trước snapshot cũng được merge theo version, nên không mất gì giữa hai bước.
- **Backpressure**: hub giữ một channel **có giới hạn** (`WS_CLIENT_BUFFER`, 64) cho mỗi client; `Publish` không bao giờ chặn —
  buffer đầy thì client bị **ngắt** (không gửi close frame: socket của nó có thể đã đầy, close handshake sẽ treo nhiều giây).
  Client hiểu mọi lần đóng bất thường là "nối lại + tải lại snapshot". Thêm: `WS_WRITE_TIMEOUT` cho mỗi message, ping mỗi
  `WS_PING_INTERVAL` (không có pong trong `WS_PING_TIMEOUT` → ngắt), `WS_MAX_CONNECTIONS` (vượt → 503).
- **Mỗi kết nối 2 goroutine**: một ghi (select trên buffer, ping, shutdown), một đọc (xử lý pong/close; client gửi data message → 1008).
- **Shutdown**: từ chối kết nối mới, gửi 1001 cho mọi kết nối (client nối sang replica khác), chờ tới `SHUTDOWN_TIMEOUT`.
  `http.Server.Shutdown` không chờ kết nối đã hijack, nên handler tự đếm bằng `WaitGroup`.
- Endpoint công khai (seat map vốn công khai cho event đã publish); `Origin` của trình duyệt phải là chính service hoặc nằm trong
  `WS_ALLOWED_ORIGINS` (chặn trang lạ mở kết nối bằng trình duyệt của người dùng).

## Evidence

- `services/realtime/internal/e2e`: **2 replica** + Redpanda thật — client ở replica nào cũng nhận đúng update của event mình, đúng thứ tự,
  không nhận event khác (tiêu chí "Xong khi" của Phase 5).
- `internal/ws`: client bị treo bị ngắt và tài nguyên được giải phóng; client chậm bị drop; peer chết bị ping phát hiện; client sống trả lời
  ping; 503 khi quá giới hạn; origin lạ bị từ chối; shutdown gửi 1001. Chạy với `-race` và `goleak`.
- `booking/internal/adapter/postgres`: giữ → bán ghi đúng 2 message, version 1 → 2; nhả khi không còn gì để nhả không ghi gì.
  `booking/internal/e2e/pipeline_test.go`: relay đẩy `held v1` rồi `sold v2` lên Kafka, key = event.
- `make ws-fanout` (binary thật, 10 000 kết nối, máy dev): 2 goroutine/kết nối, ~19 KiB heap và ~34 KiB RSS mỗi kết nối
  (10k ≈ 190 MiB heap, 350 MiB RSS); một update tới đủ 10k client: p50 52 ms, p99 88 ms (tính từ lúc produce vào Kafka).

## Consequences

- Booking chỉ cần ghi outbox; không biết gì về WebSocket. Muốn đẩy thêm loại thông báo (trạng thái order cho người mua) → thêm message vào
  topic + loại update ở realtime, không đổi kiến trúc.
- Thêm một service để deploy/giám sát; metrics `realtime_connections`, `realtime_slow_clients_dropped_total`,
  `realtime_feed_delay_seconds` (Phase 6 dựng dashboard/alert).
- Mỗi replica đọc toàn bộ topic: khi số replica × lưu lượng seat event lớn (không phải ở quy mô này) → chuyển sang lọc theo event
  (mỗi replica chỉ đọc partition của những event có client) hoặc Redis pub/sub theo kênh event.
- Ở 100k+ kết nối/replica, 2 goroutine + buffer bufio mỗi kết nối sẽ là chi phí chính → khi đó mới cân nhắc epoll (gobwas/ws, netpoll).
