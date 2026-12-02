# API flows

What happens inside the booking service for each endpoint: which layers run, which SQL is executed,
where transactions and locks are, and which errors can come out.
For the request/response contract see [api.md](api.md) and Swagger UI (`/docs`); for tables and queries see [database.md](database.md).

Code map used below:

| Name in this doc | Code |
|---|---|
| handler | `internal/adapter/httpapi/handler.go` |
| `Auth` service | `internal/app/auth.go` |
| `Catalog` service | `internal/app/catalog.go` |
| `Orders` service, hold strategies | `internal/app/orders.go`, `internal/app/hold.go` |
| seat lock (redis strategy) | `internal/adapter/valkey/seatlock.go` |
| domain | `internal/domain/*.go` |
| repositories / SQL | `internal/adapter/postgres/repos.go`, `queries/*.sql` |
| payment client | `internal/adapter/paymentgrpc/client.go` (calls the payment service, see [payments.md](payments.md)) |

---

## Common request pipeline

Every request passes through the same middleware chain before reaching a handler:

```mermaid
flowchart LR
    A[client] --> B[requestID] --> C[accessLog] --> D[recoverer] --> E[securityHeaders] --> F[authenticate] --> G[router] --> H[handler]
```

| Step | Does | Can stop the request with |
|---|---|---|
| `requestID` | Uses `X-Request-ID` if it matches `^[A-Za-z0-9._-]{1,128}$`, otherwise generates a UUID; puts it in the context and the response header | — |
| `accessLog` | After the response: logs method, path, status, bytes, `duration_ms` (health probes at debug level, 5xx at error) | — |
| `recoverer` | Catches panics, logs the stack trace | 500 problem |
| `securityHeaders` | `X-Content-Type-Options: nosniff`; `Cache-Control: no-store` on `/v1/*` | — |
| `authenticate` | No `Authorization` header → anonymous. Otherwise requires `Bearer <jwt>`, verifies HS256 signature, `iss`, `aud`, `exp` and stores the `Principal` (user ID + role) in the context | 401 problem |
| router | Go `http.ServeMux` method + path patterns | plain-text 404/405 for unknown routes |

Inside a handler the order is always:

1. parse path parameters (`id` must be a UUID → else **400**) and query parameters (`limit`, `cursor`, `status` → else **400**);
2. decode the JSON body (≤ 1 MiB, one object, no unknown fields, correct types → else **400**);
3. call the use case, passing `r.Context()` and the `Principal`;
4. the use case checks authorization (**401** anonymous / **403** not admin), validates with the domain (**400**), and runs repository calls;
5. render the result as JSON, or the error as an RFC 9457 problem.

> Because parsing happens before the use case, an anonymous request with an invalid body or ID gets **400**, not 401.

Error rendering (`writeError`): `*domain.Error` → status by kind (validation 400, not found 404, conflict 409, unauthenticated 401, forbidden 403, unprocessable 422) with its message as `detail`; any other error → 500 with a generic message, logged with the `request_id`. A cancelled request (client went away) is logged and nothing is written.

---

## Operations

### `GET /healthz` — liveness

1. Returns `200 {"status":"ok"}` immediately. No dependency is checked: a slow database must not make Kubernetes restart the pod.

### `GET /readyz` — readiness

1. If shutdown has started → `503 {"status":"shutting_down"}`.
2. `pool.Ping` with a 2 s timeout. Failure → `503 {"status":"unavailable"}` (warning logged).
3. `200 {"status":"ok"}`.

### `GET /openapi.yaml`, `GET /docs`

Only registered when `DOCS_ENABLED=true`. Serve the embedded spec (`application/yaml`) and a Swagger UI page that loads a pinned `swagger-ui-dist` from jsDelivr and points it at `/openapi.yaml`.

---

## Auth

### `POST /v1/auth/register`

