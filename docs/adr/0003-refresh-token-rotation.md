# ADR-0003: Access token JWT ngắn hạn + refresh token opaque có rotation và phát hiện reuse

- **Status:** Accepted
- **Date:** 2026-12-01
- **Deciders:** huydevct

## Context

API cần xác thực stateless cho các request thường (không query DB mỗi lần), nhưng vẫn phải đăng xuất được
và giảm thiệt hại khi token bị lộ.

## Options considered

### Option A — Chỉ JWT, thời hạn dài
- ✅ Ưu: đơn giản, hoàn toàn stateless.
- ❌ Nhược: không thu hồi được; lộ token = mất tài khoản tới khi hết hạn.

### Option B — Session ID lưu server (cookie)
- ✅ Ưu: thu hồi tức thì.
- ❌ Nhược: mỗi request phải tra session store; khó dùng cho nhiều service (Phase 3+).

### Option C — JWT access token 15 phút + refresh token opaque, rotation, phát hiện reuse
- ✅ Ưu: request thường không chạm DB; refresh token thu hồi được; phát hiện token bị đánh cắp.
- ❌ Nhược: phức tạp hơn; client gửi refresh trùng (2 tab) sẽ bị đăng xuất.

## Decision

Chọn **Option C**:

- **Access token:** JWT HS256, 15 phút, claim `sub`, `role`, `iss`, `aud`, `exp`, `jti`. Khi verify chỉ chấp nhận `HS256` (chặn `alg: none` / algorithm confusion), bắt buộc `exp`, kiểm tra `iss`/`aud`.
- **Refresh token:** 32 byte ngẫu nhiên (base64url), DB chỉ lưu SHA-256. Hạn 30 ngày.
- **Family:** mỗi lần login là một family. Refresh → token cũ `revoked_at` + `replaced_by`, cấp token mới cùng family, trong một transaction có `SELECT ... FOR UPDATE`.
- **Reuse:** dùng lại token đã rotate → thu hồi cả family, **commit** việc thu hồi, rồi trả 401.
- **Logout:** thu hồi family; idempotent (token lạ vẫn trả 204, không tiết lộ gì).
- **Password:** argon2id (m=19 MiB, t=2, p=1 theo OWASP); login với email không tồn tại vẫn chạy verify trên một hash giả để thời gian phản hồi giống nhau.

## Consequences

- Thu hồi access token phải chờ tối đa 15 phút (chấp nhận).
- Bảng `refresh_tokens` lớn dần → cần job dọn token hết hạn (để dành cho Phase 2/4 khi có worker).
- Khi có nhiều service (Phase 3), có thể chuyển sang ký bất đối xứng (EdDSA/RS256) để service khác verify mà không cần biết secret.
- Refresh token đang trả trong JSON body (phù hợp API client). Nếu có frontend web, nên chuyển sang cookie `HttpOnly; Secure; SameSite=Strict`.
