# ADR-0002: Dùng sqlc + pgx thay vì ORM

- **Status:** Accepted
- **Date:** 2026-12-01
- **Deciders:** huydevct

## Context

Booking service cần kiểm soát chặt SQL: lock hàng (`SELECT ... FOR UPDATE`), keyset pagination với so sánh tuple,
`COPY` để tạo hàng nghìn ghế, và sắp tới (Phase 2) là các câu `UPDATE ... WHERE status = 'available'` có điều kiện.
Đây là những chỗ ORM thường che khuất hoặc sinh SQL khó đoán.

## Options considered

### Option A — ORM (GORM, ent)
- ✅ Ưu: ít code tay, có sẵn quan hệ, migration tự động.
- ❌ Nhược: SQL sinh ra khó đoán; lock/keyset/COPY phải "thoát" ra raw SQL; lỗi kiểu dữ liệu phát hiện lúc chạy; reflection chậm hơn.

### Option B — `database/sql` / pgx viết tay hoàn toàn
- ✅ Ưu: toàn quyền kiểm soát.
- ❌ Nhược: nhiều boilerplate `Scan`, dễ lệch giữa câu SQL và struct.

### Option C — sqlc + pgx/v5
- ✅ Ưu: viết SQL thật, sqlc **kiểm tra SQL với schema lúc generate** và sinh code Go có kiểu; pgx là driver Postgres nhanh nhất, hỗ trợ `COPY`, kiểu `uuid`, `timestamptz`.
- ❌ Nhược: query động (filter tuỳ chọn) phải viết bằng `sqlc.narg(...) IS NULL OR ...`; phải chạy `make generate` sau khi sửa SQL.

## Decision

Chọn **Option C**. Schema nằm ở `migrations/` (goose), query ở `internal/adapter/postgres/queries/`, code sinh ra ở `sqlcgen/` (được commit).
Code sinh ra **không lọt ra ngoài** package `postgres`: repository map sang kiểu domain.

## Consequences

- Sửa schema/query → `make generate`; CI (Phase 8) sẽ kiểm tra code sinh ra không bị lệch (`sqlc diff`).
- Lỗi Postgres (unique, foreign key) được dịch sang lỗi domain tại một chỗ duy nhất (`mapErr`).
- Xem lại nếu cần query rất động (search nhiều tiêu chí) — khi đó cân nhắc query builder (squirrel) cho riêng chỗ đó.