```mermaid
sequenceDiagram
    participant C as Client
    participant H as handler
    participant A as Auth service
    participant D as domain
    participant DB as PostgreSQL
    C->>H: POST {email, password}
    H->>A: Register(email, password)
    A->>D: NormalizeEmail, ValidatePassword
    A->>A: argon2id hash (random salt)
    A->>DB: INSERT INTO users (role='user')
    DB-->>A: ok / unique violation
    A-->>H: User
    H-->>C: 201 User
```

| Step | Detail |
|---|---|
| 1 | Decode `{email, password}` |
| 2 | `domain.NormalizeEmail`: trim + lower-case, must be a bare address with a dot in the domain, ≤ 254 chars |
| 3 | `domain.ValidatePassword`: 8–128 characters (runes) |
| 4 | Hash with argon2id (m=19 MiB, t=2, p=1, 16-byte salt) |
| 5 | New user: UUIDv7, role `user`, timestamps from the clock |
| 6 | `CreateUser` → `INSERT` |
| 7 | `201` with `{id, email, role, created_at}` (never the hash) |

| Status | When |
|---|---|
| 400 | Invalid JSON; invalid email (checked first, so only that field is reported); password length |
| 409 | `users_email_key` violated → `email is already registered` |

### `POST /v1/auth/login`

| Step | Detail |
|---|---|
| 1 | Decode `{email, password}`; normalize the email — if it is not a valid address → 401 (same message as wrong password) |
| 2 | `GetUserByEmail` |
| 3 | Not found → verify the password against a **dummy hash** anyway, then 401. Login time is the same whether the email exists or not (no user enumeration) |
| 4 | argon2id verify in constant time; mismatch → 401 |
| 5 | Start a session: new `family_id`; refresh token = 32 random bytes (base64url); store **only its SHA-256** with `expires_at = now + REFRESH_TOKEN_TTL` (`CreateRefreshToken`) |
| 6 | Issue the access token: JWT HS256 with `sub`, `role`, `iss`, `aud`, `iat`, `nbf`, `exp = now + ACCESS_TOKEN_TTL`, random `jti` |
| 7 | `200 {access_token, token_type:"Bearer", expires_in, refresh_token, refresh_token_expires_at}` |

| Status | When |
|---|---|
| 400 | Malformed body |
| 401 | `invalid email or password` (unknown email, wrong password or invalid email format — indistinguishable on purpose) |

### `POST /v1/auth/refresh`

```mermaid
sequenceDiagram
    participant C as Client
    participant A as Auth service
    participant DB as PostgreSQL
    C->>A: refresh_token R1
    A->>DB: BEGIN
    A->>DB: SELECT … WHERE token_hash = sha256(R1) FOR UPDATE
    alt not found
        A->>DB: ROLLBACK
        A-->>C: 401 invalid refresh token
    else R1 already revoked (reuse!)
        A->>DB: UPDATE … SET revoked_at WHERE family_id = F
        A->>DB: COMMIT
        A-->>C: 401 invalid refresh token (warning logged)
    else R1 expired
        A->>DB: ROLLBACK
        A-->>C: 401 refresh token expired
    else valid
        A->>DB: SELECT user
        A->>DB: INSERT R2 (family F)
        A->>DB: UPDATE R1 SET revoked_at, replaced_by = R2
        A->>DB: COMMIT
        A-->>C: 200 new access token + R2
    end
```

| Step | Detail |
|---|---|
| 1 | Decode `{refresh_token}`; empty → 400 |
| 2 | **Transaction**: `GetRefreshTokenByHashForUpdate` locks the token row, so two concurrent refreshes of the same token are serialized — the second one sees it revoked |
| 3 | Revoked (already rotated or logged out) → **reuse detected**: `RevokeRefreshTokenFamily`, and the transaction **commits** (the callback returns nil) so the revocation sticks; then 401 |
| 4 | Expired → 401 |
| 5 | Load the user (`GetUserByID`) to put the **current** role in the new access token |
| 6 | Insert the new token in the same family, then mark the old one `revoked_at = now, replaced_by = new` (insert first because `replaced_by` is a foreign key) |
| 7 | Commit, return the new pair |

