# Observability

Traces, metrics, logs, SLOs and profiling for every process. Decisions and their reasons:
[ADR-0015](adr/0015-observability-otel-traces-prometheus-slo.md); the performance fix that tracing revealed:
[ADR-0016](adr/0016-outbox-relay-listen-notify.md).

```
                     spans (OTLP/HTTP :4318)
  booking-api ───────────┐
  booking-worker ────────┤                ┌────────── Tempo :3200 ──── service graph + span metrics ──┐
  payment-api ───────────┼───────────────▶│  traces                                                   │ remote write
  payment-worker ────────┤                └───────────────▲───────────────────────────────────────────┘
  mockbank ──────────────┤                                │ trace by ID                               ▼
  realtime ──────────────┘                     Grafana :3000  ◀──── queries ────  Prometheus :19090
                                                     ▲                               │ scrapes /metrics (OpenMetrics:
  every process: admin port /metrics ────────────────┼───────────────────────────────┘  exemplars carry trace_id)
                 logs: JSON on stdout, each line with trace_id / span_id  (grep; Loki on Kubernetes, Phase 7)
```

## Running it

```bash
make obs-up          # infrastructure + Prometheus, Tempo, Grafana (compose profile "obs")
```

Then uncomment `OTEL_EXPORTER_OTLP_ENDPOINT=http://localhost:4318` in each `services/*/.env` (or export it in your shell) and start the
processes as usual (`make run`, `make run-worker`, …). Without the variable nothing is exported, but trace IDs still exist: in logs,
in `X-Trace-ID`, in Kafka headers and in exemplars.

| URL | What |
|---|---|
| http://localhost:3000 | Grafana (anonymous admin). Dashboard **Ticket booking → Ticket booking — RED**; **Explore → Tempo** for traces |
| http://localhost:19090 | Prometheus: targets (`/targets`), rules and alerts (`/alerts`) |
| http://localhost:3200 | Tempo API (Grafana uses it) |
| `:9091`–`:9095` `/metrics` | The processes' admin ports ([configuration.md › Ports](configuration.md#ports)) |

`make obs-down` stops the three containers, `make down` stops everything. After editing rules or `prometheus.yml`: `make obs-reload`.
Files: `compose/observability/` — `prometheus/prometheus.yml`, `prometheus/rules/slo.yml`, `prometheus/tests/slo_test.yml`, `tempo.yaml`,
`grafana/provisioning/` (datasources, dashboard provider), `grafana/dashboards/*.json`.

## Traces

OpenTelemetry SDK (`pkg/tracing`), W3C trace context. Configured with the standard variables only:

