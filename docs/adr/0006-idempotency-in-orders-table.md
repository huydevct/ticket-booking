# ADR-0006: Idempotency cho `POST /v1/orders` — lưu khoá ngay trong bảng `orders`

- **Status:** Accepted
- **Date:** 2026-12-01
- **Deciders:** huydevct

## Context

Client gửi lại request đặt ghế khi mạng chập chờn, timeout hoặc người dùng bấm hai lần. Nếu server xử lý lần hai như một request mới,
người dùng có thể giữ thêm ghế ngoài ý muốn (và sau này bị trừ tiền hai lần). Mỗi request phải mang header `Idempotency-Key`.

## Options considered

### Option A — Middleware lưu response vào bảng/kho riêng (kiểu Stripe)
Ghi khoá "đang xử lý" → chạy handler → lưu status + body.
- ✅ Ưu: dùng chung cho mọi endpoint; replay đúng từng byte, kể cả lỗi.
- ❌ Nhược: bước "lưu response" nằm **ngoài** transaction nghiệp vụ. Nếu process chết sau khi commit order nhưng trước khi lưu response,
  lần retry sẽ chạy lại và **tạo order thứ hai**. Muốn đúng tuyệt đối phải xử lý trạng thái "đang xử lý" bị bỏ dở, thêm nhiều trường hợp biên.

### Option B — Lưu khoá trong Valkey
- ✅ Ưu: nhanh.
- ❌ Nhược: không cùng transaction với Postgres → cùng vấn đề như A; mất dữ liệu khi Valkey restart.

### Option C — Cột `idempotency_key` + `request_hash` trong bảng `orders`, `UNIQUE (user_id, idempotency_key)`
- ✅ Ưu: khoá được ghi **trong cùng transaction** với việc giữ ghế → hoặc có order + khoá, hoặc không có gì. Không thể có order thứ hai.
  Hai request trùng chạy song song: request sau **chờ ở unique index** rồi nhận lỗi trùng khoá → đọc order của request trước và trả lại.
- ❌ Nhược: chỉ áp dụng cho endpoint tạo order; request thất bại (409) không được ghi nhớ — retry với cùng khoá sẽ thử lại (vô hại vì lần trước không có tác dụng phụ).

## Decision

Chọn **Option C**.

1. Header `Idempotency-Key` bắt buộc (≤ 255 ký tự), phạm vi theo từng user.
2. `request_hash` = SHA-256(event_id + seat_ids đã sắp xếp) — thứ tự ghế không làm request khác đi.
3. Luồng: tìm order theo (user, key) **trước tiên** → nếu có: hash khớp → trả lại order với `201` + `Idempotent-Replayed: true`; hash khác → `422`.
   Nếu chưa có: trong transaction **INSERT order trước**, rồi mới giữ ghế — để request trùng đồng thời bị chặn ở unique index thay vì tranh ghế.
4. Replay luôn được kiểm tra trước các kiểm tra khác (event còn bán không…), để retry sau khi event đóng bán vẫn nhận lại đúng order cũ.

## Consequences

- Phản hồi replay được dựng lại từ trạng thái **hiện tại** của order (ví dụ đã `confirmed`), không phải bản sao từng byte của lần đầu. Chấp nhận được: client quan tâm đến order, không phải byte.
- Khi có endpoint thanh toán (Phase 3), cũng dùng cùng nguyên tắc: khoá idempotency nằm trong cùng transaction với tác dụng phụ (ledger).