| Status | When |
|---|---|
| 400 | Missing `refresh_token` |
| 401 | `invalid refresh token` (unknown, reused, revoked) or `refresh token expired` |

### `POST /v1/auth/logout`

| Step | Detail |
|---|---|
| 1 | Decode `{refresh_token}`; empty → 400 |
| 2 | `GetRefreshTokenByHash` (no lock, no transaction) |
| 3 | Unknown token → **204** anyway (idempotent; reveals nothing) |
| 4 | `RevokeRefreshTokenFamily` → every token of that session is revoked |
| 5 | `204 No Content` |

Already-issued access tokens stay valid until they expire (≤ 15 min).

### `GET /v1/me`

| Step | Detail |
|---|---|
| 1 | Anonymous principal → 401 |
| 2 | `GetUserByID(principal.UserID)` |
| 3 | `200` user |

| Status | When |
|---|---|
| 401 | No/invalid/expired access token |
| 404 | The account in the token no longer exists |

---

## Venues (admin only)

### `POST /v1/venues`

| Step | Detail |
|---|---|
| 1 | Decode `{name, address}` |
| 2 | `requireAdmin` → 401 anonymous / 403 non-admin |
| 3 | `domain.NewVenue`: trims; name 1–200, address 1–500 chars — **all** invalid fields reported together |
| 4 | `CreateVenue` → `INSERT` |
| 5 | `201` + `Location: /v1/venues/{id}` |

Errors: 400, 401, 403.

### `GET /v1/venues`

| Step | Detail |
|---|---|
| 1 | `limit` 1–100 (default 20), `cursor` = base64url JSON `{"i": "<last id>"}` → else 400 |
| 2 | `requireAdmin` |
| 3 | `ListVenues(after, limit + 1)`: `WHERE id > after ORDER BY id` — fetching one extra row tells whether another page exists without `COUNT(*)` |
| 4 | More than `limit` rows → trim, `next_cursor` = cursor of the last returned venue; otherwise `next_cursor: null` |

Errors: 400, 401, 403.

### `GET /v1/venues/{id}`

`id` must be a UUID (400) → `requireAdmin` (401/403) → `GetVenue` (404) → `200`.

---

## Events

### `POST /v1/events` — create a draft

| Step | Detail |
|---|---|
| 1 | Decode `{venue_id, currency, name, description, starts_at, ends_at}` (timestamps must be RFC 3339 → else 400) |
| 2 | `requireAdmin` |
| 3 | `domain.NewEvent`: venue_id present; name 1–200; description ≤ 5000; `starts_at` in the future; `ends_at` after `starts_at`; duration ≤ 30 days; currency 3 letters (upper-cased). Times are stored in UTC. All violations reported together |
| 4 | `GetVenue(venue_id)` — missing → **400** on field `venue_id` (it is an input problem, not a missing URL resource) |
| 5 | `CreateEvent` with `status = 'draft'` |
| 6 | `201` + `Location: /v1/events/{id}` |

Errors: 400, 401, 403.

### `GET /v1/events` — list

| Step | Detail |
|---|---|
| 1 | Parse `limit`, `status` (must be `draft`/`published`/`cancelled` → else 400, also for anonymous callers), `cursor` = `{"s": starts_at, "i": id}` |
| 2 | Visible statuses: anonymous/user → `published` only (any `status` filter is ignored); admin → all, or the requested `status` |
| 3 | `ListEvents(statuses, after, limit + 1)` — keyset on `(starts_at, id)` using index `events_status_starts_at_id_idx` |
| 4 | Build `next_cursor` from the last item when there are more rows |

Errors: 400, 401 (only for a bad `Authorization` header).

