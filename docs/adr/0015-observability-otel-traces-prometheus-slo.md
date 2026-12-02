# ADR-0015: Observability — trace bằng OpenTelemetry, metrics bằng Prometheus (exemplar nối hai bên), SLO theo burn rate

- **Status:** Accepted
- **Date:** 2026-12-02
- **Deciders:** huydevct

## Context

Từ Phase 4, một lần checkout đi qua 5 process: booking-api → outbox → booking-worker → Kafka → payment-worker → bank
→ Kafka → booking-worker, cộng realtime cho seat map. Khi một request chậm, log (có `trace_id` từ Phase 4) chỉ cho biết
*nó chậm*, không cho biết *chậm ở đâu*. Mục tiêu Phase 6: **từ một request chậm, lần ra được span gây chậm trong Grafana**.

Hiện trạng trước phase này:

- Span đã được tạo (HTTP server, Kafka consumer) và `traceparent` đã đi qua Kafka header, nhưng **không export đi đâu**.
- Không có span cho SQL, Valkey, gRPC, HTTP gọi bank. payment-api không bật tracing.
- Metrics Prometheus có ở payment (gRPC), các worker (Kafka, outbox, saga), realtime — **booking-api không có metrics HTTP**.
- Mỗi process tự viết một `adminHandler` gần giống nhau; không có pprof.

Ràng buộc: chạy local bằng compose, phải chuyển được lên Kubernetes (Phase 7) và Grafana Cloud free tier (Phase 8) mà không sửa code.

## Options considered

### Metrics: OTel Metrics SDK hay giữ Prometheus client?
- **OTel Metrics SDK + Prometheus exporter**: ✅ một SDK cho cả ba tín hiệu, đổi backend bằng config.
  ❌ Thêm một lớp chuyển đổi để cuối cùng vẫn ra `/metrics` cho Prometheus scrape; exemplar qua lớp này kém ổn định hơn;
  phải viết lại toàn bộ metrics đang chạy tốt.
- **Giữ `prometheus/client_golang`**: ✅ đã dùng ở mọi service, là chuẩn thực tế của Kubernetes; hỗ trợ exemplar trực tiếp
  (`ObserveWithExemplar`); Grafana Cloud nhận remote-write Prometheus. ❌ Hai thư viện (OTel cho trace, Prometheus cho metrics).

### Trace backend
- **Jaeger**: ✅ quen thuộc. ❌ Thêm một UI riêng; nối metrics ↔ trace kém hơn trong Grafana.
- **Grafana Tempo** (nhận OTLP trực tiếp): ✅ cùng hệ với Grafana (exemplar → trace một click, service graph, span metrics
  sinh từ span); Grafana Cloud free có Tempo. ❌ Lưu trữ local trên đĩa, chỉ hợp cho dev.
- **OTel Collector ở giữa**: ✅ đổi backend, lọc, tail sampling không cần sửa app. ❌ Thêm một container nữa chưa cần ở local;
  sẽ cân nhắc khi lên Kubernetes (tail sampling, gửi sang Grafana Cloud).

### Logs
- **Loki + agent thu log**: ❌ các process chạy trên host qua `make run`, thu log stdout của chúng vào Loki ở local khá vướng;
  để Phase 7 (k8s: log stdout của pod được thu tự động).
- **Giữ JSON log ra stdout, mỗi dòng có `trace_id`/`span_id`** (đã có từ Phase 4): đủ để `grep <trace_id>`; Grafana sẽ nối
  log ↔ trace khi có Loki.

## Decision

1. **Trace = OpenTelemetry SDK, export OTLP/HTTP** khi có biến chuẩn `OTEL_EXPORTER_OTLP_ENDPOINT`. Không có biến thì không
   export (span vẫn được tạo: trace ID vẫn có trong log, header, Kafka, exemplar). Sampler và resource cấu hình bằng biến chuẩn
   `OTEL_TRACES_SAMPLER(_ARG)`, `OTEL_SERVICE_NAME`, `OTEL_RESOURCE_ATTRIBUTES` — không tự đặt tên biến riêng.
2. **Span ở mọi ranh giới I/O**, đặt tên ổn định, ít giá trị:
   - HTTP server: theo route pattern (`POST /v1/orders/{id}/confirm`), không theo path thật.
   - SQL: tên query sqlc (`pg HoldSeatsConditional`), kèm `pg pool.acquire` để thấy pool cạn.
   - Valkey: `valkey EVALSHA` (+ key đầu tiên của script).
   - gRPC: stats handler `otelgrpc`, client và server.
   - Bank: transport `otelhttp`, mỗi lần thử là một span.
   - Outbox: span `publish <type>` **bắt đầu từ lúc ghi row** (`created_at`) tới khi Kafka ack — độ dài span = thời gian
     message nằm chờ trong outbox.
   - Kafka consume; realtime `fanout`.
   - Thao tác nền không có trace cha (poll, timer) **không tạo span** — không để chúng làm ngập trace thật.
