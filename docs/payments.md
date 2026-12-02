# Payments

How the system charges money: the payment service, its gRPC API, the double-entry ledger, the (mock) bank,
and everything that keeps money correct when the bank is slow or broken.

Decisions and trade-offs: [ADR-0007](adr/0007-payment-service-grpc.md) (service + gRPC),
[ADR-0008](adr/0008-double-entry-ledger.md) (ledger), [ADR-0009](adr/0009-payment-resilience.md) (retries, breaker, reconciliation),
[ADR-0010](adr/0010-transactional-outbox.md) (outbox), [ADR-0011](adr/0011-checkout-saga-orchestration.md) (checkout saga),
[ADR-0012](adr/0012-kafka-consumer-delivery.md) (Kafka consumers).

## Components

```
client ──HTTP──▶ booking-api ─▶ booking DB (order + saga + outbox, one tx)
                                     │ booking-worker: outbox relay
                                     ▼
                     Kafka payment.commands ──▶ payment-worker ──HTTP (Idempotency-Key)──▶ mockbank :9200
                                                    │ settle: payment + ledger + outbox (one tx)
                                                    ▼                                  ▲
                                                payment DB ◀── reconciliation ─────────┘
                                                    │ payment-worker: outbox relay
                     Kafka payment.events ◀─────────┘
                           │
                           ▼ booking-worker: saga consumer (inbox dedupe) · saga timeouts ──gRPC GetPayment──▶ payment-api :9090
```

| Binary | Source | Role |
|---|---|---|
| `payment-api` | `services/payment/cmd/api` | gRPC `payment.v1.PaymentService`, standard gRPC health service, optional reflection; admin HTTP port with `/metrics`, `/healthz`, `/readyz` |
| `payment-worker` | `services/payment/cmd/worker` | Consumes `payment.commands` (charge, refund), relays its outbox to `payment.events`, reconciles every `RECONCILE_INTERVAL`; admin `:9092` |
| `payment-mockbank` | `services/payment/cmd/mockbank` | Fake card acquirer with latency and failure injection |