### `GET /v1/events/{id}`

| Step | Detail |
|---|---|
| 1 | `GetEvent` → 404 if missing |
| 2 | Not `published` and caller is not admin → **404** (drafts and cancelled events are hidden, not "forbidden") |
| 3 | `200` event |

### `PUT /v1/events/{id}` — edit a draft

All event mutations share `mutateEvent`:

```mermaid
sequenceDiagram
    participant S as Catalog service
    participant D as domain.Event
    participant DB as PostgreSQL
    S->>S: requireAdmin
    S->>DB: BEGIN
    S->>DB: SELECT * FROM events WHERE id = $1 FOR UPDATE
    S->>D: apply change (UpdateDetails / Publish / Cancel)
    alt rule violated
        S->>DB: ROLLBACK
    else ok
        S->>DB: UPDATE events SET …
        S->>DB: COMMIT
    end
```

| Step | Detail |
|---|---|
| 1 | Parse `id`, decode `{name, description, starts_at, ends_at}` (full replacement) |
| 2 | `requireAdmin`, then transaction + row lock |
| 3 | `Event.UpdateDetails`: only `draft` → else **409**; same validation as create → 400 |
| 4 | `UpdateEvent`, commit, `200` event |

Errors: 400, 401, 403, 404, 409.

### `POST /v1/events/{id}/publish`

| Step | Detail |
|---|---|
| 1 | `requireAdmin`, transaction, lock the event row |
| 2 | `CountSeatsByEvent` |
| 3 | `Event.Publish`: must be `draft`, have ≥ 1 seat, not started yet → else **409** with the reason |
| 4 | `status = 'published'`, `published_at = now`, `UpdateEvent`, commit |
| 5 | `200` event |

The row lock means publishing waits for any concurrent "add seats" on the same event to finish.

Errors: 400, 401, 403, 404, 409.

### `POST /v1/events/{id}/cancel`

Same flow as publish without the seat count. `Event.Cancel`: not already cancelled and not ended yet → else 409. Afterwards the event is hidden from non-admins (404).

Errors: 400, 401, 403, 404, 409.

---

## Seats

### `POST /v1/events/{id}/seats` — add seats to a draft

```mermaid
sequenceDiagram
    participant C as Client
    participant S as Catalog service
    participant DB as PostgreSQL
    C->>S: rows [{section,row,from,to,price}]
    S->>S: requireAdmin
    S->>DB: BEGIN
    S->>DB: SELECT … FROM events WHERE id = $1 FOR UPDATE
    S->>S: EnsureSeatsEditable (draft?)
    S->>S: domain.NewSeats (expand ranges, validate, dedupe)
    S->>DB: COPY seats FROM STDIN
    alt seat position already exists
        DB-->>S: 23505 seats_event_position_key
        S->>DB: ROLLBACK
        S-->>C: 409
    else ok
        S->>DB: COMMIT
        S-->>C: 201 created seats
    end
```

| Step | Detail |
|---|---|
| 1 | Parse `id`, decode `{rows: [...]}` |
| 2 | `requireAdmin`, transaction, lock the event row |
| 3 | Event must be `draft` → else 409 |
| 4 | `domain.NewSeats`: each row needs section (1–50), row (1–10), `1 ≤ from ≤ to ≤ 9999`, price `0 … 10¹²`; total ≤ 5000 seats; duplicates inside the request → 400. Ranges are expanded into one seat each (UUIDv7, status `available`) |
| 5 | Bulk insert with `COPY` — much faster than one `INSERT` per seat. Any duplicate against existing seats fails the whole `COPY` → nothing is inserted → 409 |
| 6 | `201 {event_id, items: [created seats]}` |

Errors: 400, 401, 403, 404, 409.

### `GET /v1/events/{id}/seats` — seat map

