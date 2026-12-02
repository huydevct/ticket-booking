# ADR-0014: Flash sale — waiting room trên Valkey (sorted set + mở cửa theo cửa sổ thời gian), admission token ký HMAC, rate limit token bucket

- **Status:** Accepted
- **Date:** 2026-12-02
- **Deciders:** huydevct

## Context

Mở bán vé hot: 50k người bấm cùng một giây cho 2k ghế. Không có gì chắn phía trước thì cả 50k request `POST /v1/orders` đập vào
Postgres cùng lúc: pool hết kết nối, latency của **mọi** người tăng vọt, phần lớn chỉ nhận 409 sau nhiều giây. Ai nhanh tay/nhiều bot hơn thì thắng.

Cần:

1. **Waiting room**: xếp hàng công bằng (đến trước vào trước), cho vào với tốc độ hệ thống chịu được, báo vị trí/thời gian chờ.
2. **Rate limit theo user**: một người (hoặc bot dùng một tài khoản) không được bắn hàng trăm request/giây.

Cả hai phải đúng khi booking API chạy **nhiều replica**, và không được thêm việc nặng vào đường nóng `PlaceOrder`.

## Options considered

### Waiting room
- **Hàng đợi trong bộ nhớ của API**: ❌ mỗi replica một hàng riêng, không công bằng, mất khi restart.
- **Bảng Postgres**: ❌ đúng thứ ta đang muốn bảo vệ khỏi bị dội.
- **Valkey sorted set + job nền định kỳ "mở cửa" cho N người**: ✅ quen thuộc. ❌ Thêm job phải chạy đúng một bản (leader), job chết → hàng đứng im.
- **Valkey sorted set + mở cửa lười trong Lua script** (chọn): mỗi lần join/hỏi vị trí, script tính số người được vào theo thời gian đã trôi.
  ✅ Không có job nền; nhiều replica dùng chung trạng thái; mọi bước nguyên tử. ❌ Việc mở cửa chỉ "chạy" khi có người hỏi
  (người chờ luôn poll theo `Retry-After`, nên thực tế không sao).

### Kiểm tra lúc đặt vé
- **Hỏi lại Valkey trong `PlaceOrder`**: ❌ thêm round-trip và điểm lỗi vào đường nóng.
- **Admission token ký HMAC (JWT HS256)** (chọn): "user U được đặt ghế của event E tới T". `PlaceOrder` chỉ verify chữ ký — không I/O.

### Rate limit
- **Fixed window** (`INCR` + `EXPIRE`): ❌ cho phép gấp đôi giới hạn ở ranh giới hai cửa sổ.
- **Sliding log** (sorted set timestamp): ✅ chính xác. ❌ Bộ nhớ O(số request) mỗi user.
- **Token bucket trong Lua** (chọn): ✅ O(1) bộ nhớ (2 field), cho phép burst có kiểm soát, tốc độ trung bình đúng; refill tính theo thời gian
  trôi nên không cần job.
- **In-memory mỗi replica** (`x/time/rate`): ❌ giới hạn thật = giới hạn × số replica.

## Decision

**Waiting room** (`adapter/valkey/waitingroom.go`, bật theo event: `waiting_room: true`, migration 00005):

```
KEYS {event}: queue (zset user → số thứ tự join), seq (INCR), state {admitted, window, used}
join:  ZADD nếu chưa có (join lại giữ chỗ cũ)
mở cửa: thời gian chia thành cửa sổ WAITING_ROOM_INTERVAL; mỗi cửa sổ cấp WAITING_ROOM_BATCH suất cho đầu hàng.
        Suất không dùng hết của cửa sổ cũ bị bỏ (không "tích luỹ"): đám đông đến sau một lúc vắng vẫn chỉ vào đúng tốc độ.
rank < admitted  →  đã vào: cấp admission token (TTL ADMISSION_TOKEN_TTL); ngược lại: vị trí, thời gian chờ ước tính, Retry-After
```

- Không ai bị xoá khỏi hàng → rank ổn định, "được vào" chỉ là `rank < admitted`. Key hết hạn khi event bắt đầu.
- Ba key dùng chung hash tag `{event_id}` → chạy được trên Valkey Cluster.
- `POST /v1/events/{id}/queue` (join, idempotent), `GET` (hỏi vị trí, nhận token mới khi token cũ hết hạn).
- `PlaceOrder` cho event có waiting room yêu cầu header `Admission-Token`: chữ ký, audience riêng (`booking-admission` —
  access token và admission token không dùng thay nhau được dù chung khoá), đúng user, đúng event, còn hạn → không thì 403.
  Replay idempotent (cùng `Idempotency-Key`) vẫn chạy trước bước này.

**Rate limit** (`adapter/valkey/ratelimit.go`): token bucket theo user (`RATE_LIMIT_BURST` token, nạp `RATE_LIMIT_PER_SECOND`/s) cho các endpoint
ghi của người mua: đặt vé, confirm, huỷ, join hàng. Vượt → **429** + `Retry-After`; mọi response có `RateLimit-Limit` / `RateLimit-Remaining`.

**Khi Valkey lỗi**: rate limit **fail open** (cho qua, log WARN) — mất Valkey không được kéo sập cả API; waiting room trả **503**
(không thể cho vào mà không biết hàng đợi). Vì cả hai tự xuống cấp, `/readyz` chỉ kiểm tra Valkey khi `HOLD_STRATEGY=redis`.

## Evidence

- `adapter/valkey/waitingroom_test.go`: vào theo đúng thứ tự join và đúng tốc độ; không tích luỹ suất sau lúc vắng; 50 join đồng thời
  nhận 50 vị trí khác nhau.
- `adapter/valkey/ratelimit_test.go`: burst, refill, trần burst sau khi nghỉ lâu, bucket theo key; 100 request đồng thời → đúng 10 qua.
- `adapter/authn/admission_test.go`: token sai event/user, hết hạn, sai chữ ký, access token dùng làm admission token → đều bị từ chối.
- `e2e/flashsale_test.go`: luồng HTTP đầy đủ (403 không token → join → 2 người vào, người thứ 3 chờ với `Retry-After` → 1 giây sau được vào →
  token hết hạn → lấy token mới) và rate limit 429 qua HTTP, tất cả kiểm tra theo `openapi.yaml`.

## Consequences

- Đặt vé ở event flash sale tốn thêm một bước cho client (join → poll → order) nhưng Postgres chỉ nhận tối đa `BATCH/INTERVAL` người mua mới mỗi giây.
- Người đã được vào **vẫn được vào** (token hết hạn thì xin lại): chặn lạm dụng bằng rate limit và giới hạn ghế/order, không bằng thu hồi suất.
- Một tài khoản = một chỗ trong hàng; chống bot nhiều tài khoản (CAPTCHA, xác minh) nằm ngoài phạm vi.
- Tốc độ mở cửa là cấu hình tĩnh. Bước tiếp theo nếu cần: điều chỉnh theo tải thật (p99 latency, số hold đang mở) — adaptive admission.
- Rate limit theo user không chặn được tấn công không đăng nhập (login, register) → cần thêm giới hạn theo IP ở edge (Cloudflare) — Phase 7.
