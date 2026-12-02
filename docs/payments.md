# Payments

How the system charges money: the payment service, its gRPC API, the double-entry ledger, the (mock) bank,
and everything that keeps money correct when the bank is slow or broken.

Decisions and trade-offs: [ADR-0007](adr/0007-payment-service-grpc.md) (service + gRPC),
[ADR-0008](adr/0008-double-entry-ledger.md) (ledger), [ADR-0009](adr/0009-payment-resilience.md) (retries, breaker, reconciliation).

## Components

```
client ──HTTP──▶ booking-api ──gRPC (service token, deadline, x-request-id)──▶ payment-api :9090 ──HTTP (Idempotency-Key)──▶ mockbank :9200
                     │                                                            │  admin :9091 (/metrics, /readyz)
                     ▼                                                            ▼
               booking DB                                                    payment DB ◀── payment-worker (reconciliation, admin :9092)
                                                                                               │
                                                                                               └──HTTP──▶ mockbank
```

| Binary | Source | Role |
|---|---|---|
| `payment-api` | `services/payment/cmd/api` | gRPC `payment.v1.PaymentService`, standard gRPC health service, optional reflection; admin HTTP port with `/metrics`, `/healthz`, `/readyz` |
| `payment-worker` | `services/payment/cmd/worker` | Reconciliation every `RECONCILE_INTERVAL` |
| `payment-mockbank` | `services/payment/cmd/mockbank` | Fake card acquirer with latency and failure injection |

Only booking may call the payment API (allowlist `ALLOWED_CALLERS`); it is never exposed publicly.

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
   └────abandoned──▶ FAILED (failure_reason = abandoned: the bank never saw it)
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

Business calls need a token; the easiest way to exercise them is through booking (`POST /v1/orders/{id}/confirm`).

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

## Confirming an order (booking side)

`POST /v1/orders/{id}/confirm` → `ConfirmOrder`:

1. Load the order (owner or admin). Confirmed → return it (idempotent). Not pending → 409.
2. Refuse if the hold ends within `PAYMENT_MIN_HOLD_LEFT` (409): the payment must not outlive the hold.
3. `Charge` over gRPC with `PAYMENT_TIMEOUT` (the deadline propagates to payment and on to the bank). **No DB transaction is open meanwhile.**
4. Outcome: `FAILED` → **402**; unknown (`UNAVAILABLE`/`DEADLINE_EXCEEDED`) → **503 + Retry-After**, order stays pending, confirming again is safe.
5. `SUCCEEDED` → transaction: confirm the order, sell its seats → 200.
6. If the order expired or was cancelled while paying → `Refund` (compensation) → 409. If the refund fails it is logged as
   `REFUND FAILED` for an operator; Phase 4 replaces this with a saga and an outbox.

booking's gRPC client retries only `UNAVAILABLE` without pushback (transport failures such as a restarting payment pod), at most 3 attempts,
with `retryThrottling`. Sequence diagram: [api-flows.md › confirm](api-flows.md#post-v1ordersidconfirm).

## Observability

| Metric (payment-api `:9091/metrics`) | |
|---|---|
| `grpc_server_handled_total{grpc_method, grpc_code}` | Calls by result |
| `grpc_server_handling_seconds{grpc_method}` | Latency histogram |
| `bank_requests_total{operation, outcome}` | Every HTTP attempt to the bank: `ok`, `declined`, `not_found`, `busy`, `server_error`, `timeout`, `network_error`, `cancelled`, `circuit_open`, … |
| `bank_request_duration_seconds{operation}` | Attempt latency |
| `bank_circuit_breaker_state` | 0 closed, 1 open, 2 half-open |

Log lines to look for: `bank outcome unknown` (WARN), `bank circuit breaker changed state` (WARN), `reconciliation finding` (INFO/WARN/ERROR),
and on booking `REFUND FAILED` (ERROR).