| Step | Detail |
|---|---|
| 1 | Same visibility check as `GET /v1/events/{id}` (non-admins: published only → else 404) |
| 2 | `ListSeatsByEvent`: `ORDER BY section, row_label, number` (text ordering: row `"10"` sorts before `"2"`) |
| 3 | Each seat is reported with its **effective** status: `held` with `held_until` in the past → `available` |
| 4 | `200 {event_id, items}` — the full map, not paginated (≤ a few thousand seats per event) |

The two queries are not in one transaction; a seat map is a read-only snapshot.

Errors: 400, 401, 404.

---

## Orders

### `POST /v1/orders` — place an order (hold seats)

```mermaid
sequenceDiagram
    participant C as Client
    participant S as Orders service
    participant L as Valkey (redis strategy only)
    participant DB as PostgreSQL
    C->>S: {event_id, seat_ids} + Idempotency-Key
    S->>DB: SELECT order WHERE user_id, idempotency_key
    alt key already used
        S-->>C: 201 same order + Idempotent-Replayed (or 422 if the request differs)
    end
    S->>DB: SELECT event (must be published, not started)
    opt HOLD_STRATEGY=redis
        S->>L: Lua: lock all seat keys or none → fencing token
        L-->>S: token / busy → 409
    end
    S->>DB: BEGIN
    S->>DB: INSERT orders (pending, idempotency_key)
    S->>DB: hold seats (strategy-specific, see below)
    alt some seat not holdable
        S->>DB: ROLLBACK (nothing held, no order)
        S-->>C: 409 seats are not available: …
    else all seats held
        S->>DB: COPY order_items · UPDATE orders SET total
        S->>DB: COMMIT
        S-->>C: 201 pending order, expires_at = now + 10 min
    end
    opt redis
        S->>L: Lua: delete seat keys still owned by us
    end
```

| Step | Detail |
|---|---|
| 1 | Decode `{event_id, seat_ids}`; caller must be authenticated (401) |
| 2 | `Idempotency-Key` header present, ≤ 255 chars → else 400 (field `Idempotency-Key`) |
| 3 | **Replay check first**: `request_hash` = SHA-256(event_id + sorted seat IDs). `GetOrderByIdempotencyKey(user, key)` → found & same hash → `201` + `Idempotent-Replayed: true`; found & different hash → **422** |
| 4 | `GetEvent`: missing or not published → 400 (field `event_id`) |
| 5 | `domain.NewOrder`: event on sale (published, not started → else 409); 1–10 seats, no duplicates, no nil IDs (400). Seat IDs are **sorted** — every transaction locks seats in the same order, so overlapping orders cannot deadlock |
| 6 | *(redis only)* lock all seats in Valkey (TTL `SEAT_LOCK_TTL`); someone else holds one → **409** without touching the database |
| 7 | **Transaction**: `CreateOrder` first — a concurrent duplicate with the same key waits on the unique index and then fails, then goes to step 3's replay |
| 8 | Hold the seats with the configured strategy (table below). Any seat not holdable → the error rolls back the whole transaction → **409** listing the unavailable seats |
| 9 | `Order.AttachSeats` captures each seat's price; `COPY` into `order_items`; `UpdateOrder` sets the total |
| 10 | Commit → `201` + `Location: /v1/orders/{id}` |

"Holdable" = `status = 'available'`, **or** `status = 'held'` with `held_until <= now` (an expired hold is reclaimed on the spot — lazy reclaim).

| Strategy | Step 8 in SQL | Who waits on whom |
|---|---|---|
| `conditional` (default) | `UPDATE seats SET status='held', order_id, held_until WHERE event_id AND id = ANY(…) AND <holdable> RETURNING *` — fewer rows than requested → 409 | Concurrent writers of the same seat wait for the row lock, then re-check `WHERE` and get 0 rows |
| `pessimistic` | `SELECT … ORDER BY id FOR UPDATE`, check `Seat.IsHoldable` in Go, then `MarkSeatsHeld` | Everyone queues on the row locks until the winner commits |
| `redis` | `GetSeatsByIDs` (no DB lock), check in Go, `MarkSeatsHeld … WHERE fence_token < $fence` | Losers are rejected by Valkey in step 6; the fencing token rejects a writer whose lock expired |