| Variable | Default | |
|---|---|---|
| `OTEL_EXPORTER_OTLP_ENDPOINT` | — | Where to send spans (OTLP/HTTP), e.g. `http://localhost:4318`. Unset: no export |
| `OTEL_TRACES_SAMPLER`, `OTEL_TRACES_SAMPLER_ARG` | `parentbased_always_on` | Production: `parentbased_traceidratio` + `0.1` (keep 10 %; children follow the root's decision) |
| `OTEL_SERVICE_NAME`, `OTEL_RESOURCE_ATTRIBUTES` | the binary's name | Override `service.name` / add attributes (e.g. `deployment.environment=prod`) |
| `OTEL_TRACES_EXPORTER=none` | | Disable export even if an endpoint is set |

Every span carries `service.name` (`booking-api`, `booking-worker`, `payment-api`, `payment-worker`, `mockbank`, `realtime`) and
`service.version` (the VCS revision of the binary).

### Spans

| Span name | Kind | Where | Notes |
|---|---|---|---|
| `POST /v1/orders/{id}/confirm` | server | booking-api | Named after the **route pattern**; `http.route`, `http.response.status_code`; 5xx = error |
| `pg <QueryName>` | client | every service | sqlc query name (`pg HoldSeatsConditional`), `pg BEGIN` / `COMMIT`, `pg COPY order_items`; `db.query.text` (parameterized SQL, no values) |
| `pg pool.acquire` | client | every service | Waiting for a pool connection — long = pool exhausted (`DATABASE_MAX_CONNS`) |
| `valkey EVALSHA` | client | booking-api | `db.valkey.key` = first key of the script (rate limit, waiting room, seat lock) |
| `publish <type>` | producer | booking-worker, payment-worker | **Starts when the row was written to the outbox**, ends when Kafka acks: its length is the outbox wait |
| `consume <type>` | consumer | both workers | Child of `publish`; `messaging.*` attributes |
| `payment.v1.PaymentService/GetPayment` | client / server | booking-worker / payment-api | `otelgrpc`; health checks and reflection are not traced |
| `bank POST` / `bank GET` | client | payment-worker, payment-api | One span **per attempt**: retries and timeouts are visible |
| `POST mockbank` | server | mockbank | Shows the injected bank latency and hangs |
| `fanout booking.v1.SeatsChanged` | consumer | realtime | One per replica; `realtime.receivers` = clients that got the update |

Rules followed by the instrumentation:

- **Span names have few distinct values** (route pattern, query name, message type) — never IDs. IDs go into attributes.
- **No root spans from background loops**: polling, timers and the relay's own queries run without a trace and create no span
  (`tracing.Start` and the pgx tracer need a parent). A trace is always something a user or a message started.
- Propagation: HTTP `traceparent` in and `X-Trace-ID` out; gRPC metadata; Kafka headers written by the outbox (`traceparent` is stored
  with the row, so the trace survives the database round trip); HTTP to the bank.

Searching in Grafana → Explore → Tempo (TraceQL):

```
{ resource.service.name = "booking-api" && duration > 500ms }            # slow requests
{ span.http.route = "/v1/orders" && status = error }                     # failed orders
{ name = "pg pool.acquire" && duration > 50ms }                          # pool exhaustion
{ name =~ "publish .*" && duration > 1s }                                # messages stuck in an outbox
```

The **Service Graph** tab (Tempo datasource) draws who calls whom with rate, errors and latency, from spans alone.

## Metrics

Prometheus client (`prometheus/client_golang`), scraped from each process's admin port. Histograms of durations carry an
**exemplar** `{trace_id="…"}` of a sampled request (`tracing.Observe`); `/metrics` speaks OpenMetrics so the exemplars are scraped, and
Prometheus runs with `--enable-feature=exemplar-storage`.

| Process (admin port) | RED | Other |
|---|---|---|
| booking-api (`:9095`) | `http_server_requests_total{method,route,code}`, `http_server_request_duration_seconds{method,route}` (exemplars), `http_server_active_requests` | |
| booking-worker (`:9093`) | `kafka_consumer_messages_total{topic,outcome}`, `kafka_consumer_handle_seconds{topic}` (exemplars) | `outbox_*`, `checkout_saga_transitions_total{from,to}` |
| payment-api (`:9091`) | `grpc_server_handled_total{grpc_method,grpc_code}`, `grpc_server_handling_seconds{grpc_method}` (exemplars) | `bank_*` |
| payment-worker (`:9092`) | as booking-worker | `outbox_*`, `bank_*`, `reconciliation_*` |
| realtime (`:9094`) | `realtime_feed_records_total{outcome}`, `realtime_feed_delay_seconds` (exemplars) | `realtime_connections`, drops, rejections ([realtime.md](realtime.md#metrics-admin-port-9094)) |
| all | | Go runtime (`go_*`) and process (`process_*`) collectors |
| Tempo → Prometheus | `traces_service_graph_request_total{client,server}`, `traces_spanmetrics_*` | Generated from spans |

**Label rule:** values must come from a small, fixed set — method, route *pattern*, status code, topic, outcome. Never a path, user,
order or event ID: every combination of label values is a time series held in Prometheus's memory, and a per-user label multiplies them
by the number of users. Unknown routes and requests rejected before routing are counted as `route="unmatched"`. Per-request detail
belongs to traces and logs; exemplars link the two. (ROADMAP Phase 6 explains this at length.)

## Logs

JSON on stdout (`pkg/logx`). Every line logged with a request's context carries `request_id`, `trace_id` and `span_id`; the access log
has method, path, status and duration. `grep <trace_id>` across all processes' output shows one checkout end to end — the same trace
ID that `X-Trace-ID`, exemplars and Tempo show. A log pipeline (Loki) comes with Kubernetes in Phase 7.

## SLOs and alerts

Rules: `compose/observability/prometheus/rules/slo.yml`. Unit tests: `make rules-test` (`promtool check config` + `promtool test rules`).

| SLO | Objective (30 days) | Bad event |
|---|---|---|
| `booking-api-availability` | 99.9 % | a `/v1` request answered with 5xx (4xx are the client's: validation, 409 seat taken, 429) |
| `booking-api-latency` | 99 % | a `/v1` request slower than 500 ms (`le="0.5"` bucket) |
| `payment-api-availability` | 99.9 % | a gRPC call ending `Unknown`, `Internal`, `Unavailable`, `DeadlineExceeded`, `DataLoss`, `Unimplemented` (health checks excluded) |

Recorded for each SLO: `slo:objective:ratio` and `slo:sli_error:ratio_rate{5m,30m,1h,2h,6h,1d,3d}`.
**Burn rate** = error ratio ÷ error budget (1 − objective): at 1 the budget lasts exactly 30 days.
One alert, `SLOBurnRateHigh`, with four rules (multi-window, multi-burn-rate — Google SRE workbook):

| Severity | Long window | Short window | Burn rate | Budget spent |
|---|---|---|---|---|
| page | 1 h | 5 m | 14.4 | 2 % in an hour |
| page | 6 h | 30 m | 6 | 5 % in 6 hours |
| ticket | 1 d | 2 h | 3 | 10 % in a day |
| ticket | 3 d | 6 h | 1 | all of it in 30 days |

Both windows must exceed the threshold: the long one proves it is significant, the short one that it is still happening (so the alert
resolves soon after a fix). Locally alerts show in Prometheus (`/alerts`) and on the dashboard; there is no Alertmanager yet.

### Operational alerts

`compose/observability/prometheus/rules/ops.yml` (tests: `tests/ops_test.yml`) covers failures that break the system before any request
fails. Each alert carries a `runbook_url` into [runbooks.md](runbooks.md):

| Alert | Expression (summary) | Severity | Why |
|---|---|---|---|
| `OutboxStuck` | `outbox_oldest_pending_age_seconds > 60` for 2 m, per job | page | The relay normally publishes within milliseconds; a minute means it is stuck (Kafka down, or a dead DB connection — found by chaos in Phase 10) |
| `KafkaDeadLetters` | any `kafka_consumer_messages_total{outcome="dead_lettered"}` increase in 15 m | ticket | A message was given up on: diagnose it |
| `KafkaConsumerRetrying` | > 50 % of messages `retried`, for 10 m | ticket | The handler's dependency is failing; lag grows |

In production these rules have to be loaded into Grafana Cloud by hand ([deployment.md › J4](deployment.md#j-everything-in-containers-demo-chaos-and-load-tests)).

## Dashboard

**Ticket booking — RED** (`compose/observability/grafana/dashboards/ticket-booking-red.json`, provisioned; edits in the UI are allowed,
export the JSON back into the repo to keep them):

1. **SLOs** — burn rate (1 h) per SLO with the alert thresholds, error budget left (30 days, approximate), firing alerts.
2. **booking-api** — requests/s per route, 5xx ratio per route, 4xx by status, **p99 per route with exemplars**, p50/p95/p99 + in-flight.
3. **payment-api** — gRPC calls per method and code, p99 with exemplars, bank attempts by outcome and breaker state.
4. **Asynchronous** — outbox backlog and oldest age, consumed messages by outcome, handler p99 (exemplars), saga transitions,
   realtime connections and seat-update delay p99 (exemplars).
5. **Go runtime** — goroutines, heap in use, CPU per process.

## From a slow request to the slow span

The "done when" of Phase 6, reproduced on the local stack:

1. Something makes one request slow — here another transaction holds a seat's row lock for 3 seconds:
   ```sql
   BEGIN; SELECT id FROM seats WHERE id = '<seat>' FOR UPDATE; SELECT pg_sleep(3); COMMIT;
   ```
   and a buyer orders that seat: `POST /v1/orders` takes 2.33 s.
2. **Dashboard → "Duration p99 by route"**: the p99 of `POST /v1/orders` jumps; the graph shows the exemplar as a dot at 2.33 s.
   (Same data from the API: `query_exemplars` on `http_server_request_duration_seconds_bucket{route="/v1/orders"}` →
   `2.332s trace_id=fc336a0fcb5a05f95f059ed470598d16`.)
3. **Click the dot → "Query with Tempo"**: the trace opens.
   ```
        0.0ms +  2331.6ms  booking-api     POST /v1/orders
        0.3ms +     1.0ms  booking-api     pg GetOrderByIdempotencyKey
        1.4ms +     0.4ms  booking-api     pg GetEvent
        1.9ms +     0.4ms  booking-api     pg BEGIN
        2.3ms +     0.8ms  booking-api     pg CreateOrder
        3.1ms +  2323.4ms  booking-api     pg HoldSeatsConditional        ◀── the slow span
     2326.7ms +     0.8ms  booking-api     pg OutboxEnqueue
     2327.5ms +     1.0ms  booking-api     pg COPY order_items
     2329.6ms +     1.8ms  booking-api     pg COMMIT
     2326.6ms +   148.9ms  booking-worker  publish booking.v1.SeatsChanged
     2468.0ms +     0.0ms  realtime        fanout booking.v1.SeatsChanged
   ```
   `HoldSeatsConditional` is an `UPDATE seats …` — 2.3 s inside one UPDATE of a few rows means waiting for a lock, not work.
4. Next step from the span: `pg_stat_activity` / `pg_locks` for who holds the lock, or the logs of that `trace_id`.

The same path works from an alert: `SLOBurnRateHigh{slo="booking-api-latency"}` → dashboard → exemplar → trace.

## Profiling (pprof)

Every admin port serves `net/http/pprof` under `/debug/pprof/` (`pkg/admin`). The admin port is internal: never publish it
(on Kubernetes it gets no Ingress; reach it with `kubectl port-forward`).

```bash
go tool pprof -http=: 'http://localhost:9095/debug/pprof/profile?seconds=30'   # CPU of booking-api while you load it
go tool pprof -http=: http://localhost:9095/debug/pprof/heap                    # live heap
go tool pprof -http=: http://localhost:9095/debug/pprof/allocs                  # allocations since start
curl -s 'http://localhost:9094/debug/pprof/goroutine?debug=1' | head -40        # goroutines of realtime, grouped by stack
curl -s -o trace.out 'http://localhost:9095/debug/pprof/trace?seconds=5' && go tool trace trace.out   # scheduler, GC, blocking
```

A CPU profile only shows time spent **on CPU**. Waiting (locks in the database, Kafka, an outbox poll) is invisible to it — that is
what traces are for. ADR-0016 is an example: the biggest latency of a checkout was waiting, found with a trace, not a profile.
(Mutex and block profiles are empty unless `runtime.SetMutexProfileFraction` / `SetBlockProfileRate` are set; they are off.)

## Benchmarks

```bash
make bench                                    # every module; BENCH=Publish COUNT=6 to narrow and repeat
make bench BENCH=SeatMap COUNT=6 > old.txt    # before a change …
make bench BENCH=SeatMap COUNT=6 > new.txt    # … and after
make benchstat old=old.txt new=new.txt        # significance-tested comparison
cd services/booking && go test -run '^$' -bench SeatMap -cpuprofile cpu.out ./internal/adapter/httpapi/ && go tool pprof -top cpu.out
```

| Benchmark | Result (i5-12400F) | What it tells |
|---|---|---|
| `httpapi.BenchmarkSeatMapEncoding` (5000 seats) | 2.4 ms, 0.95 MB, 5 007 allocs per map | Cost of serving a full seat map — why live updates beat polling it |
| `httpapi.BenchmarkObservabilityOverhead` | bare router 0.5 µs → instrumented 4–6 µs, 39 allocs | What span + metrics + exemplar cost per request (< 0.5 % of a request that queries the DB) |
| `hub.BenchmarkPublish` | 1 / 100 / 10 000 subscribers: 76 ns / 4 µs / 0.6 ms (40–60 ns per subscriber), 0 allocs | Fan-out of one seat update |
| `feed.BenchmarkEncode` | 8.6 µs, 69 allocs per record | Kafka record → client JSON, once per record and replica, not per client |

## Checkout latency

`make checkout-latency` runs the real binaries on their own databases (like `make chaos-saga`), makes 50 sequential checkouts against a
fast, healthy bank and reports confirm → confirmed p50/p90/p99, then the idle database load. Used for ADR-0016:
p50 204 → 35 ms, p99 418 → 60 ms. `ARGS="-orders 100 -outbox-poll 200ms"` to experiment.

## Known gaps

- No Alertmanager locally; in production, notifications come from Grafana Cloud once the rules are loaded there (J4, manual).
- No consumer-lag metric: lag is read with `rpk group describe` ([runbooks.md](runbooks.md#kafka-consumer-lag-or-dead-letters)).
- No log aggregation locally (Loki on Kubernetes, Phase 7).
- Local Tempo keeps traces 72 h on a Docker volume; Prometheus 15 days.
- The error-budget panel averages 5-minute ratios (not weighted by traffic) — fine for trends, not for an SLO report.
- 100 % of traces are kept locally. Production needs head sampling, and tail sampling in an OTel Collector to keep every error and slow
  trace (ROADMAP Phase 6, "head vs tail sampling").