3. **Metrics = Prometheus client**, RED cho mọi service. Thêm cho booking-api `http_server_requests_total{method,route,code}`,
   `http_server_request_duration_seconds{method,route}` và `http_server_active_requests`. Label chỉ lấy từ tập nhỏ, cố định:
   route pattern, không bao giờ là path, user, order.
4. **Exemplar** (`trace_id`) gắn vào mọi histogram độ trễ (HTTP, gRPC, Kafka handler, realtime fan-out); `/metrics` trả OpenMetrics
   để exemplar được scrape. Đây là cây cầu "điểm chậm trên đồ thị → trace".
5. **Admin port chung** (`pkg/admin`): `/metrics`, `/healthz`, `/readyz`, `/debug/pprof/*`. booking-api có admin port riêng `:9095`
   — pprof và metrics không bao giờ nằm trên port public.
6. **SLO + multi-window multi-burn-rate alert** (SRE workbook), viết dưới dạng recording rule Prometheus, có unit test `promtool`:
   - booking API availability 99,9 %;
   - booking API latency 99 % dưới 500 ms;
   - payment gRPC availability 99,9 %.
7. **Stack local** (compose profile `obs`): Prometheus (exemplar storage, nhận remote-write), Tempo (sinh service graph và span
   metrics), Grafana (provision sẵn datasource và dashboard "Ticket booking — RED").

## Evidence

- `make obs-up`, chạy đủ process với `OTEL_EXPORTER_OTLP_ENDPOINT=http://localhost:4318`. Một transaction khác giữ khoá dòng
  của một ghế 3 giây; `POST /v1/orders` cho ghế đó mất 2,33 s.
  - Prometheus `query_exemplars` trên `http_server_request_duration_seconds_bucket{route="/v1/orders"}` → exemplar
    `2.332s trace_id=fc336a…`.
  - Tempo trace `fc336a…`: `POST /v1/orders` 2331,6 ms, trong đó `pg HoldSeatsConditional` 2323,4 ms. Span gây chậm thấy ngay.
    Trace còn đi tiếp `publish booking.v1.SeatsChanged` (booking-worker) → `fanout` (realtime).
- Trace của một lần confirm đi qua **5 process** trong một trace ID (booking-api → booking-worker → payment-worker → mockbank →
  booking-worker → realtime). Chính trace này chỉ ra điểm nóng của ADR-0016.
- Test:
  - `TestRequestIsTracedAndMeasured` (booking e2e): exemplar mang đúng trace ID; span SQL là con của span request; path
    parameter không thành label.
  - `TestCheckoutThroughKafka`: span consume là con của span publish.
  - `TestTraceCrossesGRPCAndBank` (payment e2e): client → server gRPC → bank → mockbank.
  - `make rules-test`: các alert bắn khi lỗi 9 %; chỉ ticket (không page) khi chậm 3 %; im lặng khi khỏe.
- Chi phí: `BenchmarkObservabilityOverhead` cho thấy span + metrics + exemplar thêm ~4–6 µs và 34 alloc mỗi request (router trần
  ~0,5 µs). So với request có truy vấn DB (~1–3 ms) thì < 0,5 %.

## Consequences

- ✅ Một quy trình điều tra cố định: alert burn rate → dashboard RED → chấm exemplar trên đồ thị latency → trace → span chậm →
  `trace_id` trong log.
- ✅ Không khoá vào nhà cung cấp: OTLP + biến môi trường chuẩn; đổi sang Grafana Cloud/Collector chỉ đổi endpoint.
- ❌ Hai thư viện instrument (OTel cho trace, Prometheus cho metrics) — chấp nhận, vì mỗi cái là chuẩn ở mảng của nó.
- ❌ Local giữ 100 % trace (`parentbased_always_on`). Production phải sample (xem ROADMAP, câu "head vs tail sampling"):
  `parentbased_traceidratio` + `OTEL_TRACES_SAMPLER_ARG`, sau này tail sampling ở Collector để giữ mọi trace lỗi/chậm.
- ❌ Error budget 30 ngày trên dashboard là xấp xỉ (trung bình các tỉ lệ 5 phút, không trọng số theo traffic). Đủ cho local;
  Grafana Cloud SLO hoặc recording rule `[30d]` khi có dữ liệu thật.
- ❌ Chưa có Alertmanager: alert hiện trong Prometheus/Grafana nhưng chưa gửi đi đâu (Phase 8: gửi qua Grafana Cloud).
- Xem lại khi: span làm chậm hot path đáng kể, hoặc khi chuyển sang OTel Metrics là bắt buộc (ví dụ backend chỉ nhận OTLP).