Strategy comparison with load test numbers: [ADR-0005](adr/0005-seat-hold-strategy.md).

| Status | When |
|---|---|
| 400 | Bad body, missing/long `Idempotency-Key`, unknown/unpublished event, empty/duplicate/too many seats |
| 401 | Anonymous |
| 409 | Seat(s) not available (message lists them), event not on sale, seats locked by another buyer (redis), Postgres deadlock/serialization abort |
| 422 | `Idempotency-Key` reused with a different request |

### `GET /v1/orders/{id}`

`id` UUID (400) → authenticated (401) → `GetOrder` + `ListOrderItems` (404) → caller is not the owner and not admin → **404** (orders of others are invisible) → `200`.

### `POST /v1/orders/{id}/confirm`

Confirming = paying. The charge happens **outside** any database transaction; only the final state change is transactional.

```mermaid
sequenceDiagram
    actor U as Buyer
    participant B as booking-api
    participant BDB as booking DB
    participant P as payment-api
    participant PDB as payment DB
    participant K as bank
    U->>B: POST /v1/orders/{id}/confirm
    B->>BDB: GetOrder (owner/admin)
    alt already confirmed
        B-->>U: 200 (idempotent)
    end
    Note over B: pending? hold ends later than now + PAYMENT_MIN_HOLD_LEFT? else 409
    B->>P: Charge(order_id, customer, amount) — deadline PAYMENT_TIMEOUT, service token, x-request-id
    P->>PDB: INSERT payment pending ON CONFLICT (order_id) DO NOTHING / load existing
    P->>PDB: StartPaymentAttempt (attempts+1)
    P->>K: POST /v1/charges, Idempotency-Key = payment id (retry + jitter, breaker)
    alt bank answered
        K-->>P: succeeded / declined
        P->>PDB: BEGIN lock payment, update status, post ledger (charge) COMMIT
        P-->>B: Payment SUCCEEDED / FAILED
    else outcome unknown (timeouts, 5xx, breaker open)
        P-->>B: UNAVAILABLE (pushback -1) / DEADLINE_EXCEEDED — payment stays pending
        B-->>U: 503 + Retry-After: 2 (order stays pending; safe to retry)
    end
    alt FAILED
        B-->>U: 402 (failure reason in detail)
    else SUCCEEDED
        B->>BDB: BEGIN GetOrderForUpdate, Order.Confirm, SellOrderSeats, UpdateOrder COMMIT
        B-->>U: 200 confirmed
    end
```

| Step | Detail |
|---|---|
| 1 | Authenticated; `GetOrder` (404; not owner/admin → 404). `confirmed` → return it as is (200). Not `pending` → 409 |
| 2 | Hold must last at least `PAYMENT_MIN_HOLD_LEFT` (30 s) more → else 409 (`too little time left on the hold`) |
| 3 | `PaymentGateway.Charge` (gRPC, deadline `PAYMENT_TIMEOUT`). Same order ⇒ same payment ⇒ same bank idempotency key, so calling confirm again never charges twice |
| 4 | `FAILED` → 402 `payment-required`. Unknown outcome → 503 with `Retry-After` |
| 5 | `SUCCEEDED` → transaction: `GetOrderForUpdate`, `Order.Confirm` (pending and not expired), `SellOrderSeats` (`UPDATE seats SET status='sold' … WHERE order_id=$1 AND status='held'`, must match the item count), `UpdateOrder` → 200 |
| 6 | Step 5 fails because the order expired or was cancelled while paying → **compensate**: `PaymentGateway.Refund` → 409. Refund error → `REFUND FAILED` logged at ERROR for an operator (saga in Phase 4). Another order confirming the same request concurrently is not a conflict — the confirmed order is returned without refunding |