Only booking may call the payment API (allowlist `ALLOWED_CALLERS`); it is never exposed publicly.
Since Phase 4 booking charges and refunds **through Kafka** (see [Checkout saga](#checkout-saga)) and uses gRPC only to read a payment's status
(`GetPayment`) when a saga step times out. `Charge`/`Refund` stay in the gRPC API for operators and tests; they emit the same events.

## gRPC API

Contract: [`proto/payment/v1/payment.proto`](../proto/payment/v1/payment.proto). Generated Go code: `gen/go/payment/v1`.

| RPC | Idempotent by | Returns | Errors |
|---|---|---|---|
| `Charge(order_id, customer_id, amount)` | `order_id` | The payment with its outcome — **a declined charge is a result** (`FAILED` + `failure_reason`), not an error | `INVALID_ARGUMENT`; `FAILED_PRECONDITION` (order already charged with another customer/amount); `UNAVAILABLE` / `DEADLINE_EXCEEDED` (outcome unknown, payment stays `PENDING` — retry later) |
| `Refund(order_id)` | `order_id` | The payment, `REFUNDED` | `NOT_FOUND`; `FAILED_PRECONDITION` (not `SUCCEEDED`); `UNAVAILABLE` |
| `GetPayment(order_id)` | — | The payment | `NOT_FOUND` |

Money is `{amount: int64 in minor units, currency: ISO 4217}`.

Payment states:

```
PENDING ──bank ok──▶ SUCCEEDED ──refund──▶ REFUNDED
   ├────declined───▶ FAILED (failure_reason = bank decline code, e.g. insufficient_funds)
   ├────abandoned──▶ FAILED (failure_reason = abandoned: the bank never saw it)
(none) ──RefundRequested──▶ FAILED (failure_reason = cancelled: tombstone, the order was given up before any charge)
FAILED ──▶ SUCCEEDED only when reconciliation finds the bank charged it after all (the bank wins)
```

### Calling it

Every call needs metadata `authorization: Bearer <service token>` — a JWT (HS256) signed with `INTERNAL_AUTH_SECRET`,
`iss = sub = <calling service>`, `aud = payment`, short expiry. `pkg/svcauth.Signer` mints and caches it and plugs into
`grpc.WithPerRPCCredentials`. Health and reflection calls need no token.

With reflection on (`GRPC_REFLECTION=true`, default in `.env.example`) you can explore the API with [grpcurl](https://github.com/fullstorydev/grpcurl):

```bash
grpcurl -plaintext localhost:9090 list
grpcurl -plaintext localhost:9090 describe payment.v1.PaymentService
grpcurl -plaintext localhost:9090 grpc.health.v1.Health/Check
```

Business calls need a token; the easiest way to exercise payments is through booking (`POST /v1/orders/{id}/confirm`).

### Server pipeline

`RequestID → Logging → Metrics → Recovery → Auth → handler` (`pkg/grpcx`). The request ID arrives in metadata `x-request-id`
(booking forwards the user's `X-Request-ID`), so one purchase can be followed through both services' logs.

| gRPC error | When | Extra |
|---|---|---|
| `UNAVAILABLE` | Bank unreachable after retries, or circuit open | Trailer `grpc-retry-pushback-ms: -1` — "don't auto-retry, I already did" |
| `DEADLINE_EXCEEDED` | The caller's deadline passed | |
| `INTERNAL` | Bug; details are logged, never returned | |

## Ledger

Double-entry: every movement of money is a transaction of ≥ 2 entries that sum to zero (debit > 0, credit < 0).
Balances are never stored; they are `SUM(entries)` (view `ledger_account_balances`).

| Event | `bank_clearing` (asset) | `ticket_sales` (revenue) |
|---|---|---|
| Charge succeeded | + amount | − amount |
| Refund | − amount | + amount |

The database enforces the rules even against buggy code (balanced at commit, currency-consistent, append-only, one charge
and one refund per payment). Tables and constraints: [database.md › Payment database](database.md#payment-database).

Invariants checked by reconciliation (and the tests):

1. Every transaction sums to zero, so the whole ledger sums to zero per currency.
2. `bank_clearing` = sum of `succeeded` payments (refunded ones net to zero).
3. `bank_clearing` = money the bank actually holds for us (checked in `TestLedgerStaysConsistentUnderChaos`).

## Talking to the bank

`internal/adapter/bank` wraps every bank call in:

| Mechanism | Setting | Behaviour |
|---|---|---|
| Idempotency key | — | `Idempotency-Key: <payment id>`; a repeated request returns the same charge, so retries can never double-charge |
| Per-attempt timeout | `BANK_ATTEMPT_TIMEOUT` (2s) | Each HTTP attempt, always inside the caller's deadline |
| Retry | `BANK_MAX_ATTEMPTS` (4), `BANK_BACKOFF_INITIAL` (100ms), `BANK_BACKOFF_MAX` (1s) | Exponential backoff with **full jitter**; never sleeps past the deadline |
| Circuit breaker | `BANK_BREAKER_THRESHOLD` (5), `BANK_BREAKER_OPEN_TIMEOUT` (10s) | Opens after N consecutive failures, fails fast while open, lets one probe through when half-open |

| Bank answer | Retried | Counts as breaker failure |
|---|---|---|
| 2xx, 402 declined, 404 | no | no |
| 409 (same key in progress), 429 | yes | no |
| 5xx, network error, attempt timeout | yes | **yes** |
| other 4xx (our bug) | no | no |
| caller's deadline passed | no | ignored |

When the outcome stays unknown, `Charge` leaves the payment **pending** and returns `UNAVAILABLE`/`DEADLINE_EXCEEDED`.
Whatever the bank does answer is written with a context detached from the caller's cancellation — once money moved, we must remember it.

## Reconciliation (`payment-worker`)

The bank is the source of truth for whether money moved. Every run:

1. **Resolve stale pending payments** (older than `RECONCILE_PENDING_GRACE`): look the key up at the bank.
   Found → settle (`resolved`). Not found and older than `RECONCILE_ABANDON_AFTER` → `failed/abandoned`.
   Both write the outcome event (`PaymentSucceeded` / `PaymentFailed`) to the outbox in the same transaction, so the saga learns about it.
2. **Compare with the bank's charges** of the last `RECONCILE_WINDOW`: settle payments that are behind the bank
   (`resolved` if pending, `healed` if a final status was wrong), report `orphan_charge`, `amount_mismatch`, `status_conflict`,
   and settled payments the bank does not know (`missing_at_bank`).
3. **Check the ledger**: unbalanced transactions, per-currency sum, `bank_clearing` vs succeeded payments (`ledger_mismatch`).

Every step is idempotent (conditional updates, `UNIQUE (payment_id, kind)`), so several replicas can run it.

| Finding | Log level | Meaning |
|---|---|---|
| `resolved`, `abandoned` | INFO | Normal operation |
| `healed` | WARN | Our state had drifted; corrected automatically |
| `orphan_charge`, `amount_mismatch`, `status_conflict`, `missing_at_bank`, `ledger_mismatch` | ERROR | Needs a human |

Metrics: `reconciliation_findings_total{kind}`, `reconciliation_runs_total{result}` on the worker's admin port.

## Mock bank

An HTTP card acquirer kept in memory (restarting it forgets every charge).

| Endpoint | |
|---|---|
| `POST /v1/charges` | Header `Idempotency-Key`, body `{"amount":…, "currency":"VND"}` → 201 new, 200 replay, **402 declined** (amount > `MOCKBANK_DECLINE_ABOVE`), 422 key reused with another body |
| `GET /v1/charges/{key}` | 200 / 404 |
| `GET /v1/charges?since=RFC3339` | `{"charges": [...]}` (used by reconciliation) |
| `POST /v1/charges/{key}/refund` | 200 (idempotent), 404, 409 for a declined charge |
| `GET /admin/faults`, `PUT /admin/faults` | Read / change failure injection at runtime |

Failure injection (defaults ≈ 20% failures):

| Fault | Default | Effect |
|---|---|---|
| `latency_min` … `latency_max` | 20ms … 300ms | Random delay before processing. A client that gives up during it leaves **no** charge |
| `fail_before_rate` | 0.10 | 503 — nothing happened |
| `fail_after_rate` | 0.05 | 500 — **the charge was made** |
| `hang_rate`, `hang_duration` | 0.05, 30s | No answer — **the charge was made** |
| `decline_above` | 50,000,000 | Larger amounts are declined (`insufficient_funds`) |

Try the scenarios by hand (with `make run-mockbank` running):

```bash
curl -s -X PUT localhost:9200/admin/faults -d '{"hang_rate": 1, "hang_duration": "30s"}'   # bank charges, never answers
curl -s -X PUT localhost:9200/admin/faults -d '{"fail_before_rate": 1}'                    # bank down → breaker opens
curl -s -X PUT localhost:9200/admin/faults -d '{"latency_max": "300ms"}'                   # healthy again
curl -s localhost:9200/v1/charges | jq                                                     # what the bank holds
```

## Checkout saga

Booking orchestrates checkout as a saga ([ADR-0011](adr/0011-checkout-saga-orchestration.md)); payment is an idempotent participant.
Contract: [`proto/payment/v1/messages.proto`](../proto/payment/v1/messages.proto).

| Topic | Direction | Messages | Consumer group |
|---|---|---|---|
| `payment.commands` | booking → payment | `ChargeRequested{order_id, customer_id, amount}`, `RefundRequested{…, reason}` | `payment-commands` |
| `payment.events` | payment → booking | `PaymentSucceeded{order_id, payment_id, amount}`, `PaymentFailed{…, reason}`, `PaymentRefunded{…}` | `booking-checkout-saga` |

Every message is keyed by `order_id` (all messages of an order are in one partition, in order), carries CloudEvents headers
(`ce_id`, `ce_type` = proto full name, `ce_source`, `ce_time`), `traceparent` and `x-request-id`; the value is protobuf JSON (proto field names).
Failed messages go to `<topic>.<group>.retry`, then `<topic>.<group>.dlq` ([ADR-0012](adr/0012-kafka-consumer-delivery.md)).

### Booking (orchestrator)

```
order:  pending ──confirm──▶ confirming ──PaymentSucceeded──▶ confirmed (seats sold)
                                  └──PaymentFailed / timeout / seats lost──▶ failed (seats released, failure_reason)
saga:   awaiting_payment ──succeeded──▶ completed
              ├──declined──▶ aborted
              └──timeout (attempts used up) / seats lost──▶ compensating ──refunded|failed──▶ compensated
```

1. `POST /v1/orders/{id}/confirm`, **one transaction**: order `pending → confirming`, hold extended to
   `now + SAGA_STEP_TIMEOUT × (SAGA_MAX_ATTEMPTS + 1)`, saga `awaiting_payment` with `deadline_at = now + SAGA_STEP_TIMEOUT`,
   `ChargeRequested` in the outbox → **202** (`Location`, `Retry-After: 1`). Confirming a `confirming` order returns 202 again (nothing sent);
   a `confirmed` one returns 200.
2. Payment events (booking worker, consumer group `booking-checkout-saga`), one transaction each: claim the message ID in the inbox
   (duplicate → skip), lock the order, then the saga, apply:

   | Saga state | Event | Result |
   |---|---|---|
   | `awaiting_payment` | `PaymentSucceeded` | order `confirmed`, seats `sold`, saga `completed`. If the seats were reclaimed meanwhile: order `failed/seats_lost`, `RefundRequested`, saga `compensating` |
   | `awaiting_payment` | `PaymentFailed` | order `failed/payment_declined:<reason>`, seats released, saga `aborted` |
   | `compensating` | `PaymentRefunded`, `PaymentFailed` | saga `compensated` |
   | anything else | any | ignored (duplicate, late or reordered) |

3. Timeouts (booking worker, every `min(WORKER_INTERVAL, SAGA_STEP_TIMEOUT/5)`): for each saga past `deadline_at`
   - ask payment `GetPayment` over gRPC (optional, outside any transaction): `SUCCEEDED`/`FAILED` → apply as if the event had arrived;
   - otherwise, attempts left → re-send `ChargeRequested` (same order: payment does not charge twice), `attempts + 1`, new deadline;
   - attempts used up → order `failed/payment_timeout`, seats released, `RefundRequested`, saga `compensating`;
   - `compensating` past its deadline → re-send `RefundRequested` with a growing delay; logged at ERROR once it exceeds `SAGA_MAX_ATTEMPTS`.

Metric: `checkout_saga_transitions_total{from, to}`.

### Payment (participant)

| Command | Payment state | Action |
|---|---|---|
| `ChargeRequested` | none or `pending` | `Charge` (idempotent per order, bank call with the payment ID as idempotency key); `settle` writes the outcome event |
| `ChargeRequested` | final | announce the outcome again (the saga re-sent the command) — never charges twice |
| `RefundRequested` | `succeeded` | refund at the bank; `settle` writes `PaymentRefunded` |
| `RefundRequested` | `failed`, `refunded` | announce the outcome again |
| `RefundRequested` | none | create a **tombstone** payment `failed/cancelled` + `PaymentFailed`: a `ChargeRequested` still waiting in the retry topic will find it and not charge |
| `RefundRequested` | `pending` | do nothing; reconciliation settles the payment and the saga asks again |

Error classification: invalid or malformed command, or a conflicting amount/customer → `kafkax.Permanent` → DLQ.
Bank outcome unknown, database errors, timeouts → retry topic (the bank call is idempotent).

### Guarantees

- **No dual write**: every state change and its message are committed together (outbox, [ADR-0010](adr/0010-transactional-outbox.md)).
- **Never charged twice**: one payment per order, bank idempotency key, re-sent commands only re-announce.
- **Never charged without a ticket**: an order that fails after payment took the money requests a refund, and the saga keeps asking until
  payment confirms it. A charge that arrives after the order was given up hits the tombstone.
- **Never a ticket without payment**: seats are sold only by `PaymentSucceeded`.
- Verified by `make chaos-saga`: payment is killed (`SIGKILL`) in the middle of 30 checkouts, restarted, and the invariants are checked
  across both databases ([development.md › Chaos test](development.md#chaos-test-checkout-saga)).

## Observability

| Metric (payment-api `:9091/metrics`) | |
|---|---|
| `grpc_server_handled_total{grpc_method, grpc_code}` | Calls by result |
| `grpc_server_handling_seconds{grpc_method}` | Latency histogram |
| `bank_requests_total{operation, outcome}` | Every HTTP attempt to the bank: `ok`, `declined`, `not_found`, `busy`, `server_error`, `timeout`, `network_error`, `cancelled`, `circuit_open`, … |
| `bank_request_duration_seconds{operation}` | Attempt latency |
| `bank_circuit_breaker_state` | 0 closed, 1 open, 2 half-open |

Latency histograms carry the trace ID as an exemplar. Traces show the gRPC call (`otelgrpc`, client and server), one `bank POST`/`GET`
span per attempt (retries visible), the mock bank's server span and every SQL statement ([observability.md](observability.md#traces)).
The payment API availability SLO (99.9 %) counts `Unknown`, `Internal`, `Unavailable`, `DeadlineExceeded`, `DataLoss` and
`Unimplemented` as errors ([observability.md › SLOs](observability.md#slos-and-alerts)).

| Metric (both workers: payment `:9092`, booking `:9093`) | |
|---|---|
| `outbox_published_total`, `outbox_pending_messages`, `outbox_oldest_pending_age_seconds` | Outbox relay throughput and lag (alert on age) |
| `kafka_consumer_messages_total{topic, outcome}` | `ok`, `retried`, `dead_lettered` |
| `kafka_consumer_handle_seconds{topic}` | Handler latency |
| `checkout_saga_transitions_total{from, to}` (booking) | Saga state changes, e.g. `awaiting_payment → compensating` = payment timeouts |
| `reconciliation_findings_total{kind}`, `reconciliation_runs_total{result}` (payment) | Reconciliation |

Log lines to look for: `bank outcome unknown` (WARN), `bank circuit breaker changed state` (WARN), `reconciliation finding` (INFO/WARN/ERROR),
`message dead-lettered` (ERROR), `outbox relay: publish failed` (ERROR), and on booking `saga transition` and refunds still unanswered
after `SAGA_MAX_ATTEMPTS` (ERROR). Every line carries `trace_id`, so `grep <trace_id>` across both services shows one checkout end to end.
