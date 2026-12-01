# ADR-0004: Tài liệu API bằng OpenAPI viết tay (contract-first) + contract test

- **Status:** Accepted
- **Date:** 2026-12-01
- **Deciders:** huydevct

## Context

Cần Swagger để xem và thử API. Rủi ro lớn nhất của tài liệu API là **lệch khỏi code** theo thời gian.

## Options considered

### Option A — swaggo/swag (sinh spec từ comment trong code)
- ✅ Ưu: phổ biến, spec nằm cạnh handler.
- ❌ Nhược: chỉ sinh Swagger 2.0; comment không được compiler kiểm tra nên vẫn lệch được; làm handler rối; khó mô tả `oneOf`, `nullable`, problem+json.

### Option B — Sinh code server từ spec (oapi-codegen)
- ✅ Ưu: spec là nguồn sự thật, code tuân theo spec.
- ❌ Nhược: thêm một lớp code sinh ra; khó tuỳ biến middleware/lỗi theo kiểu riêng; thêm một thứ phải học cùng lúc.

### Option C — Viết tay OpenAPI 3.0, phục vụ Swagger UI, và kiểm tra bằng contract test
- ✅ Ưu: spec rõ ràng, đọc được; dùng được cho client codegen sau này; **e2e test validate mọi response thật với spec** (kin-openapi) → lệch là test đỏ.
- ❌ Nhược: phải sửa spec bằng tay khi thêm endpoint; chỉ kiểm tra những gì e2e có gọi.

## Decision

Chọn **Option C**.

- Spec: `services/booking/api/openapi.yaml` (OpenAPI 3.0.3 — 3.1 chưa được tool hỗ trợ đầy đủ), embed vào binary.
- `GET /openapi.yaml` trả spec, `GET /docs` trả Swagger UI (bản pinned trên CDN). Tắt bằng `DOCS_ENABLED=false`.
- E2E test validate response với spec, bật `IncludeResponseStatus` để **status code chưa khai báo cũng làm test fail**.

## Consequences

- Thêm/sửa endpoint = sửa spec + e2e test trong cùng PR (ghi trong `docs/development.md`).
- Phase 8: lint spec trong CI (ví dụ `redocly lint` hoặc `vacuum`).
- Nếu sau này cần client SDK, có thể sinh từ chính file spec này.