| Status | When |
|---|---|
| 200 | Confirmed (now or before) |
| 402 | Bank declined |
| 404 | Not found / not yours |
| 409 | Not pending, hold almost over, or expired during payment (money refunded) |
| 503 + `Retry-After` | Payment outcome unknown or payment service unreachable |

### `POST /v1/orders/{id}/cancel`

Same locking as confirm. `Order.Cancel` (pending only → else 409), then `ReleaseOrderSeats`: `UPDATE seats SET status='available', order_id=NULL, held_until=NULL WHERE order_id=$1 AND status='held'`. The seats are buyable immediately.

---

## Background worker — expiring holds

`cmd/worker` (`make run-worker`) runs every `WORKER_INTERVAL` (5 s):

```mermaid
sequenceDiagram
    participant W as worker
    participant DB as PostgreSQL
    loop until a batch is not full
        W->>DB: BEGIN
        W->>DB: SELECT … FROM orders WHERE status='pending' AND expires_at <= now ORDER BY expires_at LIMIT 100 FOR UPDATE SKIP LOCKED
        loop each order
            W->>DB: UPDATE seats SET status='available', order_id=NULL … WHERE order_id=$1 AND status='held'
            W->>DB: UPDATE orders SET status='expired'
        end
        W->>DB: COMMIT
    end
```

- **Several workers at once** are safe: `SKIP LOCKED` gives each transaction a different set of orders.
- **Crash mid-batch**: the transaction rolls back; the orders are still `pending` and the next round picks them up.
- **Lazy reclaim** means correctness does not depend on the worker: an expired hold can already be taken by a new order, and an expired order cannot be confirmed. The release only touches seats still pointing at the expired order.
- On SIGTERM the current round finishes, then the worker exits.

---

## Payment service — reconciliation worker

`services/payment/cmd/worker` runs every `RECONCILE_INTERVAL` (30 s). Full description: [payments.md › Reconciliation](payments.md#reconciliation-payment-worker).

```mermaid
sequenceDiagram
    participant W as payment-worker
    participant DB as payment DB
    participant K as bank
    W->>DB: ListStalePendingPayments (pending, updated_at <= now − grace)
    loop each
        W->>K: GET /v1/charges/{payment id}
        alt found
            W->>DB: settle (status + ledger, idempotent)
        else not found and older than RECONCILE_ABANDON_AFTER
            W->>DB: AbandonPayment (only if still untouched)
        end
    end
    W->>K: GET /v1/charges?since=now − window
    W->>DB: compare every charge with its payment (heal / report)
    W->>DB: ledger checks (unbalanced, sum = 0, bank_clearing = succeeded payments)
```

---

## End-to-end scenario

The typical admin flow, as exercised by `TestCatalogFlow` and `services/booking/api.http`:

```mermaid
sequenceDiagram
    actor Admin
    actor Buyer
    participant API as booking-api
    Admin->>API: POST /v1/auth/register, then make promote-admin, POST /v1/auth/login
    Admin->>API: POST /v1/venues
    Admin->>API: POST /v1/events (draft)
    Buyer->>API: GET /v1/events/{id}
    API-->>Buyer: 404 (draft is hidden)
    Admin->>API: POST /v1/events/{id}/seats
    Admin->>API: POST /v1/events/{id}/publish
    Buyer->>API: GET /v1/events, GET /v1/events/{id}/seats
    API-->>Buyer: 200 published event + seat map
    Buyer->>API: POST /v1/orders (Idempotency-Key)
    API-->>Buyer: 201 pending order, seats held 10 min
    Buyer->>API: POST /v1/orders/{id}/confirm
    API-->>Buyer: 200 confirmed (charged through the payment service), seats sold
```

Phase 4 turns the confirm hand-over between booking and payment into a saga with an outbox.
